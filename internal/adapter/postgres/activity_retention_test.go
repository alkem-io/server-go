package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func TestActivityBindingRefusesUnsetOrMalformedActivation(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	store := NewStore(source, deploymentconfig.DefaultCorePolicy())
	ctx := provisioningFixtureContext(t, store)
	handlers := consumers.Core(ctx, t, store)
	for _, age := range []string{`null`, `false`, `1.5`, `1.0`, `"1s"`, `"ALL-RETAINED"`, `9223372036854775808`, `{}`, `[]`} {
		t.Run(age, func(t *testing.T) {
			policy := fmt.Sprintf(`{"owner":"core","handler":"activity.materialize","class":"fact","template_scope":"product","replay":false,"retention":{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"max_age":%s,"expired_outcome":"activation_age_exceeded"}}}`, age)
			require.NoError(t, source.WithSession(ctx, 0, func(ctx context.Context, session *pgscope.Session) error {
				require.NoError(t, session.Write(ctx, 0, func(ctx context.Context, view *pgscope.View) error {
					_, err := view.Exec(ctx, `UPDATE attribute_type SET options=jsonb_set(options,'{bindings,activity}',$1::jsonb) WHERE namespace='member' AND name='joined.v1'`, policy)
					return err
				}))
				_, err := LoadRegistry(ctx, session, kind.GeneratedMirror(), handlers)
				require.ErrorContains(t, err, "activity retention", "an invalid activation must refuse startup")
				return nil
			}))
		})
	}
}

func TestActivityBindingMissingPolicyNamesTheStartupRefusal(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	source := pgscope.New(pool)
	store := NewStore(source, deploymentconfig.DefaultCorePolicy())
	ctx := provisioningFixtureContext(t, store)
	handlers := consumers.Core(ctx, t, store)
	for _, test := range []struct{ name, retention string }{
		{"absent_policy", ""},
		{"null_policy", "null"},
		{"absent_age", `{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"expired_outcome":"activation_age_exceeded"}}`},
		{"null_age", `{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			binding := map[string]any{"owner": "core", "handler": "activity.materialize", "class": "fact", "template_scope": "product", "replay": false}
			if test.retention != "" {
				binding["retention"] = json.RawMessage(test.retention)
			}
			encoded, err := json.Marshal(binding)
			require.NoError(t, err)
			require.NoError(t, source.WithSession(ctx, 0, func(ctx context.Context, session *pgscope.Session) error {
				require.NoError(t, session.Write(ctx, 0, func(ctx context.Context, view *pgscope.View) error {
					_, err := view.Exec(ctx, `UPDATE attribute_type SET options=jsonb_set(options,'{bindings,activity}',$1::jsonb) WHERE namespace='member' AND name='joined.v1'`, encoded)
					return err
				}))
				loaded, err := LoadRegistry(ctx, session, kind.GeneratedMirror(), handlers)
				require.ErrorContains(t, err, "activity activation max_age is unset")
				require.NotContains(t, err.Error(), "EOF")
				require.Equal(t, RegistryData{}, loaded, "a missing policy must refuse before publishing usable bindings")
				return nil
			}))
		})
	}
}
