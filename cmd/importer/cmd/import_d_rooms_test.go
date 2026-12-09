package main

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
)

func TestImporterDirectRoomIdentityAndMembers(t *testing.T) {
	f := newImportFixture(t, "Conversation owner", "Conversation member")
	ctx := t.Context()
	messaging, conversation, roomID, refusedRoom := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err := f.source.Exec(ctx, `
 INSERT INTO messaging(id,version) VALUES($1,1);
 UPDATE platform SET "messagingId"=$1;
 INSERT INTO room(id,version,"createdDate","updatedDate","messagesCount",type,"displayName")
 VALUES($2,1,'2012-02-03T04:05:06Z','2013-02-03T04:05:06Z',0,'conversation_direct','legacy-direct'),
 ($6,1,'2012-02-03T04:05:06Z','2013-02-03T04:05:06Z',0,'conversation_group','Group with one actor');
 INSERT INTO conversation(id,version,"roomId","messagingId","updatedDate") VALUES($3,1,$2,$1,'2014-02-03T04:05:06Z'),
 ($7,1,$6,$1,'2014-02-03T04:05:06Z');
 INSERT INTO conversation_membership("conversationId","actorId","createdAt")
 VALUES($3,$4,'2015-02-03T04:05:06Z'),($3,$5,'2015-02-03T04:05:06Z'),($7,$4,'2015-02-03T04:05:06Z')`,
		pgx.QueryExecModeSimpleProtocol, messaging, roomID, conversation, f.users[0].ID, f.users[1].ID, refusedRoom, uuid.New())
	require.NoError(t, err)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))
	var valid bool
	require.NoError(t, f.target.QueryRow(ctx, `SELECT r.kind='direct' AND r.pair_key=conversation_pair($2,$3)
 AND p.entity_type='messaging' AND e.created_at='2012-02-03T04:05:06Z' AND e.updated_at='2014-02-03T04:05:06Z'
 AND NOT EXISTS(SELECT FROM profile WHERE entity_id=r.id)
 AND 2=(SELECT count(*) FROM credential c WHERE c.resource_id=r.id AND c.role::text='admin' AND c.created_at='2015-02-03T04:05:06Z') -- direct participants are admins
 FROM room r JOIN entity e ON e.id=r.id JOIN entity p ON p.id=e.parent_id WHERE r.id=$1`,
		roomID, f.users[0].ID, f.users[1].ID).Scan(&valid))
	require.True(t, valid)
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var receipt struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &receipt))
	require.EqualValues(t, 1, receipt.Counts["MSG02"].Written)
	require.Equal(t, []uuid.UUID{refusedRoom}, receipt.Counts["MSG02"].Refusals["room_member_cardinality"].IDs)
}
