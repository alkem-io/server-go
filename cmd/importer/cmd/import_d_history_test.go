package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
	"github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/internal/testkit"
)

const chatImportSnapshotSchema = ` CREATE TABLE rooms(room_id text);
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
 CREATE TABLE room_account_data(room_id text,user_id text,account_data_type text,content text,stream_id bigint);`

func TestImporterSameCaptureRoomTimeline(t *testing.T) {
	f := newImportFixture(t, "History actor", "History peer", "History former member")
	ctx := t.Context()
	root, srcRoom, conversation := uuid.New(), uuid.New(), uuid.New()
	_, err := f.source.Exec(ctx, `INSERT INTO messaging(id,version) VALUES($1,1);
 UPDATE platform SET "messagingId"=$1;
 INSERT INTO room(id,version,"messagesCount",type,"displayName") VALUES($2,1,999,'conversation_direct','Legacy pair');
 INSERT INTO conversation(id,version,"roomId","messagingId") VALUES($3,1,$2,$1);
 INSERT INTO conversation_membership("conversationId","actorId") VALUES($3,$4),($3,$5)`,
		pgx.QueryExecModeSimpleProtocol, root, srcRoom, conversation, f.users[0].ID, f.users[1].ID)
	require.NoError(t, err)
	staging := uuid.MustParse("00000000-0000-4000-8000-000000000013")
	attached, orphan := uuid.New(), uuid.New()
	placed, bucket, aggregator := uuid.New(), uuid.New(), uuid.New()
	missingRoot, availableReply := uuid.New(), uuid.New()
	mediaKey, roomKey := f.legacyObject(t, []byte("image")), f.legacyObject(t, []byte("other"))
	f.exec(t, `INSERT INTO storage_bucket(id,version,"allowedMimeTypes","maxFileSize") VALUES($1,1,'',0);
 INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"externalReference") VALUES
 ($2,1,$1,$4,'sent','image/png',5,'fixture-media'),($3,1,$1,$4,'unsent','image/png',5,'fixture-orphan')`, staging, attached, orphan, mediaKey)
	f.exec(t, `INSERT INTO storage_bucket(id,version,"allowedMimeTypes","maxFileSize") VALUES($1,1,'',0);
 INSERT INTO storage_aggregator(id,version,type,"directStorageId") VALUES($2,1,'conversation',$1);
 UPDATE conversation SET "storageAggregatorId"=$2 WHERE id=$3;
 INSERT INTO file(id,version,"storageBucketId","externalID","displayName","mimeType",size,"externalReference") VALUES
 ($4,1,$1,$5,'room original','image/png',5,'fixture-room-original'),
 ($6,1,$1,repeat('0',64),'missing room media','image/png',5,'fixture-missing-root'),
 ($7,1,NULL,$5,'available reply','image/png',5,'fixture-available-reply')`,
		bucket, aggregator, conversation, placed, roomKey, missingRoot, availableReply)
	snapshot := testkit.EmptyDatabase(t)
	missingActor, unavailableContributor := uuid.New(), uuid.New()
	missingRootActor := uuid.New()
	f.exec(t, `INSERT INTO actor(id,version,type,"nameID") VALUES($1,1,'virtual-contributor','fixture-unavailable')`, unavailableContributor)
	_, err = snapshot.Exec(ctx, chatImportSnapshotSchema+`
 INSERT INTO rooms VALUES('!history:fixture.internal');
 INSERT INTO room_aliases VALUES('#'||$1::uuid::text||':fixture.internal','!history:fixture.internal');
 INSERT INTO room_tags VALUES ('@'||$2::uuid::text||':fixture.internal','!history:fixture.internal','m.favourite','{"order":0.25}'),
  ('@'||$3::uuid::text||':fixture.internal','!history:fixture.internal','m.lowpriority','{}');
 INSERT INTO events VALUES
 ('$initial','!history:fixture.internal','m.room.create',1712345678000,1,'@'||$2::uuid::text||':fixture.internal',NULL,'',true,false),
 ('$parent','!history:fixture.internal','m.room.message',1712345678001,2,'@'||$2::uuid::text||':fixture.internal',NULL,NULL,true,false),
 ('$state','!history:fixture.internal','m.room.topic',1712345678002,3,'@'||$2::uuid::text||':fixture.internal',NULL,'',true,false),
 ('$poll-start','!history:fixture.internal','org.matrix.msc3381.poll.start',1712345678001,4,'@'||$2::uuid::text||':fixture.internal',NULL,NULL,true,false),
 ('$poll-response','!history:fixture.internal','org.matrix.msc3381.poll.response',1712345678002,5,'@'||$3::uuid::text||':fixture.internal',NULL,NULL,true,false),
 ('$reply','!history:fixture.internal','m.room.message',1712345678003,6,'@'||$3::uuid::text||':fixture.internal',NULL,NULL,true,false),
 ('$unknown','!history:fixture.internal','m.unmapped',1712345678004,7,'@'||$3::uuid::text||':fixture.internal',NULL,NULL,true,false),
 ('$media','!history:fixture.internal','m.room.message',1712345678005,8,'@'||$2::uuid::text||':fixture.internal',NULL,NULL,true,false),
 ('$past','!history:fixture.internal','m.room.message',1712345678006,9,'@'||$4::uuid::text||':fixture.internal',NULL,NULL,true,false),
 ('$vc','!history:fixture.internal','m.room.message',1712345678007,10,'@'||$5::uuid::text||':fixture.internal',NULL,NULL,true,false),
 ('$placed','!history:fixture.internal','m.room.message',1712345678008,11,'@'||$2::uuid::text||':fixture.internal',NULL,NULL,true,false),
 ('$other','!elsewhere:fixture.internal','m.room.topic',1712345678009,12,'@'||$2::uuid::text||':fixture.internal',NULL,'',true,false),
 ('$thread','!history:fixture.internal','m.room.message',1712345678008,17,'@'||$3::uuid::text||':fixture.internal',NULL,NULL,true,false),
 ('$threaded','!history:fixture.internal','m.room.message',1712345678007,18,'@'||$2::uuid::text||':fixture.internal',NULL,NULL,true,false);
 INSERT INTO event_relations VALUES('$thread','$parent','m.thread'),('$threaded','$parent','m.thread');
 INSERT INTO event_json VALUES
 ('$parent','!history:fixture.internal',jsonb_build_object('type','m.room.message','content',
  jsonb_build_object('msgtype','m.text','body','fixture parent','m.mentions',
   jsonb_build_object('user_ids',jsonb_build_array('@'||$3::uuid::text||':fixture.internal'))))::text,'{}'),
 ('$poll-start','!history:fixture.internal','{"type":"org.matrix.msc3381.poll.start","content":{}}','{}'),
 ('$poll-response','!history:fixture.internal','{"type":"org.matrix.msc3381.poll.response","content":{"m.relates_to":{"rel_type":"m.reference","event_id":"$poll-start"}}}','{}'),
 ('$reply','!history:fixture.internal','{"type":"m.room.message","content":{"msgtype":"m.text","body":"fixture reply","m.relates_to":{"m.in_reply_to":{"event_id":"$parent"}}}}','{}'),
 ('$unknown','!history:fixture.internal','{"type":"m.unmapped","content":{}}','{}'),
 ('$media','!history:fixture.internal','{"type":"m.room.message","content":{"msgtype":"m.image","url":"mxc://fixture.internal/fixture-media","body":"sent"}}','{}'),
 ('$past','!history:fixture.internal','{"type":"m.room.message","content":{"msgtype":"m.text","body":"historical actor"}}','{}'),
 ('$vc','!history:fixture.internal','{"type":"m.room.message","content":{"msgtype":"m.text","body":"unavailable contributor"}}','{}'),
 ('$placed','!history:fixture.internal','{"type":"m.room.message","content":{"msgtype":"m.image","url":"mxc://fixture.internal/fixture-room-original","body":"placed media"}}','{}'),
 ('$thread','!history:fixture.internal','{"type":"m.room.message","content":{"msgtype":"m.text","body":"fixture thread","m.relates_to":{"rel_type":"m.thread","event_id":"$parent"}}}','{}'),
 ('$threaded','!history:fixture.internal','{"type":"m.room.message","content":{"msgtype":"m.text","body":"fixture threaded","m.relates_to":{"rel_type":"m.thread","event_id":"$parent","is_falling_back":true,"m.in_reply_to":{"event_id":"$thread"}}}}','{}');
 INSERT INTO local_media_repository VALUES('fixture-media'),('fixture-orphan'),('fixture-room-original');
 INSERT INTO receipts_linearized VALUES
 ('!history:fixture.internal','$reply','m.read.private','@'||$2::uuid::text||':fixture.internal',NULL,'{"ts":1712345678010}',10),
 ('!history:fixture.internal','$unknown','m.read','@'||$3::uuid::text||':fixture.internal',NULL,'{}',11),
 ('!history:fixture.internal','$thread','m.read','@'||$3::uuid::text||':fixture.internal','main','{}',12),
 ('!history:fixture.internal','$other','m.read.private','@'||$3::uuid::text||':fixture.internal','main','{}',13),
 ('!history:fixture.internal','$poll-response','m.read.private','@'||$3::uuid::text||':fixture.internal','main','{}',16);
 INSERT INTO room_account_data VALUES
 ('!history:fixture.internal','@'||$2::uuid::text||':fixture.internal','m.fully_read','{"event_id":"$state"}',14),
 ('!history:fixture.internal','@'||$3::uuid::text||':fixture.internal','m.fully_read','{"event_id":"$initial"}',15)`,
		pgx.QueryExecModeSimpleProtocol, srcRoom, f.users[0].ID, f.users[1].ID, missingActor, unavailableContributor)
	require.NoError(t, err)
	_, err = snapshot.Exec(ctx, `
 WITH cases(event_id,sort,type,content) AS (VALUES
  ('$reaction',1,'m.reaction','{"m.relates_to":{"rel_type":"m.annotation","event_id":"$parent","key":"+"}}'),
  ('$replacement',2,'m.room.message','{"msgtype":"m.text","m.relates_to":{"rel_type":"m.replace","event_id":"$parent"},"m.new_content":{"body":"edited"}}'),
  ('$redaction',3,'m.room.redaction','{"redacts":"$past"}'),
  ('$nested',4,'m.room.message','{"msgtype":"m.text","m.relates_to":{"rel_type":"m.thread","event_id":"$thread"}}'),
  ('$reaction-root',5,'m.room.message','{"msgtype":"m.text","m.relates_to":{"rel_type":"m.thread","event_id":"$reaction"}}'),
  ('$replace-root',6,'m.room.message','{"msgtype":"m.text","m.relates_to":{"rel_type":"m.thread","event_id":"$replacement"}}'),
  ('$redaction-root',7,'m.room.message','{"msgtype":"m.text","m.relates_to":{"rel_type":"m.thread","event_id":"$redaction"}}'),
  ('$dependent',8,'m.room.message','{"msgtype":"m.text","m.relates_to":{"m.in_reply_to":{"event_id":"$nested"}}}'),
  ('$reaction-carrier',9,'m.reaction','{"m.relates_to":{"rel_type":"m.thread","event_id":"$parent","key":"+","m.in_reply_to":{"event_id":"$parent"}}}'),
  ('$nonboolean',10,'m.room.message','{"msgtype":"m.text","m.relates_to":{"rel_type":"m.thread","event_id":"$parent","is_falling_back":"true"}}'),
  ('$rootless-flag',11,'m.room.message','{"msgtype":"m.text","m.relates_to":{"is_falling_back":false}}'),
 ('$null-flag',12,'m.room.message','{"msgtype":"m.text","m.relates_to":{"rel_type":"m.thread","event_id":"$parent","is_falling_back":null}}'),
 ('$missing-media-root',13,'m.room.message','{"msgtype":"m.image","url":"mxc://fixture.internal/fixture-missing-root","body":"missing root"}'),
 ('$available-media-reply',14,'m.room.message','{"msgtype":"m.image","url":"mxc://fixture.internal/fixture-available-reply","body":"available reply","m.relates_to":{"m.in_reply_to":{"event_id":"$missing-media-root"}}}')
 ), headers AS (
  INSERT INTO events SELECT event_id,'!history:fixture.internal',type,1712345678020+sort,20+sort,
   '@'||$1::uuid::text||':fixture.internal',NULL,NULL,true,false FROM cases RETURNING event_id,room_id
 )
 INSERT INTO event_json SELECT h.event_id,h.room_id,jsonb_build_object('type',c.type,'content',c.content::jsonb)::text,'{}'
 FROM headers h JOIN cases c USING (event_id)`, f.users[0].ID)
	require.NoError(t, err)
	_, err = snapshot.Exec(ctx, `INSERT INTO local_media_repository VALUES ('fixture-missing-root'),('fixture-available-reply')`)
	require.NoError(t, err)
	_, err = snapshot.Exec(ctx, `UPDATE events SET sender='@'||$1::uuid::text||':fixture.internal' WHERE event_id='$missing-media-root'`,
		missingRootActor)
	require.NoError(t, err)
	// R2-IMP-CONVERSATION-ADMIN: group rooms whose same-capture m.room.create names a participant, a resolved actor who is
	// no longer a participant, an unresolvable sender, and none at all (no Synapse room)
	groups := []struct {
		room   uuid.UUID
		sender *uuid.UUID
	}{{uuid.New(), &f.users[1].ID}, {uuid.New(), &f.users[2].ID}, {uuid.New(), new(uuid.New())}, {uuid.New(), nil}}
	for i, g := range groups {
		_, err = f.source.Exec(ctx, `INSERT INTO room(id,version,"messagesCount",type,"displayName") VALUES($1,1,0,'conversation_group','Legacy group');
 INSERT INTO conversation(id,version,"roomId","messagingId") VALUES($2,1,$1,$3);
 INSERT INTO conversation_membership("conversationId","actorId") VALUES($2,$4),($2,$5)`,
			pgx.QueryExecModeSimpleProtocol, g.room, uuid.New(), root, f.users[0].ID, f.users[1].ID)
		require.NoError(t, err)
		if g.sender == nil {
			continue
		}
		_, err = snapshot.Exec(ctx, `INSERT INTO rooms VALUES('!group'||$3||':fixture.internal');
 INSERT INTO room_aliases VALUES('#'||$1::uuid::text||':fixture.internal','!group'||$3||':fixture.internal');
 INSERT INTO events VALUES('$group-create'||$3,'!group'||$3||':fixture.internal','m.room.create',1712345678000,40+$3::int,'@'||$2::uuid::text||':fixture.internal',NULL,'',true,false)`,
			pgx.QueryExecModeSimpleProtocol, g.room, *g.sender, i)
		require.NoError(t, err)
	}
	f.bindDSNs(t)
	const verifiedOrigin = "https://legacy.fixture"
	legacyPath := "/api/private/rest/storage/document/" + placed.String()
	external := verifiedOrigin + ".invalid" + legacyPath
	config, err := json.Marshal(map[string]any{
		"volume": filepath.Join(f.dir, "blobs"), "replicas": []any{}, "legacy_origins": []string{verifiedOrigin},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, "legacy-storage.json"), config, 0o600))
	_, err = snapshot.Exec(ctx, `UPDATE event_json SET json=jsonb_set(
 json::jsonb,'{content,formatted_body}',to_jsonb($1::text))::text WHERE event_id='$parent'`, legacyPath+" "+verifiedOrigin+legacyPath+" "+external)
	require.NoError(t, err)
	synapseDSN := filepath.Join(f.dir, "synapse.dsn")
	writeFixtureDSN(t, synapseDSN, snapshot)
	output, err := f.run(t, "--synapse-dsn-file", synapseDSN)
	require.NoError(t, err, string(output))
	var formatted string
	require.NoError(t, f.target.QueryRow(ctx, `SELECT payload->>'formatted_body' FROM message
 WHERE scope_id=$1 AND payload->>'body'='fixture parent'`, srcRoom).Scan(&formatted))
	nativePath := "/api/files/" + placed.String()
	require.Equal(t, nativePath+" "+nativePath+" "+external, formatted)
	// Both direct participants are admins; a resolved group creator is created_by, and admin only while a
	// participant; the others keep their member role and an unresolved room keeps the legacy-unrecorded-creator marker
	var direct string
	require.NoError(t, f.target.QueryRow(ctx, `SELECT string_agg(role::text,',' ORDER BY role::text) FROM credential WHERE resource_id=$1`,
		srcRoom).Scan(&direct))
	require.Equal(t, "admin,admin", direct)
	for i, want := range []struct {
		roles   string
		creator *uuid.UUID
	}{{"0:member,1:admin", &f.users[1].ID}, {"0:member,1:member", &f.users[2].ID}, {"0:member,1:member", nil}, {"0:member,1:member", nil}} {
		var roles string
		var creator *uuid.UUID
		require.NoError(t, f.target.QueryRow(ctx, `SELECT (SELECT string_agg((actor_id=$2)::int||':'||role::text,',' ORDER BY actor_id=$2)
 FROM credential WHERE resource_id=$1),(SELECT NULLIF(e.created_by,m.entity_id) FROM entity e,entity_marker m
 WHERE e.id=$1 AND m.name='legacy-unrecorded-creator')`, groups[i].room, f.users[1].ID).Scan(&roles, &creator))
		require.Equal(t, want.roles, roles, "group %d", i)
		require.Equal(t, want.creator, creator, "group %d", i)
	}
	var tags string
	require.NoError(t, f.target.QueryRow(ctx, `SELECT a.value::text FROM entity_actor_attribute a
 JOIN attribute_type k ON k.id=a.attribute_type_id
 WHERE a.entity_id=$1 AND a.actor_id=$1 AND a.state_key=$2 AND k.namespace='native' AND k.name='room_tags'`,
		f.users[0].ID, srcRoom.String()).Scan(&tags))
	require.JSONEq(t, `{"tags":{"m.favourite":{"order":0.25}}}`, tags)
	report := f.report(t)
	require.Equal(t, actors.Count{Read: 4, Written: 2, Skipped: 2, Refusals: map[string]receipt.Refusal{
		"missing_create_event": {Count: 1}, "unresolvable_sender": {Count: 1}}}, report["MSG02/group_creator"])
	require.Equal(t, actors.Count{Read: 2, Written: 1, Skipped: 1, Refusals: map[string]receipt.Refusal{
		"creator_not_member": {Count: 1}}}, report["MSG02/group_creator_admin"])
	var id, related, reader, mentioned uuid.UUID
	var replyRoot *uuid.UUID
	var count int
	require.NoError(t, f.target.QueryRow(ctx, `
 SELECT parent.id,reply.relation_id,reply.reply_root_id,receipt.owner_actor_id,r.message_count,(parent.payload#>>'{mentions,actors,0}')::uuid
 FROM room r JOIN message parent ON parent.scope_id=r.id AND parent.payload->>'body'='fixture parent'
 JOIN message reply ON reply.scope_id=r.id AND reply.payload->>'body'='fixture reply'
 JOIN message receipt ON receipt.scope_id=r.id AND receipt.relation_kind='receipt' AND receipt.state_key='m.read.private|unthreaded'
 WHERE r.id=$1`, srcRoom).Scan(&id, &related, &replyRoot, &reader, &count, &mentioned))
	require.Equal(t, uuid.Version(7), id.Version())
	require.Equal(t, id, related)
	require.Nil(t, replyRoot) // MSG-ELEMENT-THREADS: a plain rich reply carries its target only
	type threadFacts struct {
		Body         string
		Target, Root *uuid.UUID
		FallingBack  *bool
	}
	rows, err := f.target.Query(ctx, `SELECT m.payload->>'body',m.relation_id,m.reply_root_id,(m.payload->'is_falling_back')::boolean
 FROM message m WHERE m.scope_id=$1 AND m.payload->>'body' IN ('fixture thread','fixture threaded') ORDER BY m.payload->>'body'`, srcRoom)
	require.NoError(t, err)
	threads, err := pgx.CollectRows(rows, pgx.RowToStructByPos[threadFacts])
	require.NoError(t, err)
	require.Len(t, threads, 2)
	require.Equal(t, threadFacts{Body: "fixture thread", Root: &id}, threads[0])
	require.Equal(t, "fixture threaded", threads[1].Body)
	require.Equal(t, &id, threads[1].Root)
	require.NotNil(t, threads[1].Target)
	require.NotEqual(t, id, *threads[1].Target) // the rich target stays distinct from the root
	require.Equal(t, new(true), threads[1].FallingBack)
	var targetBody string
	require.NoError(t, f.target.QueryRow(ctx, `SELECT payload->>'body' FROM message WHERE id=$1`, *threads[1].Target).Scan(&targetBody))
	require.Equal(t, "fixture thread", targetBody)
	var orderedBodies []string
	var nativeTimes, sourceTimes []int64
	require.NoError(t, f.target.QueryRow(ctx, `
 SELECT array_agg(payload->>'body' ORDER BY origin_server_ts),
  array_agg(origin_server_ts ORDER BY origin_server_ts),
  array_agg((extract(epoch FROM created_at)*1000)::bigint ORDER BY origin_server_ts)
 FROM message WHERE scope_id=$1 AND payload->>'body' IN ('placed media','fixture thread','fixture threaded')`, srcRoom).
		Scan(&orderedBodies, &nativeTimes, &sourceTimes))
	require.Equal(t, []string{"placed media", "fixture thread", "fixture threaded"}, orderedBodies)
	require.Equal(t, []int64{1712345678008, 1712345678009, 1712345678010}, nativeTimes)
	require.Equal(t, []int64{1712345678008, 1712345678008, 1712345678007}, sourceTimes)
	require.Equal(t, f.users[0].ID, reader)
	require.Equal(t, f.users[1].ID, mentioned)
	require.Equal(t, 7, count)
	var readAnchors map[string]string
	var orderedReads []string
	var firstReadAt, lastEventAt int64
	require.NoError(t, f.target.QueryRow(ctx, `SELECT jsonb_object_agg(r.state_key,m.payload->>'body'),
  array_agg(r.state_key ORDER BY r.origin_server_ts),min(r.origin_server_ts),
  (SELECT max(origin_server_ts) FROM message WHERE scope_id=$1 AND state_key IS NULL)
 FROM message r JOIN message m ON m.id=r.relation_id WHERE r.scope_id=$1
 AND r.relation_kind IN ('receipt','fully_read')`, srcRoom).Scan(&readAnchors, &orderedReads, &firstReadAt, &lastEventAt))
	require.Equal(t, []string{
		"m.read.private|unthreaded", f.users[1].ID.String() + "|m.read|unthreaded", f.users[1].ID.String() + "|m.read|main",
		"m.fully_read", "m.read.private|main",
	}, orderedReads)
	require.Equal(t, lastEventAt+1, firstReadAt)
	require.Equal(t, map[string]string{
		"m.fully_read":                                "fixture parent",
		"m.read.private|main":                         "fixture parent",
		"m.read.private|unthreaded":                   "fixture reply",
		f.users[1].ID.String() + "|m.read|main":       "placed media",
		f.users[1].ID.String() + "|m.read|unthreaded": "fixture reply",
	}, readAnchors)
	var linked bool
	require.NoError(t, f.target.QueryRow(ctx, `SELECT EXISTS(
 SELECT FROM file f JOIN entity_marker a ON a.entity_id=f.created_by
 JOIN message m ON (m.scope_id,m.media_file_id)=(f.owner_entity_id,f.id)
 JOIN link l ON l.id=m.media_locator_id AND l.file_id=f.id
 WHERE f.id=$1 AND f.bucket_id=entity_bucket($2) AND a.name='legacy-unrecorded-creator'
 AND f.owner_entity_id=$2 AND l.uri='mxc://fixture.internal/fixture-media'
 AND EXISTS(SELECT FROM blob b JOIN blob_replica r USING(content_hash) WHERE b.content_hash=f.content_hash
  AND r.target='fixture' AND r.state='present'))
 AND NOT EXISTS(SELECT FROM file WHERE id=$3)`, attached, srcRoom, orphan).Scan(&linked))
	require.True(t, linked)
	f.migratedBlob(t, mediaKey, []byte("image"))
	require.NoError(t, f.target.QueryRow(ctx, `SELECT EXISTS(SELECT FROM file f
 JOIN message m ON (m.scope_id,m.media_file_id)=(f.owner_entity_id,f.id)
 WHERE f.id=$1 AND f.bucket_id=entity_bucket($2) AND f.owner_entity_id=$2)
 AND NOT EXISTS(SELECT FROM file WHERE id IN ($3,$4))
 AND NOT EXISTS(SELECT FROM message WHERE scope_id=$2 AND payload->>'body' IN ('missing root','available reply'))
 AND NOT EXISTS(SELECT FROM entity WHERE id=$5)`,
		placed, srcRoom, missingRoot, availableReply, missingRootActor).Scan(&linked))
	require.True(t, linked)
	require.NoError(t, f.target.QueryRow(ctx, `SELECT EXISTS(SELECT FROM message m JOIN parked_actor p ON p.id=m.sender_id
 WHERE m.scope_id=$1 AND p.id=$2 AND p.mode='scrub' AND m.payload->>'body'='historical actor')`, srcRoom, missingActor).Scan(&linked))
	require.True(t, linked)
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var receipt struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &receipt))
	require.EqualValues(t, 23, receipt.Counts["MSG01"].Read)
	require.EqualValues(t, 10, receipt.Counts["MSG01"].Written)
	require.EqualValues(t, 1, receipt.Counts["MSG01"].Refusals["unmapped_kind"].Count)
	refusals := receipt.Counts["MSG01"].Refusals
	require.Equal(t, []string{"$unknown"}, refusals["unmapped_kind"].SourceEventKeys)
	require.Equal(t, []string{"$reaction-carrier"}, refusals["invalid_thread_carrier"].SourceEventKeys)
	require.ElementsMatch(t, []string{"$nested", "$reaction-root", "$replace-root", "$redaction-root", "$dependent", "$available-media-reply"},
		refusals["unmapped_relation"].SourceEventKeys)
	require.Equal(t, []string{"$missing-media-root"}, refusals["unmapped_media"].SourceEventKeys)
	require.ElementsMatch(t, []string{"$nonboolean", "$rootless-flag", "$null-flag"}, refusals["invalid_falling_back"].SourceEventKeys)
	require.Equal(t, actors.Count{Written: 2, SourceEventKeys: []string{"$thread", "$threaded"}}, receipt.Counts["MSG01/timestamps_adjusted"])
	require.EqualValues(t, 1, receipt.Counts["MSG01"].Refusals["unmapped_sender_kind"].Count)
	require.Equal(t, actors.Count{Read: 2, Skipped: 2}, receipt.Counts["MSG01/polls_not_imported_by_design"])
	require.EqualValues(t, 7, receipt.Counts["MSG01/read_state"].Read)
	require.EqualValues(t, 5, receipt.Counts["MSG01/read_state"].Written)
	require.EqualValues(t, 1, receipt.Counts["MSG01/read_state"].Refusals["unmapped_read_event"].Count)
	require.EqualValues(t, 1, receipt.Counts["MSG01/read_state"].Refusals["no_prior_imported_message"].Count)
	reanchored := receipt.Counts["MSG01/read_state/reanchored"]
	require.EqualValues(t, 4, reanchored.Written)
	require.Len(t, reanchored.SourceEventKeys, 4)
	markerKeys := make([]map[string]any, 0, len(reanchored.SourceEventKeys))
	for _, key := range reanchored.SourceEventKeys {
		var marker map[string]any
		require.NoError(t, json.Unmarshal([]byte(key), &marker))
		markerKeys = append(markerKeys, marker)
	}
	require.Contains(t, markerKeys, map[string]any{"room": srcRoom.String(), "kind": "m.read", "actor": "@" + f.users[1].ID.String() + ":fixture.internal",
		"stream": float64(12), "thread": "main", "event": "$thread"})
	require.Len(t, receipt.Counts["MSG01/read_state"].Refusals["unmapped_read_event"].SourceEventKeys, 1)
	require.Equal(t, []uuid.UUID{missingActor}, receipt.Counts["MSG01/parked_sender"].AlteredIDs)
	require.EqualValues(t, 2, receipt.Counts["FIL04/staging"].Read)
	require.EqualValues(t, 1, receipt.Counts["FIL04/staging"].Written)
	require.Equal(t, []uuid.UUID{orphan}, receipt.Counts["FIL04/staging"].Refusals["orphaned_upload"].IDs)
}
