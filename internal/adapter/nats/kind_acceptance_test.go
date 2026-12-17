package nats_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	adapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
)

func TestSeededKindValidationThroughConsumer(t *testing.T) {
	t.Parallel()
	ctx, pool, client, js := infrastructure(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	capability := "validation-" + uuid.NewString()
	eventKind := "fixture.validation." + uuid.NewString() + ".v1"
	bindTestKinds(t, ctx, pool, store, capability, "command", eventKind)
	var validation error
	var effects []kind.OutboxEvent
	handler := handlerFunc(func(ctx context.Context, event app.OutboxMessage) error {
		var request struct {
			Kind      string
			Blueprint string
		}
		if err := json.Unmarshal(event.Payload, &request); err != nil {
			return err
		}
		selected := kind.Post(request.Kind)
		validated, err := selected.Validate(ctx, kind.ValidateInput{Operation: kind.OperationCreate, Blueprint: kind.Blueprint(request.Blueprint)})
		validation = err
		if validation != nil {
			return validation
		}
		effects, err = selected.SideEffects(ctx, kind.Created{Blueprint: validated.Blueprint, Node: kind.Node{ID: event.AggregateID, EntityType: "post", Kind: request.Kind}})
		return err
	})
	consumer, err := client.Consumer(ctx, capability, []kind.Binding{{Kind: eventKind, Capability: capability}}, handler, store, []time.Duration{time.Millisecond})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, js.DeleteConsumer(context.Background(), adapter.StreamName, capability)) })
	for _, name := range []string{"document", "poll", "event", "contributors", "spaces", "form", "form_response"} {
		for _, blueprint := range []string{`{}`, ``, `null`, `[]`, `42`, `invalid JSON`} {
			t.Run(name+"/"+blueprint, func(t *testing.T) {
				payload, err := json.Marshal(map[string]string{"Kind": name, "Blueprint": blueprint})
				require.NoError(t, err)
				require.NoError(t, store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
					return tx.Enqueue(ctx, []kind.OutboxEvent{{Kind: eventKind, AggregateID: uuid.New(), Payload: payload}})
				}))
				publishFixtureEvent(t, ctx, pool, client, eventKind)
				durable, err := js.Consumer(ctx, adapter.StreamName, capability)
				require.NoError(t, err)
				batch, err := durable.Fetch(1, jetstream.FetchMaxWait(time.Second))
				require.NoError(t, err)
				received := false
				for message := range batch.Messages() {
					received = true
					require.NoError(t, consumer.Deliver(ctx, message))
					if blueprint == `{}` && name != "form_response" && name != "form" && name != "contributors" {
						require.NoError(t, validation)
						require.Empty(t, effects, "no factory document receipt must not invent an engine command")
					} else {
						require.Error(t, validation)
						metadata, err := message.Metadata()
						require.NoError(t, err)
						stream, err := js.Stream(ctx, adapter.StreamName)
						require.NoError(t, err)
						require.NoError(t, stream.DeleteMsg(ctx, metadata.Sequence.Stream))
					}
				}
				require.NoError(t, batch.Error())
				require.True(t, received)
			})
		}
	}
}
