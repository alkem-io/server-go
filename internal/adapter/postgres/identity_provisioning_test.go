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
	observed := identity.Identity{ID: uuid.New(), Email: "registration@example.test", State: "active", FirstName: "New", LastName: "Registrant", Terms: new(true),
		CredentialTypes: []string{"password"}, UpdatedAt: time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)}
	service := app.IdentityProvisioner{Repository: store, Provider: currentCaptureProvider{observed: &observed}, Timeout: 5 * time.Second, CoreServiceActor: captureCore}
	require.NoError(t, service.Provision(t.Context(), observed.ID))
	var unverified int
	require.NoError(t, pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM "user" WHERE email=$1)+(SELECT count(*) FROM identity_binding WHERE provider='kratos' AND external_id=($2::uuid)::text)`,
		observed.Email, observed.ID).Scan(&unverified))
	require.Zero(t, unverified, "a password sign-up becomes a user only when its address is verified (#363)")
	observed.EmailVerified = true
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
 (SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind IN ('identity.email_verified.v1','identity.password_changed.v1')
  AND (kind<>'identity.email_verified.v1' OR (payload->>'became_verified')::boolean))`, actor, captureCore).Scan(&settings, &facts, &audits, &history))
	require.Zero(t, settings, "provisioning stores no default settings")
	require.Equal(t, 1, facts)
	require.Equal(t, 1, audits)
	require.Equal(t, 1, history, "the creation is the verification: the welcome and the claim follow its verified fact")
	requireReadAssistantDefaults(t, ctx, pool, actor)

	existing := &user.User{Email: "existing@example.test", FirstName: "Existing", LastName: "Registrant"}
	linkActor, err := testkit.SeedUserGraph(ctx, pool, existing, "Existing Registrant")
	require.NoError(t, err)
	observed.ID, observed.Email, observed.EmailVerified = uuid.New(), existing.Email, false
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

	observed.ID, observed.Email, observed.EmailVerified = uuid.New(), "registration-rollback@example.test", true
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

// Two people with the same name signing up at the same moment are both provisioned in their own sign-in, with
// distinct handles: the second waits on the handle index for the first's commit and mints the next free handle,
// where it used to fail and wait for the capture loop (#236).
func TestSameNameSignUpsAtTheSameMomentAreBothProvisioned(t *testing.T) {
	t.Parallel()
	ctx, pool, store, _, _ := captureFixture(t)
	first, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = first.Rollback(context.Background()) }()
	var firstUser uuid.UUID
	require.NoError(t, first.QueryRow(ctx, `SELECT (create_user_graph(NULL,'same-name-a@example.test','Same','Name','Same Name',$1)->>'user_id')::uuid`,
		uuid.New()).Scan(&firstUser))

	second := identity.Identity{ID: uuid.New(), Email: "same-name-b@example.test", State: "active", FirstName: "Same", LastName: "Name",
		EmailVerified: true, Terms: new(true), UpdatedAt: time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)}
	service := app.IdentityProvisioner{Repository: store, Provider: currentCaptureProvider{observed: &second}, Timeout: 10 * time.Second, CoreServiceActor: captureCore}
	provisioned := make(chan error, 1)
	go func() { provisioned <- service.ProvisionOnce(t.Context(), second.ID) }()
	require.Eventually(t, func() bool {
		var waiting bool
		return pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database()
 AND wait_event_type='Lock' AND wait_event='transactionid')`).Scan(&waiting) == nil && waiting
	}, 10*time.Second, 5*time.Millisecond, "the second sign-up waits on the first's uncommitted handle")
	require.NoError(t, first.Commit(ctx))
	require.NoError(t, <-provisioned, "the second sign-up is provisioned in its own attempt")

	var handles []string
	require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(e.handle ORDER BY e.handle) FROM entity e
 WHERE e.id=$1 OR e.id=(SELECT actor_id FROM identity_binding WHERE provider='kratos' AND external_id=($2::uuid)::text)`,
		firstUser, second.ID).Scan(&handles))
	require.Equal(t, []string{"same-name", "same-name-1"}, handles)
}

// A social sign-up becomes a user at once, its address verified or not, as in legacy; with no verification step, its
// creation records no address becoming verified (#363).
func TestSocialSignUpIsProvisionedBeforeVerification(t *testing.T) {
	t.Parallel()
	ctx, pool, store, _, _ := captureFixture(t)
	observed := identity.Identity{ID: uuid.New(), Email: "social@example.test", State: "active", FirstName: "Social", LastName: "Sign-up",
		Terms: new(true), CredentialTypes: []string{"oidc"}, UpdatedAt: time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)}
	service := app.IdentityProvisioner{Repository: store, Provider: currentCaptureProvider{observed: &observed}, Timeout: 5 * time.Second, CoreServiceActor: captureCore}
	require.NoError(t, service.ProvisionOnce(t.Context(), observed.ID))
	var registered, verified int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE o.kind='identity.registered.v1'),count(*) FILTER (WHERE o.kind='identity.email_verified.v1')
 FROM identity_binding b JOIN outbox o ON o.aggregate_id=b.actor_id WHERE b.provider='kratos' AND b.external_id=($1::uuid)::text`, observed.ID).Scan(&registered, &verified))
	require.Equal(t, 1, registered)
	require.Zero(t, verified)
}

// A user's second-factor methods are captured with the others, so User.credentialTypes shows whether MFA is enabled
// under the same READ_USER_AUTHENTICATION gate (#395).
func TestSecondFactorMethodsAreCapturedAsCredentialTypes(t *testing.T) {
	t.Parallel()
	ctx, pool, store, _, _ := captureFixture(t)
	observed := identity.Identity{ID: uuid.New(), Email: "second-factor@example.test", State: "active", FirstName: "Second", LastName: "Factor",
		Terms: new(true), EmailVerified: true, UpdatedAt: time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC),
		CredentialTypes: []string{"password", "totp", "webauthn", "lookup_secret"}}
	service := app.IdentityProvisioner{Repository: store, Provider: currentCaptureProvider{observed: &observed}, Timeout: 5 * time.Second, CoreServiceActor: captureCore}
	require.NoError(t, service.ProvisionOnce(t.Context(), observed.ID))
	var methods []string
	require.NoError(t, pool.QueryRow(ctx, `SELECT credential_types FROM identity_binding WHERE provider='kratos' AND external_id=($1::uuid)::text`,
		observed.ID).Scan(&methods))
	require.Equal(t, []string{"lookup_secret", "password", "totp", "webauthn"}, methods)
}
