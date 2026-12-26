package bootstrap_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/bootstrap"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/migrations"
)

func bootstrapFixture(t *testing.T) (*pgxpool.Pool, func(config.Bootstrap) error) {
	t.Helper()
	pool := testkit.EmptyDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, migrations.Up(ctx, pool))
	source := pgscope.New(pool)
	store := postgres.NewStore(source, config.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	core, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	return pool, func(cfg config.Bootstrap) error {
		return bootstrap.Run(t.Context(), store, cfg, core, zap.NewNop())
	}
}

func TestSeedBootstrap(t *testing.T) {
	t.Run("fresh and repeated start", func(t *testing.T) {
		pool, start := bootstrapFixture(t)
		cfg := config.Bootstrap{StorageTargets: []config.BootstrapStorageTarget{
			{Name: "test", Kind: "fs", Endpoint: "/tmp/seed"},
		}}
		require.NoError(t, start(cfg))
		requireSeed(t, pool, 3)
		before := seedSnapshot(t, pool)
		require.NoError(t, start(cfg))
		require.Equal(t, before, seedSnapshot(t, pool))
	})
	t.Run("interrupted start and configured users", func(t *testing.T) {
		pool, start := bootstrapFixture(t)
		dev := config.BootstrapUser{
			Email: "dev@example.test", FirstName: "Dev", LastName: "Roles",
			DisplayName: "Dev Roles", PlatformRoles: []string{"invalid-role"},
		}
		cfg := config.Bootstrap{ExtraUsers: []config.BootstrapUser{dev}}
		require.ErrorContains(t, start(cfg), "bootstrap users")
		require.Equal(t, 3, count(t, pool, `SELECT count(*) FROM "user"`))
		require.Zero(t, count(t, pool, `SELECT count(*) FROM entity WHERE entity_type='space' AND authoring_scope_id IS NULL`))
		before := seedSnapshot(t, pool)
		cfg.ExtraUsers[0].PlatformRoles = []string{"roles-admin"}
		require.NoError(t, start(cfg))
		requireSeed(t, pool, 4)
		require.Equal(t, 1, count(t, pool, `SELECT count(*) FROM credential c JOIN "user" u ON u.id=c.actor_id
		    WHERE u.email='dev@example.test' AND c.role::public.authz_relation='roles-admin'`))
		after := seedSnapshot(t, pool)
		for table, rows := range before {
			for _, row := range rows {
				require.Contains(t, after[table], row, table)
			}
		}
	})
}

func TestSeedSDGChoiceLabelsAndUpgrade(t *testing.T) {
	pool, start := bootstrapFixture(t)
	require.NoError(t, start(config.Bootstrap{}))
	var id uuid.UUID
	const choices = `FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id JOIN entity e ON e.id=cs.owner_entity_id WHERE e.handle='sdgs'`
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT c.id `+choices+` AND c.value='1 · No Poverty' AND c.settings->>'key'='sdg-1'`).Scan(&id))
	_, err := pool.Exec(t.Context(), `UPDATE choice SET value='sdg-1',description='1 · No Poverty',settings='{}' WHERE id=$1`, id)
	require.NoError(t, err)
	require.NoError(t, start(config.Bootstrap{}))
	var value, key string
	var description *string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT value,settings->>'key',description FROM choice WHERE id=$1`, id).Scan(&value, &key, &description))
	require.Equal(t, "1 · No Poverty", value)
	require.Equal(t, "sdg-1", key)
	require.Nil(t, description)
}

func count(t *testing.T, pool *pgxpool.Pool, query string) int {
	t.Helper()
	var n int
	require.NoError(t, pool.QueryRow(t.Context(), query).Scan(&n))
	return n
}

func requireSeed(t *testing.T, pool *pgxpool.Pool, users int) {
	t.Helper()
	for _, want := range []struct {
		n     int
		query string
	}{
		{users, `SELECT count(*) FROM "user"`},
		{0, `SELECT count(*) FROM "user" u
		    JOIN entity_attribute v ON v.entity_id=u.id
		    JOIN attribute_type a ON a.id=v.attribute_type_id AND a.namespace='core' AND a.name='user_settings'`},
		{users + 1, `SELECT count(*) FROM account`},
		{1, `SELECT count(*) FROM agent WHERE kind::public.authz_entity_kind='assistant'`},
		{7, `SELECT count(*) FROM label l JOIN agent a ON a.id=l.entity_id WHERE a.kind::public.authz_entity_kind='assistant'`},
		{4, `SELECT count(*) FROM template_default WHERE template_id IS NOT NULL`},
		{5, `SELECT count(*) FROM template`},
		{1, `SELECT count(*) FROM organization`},
		{1, `SELECT count(*) FROM innovation_pack`},
		{17, `SELECT count(*) FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id
		    JOIN attribute_type a ON a.id=cs.attribute_type_id WHERE a.namespace='core' AND a.name='classification'`},
		{1, `SELECT count(*) FROM entity_marker WHERE name='CHAT_GUIDANCE'`},
		{12, `SELECT count(*) FROM license_plan`},
		{18, `SELECT count(*) FROM plan_entitlement pe JOIN license_plan p ON p.id=pe.plan_id WHERE p.sort_order>0`},
		{1, `SELECT count(*) FROM entity_attribute v JOIN attribute_type a ON a.id=v.attribute_type_id WHERE a.name='application_form'`},
		{1, `SELECT count(*) FROM space s JOIN entity e ON e.id=s.id JOIN entity_reference r ON r.owner_entity_id=s.id
		    JOIN entity_fact f ON f.entity_id=s.id WHERE e.handle='eco1' AND r.role='host' AND r.target_entity_id=s.account_id
		    AND f.fact_id='parent_rights_policy' AND (f.value).string_value='closed'`},
		{8, `SELECT count(*) FROM entity_fact WHERE fact_id='archived'`},
		{5, `SELECT count(*) FROM entity_fact WHERE fact_id='archived' AND (value).boolean_value`},
		{0, `SELECT count(*) FROM identity_binding`},
		{0, `SELECT count(*) FROM outbox`},
	} {
		require.Equal(t, want.n, count(t, pool, want.query), want.query)
	}
}

func seedSnapshot(t *testing.T, pool *pgxpool.Pool) map[string][]string {
	t.Helper()
	tables := []string{"entity", "fact_type", "entity_fact", "profile", "storage_bucket", "storage_target", "agent",
		"label", "template", "template_default", "choice_set", "choice", "post", "space", "room", "organization",
		"account", "credential", "innovation_pack", "ai_persona", "entity_marker", "user", "identity_binding",
		"license_plan", "plan_entitlement", "plan_assignment", "entity_attribute", "entity_reference", "outbox"}
	out := make(map[string][]string, len(tables))
	for _, table := range tables {
		var rows []byte
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT COALESCE(jsonb_agg(x ORDER BY x),'[]') FROM
		    (SELECT jsonb_build_array(t.xmin::text,to_jsonb(t)) x FROM "`+table+`" t) s`).Scan(&rows))
		var values []json.RawMessage
		require.NoError(t, json.Unmarshal(rows, &values))
		for _, value := range values {
			out[table] = append(out[table], string(value))
		}
	}
	return out
}

func TestSeedSharedSubspaceCreationEmitsEvent(t *testing.T) {
	pool, start := bootstrapFixture(t)
	require.NoError(t, start(config.Bootstrap{}))
	ctx := t.Context()
	source := pgscope.New(pool)
	store := postgres.NewStore(source, config.DefaultCorePolicy())
	core, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	ctx = app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core})
	var parent uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='space' AND handle='eco1'`).Scan(&parent))
	create := app.Creation{Repo: store}
	id, err := create.CreateSpace(ctx, parent, core, app.NewSpace{Profile: app.CreationProfile{Name: "A subspace"}})
	require.NoError(t, err)
	var aggregate uuid.UUID
	var wire string
	require.NoError(t, pool.QueryRow(ctx, `SELECT kind,aggregate_id FROM outbox`).Scan(&wire, &aggregate))
	require.Equal(t, "activity.subspace.created.v1", wire)
	require.Equal(t, id, aggregate)
}
