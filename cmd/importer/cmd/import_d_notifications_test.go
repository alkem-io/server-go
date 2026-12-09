package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/actors"
)

func TestImporterOtherHistoricalAuditCategories(t *testing.T) {
	f := newImportFixture(t, "Audit contributor")
	ctx := t.Context()
	operation, deletion, unknown, outcomeOnly, rejected, resource := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	subject := f.users[0].ID
	_, err := f.source.Exec(ctx, `ALTER TYPE platform_audit_category ADD VALUE 'authentication'`)
	require.NoError(t, err)
	_, err = f.source.Exec(ctx, `INSERT INTO platform_audit_entry
 (id,"rowId",category,"subjectUserId","initiatorUserId","initiatorRole",outcome,details)
 VALUES($1,1,'platform_operations',$2,$2,'self','operation_succeeded','{"action":"fixture-operation","result":42}'),
 ($3,2,'account_deletion',$2,$2,'self','account_deleted','{"source":"fixture"}'),
 ($4,3,'authentication',$2,$2,'self','observed','{"action":"fixture-auth"}'),
 ($5,4,'authentication',$2,$2,'self','configuration_changed','{}'),
 ($6,5,'platform_role_assignment',$2,$2,'self','role_grant_rejected','{}'),($7,6,'platform_resource',$2,$2,'self','configuration_changed','{}')`,
		operation, subject, deletion, unknown, outcomeOnly, rejected, resource)
	require.NoError(t, err)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))
	var category, action, outcome string
	var actor uuid.UUID
	var payload []byte
	const row = `SELECT category,action,outcome,subject_id,payload FROM audit_entry WHERE id=$1`
	require.NoError(t, f.target.QueryRow(ctx, row, operation).Scan(&category, &action, &outcome, &actor, &payload))
	require.Equal(t, "platform_operations", category)
	require.Equal(t, "fixture-operation", action)
	require.Equal(t, "operation_succeeded", outcome)
	require.Equal(t, subject, actor)
	require.JSONEq(t, `{"action":"fixture-operation","result":42}`, string(payload))
	require.NoError(t, f.target.QueryRow(ctx, row, deletion).Scan(&category, &action, &outcome, &actor, &payload))
	require.Equal(t, "actor_parked", category)
	require.Equal(t, "account_deleted", action)
	require.Equal(t, "account_deleted", outcome)
	require.JSONEq(t, `{"source":"fixture"}`, string(payload))
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var receipt struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &receipt))
	require.EqualValues(t, 6, receipt.Counts["audit_entry"].Read)
	require.EqualValues(t, 6, receipt.Counts["audit_entry"].Written) // authentication is declared
	require.Equal(t, actors.Count{Read: 2, Written: 2, SkippedIDs: []uuid.UUID{}}, receipt.Counts["audit/category/authentication"])
	require.NoError(t, f.target.QueryRow(ctx, row, unknown).Scan(&category, &action, &outcome, &actor, &payload))
	require.Equal(t, "authentication", category)
	require.Equal(t, "fixture-auth", action)
	require.Equal(t, "observed", outcome)
	require.JSONEq(t, `{"action":"fixture-auth"}`, string(payload))
	// The second-factor writer records no details.action: the action is its recorded outcome.
	require.NoError(t, f.target.QueryRow(ctx, row, outcomeOnly).Scan(&category, &action, &outcome, &actor, &payload))
	require.Equal(t, "authentication", category)
	require.Equal(t, "configuration_changed", action)
	require.Equal(t, "configuration_changed", outcome)
	// So do the role and resource writers for every outcome, including a rejected grant (S19: every legacy row imports).
	for id, want := range map[uuid.UUID][2]string{rejected: {"platform_role_assignment", "role_grant_rejected"}, resource: {"platform_resource", "configuration_changed"}} {
		require.NoError(t, f.target.QueryRow(ctx, row, id).Scan(&category, &action, &outcome, &actor, &payload))
		require.Equal(t, [3]string{want[0], want[1], want[1]}, [3]string{category, action, outcome})
	}
}

func TestImporterInboxHistoryAndRefusals(t *testing.T) {
	f := newImportFixture(t, "Inbox actor", "Inbox recipient")
	ctx := t.Context()
	recipient, actor := f.users[1].ID, f.users[0].ID
	recent, pruned, unmapped, leads := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	_, err := f.source.Exec(ctx, `INSERT INTO in_app_notification
 (id,version,"rowId",type,state,category,"triggeredAt","receiverID","triggeredByID",payload)
 VALUES($1,1,1,'USER_MESSAGE','read','messages',now() AT TIME ZONE 'UTC',$4,$5,'{"discard":"old frozen display"}'),
 ($2,1,2,'USER_MESSAGE','unread','messages',(now()-interval '3 days') AT TIME ZONE 'UTC',$4,$5,'{}'),
 ($3,1,3,'UNKNOWN_EVENT','unread','messages',now() AT TIME ZONE 'UTC',$4,$5,'{}'),
 ($6,1,4,'SPACE_LEAD_COMMUNICATION_MESSAGE','unread','space',now() AT TIME ZONE 'UTC',$4,$5,'{}')`,
		recent, pruned, unmapped, recipient, actor, leads)
	require.NoError(t, err)
	configPath := filepath.Join(t.TempDir(), "alkemio.yml")
	require.NoError(t, os.WriteFile(configPath, []byte("core: {notifications: {inbox: {days: 2, cap: 1}}}\n"), 0o600))
	t.Setenv("ALKEMIO_CONFIG_PATH", configPath)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))

	var id uuid.UUID
	var sequence int64
	var state, purpose string
	var payload []byte
	require.NoError(t, f.target.QueryRow(ctx, `SELECT n.id,n.outbox_id,n.state,t.name,n.payload FROM notification n JOIN attribute_type t ON t.id=n.type_id WHERE n.recipient_id=$1`,
		recipient).Scan(&id, &sequence, &state, &purpose, &payload))
	require.Equal(t, "read", state)
	require.Equal(t, "message_received", purpose)
	require.Equal(t, uuid.NewSHA1(recipient, []byte(fmt.Sprintf("%d:%s", sequence, purpose))), id)
	require.JSONEq(t, fmt.Sprintf(`{"refs":{"actors":["%s"]}}`, actor), string(payload))
	var noDelivery bool
	require.NoError(t, f.target.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM outbox) AND NOT EXISTS(SELECT FROM notification_delivery)`).Scan(&noDelivery))
	require.True(t, noDelivery)
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	var receipt struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &receipt))
	require.EqualValues(t, 4, receipt.Counts["NOT04"].Read)
	require.EqualValues(t, 2, receipt.Counts["NOT04"].Written)
	require.Equal(t, []uuid.UUID{unmapped}, receipt.Counts["NOT04"].Refusals["unmapped_purpose"].IDs)
	require.Equal(t, []uuid.UUID{leads}, receipt.Counts["NOT04"].Refusals["space_lead_message_dropped"].IDs)
	require.Equal(t, []uuid.UUID{pruned}, receipt.Counts["notification/pruned"].AlteredIDs)
}

func TestImporterWebPushRefusesUndeclaredStatus(t *testing.T) {
	f := newImportFixture(t, "Push owner")
	ctx := t.Context()
	id, invalid := uuid.New(), uuid.New()
	_, err := f.source.Exec(ctx, `INSERT INTO push_subscription
 (id,version,endpoint,p256dh,auth,status,"userId") VALUES
 ($1,1,'https://push.fixture/active','fixture-p256dh','fixture-auth','active',$3),
 ($2,1,'https://push.fixture/unknown','fixture-p256dh','fixture-auth','unknown',$3)`, id, invalid, f.users[0].ID)
	require.NoError(t, err)
	f.bindDSNs(t)
	output, err := f.run(t)
	require.NoError(t, err, string(output))
	var active uuid.UUID
	require.NoError(t, f.target.QueryRow(ctx, `SELECT id FROM push_subscription WHERE status='active'`).Scan(&active))
	require.Equal(t, id, active)
	raw, err := os.ReadFile(f.output)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "fixture-p256dh")
	require.NotContains(t, string(output), "fixture-auth")
	var receipt struct{ Counts actors.Report }
	require.NoError(t, json.Unmarshal(raw, &receipt))
	require.EqualValues(t, 2, receipt.Counts["NOT02"].Read)
	require.EqualValues(t, 1, receipt.Counts["NOT02"].Written)
	require.Equal(t, []uuid.UUID{invalid}, receipt.Counts["NOT02"].Refusals["unknown_status"].IDs)
}
