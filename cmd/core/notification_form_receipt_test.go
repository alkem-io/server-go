package main

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
)

func TestCommittedFormResponseReceiptThroughSMTP(t *testing.T) {
	// Serial: starts its own service containers.
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.coreActor, Effective: f.coreActor})
	const purpose = "user_collaboration_callout_form_response_receipt"
	const source = "post.response.created.v1"
	const sender = "notifications@example.test"
	const address = "form-submitter@example.test"
	const origin = "https://alkemio.example.test"
	_, err := f.pool.Exec(ctx, `UPDATE "user" SET email=$2 WHERE id=$1`, f.member, address)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
 SELECT $1,id,false,false,false FROM attribute_type WHERE kind='notification' AND name=$2`, f.member, purpose)
	require.NoError(t, err)
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })
	providers := config.NotificationProviders{}
	providers.SMTP.Address, providers.SMTP.From = listener.Addr().String(), sender
	var bindings []kind.Binding
	for _, binding := range f.services.outbox.bindings {
		if binding.Kind == source && binding.Capability == app.NotificationCapability {
			bindings = append(bindings, binding)
		}
	}
	require.Len(t, bindings, 1)
	privateKey, publicKey, err := webpush.GenerateVAPIDKeys()
	require.NoError(t, err)
	providers.WebPush.Subject, providers.WebPush.PrivateKey = sender, privateKey
	worker, err := notificationDeliveryWorker(ctx, f.store, bindings, providers, &publicKey, origin, matrixclient.MatrixIDs{}, emptyTestEmailBlacklist)
	require.NoError(t, err)
	worker.Policy = fixtureDeliveryPolicy
	consumer := &app.NotificationConsumer{Apply: f.store.MaterializeNotification, Actor: f.coreActor, Logger: zap.NewNop(), Origin: origin}
	outbox := coreOutbox{bindings: bindings, handlers: map[string]app.ConsumerHandler{app.NotificationHandlerName: consumer},
		deadLetters: f.store, backoff: []time.Duration{time.Second}}
	broker := testBroker(t, runtimeStartupNATS(t))
	audiences := []struct{ policy, acknowledgment, copy string }{
		{"all", "members", "Members of Documents can read your response"},
		{"admins", "admins", "Only the admins of Documents can read your response"},
		{"own", "admins", "This form is set to show responses to their authors"},
	}
	require.NoError(t, serveWithOutbox(ctx, f.store, outbox, broker, zap.NewNop(), func(ctx context.Context) error {
		for _, audience := range audiences {
			question := uuid.New()
			name := "Feedback " + audience.policy
			formBlueprint := postControlsBlueprint("form", name, map[string]any{
				"response_defaults": map[string]any{"title": name, "questions": []any{
					map[string]any{"id": question, "prompt": "Synthetic question", "type": "short_text", "required": true}}},
				"response_policy": map[string]any{"read": audience.policy, "who": "members", "accept_new": true},
			}, nil)
			form, codes := postControlsCreate(t, f, f.admin, f.space, formBlueprint)
			require.Empty(t, codes)
			blueprint := postControlsBlueprint("form_response", "", map[string]any{"acknowledged_visibility": audience.acknowledgment}, nil)
			node := blueprint["nodes"].([]any)[0].(map[string]any)
			delete(node, "profile")
			const countResponseFacts = `SELECT count(*) FROM outbox WHERE kind=$1`
			var before, after int
			require.NoError(t, f.pool.QueryRow(ctx, countResponseFacts, source).Scan(&before))
			_, codes = postControlsCreate(t, f, f.member, form, blueprint)
			require.NotEmpty(t, codes, "a missing required answer is refused")
			require.NoError(t, f.pool.QueryRow(ctx, countResponseFacts, source).Scan(&after))
			require.Equal(t, before, after, "a refused submission emits no response fact")
			node["attributes"] = []any{map[string]any{"type": "core.form_answers", "value": []any{
				map[string]any{"questionID": question, "text": "private fixture answer"}}}}
			var result struct {
				CreatePost struct{ Node struct{ ID uuid.UUID } }
			}
			require.Empty(t, f.call(t, f.member, postControlsCreateMutation, map[string]any{
				"in": map[string]any{"parent": form, "blueprint": blueprint, "notify": false},
			}, &result))
			fact := app.OutboxMessage{Kind: source, AggregateID: result.CreatePost.Node.ID}
			var submitted time.Time
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT id,(payload->>'occurred_at')::timestamptz FROM outbox
 WHERE kind=$1 AND aggregate_id=$2`, source, fact.AggregateID).Scan(&fact.ID, &submitted))
			require.Eventually(t, func() bool {
				var complete bool
				return f.pool.QueryRow(ctx, `SELECT notification_intake_complete FROM outbox WHERE id=$1`, fact.ID).Scan(&complete) == nil && complete
			}, 8*time.Second, 25*time.Millisecond)
			key := (app.NotificationDelivery{OutboxID: fact.ID, Purpose: purpose, DestinationKey: f.member.String(), Channel: "email"}).ProviderKey()
			mail := make(chan error, 1)
			go func() {
				mail <- receiveMountedNotification(listener, sender, address, uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)),
					fmt.Sprintf("Documents - Your response to %q was received", name),
					audience.copy, submitted.UTC().Format("2 January 2006, 15:04 UTC"))
			}()
			sent, err := worker.DeliverNext(ctx)
			require.NoError(t, err)
			require.True(t, sent)
			require.NoError(t, <-mail)
			require.NoError(t, consumer.Handle(ctx, fact))
			var deliveries []string
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT purpose||':'||channel||':'||state
 FROM notification_delivery WHERE outbox_id=$1)`, fact.ID).Scan(&deliveries))
			require.Equal(t, []string{purpose + ":email:sent"}, deliveries)
		}
		return nil
	}))
}
