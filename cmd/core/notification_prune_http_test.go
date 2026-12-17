package main

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestOperatorPrunesNotificationInboxAndReceivesAuditIDOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFileFixture(t)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `
INSERT INTO credential(actor_id,resource_id,role) VALUES($1, platform_id(), 'operations-admin');`, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `
INSERT INTO notification(id,type_id,recipient_id,outbox_id,created_at)
SELECT uuidv7(),t.id,$1::uuid,i,now()-make_interval(mins=>i)
FROM generate_series(1,101) i, attribute_type t WHERE t.namespace='core' AND t.name='mention'
UNION ALL
SELECT uuidv7(),t.id,$1::uuid,102,now()-interval '91 days'
FROM attribute_type t WHERE t.namespace='core' AND t.name='mention'`, f.member)
	require.NoError(t, err)
	const command = `mutation {ops(command:"prune-notifications"){command ok output auditEntryId}}`
	remaining := func() int {
		var n int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM notification WHERE recipient_id=$1`, f.member).Scan(&n))
		return n
	}
	require.Equal(t, []string{"FORBIDDEN"}, f.do(t, f.outsider, command, nil).codes())
	require.Equal(t, 102, remaining())

	query := "AppendAuditEntry"
	f.faults.fail.Store(&query)
	failed := f.do(t, f.admin, command, nil)
	f.faults.fail.Store(nil)
	require.NotEmpty(t, failed.Errors)
	require.Equal(t, 102, remaining(), "an unrecorded prune left its inbox intact")

	var response struct {
		Ops struct {
			Command      string
			OK           bool
			Output       json.RawMessage
			AuditEntryID uuid.UUID
		}
	}
	reply := f.do(t, f.admin, command, nil)
	require.Empty(t, reply.Errors)
	require.NoError(t, json.Unmarshal(reply.Data, &response))
	require.Equal(t, "prune-notifications", response.Ops.Command)
	require.True(t, response.Ops.OK)
	require.JSONEq(t, `{"removedCountOutsideRetentionPeriod":1,"removedCountExceedingUserLimit":1}`, string(response.Ops.Output))
	require.Equal(t, 100, remaining())

	var payload json.RawMessage
	require.NoError(t, f.pool.QueryRow(ctx, `
SELECT payload FROM audit_entry WHERE id=$1 AND initiator_id=$2 AND effective_actor_id=$2
  AND category='platform_operations' AND action='prune-notifications' AND outcome='completed'`,
		response.Ops.AuditEntryID, f.admin).Scan(&payload))
	require.JSONEq(t, string(response.Ops.Output), string(payload))
}
