package postgres

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

type registryReceiptConsumer struct{ registryConsumer }

func (registryReceiptConsumer) AppliedReceipt(context.Context, app.OutboxMessage) (bool, error) {
	return false, nil
}

func TestRegistryMissingSourcePolicyIsExplicitAndWiringComplete(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	store := NewStore(source, deploymentconfig.DefaultCorePolicy())
	ctx := provisioningFixtureContext(t, store)
	mirror := testkit.DeclareOutbox(t, ctx, pool, "fixture", "command", false, "fixture.receipt.v1")
	handlers := consumers.Core(ctx, t, store)
	handlers["receipt"] = registryReceiptConsumer{}
	handlers["ordinary"] = registryConsumer{}
	for _, test := range []struct {
		name, policy, class, handler string
		valid                        bool
	}{
		{"absent", "", "command", "ordinary", true},
		{"quarantine", `"quarantine"`, "command", "ordinary", true},
		{"receipt", `"destination_receipt"`, "command", "receipt", true},
		{"wrong_type", `true`, "command", "receipt", false},
		{"null", `null`, "command", "receipt", false},
		{"empty", `""`, "command", "receipt", false},
		{"unknown", `"unlisted"`, "command", "receipt", false},
		{"unsupported", `"destination_receipt"`, "command", "ordinary", false},
		{"not_command", `"destination_receipt"`, "fact", "receipt", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			binding := map[string]any{"owner": "core", "handler": test.handler, "class": test.class, "template_scope": "construction", "replay": false, "retention": "1d"}
			if test.policy != "" {
				binding["missing_source"] = json.RawMessage(test.policy)
			}
			raw, err := json.Marshal(binding)
			require.NoError(t, err)
			require.NoError(t, source.WithSession(ctx, 0, func(ctx context.Context, session *pgscope.Session) error {
				require.NoError(t, session.Write(ctx, 0, func(ctx context.Context, view *pgscope.View) error {
					_, err := view.Exec(ctx, `UPDATE attribute_type SET options=jsonb_set(options,'{bindings,fixture}',$1::jsonb) WHERE namespace='fixture' AND name='receipt.v1'`, raw)
					return err
				}))
				loaded, err := LoadRegistry(ctx, session, mirror, handlers)
				if !test.valid {
					require.Error(t, err, "invalid declaration must refuse startup")
					return nil
				}
				require.NoError(t, err)
				var policy kind.MissingSourcePolicy
				if test.policy != "" {
					require.NoError(t, json.Unmarshal([]byte(test.policy), &policy))
				}
				require.Contains(t, loaded.Bindings, kind.Binding{
					Kind: "fixture.receipt.v1", Capability: "fixture", Owner: "core",
					Handler: test.handler, MissingSource: policy,
				})
				return nil
			}))
		})
	}
}
