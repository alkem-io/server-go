package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/domain/user"
	"github.com/alkem-io/server-go/internal/identity"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestIdentityProvisionWithoutActorScope(t *testing.T) {
	t.Parallel()
	ctx, pool, store, _, _ := captureFixture(t)
	observed := identity.Identity{ID: uuid.New(), Email: "registration@example.test", State: "active", FirstName: "New", LastName: "Registrant", Terms: new(true)}
	service := app.IdentityProvisioner{Repository: store, Provider: currentCaptureProvider{observed: &observed}, Timeout: 5 * time.Second, CoreServiceActor: captureCore}
	start := make(chan struct{})
	var concurrent errgroup.Group
	for range 2 {
		concurrent.Go(func() error {
			<-start
			return service.Provision(t.Context(), observed.ID)
		})
	}
	close(start)
	require.NoError(t, concurrent.Wait())
	require.NoError(t, service.Provision(t.Context(), observed.ID))
	var actor uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT actor_id FROM identity_binding WHERE provider='kratos' AND external_id=($1::uuid)::text`, observed.ID).Scan(&actor))
	var creator uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT created_by FROM entity WHERE id=$1`, actor).Scan(&creator))
	require.Equal(t, captureCore, creator)
	var settings, facts, audits, history int
	require.NoError(t, pool.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='user_settings'),
 (SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind='identity.registered.v1'
  AND payload=jsonb_build_object('refs',jsonb_build_object('actors',jsonb_build_array($1::uuid),'subjects','[]'::jsonb),'actor_facts','{}'::jsonb,'authoring',false)),
 (SELECT count(*) FROM audit_entry WHERE subject_id=$1 AND category='identity_provisioning' AND action='provision' AND outcome='created' AND initiator_id=$2 AND effective_actor_id=$2),
 (SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind IN ('identity.email_verified.v1','identity.password_changed.v1'))`, actor, captureCore).Scan(&settings, &facts, &audits, &history))
	require.Zero(t, settings, "provisioning stores no default settings")
	require.Equal(t, 1, facts)
	require.Equal(t, 1, audits)
	require.Zero(t, history)
	requireReadAssistantDefaults(t, ctx, pool, actor)

	existing := &user.User{Email: "existing@example.test", FirstName: "Existing", LastName: "Registrant"}
	linkActor, err := testkit.SeedUserGraph(ctx, pool, existing, "Existing Registrant")
	require.NoError(t, err)
	observed.ID, observed.Email = uuid.New(), existing.Email
	require.NoError(t, service.Provision(t.Context(), observed.ID))
	var bound bool
	boundQuery := `SELECT EXISTS (SELECT 1 FROM identity_binding WHERE provider='kratos' AND actor_id=$1 AND external_id=($2::uuid)::text)`
	require.NoError(t, pool.QueryRow(ctx, boundQuery, linkActor, observed.ID).Scan(&bound))
	require.False(t, bound)
	observed.EmailVerified = true
	require.NoError(t, service.Provision(t.Context(), observed.ID))
	require.NoError(t, pool.QueryRow(ctx, boundQuery, linkActor, observed.ID).Scan(&bound))
	require.True(t, bound)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1`, linkActor).Scan(&facts))
	require.Zero(t, facts)

	firstBinding := observed.ID
	observed.ID = uuid.New()
	require.ErrorIs(t, service.Provision(t.Context(), observed.ID), app.ErrIdentityProvisionConflict, "a different retained binding refuses the link")
	require.NoError(t, store.WithIdentityCaptureWrite(ctx, firstBinding, func(ctx context.Context, tx app.IdentityCaptureTx) error {
		return tx.RetireIdentityBinding(ctx)
	}))
	require.NoError(t, service.Provision(t.Context(), observed.ID))
	require.NoError(t, pool.QueryRow(ctx, boundQuery, linkActor, observed.ID).Scan(&bound))
	require.True(t, bound)
	binding, err := store.IdentityCaptureBinding(ctx, firstBinding)
	require.NoError(t, err)
	require.Equal(t, "deleted", binding.State)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1`, linkActor).Scan(&facts))
	require.Zero(t, facts, "relink preserves the actor and emits no registration fact")

	observed.ID, observed.Email = uuid.New(), "registration-rollback@example.test"
	delete(store.producerKinds, "identity.registered.v1")
	require.ErrorIs(t, service.Provision(t.Context(), observed.ID), domain.ErrKindUnbound)
	require.NoError(t, pool.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM "user" WHERE email=$1),
 (SELECT count(*) FROM identity_binding WHERE provider='kratos' AND external_id=($2::uuid)::text),
 (SELECT count(*) FROM audit_entry WHERE category='identity_provisioning' AND payload->>'kratos_identity_id'=($2::uuid)::text)`,
		observed.Email, observed.ID).Scan(&settings, &facts, &audits))
	require.Zero(t, settings)
	require.Zero(t, facts)
	require.Zero(t, audits)
}

// requireReadAssistantDefaults checks a new user's assistant selection: every READ choice of core.assistant_capabilities, in
// catalogue order, and no other (legacy S:user.service.ts:504-510; an absent capability is disabled).
func requireReadAssistantDefaults(t *testing.T, ctx context.Context, pool *pgxpool.Pool, actor uuid.UUID) {
	t.Helper()
	const catalogue = `FROM choice c JOIN choice_set s ON s.id=c.choice_set_id AND s.owner_entity_id IS NULL
 JOIN attribute_type a ON a.id=s.attribute_type_id AND a.namespace='core' AND a.name='assistant_capabilities'`
	var want, got []string
	require.NoError(t, pool.QueryRow(ctx, `SELECT COALESCE(array_agg(c.value ORDER BY c.sort_order,c.value),'{}') `+catalogue+
		` WHERE c.settings->>'kind'='READ'`).Scan(&want))
	require.NotEmpty(t, want, "the catalogue holds READ capabilities")
	require.NoError(t, pool.QueryRow(ctx, `SELECT COALESCE(array_agg(c.value ORDER BY l.sort_order),'{}') `+catalogue+
		` JOIN label l ON l.value_id=c.id AND l.entity_id=$1 AND l.actor_id IS NULL`, actor).Scan(&got))
	require.Equal(t, want, got, "a new user's assistant may use every READ capability, and only those")
}

func TestCreateUserSelectsTheReadAssistantCapabilities(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	creator := app.Creation{Repo: NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())}
	coreCtx := app.WithActor(ctx, app.ActorContext{Requester: captureCore, Effective: captureCore})
	created, err := creator.CreateUser(coreCtx, entity.PlatformID, captureCore, app.NewUser{
		Email: uuid.NewString() + "@example.test", FirstName: "Fresh", LastName: "User",
		Profile: app.CreationProfile{Name: "Fresh user"},
	})
	require.NoError(t, err)
	requireReadAssistantDefaults(t, ctx, pool, created)
}
