package main

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
)

type opsResult struct {
	Command      string
	Ok           bool
	AuditEntryID uuid.UUID
}

const opsDocument = `mutation($c:String!){ops(command:$c){command ok auditEntryId}}`

func TestOpsReindexCommitsAuditAndOutboxCommand(t *testing.T) {
	var ops *app.OpsService
	f := newFileFixture(t, func(s *app.Services, _ *postgres.Store) { ops = s.Ops })
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'operations-admin')`, f.outsider)
	require.NoError(t, err)
	audits := func() (n int) {
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_entry WHERE category='platform_operations' AND action='reindex'`).Scan(&n))
		return n
	}
	reindex := func(actor uuid.UUID, command string) (fileAnswer, opsResult) {
		answer := f.do(t, actor, opsDocument, map[string]any{"c": command})
		var data struct{ Ops opsResult }
		if len(answer.Errors) == 0 {
			require.NoError(t, json.Unmarshal(answer.Data, &data))
		}
		return answer, data.Ops
	}
	require.False(t, ops.SearchEnabled)
	ops.SearchEnabled = true
	commands := func() (n int) {
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM outbox WHERE kind=$1`, app.SearchReindexKind).Scan(&n))
		return n
	}

	answer, result := reindex(f.outsider, "reindex")
	require.Empty(t, answer.Errors)
	require.True(t, result.Ok)
	require.Equal(t, "reindex", result.Command)
	var category, action, outcome string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT category,action,outcome FROM audit_entry WHERE id=$1`, result.AuditEntryID).Scan(&category, &action, &outcome))
	require.Equal(t, []string{"platform_operations", "reindex", "requested"}, []string{category, action, outcome})
	var commandAudit uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (payload->>'audit_id')::uuid FROM outbox WHERE kind=$1`, app.SearchReindexKind).Scan(&commandAudit))
	require.Equal(t, result.AuditEntryID, commandAudit)

	answer, _ = reindex(f.admin, "reindex")
	require.Equal(t, []string{"FORBIDDEN"}, answer.codes(), "the operations privilege on the platform only")
	statement := "DecideAccess"
	f.faults.fail.Store(&statement)
	answer, _ = reindex(f.outsider, "reindex")
	f.faults.fail.Store(nil)
	require.NotEmpty(t, answer.codes(), "operations refuses to enqueue when the privilege check fails")
	require.Equal(t, 1, audits())
	require.Equal(t, 1, commands())
	statement = "AppendAuditEntry"
	f.faults.fail.Store(&statement)
	answer, _ = reindex(f.outsider, "reindex")
	f.faults.fail.Store(nil)
	require.NotEmpty(t, answer.codes(), "no pass without its audit entry")
	answer, _ = reindex(f.outsider, "outbox-replay")
	require.Equal(t, []string{"VALIDATION"}, answer.codes(), "only reindex is built")
	require.Equal(t, 1, audits(), "a refused command has no effect")
	require.Equal(t, 1, commands())
	statement = "InsertOutbox"
	f.faults.fail.Store(&statement)
	answer, _ = reindex(f.outsider, "reindex")
	f.faults.fail.Store(nil)
	require.NotEmpty(t, answer.codes(), "a failed enqueue rolls back the audit too")
	require.Equal(t, 1, audits())
	require.Equal(t, 1, commands())

	ops.SearchEnabled = false
	answer, result = reindex(f.outsider, "reindex")
	require.Empty(t, answer.Errors)
	require.False(t, result.Ok)
	require.NotEqual(t, uuid.Nil, result.AuditEntryID)
	require.Equal(t, 2, audits())
	require.Equal(t, 1, commands())
}
