package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
	importreceipt "github.com/alkem-io/server-go/cmd/importer/receipt"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestImporterDirectRoomIdentityAndMembers(t *testing.T) {
	f := newImportFixture(t, "Conversation owner", "Conversation member")
	ctx := t.Context()
	messaging, keeper, shared, other := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	group, singleDirect, emptyGroup, emptyDirect := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	missingAlias, ambiguousAlias, sharedHistory := uuid.New(), uuid.New(), uuid.New()
	peer, member := f.users[0].ID, f.users[1].ID
	longTitle := strings.Repeat("é", 129)
	f.exec(t, `
 INSERT INTO messaging(id,version) VALUES($1,1);
 UPDATE platform SET "messagingId"=$1;
 WITH input(id,kind,title,created_at,updated_at,participants) AS (VALUES
  ($2::uuid,'conversation_direct','legacy pair','2012-02-03T04:05:06Z'::timestamptz,'2013-02-03T04:05:06Z'::timestamptz,ARRAY[$9::uuid,$10::uuid]),
  ($3,'conversation_direct',NULL,'2013-02-03T04:05:06Z','2014-02-03T04:05:06Z',ARRAY[$9::uuid,$10::uuid]),
  ($4,'conversation_direct',NULL,'2014-02-03T04:05:06Z','2015-02-03T04:05:06Z',ARRAY[$9::uuid,$10::uuid]),
  ($5,'conversation_group',$11,'2015-02-03T04:05:06Z','2015-02-03T04:05:06Z',ARRAY[$9::uuid]),
  ($6,'conversation_direct',NULL,'2015-02-03T04:05:06Z','2015-02-03T04:05:06Z',ARRAY[$9::uuid]),
  ($7,'conversation_group','Empty','2015-02-03T04:05:06Z','2015-02-03T04:05:06Z','{}'),
  ($8,'conversation_direct',NULL,'2015-02-03T04:05:06Z','2015-02-03T04:05:06Z','{}'),
  ($12,'conversation_group','Missing alias','2015-02-03T04:05:06Z','2015-02-03T04:05:06Z',ARRAY[$9::uuid]),
  ($13,'conversation_group','Ambiguous alias','2015-02-03T04:05:06Z','2015-02-03T04:05:06Z',ARRAY[$9::uuid]),
  ($14,'conversation_group','Shared history','2015-02-03T04:05:06Z','2015-02-03T04:05:06Z',ARRAY[$9::uuid])
 ), rooms AS (
  INSERT INTO room(id,version,"createdDate","updatedDate","messagesCount",type,"displayName")
  SELECT id,1,created_at,updated_at,0,kind,COALESCE(title,'') FROM input RETURNING id
 ), conversations AS (
  INSERT INTO conversation(id,version,"roomId","messagingId","updatedDate")
  SELECT id,1,id,$1,updated_at FROM input JOIN rooms USING(id) RETURNING id
 )
 INSERT INTO conversation_membership("conversationId","actorId","createdAt")
 SELECT id,actor,'2015-02-03T04:05:06Z' FROM input JOIN conversations USING(id),unnest(participants) a(actor)`,
		messaging, keeper, shared, other, group, singleDirect, emptyGroup, emptyDirect, peer, member, longTitle, missingAlias, ambiguousAlias, sharedHistory)
	f.bindDSNs(t)
	snapshot := testkit.EmptyDatabase(t)
	_, err := snapshot.Exec(ctx, chatImportSnapshotSchema+`
 INSERT INTO rooms VALUES('!original:fixture.internal'),('!other:fixture.internal'),('!group:fixture.internal'),
  ('!ambiguous:example.test'),('!alternate:example.test'),('!shared:example.test');
 INSERT INTO room_aliases VALUES
  ('#'||$1::uuid::text||':fixture.internal','!original:fixture.internal'),
  ('#'||$2::uuid::text||':fixture.internal','!original:fixture.internal'),
  ('#'||$3::uuid::text||':fixture.internal','!other:fixture.internal'),
  ('#'||$4::uuid::text||':fixture.internal','!group:fixture.internal'),
  ('#'||$6::uuid::text||':fixture.internal','!original:fixture.internal'),
  ('#'||$8::uuid::text||':example.test','!ambiguous:example.test'),
  ('#'||$8::uuid::text||':example.test','!alternate:example.test'),
  ('#'||$9::uuid::text||':example.test','!shared:example.test'),
  ('#'||$10::uuid::text||':example.test','!shared:example.test');
 WITH fixture(id,physical,ts,stream,reply) AS (VALUES
  ('$first','!original:fixture.internal',10,1,NULL::text),
  ('$other-first','!other:fixture.internal',20,2,NULL),
  ('$parent','!original:fixture.internal',30,3,NULL),
  ('$other-second','!other:fixture.internal',30,4,NULL),
  ('$reply','!original:fixture.internal',20,5,'$parent'),
  ('$reply-descendant','!original:fixture.internal',22,6,'$reply'),
  ('$group','!group:fixture.internal',40,7,NULL)
 ), events_written AS (
  INSERT INTO events(event_id,room_id,type,origin_server_ts,stream_ordering,sender,processed,outlier)
  SELECT id,physical,'m.room.message',ts,stream,'@'||$5::uuid::text||':fixture.internal',true,false FROM fixture RETURNING event_id
 )
 INSERT INTO event_json
 SELECT id,physical,jsonb_build_object('type','m.room.message','content',
  jsonb_strip_nulls(jsonb_build_object('msgtype','m.text','body',id,'m.relates_to',
   CASE WHEN reply IS NOT NULL THEN jsonb_build_object('m.in_reply_to',jsonb_build_object('event_id',reply)) END)))::text,'{}'
 FROM fixture JOIN events_written ON event_id=id;
 INSERT INTO receipts_linearized VALUES
  ('!original:fixture.internal','$reply','m.read.private','@'||$5::uuid::text||':fixture.internal',NULL,'{}',8),
  ('!other:fixture.internal','$other-first','m.read.private','@'||$5::uuid::text||':fixture.internal',NULL,'{}',9),
  ('!other:fixture.internal','$other-first','m.read.private','@'||$7::uuid::text||':fixture.internal',NULL,'{}',10);
 INSERT INTO room_tags VALUES
  ('@'||$5::uuid::text||':fixture.internal','!original:fixture.internal','m.favourite','{"order":0.5}'),
  ('@'||$5::uuid::text||':fixture.internal','!other:fixture.internal','m.favourite','{"order":0.25}')`,
		pgx.QueryExecModeSimpleProtocol, keeper, shared, other, group, peer, singleDirect, member, ambiguousAlias, sharedHistory, uuid.New())
	require.NoError(t, err)
	synapseDSN := filepath.Join(f.dir, "synapse.dsn")
	writeFixtureDSN(t, synapseDSN, snapshot)
	output, err := f.run(t, "--synapse-dsn-file", synapseDSN)
	require.NoError(t, err, string(output))

	var valid bool
	require.NoError(t, f.target.QueryRow(ctx, `SELECT r.kind='direct' AND r.pair_key=conversation_pair($2,$3)
 AND p.entity_type='messaging' AND e.created_at='2012-02-03T04:05:06Z' AND e.updated_at='2015-02-03T04:05:06Z'
 AND NOT EXISTS(SELECT FROM profile WHERE entity_id=r.id)
 AND 2=(SELECT count(*) FROM credential c WHERE c.resource_id=r.id AND c.role::text='admin' AND c.created_at='2015-02-03T04:05:06Z')
 FROM room r JOIN entity e ON e.id=r.id JOIN entity p ON p.id=e.parent_id WHERE r.id=$1`,
		keeper, peer, member).Scan(&valid))
	require.True(t, valid)
	var bodies []string
	var clock, recorded []int64
	require.NoError(t, f.target.QueryRow(ctx, `SELECT array_agg(payload->>'body' ORDER BY origin_server_ts),
 array_agg(origin_server_ts ORDER BY origin_server_ts),
 array_agg((extract(epoch FROM created_at)*1000)::bigint ORDER BY origin_server_ts)
 FROM message WHERE scope_id=$1 AND payload ? 'body'`, keeper).Scan(&bodies, &clock, &recorded))
	require.Equal(t, []string{"$first", "$other-first", "$parent", "$other-second", "$reply", "$reply-descendant"}, bodies)
	require.Equal(t, []int64{10, 20, 30, 31, 32, 33}, clock)
	require.Equal(t, []int64{10, 20, 30, 30, 20, 22}, recorded)
	var parent, readAnchor, title string
	require.NoError(t, f.target.QueryRow(ctx, `SELECT p.payload->>'body' FROM message m JOIN message p ON p.id=m.relation_id
 WHERE m.scope_id=$1 AND m.payload->>'body'='$reply'`, keeper).Scan(&parent))
	require.Equal(t, "$parent", parent)
	require.NoError(t, f.target.QueryRow(ctx, `SELECT p.payload->>'body' FROM message m JOIN message p ON p.id=m.relation_id
 WHERE m.scope_id=$1 AND m.state_key='m.read.private|unthreaded'`, keeper).Scan(&readAnchor))
	require.Equal(t, "$parent", readAnchor)
	require.NoError(t, f.target.QueryRow(ctx, `SELECT p.display_name FROM room r JOIN profile p ON p.entity_id=r.id
 WHERE r.id=$1 AND r.kind='group' AND r.message_count=1
 AND 1=(SELECT count(*) FROM credential c WHERE c.resource_id=r.id AND c.actor_id=$2 AND c.role::text='member')`,
		group, peer).Scan(&title))
	require.Equal(t, strings.Repeat("é", 128), title)

	var pins, excluded, remapped int
	require.NoError(t, f.target.QueryRow(ctx, `SELECT count(*) FROM entity_actor_attribute
 WHERE state_key=$1::uuid::text AND value#>>'{tags,m.favourite,order}'='0.25'`, keeper).Scan(&pins))
	require.Equal(t, 1, pins)
	require.NoError(t, f.target.QueryRow(ctx, `SELECT count(*) FROM room WHERE id=ANY($1)`,
		[]uuid.UUID{shared, other, singleDirect, emptyGroup, emptyDirect}).Scan(&excluded))
	require.Zero(t, excluded)
	require.NoError(t, f.source.QueryRow(ctx, `SELECT count(*) FROM import_mapping.entity_ids
 WHERE source_table='room' AND target_id=$1 AND source_id=ANY($2)`,
		keeper, []uuid.UUID{shared, other}).Scan(&remapped))
	require.Equal(t, 2, remapped)

	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var result struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &result))
	require.EqualValues(t, 7, result.Counts["MSG02"].Written)
	require.ElementsMatch(t, []uuid.UUID{singleDirect, emptyGroup, emptyDirect}, result.Counts["MSG02"].Refusals["room_member_cardinality"].IDs)
	require.ElementsMatch(t, []uuid.UUID{shared, other}, result.Counts["MSG02/merged_direct_rooms"].AlteredIDs)
	t.Run("merged room mappings", func(t *testing.T) {
		require.ElementsMatch(t, []importreceipt.IDMapping{{SourceID: shared, TargetID: keeper}, {SourceID: other, TargetID: keeper}},
			result.Counts["MSG02/merged_direct_rooms"].Mappings)
	})
	require.Equal(t, []uuid.UUID{group}, result.Counts["MSG02/shortened_group_titles"].AlteredIDs)
	require.EqualValues(t, 7, result.Counts["MSG01"].Written)
	t.Run("alias refusal reasons", func(t *testing.T) {
		require.EqualValues(t, 3, result.Counts["EXT01/unmapped_rooms"].Skipped)
		require.Equal(t, map[uuid.UUID]string{
			missingAlias: "missing_synapse_alias", ambiguousAlias: "ambiguous_synapse_alias", sharedHistory: "shared_synapse_history",
		}, result.Counts["EXT01/unmapped_rooms"].FailureReasons)
	})
	markers := result.Counts["MSG01/read_state"]
	require.EqualValues(t, 3, markers.Read)
	require.EqualValues(t, 1, markers.Written)
	require.EqualValues(t, 2, markers.Skipped)
	require.EqualValues(t, 1, markers.Refusals["merged_source_read_marker"].Count)
	require.EqualValues(t, 1, markers.Refusals["no_contiguous_read_prefix"].Count)
	require.EqualValues(t, 2, result.Counts["MSG01/read_state/source_consumed"].Read)
	require.EqualValues(t, 1, result.Counts["MSG01/read_state/reanchored"].Written)
}
