package main

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
)

func TestOperatorReplaysADeadLetterThroughHTTP(t *testing.T) {
	// Serial: starts its own service containers.
	broker := testBroker(t, runtimeStartupNATS(t))
	var store *postgres.Store
	f := newFileFixture(t, func(_ *app.Services, db *postgres.Store) { store = db })
	core, err := coreServiceActor(t.Context(), store)
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core})
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'operations-admin')`, f.admin)
	require.NoError(t, err)
	consent := f.do(t, f.member, `mutation($id:UUID!){setSettings(id:$id,namespace:"core",name:"email_contact",value:true){id}}`,
		map[string]any{"id": f.member})
	require.Empty(t, consent.Errors)
	const sourceKind = "contact.message.v1"
	sent := f.do(t, f.outsider, `mutation($id:UUID!){sendContactMessage(actor:$id,message:"Replay test")}`, map[string]any{"id": f.member})
	require.Empty(t, sent.Errors)

	var id int64
	var originallyCreated time.Time
	var original json.RawMessage
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id,created_at,payload FROM outbox WHERE kind=$1`, sourceKind).Scan(&id, &originallyCreated, &original))
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(f.pool), kind.GeneratedMirror())
	require.NoError(t, err)
	logger := zap.NewNop()
	worker := &app.NotificationConsumer{Apply: store.MaterializeNotification, Actor: core, Origin: "https://example.test", Logger: logger}
	outbox := coreOutbox{handlers: map[string]app.ConsumerHandler{app.NotificationHandlerName: worker},
		deadLetters: store, backoff: []time.Duration{80 * time.Millisecond}}
	for _, binding := range registry.Bindings {
		if binding.Kind == sourceKind {
			require.True(t, binding.Replayable)
			outbox.bindings = append(outbox.bindings, binding)
		}
	}
	require.Len(t, outbox.bindings, 1)
	failAt := "BeginNotificationIntake"
	f.faults.fail.Store(&failAt)
	idText := strconv.FormatInt(id, 10)
	const command = `mutation($args:JSON!){ops(command:"outbox-replay",args:$args){command ok output auditEntryId}}`
	args := map[string]any{"args": map[string]any{"ids": []string{idText}, "capability": "notifications"}}
	require.NoError(t, serveWithOutbox(ctx, store, outbox, broker, logger, func(ctx context.Context) error {
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			var deadLetter bool
			assert.NoError(c, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM audit_entry WHERE category='outbox'
 AND action='dead_letter' AND payload->>'outbox_id'=$1 AND payload->>'redelivery'='0')`, idText).Scan(&deadLetter))
			assert.True(c, deadLetter)
		}, 8*time.Second, 25*time.Millisecond)
		f.faults.fail.Store(nil)
		require.Equal(t, []string{"FORBIDDEN"}, f.do(t, f.outsider, command, args).codes())
		var withoutLetter int64
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload,published_at)
SELECT kind,aggregate_id,payload,now() FROM outbox WHERE id=$1 RETURNING id`, id).Scan(&withoutLetter))
		partial := map[string]any{"args": map[string]any{"ids": []string{idText, strconv.FormatInt(withoutLetter, 10)}, "capability": "notifications"}}
		require.Equal(t, []string{"CONFLICT"}, f.do(t, f.admin, command, partial).codes())
		var before int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT redelivery FROM outbox WHERE id=$1`, id).Scan(&before))
		require.Zero(t, before)
		reply := f.do(t, f.admin, command, args)
		require.Empty(t, reply.Errors)
		var result struct {
			Ops struct {
				OK           bool
				AuditEntryID uuid.UUID
			}
		}
		require.NoError(t, json.Unmarshal(reply.Data, &result))
		require.True(t, result.Ops.OK)
		var auditCount int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE id=$1 AND initiator_id=$2
 AND action='outbox-replay' AND category='platform_operations'`, result.Ops.AuditEntryID, f.admin).Scan(&auditCount))
		require.Equal(t, 1, auditCount)
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			var redelivery, notifications int
			var createdAt time.Time
			var payload json.RawMessage
			assert.NoError(c, f.pool.QueryRow(ctx, `SELECT redelivery,created_at,payload,
 (SELECT count(*) FROM notification WHERE outbox_id=$1) FROM outbox WHERE id=$1`, id).
				Scan(&redelivery, &createdAt, &payload, &notifications))
			assert.Equal(c, 1, redelivery)
			assert.Equal(c, 1, notifications)
			assert.Equal(c, originallyCreated, createdAt)
			assert.JSONEq(c, string(original), string(payload))
		}, 8*time.Second, 25*time.Millisecond)
		require.Equal(t, []string{"CONFLICT"}, f.do(t, f.admin, command, args).codes())
		return nil
	}))
}
