package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
	"github.com/alkem-io/server-go/internal/testkit"
)

func (f *importFixture) sourceComments(t *testing.T, post uuid.UUID) uuid.UUID {
	t.Helper()
	room := uuid.New()
	_, err := f.source.Exec(t.Context(), `INSERT INTO room(id,version,"createdDate","updatedDate",type,"displayName","messagesCount")
 VALUES($1,1,'2010-01-02T03:04:05Z','2010-06-07T08:09:10Z','callout','Source comments',999);
 UPDATE callout SET "commentsId"=$1 WHERE id=$2`, pgx.QueryExecModeSimpleProtocol, room, post)
	require.NoError(t, err)
	return room
}

// synapseCapture is a synthetic same-capture Synapse holding each given source room under its legacy alias; a true room
// carries one text message (HISTORY), a false one none (EXAMINED_EMPTY); each poll room also carries a legacy poll start and
// response. It returns the importer arguments that bind it.
func (f *importFixture) synapseCapture(t *testing.T, rooms map[uuid.UUID]bool, pollRooms ...uuid.UUID) []string {
	t.Helper()
	snapshot := testkit.EmptyDatabase(t)
	_, err := snapshot.Exec(t.Context(), `
 CREATE TABLE rooms(room_id text);
 CREATE TABLE room_aliases(room_alias text,room_id text);
 CREATE TABLE room_tags(user_id text,room_id text,tag text,content text);
 CREATE TABLE events(event_id text,room_id text,type text,origin_server_ts bigint,stream_ordering bigint,sender text,
  rejection_reason text,state_key text,processed boolean,outlier boolean);
 CREATE TABLE event_json(event_id text,room_id text,json text,internal_metadata text);
 CREATE TABLE event_relations(event_id text,relates_to_id text,relation_type text);
 CREATE TABLE state_events(event_id text);
 CREATE TABLE redactions(event_id text,redacts text);
 CREATE TABLE rejections(event_id text);
 CREATE TABLE receipts_linearized(room_id text,event_id text,receipt_type text,user_id text,thread_id text,data text,stream_id bigint);
 CREATE TABLE local_media_repository(media_id text PRIMARY KEY);
 CREATE TABLE room_account_data(room_id text,user_id text,account_data_type text,content text,stream_id bigint)`)
	require.NoError(t, err)
	order := int64(0)
	for room, history := range rooms {
		external := "!" + room.String()[:8] + ":fixture.internal"
		_, err = snapshot.Exec(t.Context(), `INSERT INTO rooms VALUES($1); INSERT INTO room_aliases VALUES('#'||$2::uuid::text||':fixture.internal',$1)`,
			pgx.QueryExecModeSimpleProtocol, external, room)
		require.NoError(t, err)
		if history {
			order++
			event := "$" + room.String()[:8]
			_, err = snapshot.Exec(t.Context(), `INSERT INTO events VALUES($1,$2,'m.room.message',1712345678000+$3,$3,'@'||$4::uuid::text||':fixture.internal',NULL,NULL,true,false);
 INSERT INTO event_json VALUES($1,$2,'{"type":"m.room.message","content":{"msgtype":"m.text","body":"fixture comment"}}','{}')`,
				pgx.QueryExecModeSimpleProtocol, event, external, order, f.users[0].ID)
			require.NoError(t, err)
		}
	}
	for _, room := range pollRooms {
		external := "!" + room.String()[:8] + ":fixture.internal"
		for _, kind := range []string{"org.matrix.msc3381.poll.start", "org.matrix.msc3381.poll.response"} {
			order++
			event := "$" + room.String()[:8] + kind[len(kind)-5:]
			_, err = snapshot.Exec(t.Context(), `INSERT INTO events VALUES($1,$2,$3,1712345678000+$4,$4,'@'||$5::uuid::text||':fixture.internal',NULL,NULL,true,false);
 INSERT INTO event_json VALUES($1,$2,jsonb_build_object('type',$3::text,'content','{}'::jsonb)::text,'{}')`,
				pgx.QueryExecModeSimpleProtocol, event, external, kind, order, f.users[0].ID)
			require.NoError(t, err)
		}
	}
	path := filepath.Join(f.dir, "synapse.dsn")
	writeFixtureDSN(t, path, snapshot)
	return []string{"--synapse-dsn-file", path}
}

func TestImporterPostCommentsHistoryAndInitialization(t *testing.T) {
	f := newImportFixture(t, "Comments author")
	body := "Unchanged complete body"
	posts := make([]uuid.UUID, 3, 4)
	for i := range posts {
		posts[i] = f.textCallout(t, f.spaces[i], &f.users[0].ID, "published", &body)
	}
	carried, empty := f.sourceComments(t, posts[0]), f.sourceComments(t, posts[1])
	response, responseProfile, responseRoom := uuid.New(), uuid.New(), uuid.New()
	_, err := f.source.Exec(t.Context(), `UPDATE callout SET settings=jsonb_set(settings,'{framing,commentsEnabled}','true') WHERE id=$1;
 INSERT INTO room(id,version,"createdDate","updatedDate",type,"displayName","messagesCount") VALUES($2,1,'2011-02-03T04:05:06Z','2011-07-08T09:10:11Z','post','Response comments',777);
 INSERT INTO profile(id,version,type,"displayName",description) VALUES($3,1,'post','Response body',$4);
 INSERT INTO post(id,version,"nameID","createdBy","profileId","commentsId") VALUES($5,1,'comments-response',$6,$3,$2);
 INSERT INTO callout_contribution(id,version,type,"sortOrder","calloutId","postId") VALUES($7,1,'post',0,$8,$5)`,
		pgx.QueryExecModeSimpleProtocol, posts[1], responseRoom, responseProfile, body, response, f.users[0].ID, uuid.New(), posts[0])
	require.NoError(t, err)
	capture := f.synapseCapture(t, map[uuid.UUID]bool{carried: true, empty: false, responseRoom: true})
	f.bindDSNs(t)
	before := time.Now().UTC()
	out, err := f.run(t, capture...)
	require.NoError(t, err, string(out))
	after := time.Now().UTC()
	posts = append(posts, response)
	initialized := []time.Time{}
	for _, post := range posts {
		var id, creator uuid.UUID
		var created, updated time.Time
		var count, profiles, grants int
		var last *time.Time
		var kind string
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT e.id,e.created_by,e.created_at,e.updated_at,r.kind,r.message_count,r.last_message_at,
 (SELECT count(*) FROM profile WHERE entity_id=e.id),(SELECT count(*) FROM credential WHERE resource_id=e.id)
 FROM entity e JOIN room r ON r.id=e.id WHERE e.parent_id=$1`, post).Scan(&id, &creator, &created, &updated, &kind, &count, &last, &profiles, &grants))
		var marker uuid.UUID
		require.NoError(t, f.target.QueryRow(t.Context(), `SELECT entity_id FROM entity_marker WHERE name='legacy-unrecorded-creator'`).Scan(&marker))
		require.Equal(t, marker, creator)
		require.Equal(t, "comments", kind)
		if post == posts[0] || post == response { // the capture's message reaches the carried room through the history family
			require.Equal(t, 1, count)
			require.NotNil(t, last)
		} else {
			require.Zero(t, count)
			require.Nil(t, last)
		}
		require.Equal(t, 1, profiles, "a content room carries its owner's name (rooms.SyncNamesSQL)")
		require.Zero(t, grants)
		switch post {
		case posts[0]:
			require.Equal(t, carried, id)
			require.Equal(t, time.Date(2010, 1, 2, 3, 4, 5, 0, time.UTC), created.UTC())
			require.Equal(t, time.Date(2010, 6, 7, 8, 9, 10, 0, time.UTC), updated.UTC())
		case response:
			require.Equal(t, responseRoom, id)
			require.Equal(t, time.Date(2011, 2, 3, 4, 5, 6, 0, time.UTC), created.UTC())
			require.Equal(t, time.Date(2011, 7, 8, 9, 10, 11, 0, time.UTC), updated.UTC())
		default:
			require.Equal(t, uuid.Version(7), id.Version())
			require.NotEqual(t, empty, id)
			require.True(t, !created.Before(before) && !created.After(after))
			require.Equal(t, created, updated)
			initialized = append(initialized, created)
		}
	}
	require.Equal(t, initialized[0], initialized[1], "new children use the single load transaction's default timestamp")
	var children, duplicate int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM room),
 (SELECT count(*) FROM (SELECT parent_id FROM entity WHERE entity_type='room' GROUP BY parent_id HAVING count(*)<>1) x)`).Scan(&children, &duplicate))
	require.Equal(t, 4, children)
	require.Zero(t, duplicate)
	output, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var report struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(output, &report))
	require.EqualValues(t, 2, report.Counts["PST06/carried"].Written)
	require.EqualValues(t, 2, report.Counts["PST06/initialized"].Written)
	require.Equal(t, actors.Count{Read: 3, Written: 2, Skipped: 1}, report.Counts["PST06/history"], "three source rooms examined in the capture, two with history")
	require.Equal(t, []uuid.UUID{empty}, report.Counts["PST06/omitted_empty_source"].SkippedIDs)
}

// The comments history comes from the same-capture Synapse in-process: rooms without a
// capture, or a source room the capture does not resolve (UNKNOWN, never false), stop the import before any write.
func TestImporterPostCommentsHistoryRefusals(t *testing.T) {
	for defect, expected := range map[string]string{"no capture": "need the same-capture Synapse", "unknown room": "unknown in the same capture"} {
		t.Run(defect, func(t *testing.T) {
			f := newImportFixture(t, "History input author")
			body := "Original body"
			post := f.textCallout(t, f.spaces[0], &f.users[0].ID, "published", &body)
			f.sourceComments(t, post)
			var args []string
			if defect == "unknown room" {
				args = f.synapseCapture(t, map[uuid.UUID]bool{uuid.New(): true})
			}
			f.bindDSNs(t)
			out, err := f.run(t, args...)
			require.Error(t, err, string(out))
			require.Contains(t, string(out), expected)
			var posts int
			require.NoError(t, f.target.QueryRow(t.Context(), `SELECT count(*) FROM post`).Scan(&posts))
			require.Zero(t, posts)
			_, err = os.Stat(f.output)
			require.True(t, os.IsNotExist(err))
		})
	}
}

func TestImporterPostCommentsRejectsUnselectedSourceOwner(t *testing.T) {
	f := newImportFixture(t, "Shared source room author")
	body := "Selected complete body"
	post := f.textCallout(t, f.spaces[0], &f.users[0].ID, "published", &body)
	room := f.sourceComments(t, post)
	_, err := f.source.Exec(t.Context(), `INSERT INTO profile(id,version,type,"displayName") VALUES($1,1,'post','Unselected response');
 INSERT INTO post(id,version,"nameID","createdBy","profileId","commentsId") VALUES($2,1,'unselected-response',$3,$1,$4)`,
		pgx.QueryExecModeSimpleProtocol, uuid.New(), uuid.New(), f.users[0].ID, room)
	require.NoError(t, err)
	capture := f.synapseCapture(t, map[uuid.UUID]bool{room: true})
	f.bindDSNs(t)
	out, err := f.run(t, capture...)
	require.Error(t, err, string(out))
	require.Contains(t, string(out), "23514")
	var posts, rooms int
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM post),(SELECT count(*) FROM room)`).Scan(&posts, &rooms))
	require.Zero(t, posts)
	require.Zero(t, rooms)
}

// Legacy poll events are not history. A room with a message and poll events is HISTORY,
// a room with poll events only is EXAMINED_EMPTY; neither is unknown.
func TestImporterPostCommentsPollEventsAreNotHistory(t *testing.T) {
	f := newImportFixture(t, "Poll comments author")
	body := "Poll room body"
	posts := []uuid.UUID{f.textCallout(t, f.spaces[0], &f.users[0].ID, "published", &body), f.textCallout(t, f.spaces[1], &f.users[0].ID, "published", &body)}
	withMessage, pollsOnly := f.sourceComments(t, posts[0]), f.sourceComments(t, posts[1])
	capture := f.synapseCapture(t, map[uuid.UUID]bool{withMessage: true, pollsOnly: false}, withMessage, pollsOnly)
	f.bindDSNs(t)
	out, err := f.run(t, capture...)
	require.NoError(t, err, string(out))
	var carried, initialized bool
	require.NoError(t, f.target.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM room WHERE id=$1),
 EXISTS(SELECT FROM entity WHERE parent_id=$2 AND entity_type='room' AND id<>$3)`, withMessage, posts[1], pollsOnly).Scan(&carried, &initialized))
	require.True(t, carried, "a room with a message and poll events keeps its source identity")
	require.True(t, initialized, "a room with poll events only gets a native child")
	require.Equal(t, actors.Count{Read: 2, Written: 1, Skipped: 1}, f.report(t)["PST06/history"])
}
