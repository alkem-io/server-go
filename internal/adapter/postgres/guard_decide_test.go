package postgres

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// demandTracer counts the evaluation statements and the demands each one carries.
type demandTracer struct {
	SQLTracer
	mu      sync.Mutex
	evals   int
	demands []int
}

func (d *demandTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "public.authz_evaluate(") {
		d.mu.Lock()
		d.evals++
		if privileges, ok := data.Args[0].([]string); ok {
			targets := data.Args[1].([]uuid.UUID)
			d.demands = append(d.demands, len(targets)*len(privileges))
		}
		d.mu.Unlock()
	}
	return d.SQLTracer.TraceQueryStart(ctx, conn, data)
}

func (d *demandTracer) take() (int, []int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	evals, demands := d.evals, d.demands
	d.evals, d.demands = 0, nil
	return evals, demands
}

// Compare the single question and the ordered batch against full-set verdicts on the same binding.
func TestGuardChecksSingleAndBatchAgainstFullSets(t *testing.T) {
	ctx, owner, _, first, _ := captureFixture(t)
	tx, err := owner.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	_, err = tx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, captureCore.String())
	require.NoError(t, err)
	user := func(name string) (uuid.UUID, uuid.UUID) {
		var id, account uuid.UUID
		require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM
 (SELECT create_user_graph(NULL,$1,'Guard',$2,$2) g) x`, uuid.NewString()+"@example.test", name).Scan(&id, &account))
		return id, account
	}
	creator, account := user("Creator")
	member, _ := user("Member")
	facts := func(policy string) string {
		return `{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"` +
			policy + `","allow_platform_support_as_admin":false,"visibility":"active"}`
	}
	var private, public, org, middle, deep uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Guard private',$1::jsonb,$2,$3)`, facts("closed"), account, creator).Scan(&private))
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Guard public',$1::jsonb,$2,$3)`, facts("inherit"), account, creator).Scan(&public))
	for i, target := range []*uuid.UUID{&middle, &deep} {
		parent := private
		if i == 1 {
			parent = middle
		}
		require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph($1,NULL,'Guard nested space',$2::jsonb,NULL,$3)`,
			parent, facts("closed"), creator).Scan(target))
	}
	require.NoError(t, tx.QueryRow(ctx, `SELECT (create_organization(NULL,'Guard organization',p_created_by=>$1,p_creator_roles=>true)->>'organization_id')::uuid`, creator).Scan(&org))
	_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, member, private)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	tracer := &demandTracer{}
	configuration := owner.Config().Copy()
	configuration.ConnConfig.Tracer = tracer
	runtime, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	defer runtime.Close()
	store := NewStore(pgscope.New(runtime), deploymentconfig.DefaultCorePolicy())
	guard := &app.AuthzGuard{Access: store.Credentials(), Logger: zap.NewNop()}
	var privileges []credential.Privilege
	rows, err := owner.Query(ctx, `SELECT unnest(enum_range(NULL::public.authz_privilege))::text`)
	require.NoError(t, err)
	for rows.Next() {
		var label string
		require.NoError(t, rows.Scan(&label))
		p, err := credential.ParsePrivilege(label)
		require.NoError(t, err, "every label of the live enum has a generated privilege")
		privileges = append(privileges, p)
	}
	rows.Close()
	require.NoError(t, rows.Err())
	all := func(ctx context.Context, target uuid.UUID) (map[string]bool, error) {
		distinct := privileges[:len(privileges)-1]
		demands := make([]app.AuthorizationDemand, len(distinct))
		for i, p := range distinct {
			demands[i] = app.AuthorizationDemand{Target: target, Privilege: app.AuthorizationPrivilege(p.String())}
		}
		decisions, err := readValue(ctx, store, func(ctx context.Context, bound *BoundStore) ([]app.AuthorizationDecision, error) {
			return bound.EvaluateAuthorization(ctx, demands, false)
		})
		if err != nil {
			return nil, err
		}
		require.Len(t, decisions, len(distinct))
		out := map[string]bool{}
		for _, d := range decisions {
			out[string(d.Privilege)] = d.Allowed
		}
		return out, nil
	}
	actors := []struct {
		name  string
		actor app.ActorContext
	}{
		{"visitor", app.ActorContext{Anonymous: true}},
		{"outsider", app.ActorContext{Requester: first.ActorID, Effective: first.ActorID}},
		{"member", app.ActorContext{Requester: member, Effective: member}},
		{"admin", app.ActorContext{Requester: creator, Effective: creator}},
		{"organization acted for by its admin", app.ActorContext{Requester: creator, Effective: org}},
	}
	unknown := uuid.New()
	targets := []uuid.UUID{deep, unknown, entity.PlatformID, public, org, private, deep}
	slices.Reverse(privileges)
	privileges = append(privileges, credential.PrivilegeRead())
	compare := func(round string) (allowed, denied, refusedBindings int) {
		for _, a := range actors {
			t.Run(round+"/"+a.name, func(t *testing.T) {
				actx := app.WithActor(ctx, a.actor)
				oneAllowed, oneDenied, oneRefused := compareGuardDecisions(actx, t, guard, tracer, targets, privileges, all)
				allowed += oneAllowed
				denied += oneDenied
				refusedBindings += oneRefused
			})
		}
		return allowed, denied, refusedBindings
	}
	allowed, denied, refused := compare("live")
	require.Positive(t, allowed)
	require.Positive(t, denied)
	require.Zero(t, refused)
	t.Logf("live: %d allowed and %d denied in exact single/batch order", allowed, denied)

	admin := app.WithActor(ctx, actors[3].actor)
	checkGuardBatchBudget(admin, t, guard, tracer, creator, deep)
	undeclared, err := credential.ParsePrivilege("internal")
	require.Error(t, err)
	// A parse failure yields a zero privilege. The store still binds the actor and denies that question.
	t.Run("unrecognized privilege has the same verdict as a refusal", func(t *testing.T) {
		want, err := all(admin, private)
		require.NoError(t, err)
		var deniedPrivilege credential.Privilege
		for _, privilege := range privileges {
			if !want[privilege.String()] {
				deniedPrivilege = privilege
				break
			}
		}
		require.NotEmpty(t, deniedPrivilege.String())
		tracer.take()
		got, err := guard.CheckPrivileges(admin, creator, []uuid.UUID{private}, []credential.Privilege{credential.PrivilegeRead(), deniedPrivilege})
		require.NoError(t, err)
		require.Equal(t, []bool{true, false}, got)
		evals, _ := tracer.take()
		require.Equal(t, 1, evals)
		allowed, err := store.Credentials().HasPrivilege(admin, creator, private, undeclared)
		require.NoError(t, err)
		require.False(t, allowed)
		// The entity check asks an undeclared label as a batch with no question: one bound evaluation, no answer.
		tracer.take()
		got, err = guard.CheckPrivileges(admin, creator, []uuid.UUID{private}, nil)
		require.NoError(t, err)
		require.Empty(t, got)
		evals, _ = tracer.take()
		require.Equal(t, 1, evals)
	})
	outsider := app.WithActor(ctx, actors[1].actor)
	// the plan catalogue's one gate is READ on the licensing node, which registered users hold (grant 206),
	// in place of the undeclared READ_PLAN_CATALOG over the platform; anonymous holds none
	t.Run("plan catalogue under READ on the licensing node", func(t *testing.T) {
		plans := &app.PlanService{Repo: store.Plans(), Guard: guard}
		for _, actx := range []context.Context{admin, outsider} {
			_, err := plans.Plans(actx, nil)
			require.NoError(t, err)
			plan, err := plans.GetPlanByID(actx, unknown)
			require.ErrorIs(t, err, domain.ErrNotFound, "an unknown plan")
			require.Nil(t, plan)
		}
		rows, err := plans.Plans(app.WithActor(ctx, app.ActorContext{Anonymous: true}), nil)
		require.ErrorIs(t, err, domain.ErrForbidden)
		require.Nil(t, rows)
	})
	t.Run("legacy denial of an internal-only setting", func(t *testing.T) {
		settings := &app.SettingsService{Tx: store}
		id, err := settings.SetSetting(admin, private, "entity_reference.role", "host", nil)
		require.ErrorIs(t, err, domain.ErrForbidden)
		require.Equal(t, uuid.Nil, id)
		id, err = settings.SetSetting(outsider, private, "entity_reference.role", "host", nil)
		require.ErrorIs(t, err, domain.ErrNotFound)
		require.Equal(t, uuid.Nil, id)
	})
	t.Run("undeclared setting privilege keeps the visibility mask", func(t *testing.T) {
		_, err := owner.Exec(ctx, `INSERT INTO attribute_type(namespace,name,kind,options)
 VALUES('core','fixture_bad_privilege','setting','{"privileges":{"write":"update-content"}}')`)
		require.NoError(t, err)
		settings := &app.SettingsService{Tx: store}
		_, err = settings.SetSetting(admin, private, "core", "fixture_bad_privilege", nil)
		require.ErrorIs(t, err, domain.ErrForbidden)
		_, err = settings.SetSetting(outsider, private, "core", "fixture_bad_privilege", nil)
		require.ErrorIs(t, err, domain.ErrNotFound)
	})

	mutate, err := owner.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = mutate.Rollback(context.WithoutCancel(ctx)) }()
	_, err = mutate.Exec(ctx, `UPDATE lifecycle_state SET principal=false WHERE (kind,state)=(
 SELECT c.lifecycle_kind,u.status FROM "user" u JOIN entity e USING(id)
 JOIN entity_type_config c ON c.entity_type=e.entity_type WHERE u.id=$1)`, member)
	require.NoError(t, err)
	require.NoError(t, mutate.Commit(ctx))
	runtime.Reset() // a lifecycle state is a type-level declaration, built once per backend: ask on a fresh one
	notLive, _, refusedBindings := compare("users not live")
	require.Less(t, notLive, allowed, "held credentials of users who are not live stop counting")
	require.Positive(t, refusedBindings, "a user who is not live can no longer act for the organization")
	delegated := app.WithActor(ctx, actors[4].actor)
	for _, asked := range [][]credential.Privilege{{credential.PrivilegeRead()}, {}} {
		_, err := guard.CheckPrivileges(delegated, org, []uuid.UUID{private}, asked)
		require.Error(t, err)
		require.Equal(t, "42501", sqlState(err))
	}
	_, err = store.Credentials().HasPrivilege(delegated, org, private, undeclared)
	require.Error(t, err)
	require.Equal(t, "42501", sqlState(err))
	t.Logf("users not live: %d allowed, %d refused at the binding", notLive, refusedBindings)
}

func checkGuardBatchBudget(ctx context.Context, t *testing.T, guard *app.AuthzGuard, tracer *demandTracer, creator, deep uuid.UUID) {
	t.Helper()
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, target := range []uuid.UUID{deep, entity.PlatformID} {
		_, err := guard.CheckPrivilege(bounded, creator, target, credential.PrivilegeRead())
		require.NoError(t, err, "bounded point query on %s", target)
	}
	for _, size := range []int{1, 20, 200} {
		targets := []uuid.UUID{deep}
		for len(targets) < size {
			targets = append(targets, uuid.New())
		}
		tracer.take()
		answers, err := guard.CheckPrivileges(bounded, creator, targets, []credential.Privilege{credential.PrivilegeRead(), credential.PrivilegeReadMeta()})
		require.NoError(t, err)
		require.Len(t, answers, 2*size)
		evals, demands := tracer.take()
		require.Equal(t, 1, evals)
		require.Equal(t, []int{2 * size}, demands)
	}
}

func compareGuardDecisions(ctx context.Context, t *testing.T, guard *app.AuthzGuard,
	tracer *demandTracer, targets []uuid.UUID, privileges []credential.Privilege,
	fullSet func(context.Context, uuid.UUID) (map[string]bool, error),
) (allowed, denied, refusedBindings int) {
	t.Helper()
	subject := app.VerdictActor(ctx)
	expected := make([]bool, 0, len(targets)*len(privileges))
	byTarget := make(map[uuid.UUID]map[string]bool)
	var refused error
	for _, target := range targets {
		want, seen := byTarget[target]
		if !seen {
			want, refused = fullSet(ctx, target)
			if refused != nil {
				break
			}
			byTarget[target] = want
		}
		for _, privilege := range privileges {
			expected = append(expected, want[privilege.String()])
		}
	}

	tracer.take()
	batch, err := guard.CheckPrivileges(ctx, subject, targets, privileges)
	if refused != nil {
		require.Error(t, err)
		require.Equal(t, sqlState(refused), sqlState(err))
		for _, target := range targets {
			_, err := guard.CheckPrivilege(ctx, subject, target, credential.PrivilegeRead())
			require.Error(t, err)
			require.Equal(t, sqlState(refused), sqlState(err))
		}
		return 0, 0, 1
	}
	require.NoError(t, err)
	require.Equal(t, expected, batch)
	evals, demands := tracer.take()
	require.Equal(t, 1, evals)
	require.Equal(t, []int{len(targets) * len(privileges)}, demands)

	for i, target := range targets {
		for j, privilege := range privileges {
			one, err := guard.CheckPrivilege(ctx, subject, target, privilege)
			require.NoError(t, err)
			require.Equal(t, expected[i*len(privileges)+j], one, "%s on %s", privilege, target)
			evals, demands := tracer.take()
			require.Equal(t, 1, evals)
			require.Equal(t, []int{1}, demands)
			if one {
				allowed++
			} else {
				denied++
			}
		}
	}
	return allowed, denied, refusedBindings
}

func sqlState(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code
	}
	return err.Error()
}
