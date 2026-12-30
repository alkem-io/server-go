package migrations_test

import (
	"context"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/migrations"
)

// A reply, reaction or edit redacted or erased before #237 loses what hangs below it on upgrade, as one redacted or
// erased from then on does; the stub, its redactions, a redacted root's relations and every other relation stay, a read
// marker keeps naming the removed reaction, and every remaining reaction and edit names its chain root.
func TestUpgradeDeletesRelationsBelowEarlierRedactionsAndNamesChainRoots(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	released := fstest.MapFS{}
	names, err := fs.Glob(migrations.FS, "*.up.sql")
	require.NoError(t, err)
	for _, name := range names {
		if strings.HasSuffix(name, "_message_thread_reads.up.sql") {
			break
		}
		body, err := migrations.FS.ReadFile(name)
		require.NoError(t, err)
		released[name] = &fstest.MapFile{Data: body}
	}
	pool := testkit.EmptyDatabase(t)
	require.NoError(t, migrations.UpFrom(ctx, pool, released))
	people := map[string]uuid.UUID{}
	for _, name := range []string{"Creator", "Peer", "Erased"} {
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph($1,$1||'@test.invalid',$2,'Person',$2||' Person')->>'user_id')::uuid`,
			strings.ToLower(name), name).Scan(&id))
		people[name] = id
	}
	creator, peer, erased := people["Creator"], people["Peer"], people["Erased"]
	var room uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_entity_with_profile('room',(SELECT id FROM entity WHERE entity_type='messaging'),
 NULL,'Room',NULL,p_created_by=>$1,p_detail=>'{"kind":"group"}')`, creator).Scan(&room))
	ts := int64(1000)
	post := func(sender uuid.UUID, kind string, root, target *uuid.UUID) uuid.UUID {
		t.Helper()
		ts++
		var relation *string
		if target != nil {
			relation = &kind
		}
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,origin_server_ts,kind_id,sender_id,reply_root_id,relation_id,relation_kind,payload)
 SELECT $1,$2,id,$3,$4,$5,$6,CASE name WHEN 'redaction' THEN '{}'::jsonb WHEN 'reaction' THEN '{"key":"👍"}' ELSE '{"body":"text"}' END
   || jsonb_build_object('refs',jsonb_build_object('actors',jsonb_build_array($3::uuid),'subjects','[]'::jsonb))
 FROM attribute_type WHERE namespace='native' AND kind='message' AND name=$7 RETURNING id`,
			room, ts, sender, root, target, relation, kind).Scan(&id))
		return id
	}
	// The redaction trigger strips each target and its edits as it always has.
	root := post(creator, "text", nil, nil)
	reply := post(peer, "text", &root, nil)
	onReply := post(creator, "reaction", nil, &reply)
	onReaction := post(peer, "reaction", nil, &onReply)
	replyEdit := post(peer, "replace", nil, &reply)
	onReplyEdit := post(creator, "reaction", nil, &replyEdit)
	undo := post(peer, "redaction", nil, &onReaction)
	replyRedaction := post(peer, "redaction", nil, &reply)
	reaction := post(creator, "reaction", nil, &root)
	onRedacted := post(peer, "reaction", nil, &reaction)
	reactionRedaction := post(creator, "redaction", nil, &reaction)
	second := post(creator, "text", &root, nil)
	secondEdit := post(creator, "replace", nil, &second)
	onSecondEdit := post(peer, "reaction", nil, &secondEdit)
	onSecond := post(peer, "reaction", nil, &second)
	editRedaction := post(creator, "redaction", nil, &secondEdit)
	gone := post(erased, "text", &root, nil)
	onGone := post(peer, "reaction", nil, &gone)
	goneEdit := post(erased, "replace", nil, &gone)
	onGoneEdit := post(creator, "reaction", nil, &goneEdit)
	kept := post(peer, "text", &root, nil)
	onKept := post(creator, "reaction", nil, &kept)
	keptEdit := post(peer, "replace", nil, &kept)
	onKeptEdit := post(creator, "reaction", nil, &keptEdit)
	other := post(creator, "text", nil, nil)
	onOther := post(peer, "reaction", nil, &other)
	otherAnswer := post(peer, "text", &other, nil)
	otherEdit := post(creator, "replace", nil, &other)
	onOtherEdit := post(peer, "reaction", nil, &otherEdit)
	otherRedaction := post(creator, "redaction", nil, &other)
	// Erasing a sender strips their timeline messages through the message guard's scrub path.
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.message_scrub_actor',$1::text,true)`, erased); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE message SET payload=jsonb_build_object('refs',payload->'refs') WHERE sender_id=$1`, erased)
		return err
	}))
	_, err = pool.Exec(ctx, `INSERT INTO read_marker(room_id,reader_id,kind,category,target_id,target_ts)
 SELECT $1,$2,'receipt','unthreaded',id,origin_server_ts FROM message WHERE id=$3`, room, creator, onReply)
	require.NoError(t, err)

	require.NoError(t, migrations.Up(ctx, pool))
	require.NoError(t, migrations.Check(ctx, pool))
	rows, err := pool.Query(ctx, `SELECT id FROM message WHERE scope_id=$1`, room)
	require.NoError(t, err)
	stored, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	require.ElementsMatch(t, []uuid.UUID{root, reply, replyRedaction, reaction, reactionRedaction, second, secondEdit, onSecond,
		editRedaction, gone, kept, onKept, keptEdit, onKeptEdit, other, onOther, otherAnswer, otherEdit, onOtherEdit, otherRedaction}, stored,
		"gone: below the redacted reply %v, the redacted reaction %v, the redacted edit %v and the erased reply %v",
		[]uuid.UUID{onReply, onReaction, replyEdit, onReplyEdit, undo}, onRedacted, onSecondEdit, []uuid.UUID{onGone, goneEdit, onGoneEdit})
	var target uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT target_id FROM read_marker WHERE room_id=$1 AND reader_id=$2`, room, creator).Scan(&target))
	require.Equal(t, onReply, target, "a receipt keeps its position on the removed reaction")
	roots := map[uuid.UUID]uuid.UUID{}
	rows, err = pool.Query(ctx, `SELECT id,relation_root_id FROM message WHERE scope_id=$1 AND relation_root_id IS NOT NULL`, room)
	require.NoError(t, err)
	var id, chainRoot uuid.UUID
	_, err = pgx.ForEachRow(rows, []any{&id, &chainRoot}, func() error { roots[id] = chainRoot; return nil })
	require.NoError(t, err)
	require.Equal(t, map[uuid.UUID]uuid.UUID{reaction: root, secondEdit: root, onSecond: root, onKept: root, keptEdit: root,
		onKeptEdit: root, onOther: other, otherEdit: other, onOtherEdit: other}, roots)
}
