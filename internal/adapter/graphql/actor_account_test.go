package graphql_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

type viewerAccountResult struct {
	Data *struct {
		Viewer struct {
			Actor   *struct{ ID uuid.UUID }
			Account *struct {
				ID        uuid.UUID
				CanCreate []struct {
					Kind, Reason  string
					Allowed       bool
					ByEntitlement []struct {
						Name    string
						Allowed bool
					}
				}
				Entitlements    *[]struct{ Name string }
				PlanAssignments []struct{ ID uuid.UUID }
			}
		}
	}
	Errors     []struct{ Extensions struct{ Code string } }
	Extensions struct {
		SQL int `json:"sqlQueries"`
	}
}

// Viewer.account: the viewer's own account as it reads it, the account entity's F1 read,
// with canCreate from account_can_create_from_grants; admitted exactly as the create-space dialog selects it, one statement
// beside the bound session.
func TestViewerAccountOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	configuration := f.pool.Config().Copy()
	configuration.ConnConfig.Tracer = postgres.SQLTracer{} // the server's sqlQueries extension counts through it
	traced, err := pgxpool.NewWithConfig(t.Context(), configuration)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := registeredStore(t, pgscope.New(traced))
	core, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	user, err := app.Creation{Repo: store}.CreateUser(app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core}),
		entity.PlatformID, core, app.NewUser{Email: uuid.NewString() + "@example.test", FirstName: "Account", LastName: "Viewer",
			Profile: app.CreationProfile{Name: "Account viewer"}})
	require.NoError(t, err)
	var account uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM entity WHERE entity_type='account' AND parent_id=$1`, user).Scan(&account))
	server := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Viewer: &app.ViewerService{Reader: store, Accounts: store}}}}), true, false)
	ask := func(actor app.ActorContext, query string) viewerAccountResult {
		t.Helper()
		body, err := json.Marshal(map[string]any{"query": query})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(t.Context(), actor), http.MethodPost, "/api/private/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		var result viewerAccountResult
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		return result
	}
	space := func(result viewerAccountResult) (allowed bool, reason string) {
		t.Helper()
		require.Empty(t, result.Errors)
		require.NotNil(t, result.Data.Viewer.Account)
		require.Equal(t, account, result.Data.Viewer.Account.ID)
		for _, kind := range result.Data.Viewer.Account.CanCreate {
			if kind.Kind == "space" {
				require.NotEmpty(t, kind.ByEntitlement)
				return kind.Allowed, kind.Reason
			}
		}
		t.Fatal("no space kind in canCreate")
		return false, ""
	}
	viewer := app.ActorContext{Requester: user, Effective: user}
	dialog := `{viewer{account{id canCreate{kind allowed reason byEntitlement{name allowed}}}}}`
	result := ask(viewer, dialog)
	space(result)
	require.Equal(t, 2, result.Extensions.SQL, "the bound session and the account statement")
	both := ask(viewer, `{viewer{actor{id} account{id canCreate{kind allowed}}}}`)
	require.Empty(t, both.Errors)
	require.Equal(t, user, both.Data.Viewer.Actor.ID)
	require.Equal(t, 3, both.Extensions.SQL, "the face and the account in one read scope")
	anonymous := ask(app.ActorContext{Anonymous: true}, `{viewer{account{id}}}`)
	require.Empty(t, anonymous.Errors)
	require.Nil(t, anonymous.Data.Viewer.Account)
	require.Zero(t, anonymous.Extensions.SQL)
	// planAssignments answers under its own declared field privilege (READ_LICENSE, ACCOUNT-LICENSE-READ), which the account's
	// own admin holds: the owner reads every assignment the account holds
	var rows int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM plan_assignment WHERE target_entity_id=$1`, account).Scan(&rows))
	require.Positive(t, rows, "the account holds its base plan assignments")
	plans := ask(viewer, `{viewer{account{id planAssignments{id}}}}`)
	require.Empty(t, plans.Errors)
	require.Len(t, plans.Data.Viewer.Account.PlanAssignments, rows, "the account's own admin reads its plan assignments")
}

func TestViewerCredentialMethodsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newReadRulesFixture(t)
	self, other, usersAdmin := f.actors["member"], f.actors["non-member"], f.actors["platform"]
	_, err := f.owner.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'users-admin')`, usersAdmin.Requester)
	require.NoError(t, err)
	for _, actor := range []app.ActorContext{self, other, usersAdmin} {
		_, err := f.owner.Exec(t.Context(), `INSERT INTO identity_binding
 (actor_id,provider,external_id,state,bound_at,provider_confirmed,credential_types,oidc_providers)
 VALUES($1,'kratos',$2,'bound',now(),true,ARRAY['password','oidc','passkey'],ARRAY['apple','github','partner-SSO'])`,
			actor.Requester, uuid.NewString())
		require.NoError(t, err)
	}
	type user struct {
		ID              uuid.UUID
		CredentialTypes []string
		OIDCProviders   []string
	}
	type answer struct {
		Data struct {
			Viewer struct{ Actor *user }
			Node   *user
		}
		Errors     []struct{ Extensions struct{ Code string } }
		Extensions struct {
			SQL      int `json:"sqlQueries"`
			Controls int `json:"sqlControls"`
		}
	}
	ask := func(actor app.ActorContext, target uuid.UUID, query string) answer {
		t.Helper()
		body, err := json.Marshal(map[string]any{"query": query, "variables": map[string]any{"id": target}})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(t.Context(), actor), http.MethodPost, "/api/private/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code)
		var result answer
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
		return result
	}

	const basic = `{viewer{actor{id}}}`
	const methods = `{viewer{actor{id ... on User{credentialTypes oidcProviders}}}}`
	const point = `query($id:UUID!){node(id:$id){id ... on User{credentialTypes oidcProviders}}}`
	require.Empty(t, ask(self, uuid.Nil, basic).Errors) // warm the connection's codec
	require.Equal(t, 2, ask(self, uuid.Nil, basic).Extensions.SQL)
	got := ask(self, uuid.Nil, methods)
	require.Empty(t, got.Errors)
	require.Equal(t, &user{ID: self.Requester, CredentialTypes: []string{"password", "oidc", "passkey"},
		OIDCProviders: []string{"github", "partner-SSO"}}, got.Data.Viewer.Actor)
	require.Equal(t, 3, got.Extensions.SQL, "one actor bind, one face read and one credential read")
	require.Equal(t, 2, got.Extensions.Controls, "the reads share one transaction")
	missing := ask(f.actors["admin"], uuid.Nil, methods)
	require.Empty(t, missing.Errors)
	require.Equal(t, &user{ID: f.actors["admin"].Requester}, missing.Data.Viewer.Actor)

	admin := ask(usersAdmin, uuid.Nil, methods)
	require.Empty(t, admin.Errors)
	require.Equal(t, &user{ID: usersAdmin.Requester, CredentialTypes: []string{"password", "oidc", "passkey"},
		OIDCProviders: []string{"github", "partner-SSO"}}, admin.Data.Viewer.Actor)
	require.Equal(t, 3, admin.Extensions.SQL)
	_, err = f.owner.Exec(t.Context(), `UPDATE identity_binding SET oidc_providers=ARRAY['apple'] WHERE actor_id=$1`, usersAdmin.Requester)
	require.NoError(t, err)
	require.Equal(t, []string{}, ask(usersAdmin, uuid.Nil, methods).Data.Viewer.Actor.OIDCProviders)
	require.True(t, f.answered(t, usersAdmin, other.Requester, "READ_USER_AUTHENTICATION"))
	require.False(t, f.answered(t, self, other.Requester, "READ_USER_AUTHENTICATION"))

	public := ask(self, other.Requester, point)
	require.Empty(t, public.Errors)
	require.Equal(t, &user{ID: other.Requester}, public.Data.Node)
	require.Equal(t, 2, public.Extensions.SQL, "the other actor never reads credential metadata")

	for _, caller := range []struct {
		name   string
		actor  app.ActorContext
		target uuid.UUID
	}{
		{"self", self, self.Requester}, {"users admin", usersAdmin, other.Requester},
	} {
		t.Run(caller.name, func(t *testing.T) {
			got := ask(caller.actor, caller.target, point)
			require.Empty(t, got.Errors)
			require.Equal(t, &user{ID: caller.target, CredentialTypes: []string{"password", "oidc", "passkey"},
				OIDCProviders: []string{"github", "partner-SSO"}}, got.Data.Node)
			require.Equal(t, 3, got.Extensions.SQL)
			require.Equal(t, 2, got.Extensions.Controls)
		})
	}
	for _, selection := range []struct {
		field string
		want  *user
	}{
		{"credentialTypes", &user{ID: other.Requester, CredentialTypes: []string{"password", "oidc", "passkey"}}},
		{"oidcProviders", &user{ID: other.Requester, OIDCProviders: []string{"github", "partner-SSO"}}},
	} {
		got := ask(usersAdmin, other.Requester, `query($id:UUID!){node(id:$id){id ... on User{`+selection.field+`}}}`)
		require.Empty(t, got.Errors)
		require.Equal(t, selection.want, got.Data.Node)
		require.Equal(t, 3, got.Extensions.SQL)
	}
	missing = ask(usersAdmin, f.actors["admin"].Requester, point)
	require.Empty(t, missing.Errors)
	require.Equal(t, &user{ID: f.actors["admin"].Requester}, missing.Data.Node)
	require.Equal(t, 3, missing.Extensions.SQL)
	unknown := ask(usersAdmin, uuid.New(), point)
	require.Empty(t, unknown.Errors)
	require.Nil(t, unknown.Data.Node)
	require.Equal(t, 2, unknown.Extensions.SQL)
	idOnly := ask(usersAdmin, other.Requester, `query($id:UUID!){node(id:$id){id}}`)
	require.Empty(t, idOnly.Errors)
	require.Equal(t, 2, idOnly.Extensions.SQL)

	anonymous := ask(app.ActorContext{Anonymous: true}, uuid.Nil, methods)
	require.Empty(t, anonymous.Errors)
	require.Nil(t, anonymous.Data.Viewer.Actor)
	require.Zero(t, anonymous.Extensions.SQL)
}

func TestUserCredentialPointWithAccountAndDirectory(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	f.hold(t, f.admin, entity.PlatformID, "users-admin")
	_, err := f.pool.Exec(t.Context(), `INSERT INTO identity_binding
 (actor_id,provider,external_id,state,bound_at,provider_confirmed,credential_types,oidc_providers)
 VALUES($1,'kratos',$2,'bound',now(),true,ARRAY['oidc'],ARRAY['github'])`, f.admin, uuid.NewString())
	require.NoError(t, err)
	vars := map[string]any{"id": f.admin}

	const combined = `query($id:UUID!){node(id:$id){... on User{
 account{planAssignments{id} host{... on User{credentialTypes oidcProviders}}}
 memberships{space{host{... on Organization{account{id canAcceptTransfer}}}}}
 credentialTypes oidcProviders
 }}}`
	point, _ := f.ask(t, &f.admin, combined, vars)
	require.Empty(t, point.Errors)
	require.Contains(t, string(point.Data), `"credentialTypes":["oidc"]`)
	require.Contains(t, string(point.Data), `"oidcProviders":["github"]`)
	require.Contains(t, string(point.Data), `"host":{"credentialTypes":null,"oidcProviders":null}`)
	require.Contains(t, string(point.Data), `"canAcceptTransfer":`)
	require.Equal(t, 6, point.Extensions.SQL, "the five-statement composed account query (plans read with the accounts) adds one credential read")

	const cards = `query($id:UUID!){actors(filter:{ids:[$id]}){edges{node{id}}}}`
	const list = `query($id:UUID!){actors(filter:{ids:[$id]}){edges{node{id ... on User{credentialTypes oidcProviders}}}}}`
	base, _ := f.ask(t, &f.admin, cards, vars)
	actors, _ := f.ask(t, &f.admin, list, vars)
	require.Empty(t, base.Errors)
	require.Empty(t, actors.Errors)
	require.Contains(t, string(actors.Data), `"credentialTypes":null`)
	require.Contains(t, string(actors.Data), `"oidcProviders":null`)
	require.Equal(t, base.Extensions.SQL, actors.Extensions.SQL, "a list adds no credential reads")

	const viewer = `{viewer{actor{... on User{credentialTypes}} account{host{... on User{credentialTypes oidcProviders}}}}}`
	own, _ := f.ask(t, &f.admin, viewer, nil)
	require.Empty(t, own.Errors)
	require.Contains(t, string(own.Data), `"actor":{"credentialTypes":["oidc"]}`)
	require.Contains(t, string(own.Data), `"host":{"credentialTypes":null,"oidcProviders":null}`)
}

func TestSpaceHostAccountIdentityUsesPageVerdictOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	// Exercise the proposed declaration in this test's private database before the paired seed change folds.
	declared, err := f.pool.Exec(t.Context(), `UPDATE attribute_type
	 SET options=options||'{"selected_reference":{"owner":"target_parent","field":"account","path":"account.id","target_field":"id"}}'::jsonb
	 WHERE namespace='entity_reference.role' AND name='host'`)
	require.NoError(t, err)
	require.EqualValues(t, 1, declared.RowsAffected())
	config := f.pool.Config().Copy()
	config.MaxConns = 1
	config.ConnConfig.Tracer = postgres.SQLTracer{}
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store := registeredStore(t, pgscope.New(pool))
	reader := &app.SubtreeService{Repository: store, Faces: store, Accounts: store}
	svc := &app.Services{Subtree: reader, Boot: &app.BootService{Reader: reader, Repository: store},
		Viewer: &app.ViewerService{Reader: store, Accounts: store}}
	server := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: svc}}), true, false)
	type accountResult struct {
		Data struct {
			Node *struct {
				Host *struct {
					ID      uuid.UUID
					Account *struct{ ID uuid.UUID }
				}
			}
		}
		Errors     []json.RawMessage
		Extensions struct{ SQLQueries, SQLControls int }
	}
	read := func(actor uuid.UUID) accountResult {
		t.Helper()
		input, err := json.Marshal(map[string]any{
			"query":     `query($id: UUID!) { node(id:$id) { ... on Space { host { id account { id __typename } } } } }`,
			"variables": map[string]any{"id": f.space},
		})
		require.NoError(t, err)
		ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
		request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(input))
		request.Header.Set("Content-Type", "application/json")
		warm := httptest.NewRecorder()
		server.ServeHTTP(warm, request)
		request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(input))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		var result accountResult
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
		require.Empty(t, result.Errors, response.Body.String())
		require.NotNil(t, result.Data.Node)
		return result
	}
	for _, actor := range []uuid.UUID{f.admin, f.member} {
		result := read(actor)
		require.Equal(t, 2, result.Extensions.SQLQueries, "one actor bind and one page read")
		require.Equal(t, 2, result.Extensions.SQLControls)
		if actor == f.admin {
			require.NotNil(t, result.Data.Node.Host)
			require.Equal(t, f.admin, result.Data.Node.Host.ID)
			require.NotNil(t, result.Data.Node.Host.Account)
			require.Equal(t, f.hostAccount, result.Data.Node.Host.Account.ID)
		} else if result.Data.Node.Host != nil {
			require.Nil(t, result.Data.Node.Host.Account, "a member cannot read the host's private account")
		}
	}

	changed, err := f.pool.Exec(t.Context(), `UPDATE attribute_type SET options=jsonb_set(options,'{selected_reference,path}','"account.canCreate"')
	 WHERE namespace='entity_reference.role' AND name='host'`)
	require.NoError(t, err)
	require.EqualValues(t, 1, changed.RowsAffected())
	// the declared path decides whether the page supplies the identity: without it, the host (a face only the page discovers)
	// has its account read after the page, one more statement under the account's own verdict
	input, err := json.Marshal(map[string]any{"query": `query($id: UUID!) { node(id:$id) { ... on Space { host { id account { id __typename } } } } }`,
		"variables": map[string]any{"id": f.space}})
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin}),
		http.MethodPost, "/graphql", bytes.NewReader(input))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	var served struct {
		Errors     []json.RawMessage
		Extensions struct{ SQLQueries int }
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &served))
	require.Empty(t, served.Errors, response.Body.String())
	require.Contains(t, response.Body.String(), `"account":{"id":"`+f.hostAccount.String()+`"`)
	require.Equal(t, 3, served.Extensions.SQLQueries, "one actor bind, the page and the owners' account statement")
}

// Organization.account through node(id: org), as the client's organisation tab reads it:
// the face's own account field, which legacy shows to UPDATE holders on the organisation only (its admins and owners;
// S:domain/community/organization/organization.resolver.fields.ts:242-253, 294-305): an outsider gets null, and the typed
// fragment's account selection is admitted exactly as Viewer.account's.
func TestOrganizationAccountOverNodeOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	configuration := f.pool.Config().Copy()
	configuration.ConnConfig.Tracer = postgres.SQLTracer{}
	traced, err := pgxpool.NewWithConfig(t.Context(), configuration)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := postgres.NewStore(pgscope.New(traced), deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), pgscope.New(traced), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	reader := &app.SubtreeService{Repository: store, Accounts: store}
	server := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Subtree: reader, Boot: &app.BootService{Reader: reader, Repository: store},
			Viewer: &app.ViewerService{Reader: store, Accounts: store}}}}), true, false)
	type answer struct {
		Data *struct {
			Node *struct {
				Account *struct {
					ID              uuid.UUID
					Entitlements    *[]struct{ Name string }
					PlanAssignments []struct{ ID uuid.UUID }
				}
			}
		}
		Errors     []struct{ Extensions struct{ Code string } }
		Extensions struct {
			SQL int `json:"sqlQueries"`
		}
	}
	ask := func(actor uuid.UUID, selection string) answer {
		t.Helper()
		body, err := json.Marshal(map[string]any{"query": `query($id: UUID!){node(id: $id){... on Organization{account{` + selection + `}}}}`,
			"variables": map[string]any{"id": f.org}})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor}),
			http.MethodPost, "/api/private/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		var result answer
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		return result
	}
	dialog := `id canCreate{kind allowed reason byEntitlement{name allowed}}`
	outsider := ask(f.outsider, dialog)
	require.Empty(t, outsider.Errors)
	require.NotNil(t, outsider.Data.Node, "the organisation's face is readable")
	require.Nil(t, outsider.Data.Node.Account, "its account is not: legacy shows it to UPDATE holders on the organisation only")
	// planAssignments under its own field verdict: the organisation's admin is its account's admin (AssignRole), so it reads
	// the account's assignments; the outsider above never reaches the account
	var rows int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM plan_assignment WHERE target_entity_id=$1`, f.account).Scan(&rows))
	require.Positive(t, rows, "the organisation's account holds plan assignments")
	plans := ask(f.admin, `id planAssignments{id}`)
	require.Empty(t, plans.Errors)
	require.NotNil(t, plans.Data.Node.Account)
	require.Len(t, plans.Data.Node.Account.PlanAssignments, rows, "the account's admin reads its plan assignments")
}

// The client's V2Foundation as a registered user reads it: its own names and avatar on the
// actor face, its live platform credentials and its privileges on the platform node, and its account with entitlements,
// which the account's own admin reads (READ_LICENSE); one bound session.
func TestViewerBootDocumentOverHTTP(t *testing.T) {
	// Serial: it measures a latency budget; wall time is gated outside -race runs.
	f := newCreateSpaceFixture(t)
	configuration := f.pool.Config().Copy()
	configuration.ConnConfig.Tracer = postgres.SQLTracer{}
	traced, err := pgxpool.NewWithConfig(t.Context(), configuration)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := registeredStore(t, pgscope.New(traced))
	core, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	user, err := app.Creation{Repo: store}.CreateUser(app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core}),
		entity.PlatformID, core, app.NewUser{Email: uuid.NewString() + "@example.test", FirstName: "Boot", LastName: "Viewer",
			Profile: app.CreationProfile{Name: "Boot viewer"}})
	require.NoError(t, err)
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	hash := sha256.Sum256([]byte("boot avatar " + uuid.NewString()))
	var avatar uuid.UUID
	for _, statement := range []string{`SELECT set_config('app.actor',$1::text,true),set_config('app.requester',$1::text,true),$2::uuid`,
		// a live support credential and an expired users-admin one: only the live one is held
		`INSERT INTO credential(actor_id,resource_id,role,issued_by,expires_at)
 VALUES($2,platform_id(),'support',$1,NULL),($2,platform_id(),'users-admin',$1,now()-interval '1 day')`} {
		_, err = tx.Exec(t.Context(), statement, core, user)
		require.NoError(t, err, statement)
	}
	_, err = tx.Exec(t.Context(), `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,gen_random_uuid()::text,4,true)`, hash[:])
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(t.Context(), `INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
 VALUES(entity_bucket($1),$2,'image/png',4,'avatar.png',$1,'{"format":"png","format_version":1}') RETURNING id`, user, hash[:]).Scan(&avatar))

	for _, statement := range []string{`UPDATE file SET owner_entity_id=$1 WHERE id=$2`, `UPDATE profile SET avatar_file_id=$2 WHERE entity_id=$1`} {
		_, err = tx.Exec(t.Context(), statement, user, avatar)
		require.NoError(t, err, statement)
	}
	require.NoError(t, tx.Commit(t.Context()))
	server := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Viewer: &app.ViewerService{Reader: store, Accounts: store}}}}), true, false)
	body, err := json.Marshal(map[string]any{"query": nativeFoundationDocument, "variables": map[string]any{"origin": "https://platform.test/", "resolveHomepage": false}})
	require.NoError(t, err)
	var result struct {
		Data struct {
			Viewer struct {
				Actor struct {
					FirstName, LastName *string
					About               struct {
						Facets metaResponseFacets
					}
				}
				Account *struct {
					ID           uuid.UUID
					Entitlements []json.RawMessage
					CanCreate    []json.RawMessage
				}
				PlatformRoles, PlatformPrivileges []string
			}
		}
		Errors     []json.RawMessage
		Extensions struct {
			SQL int `json:"sqlQueries"`
		}
	}
	testkit.AnalyzeBeforeBudget(t, f.pool)
	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for range cap(samples) { // five warmups, then fifty measured; the first also loads the codecs
		start := time.Now()
		request := httptest.NewRequestWithContext(app.WithActor(t.Context(), app.ActorContext{Requester: user, Effective: user}),
			http.MethodPost, "/api/private/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		result.Data.Viewer.Account = nil
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		samples = append(samples, testkit.BudgetSample{SQLQueries: result.Extensions.SQL, Elapsed: time.Since(start)})
	}
	testkit.AssertBudget(t, nativeFoundationDocument, "registered viewer, the client's V2Foundation", samples)
	require.Empty(t, result.Errors)
	viewer := result.Data.Viewer
	require.Equal(t, "Boot", *viewer.Actor.FirstName)
	require.Equal(t, "Viewer", *viewer.Actor.LastName)
	require.Equal(t, avatar.String(), viewer.Actor.About.Facets.image("avatar")["file_id"])
	require.Equal(t, []string{"support"}, viewer.PlatformRoles, "the live credential only")
	require.Subset(t, viewer.PlatformPrivileges, []string{"READ_USERS", "PLATFORM_SUPPORT_LISTS_READ", "CREATE_ORGANIZATION"})
	require.NotContains(t, viewer.PlatformPrivileges, "PLATFORM_USERS_ADMIN", "an expired credential grants nothing")
	require.NotNil(t, viewer.Account)
	require.NotEmpty(t, viewer.Account.CanCreate)
	require.NotNil(t, viewer.Account.Entitlements, "the account's own admin reads its licence")
	require.Equal(t, 4, result.Extensions.SQL, "the bound session, the face, the platform and the account (db/budgets.tsv viewer)")
}

// User.email and User.phone under their declared READ_USER_PII (grant 17:
// the admin of a space the user is a member of), as the client's SpaceCommunityAdmin selects it on an actor
// (`... on User { firstName email }`) and the settings profile tab selects phone: the space's admin
// reads its member's email and phone, an outsider gets null beside the readable face.
func TestUserEmailUnderReadUserPIIOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	var email string
	const phone = "+31201234567"
	require.NoError(t, f.pool.QueryRow(t.Context(), `UPDATE "user" SET phone=$2 WHERE id=$1 RETURNING email`, f.member, phone).Scan(&email))
	ask := func(actor uuid.UUID) (user *struct{ FirstName, Email, Phone *string }) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"query": `query($id: UUID!){node(id: $id){... on User{firstName email phone}}}`,
			"variables": map[string]any{"id": f.member}})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor}),
			http.MethodPost, "/api/private/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, request)
		var result struct {
			Data struct {
				Node *struct{ FirstName, Email, Phone *string }
			}
			Errors []json.RawMessage
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		require.Empty(t, result.Errors)
		require.NotNil(t, result.Data.Node, "the member's face is readable")
		return result.Data.Node
	}
	admin := ask(f.eco1Admin)
	require.NotNil(t, admin.Email)
	require.Equal(t, email, *admin.Email, "the space's admin reads its member's email")
	require.NotNil(t, admin.Phone)
	require.Equal(t, phone, *admin.Phone, "and phone")
	outsider := ask(f.outsider)
	require.Nil(t, outsider.Email, "without READ_USER_PII the email is null")
	require.Nil(t, outsider.Phone, "and the phone")
}

// User.assistantCapabilities is the user's selection over core.assistant_capabilities, read under the read field
// assistant_capabilities' READ_USER_SETTINGS (legacy User.settings, S:user.resolver.fields.ts:270-282): the user reads
// their enabled capabilities in order, [] when none is enabled, and anyone without the privilege reads null.
func TestUserAssistantCapabilitiesUnderReadUserSettingsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	rows, err := f.pool.Query(t.Context(), `SELECT c.id,c.value FROM choice c JOIN choice_set s ON s.id=c.choice_set_id
 JOIN attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='assistant_capabilities'
 AND s.owner_entity_id IS NULL ORDER BY c.value LIMIT 2`)
	require.NoError(t, err)
	var enabled []string
	for position := 0; rows.Next(); position++ {
		var choice uuid.UUID
		var value string
		require.NoError(t, rows.Scan(&choice, &value))
		// stored in reverse value order: the read follows the selection's order, not the values'
		_, err := f.pool.Exec(t.Context(), `INSERT INTO label(entity_id,value_id,sort_order) VALUES($1,$2,$3)`, f.member, choice, 1-position)
		require.NoError(t, err)
		enabled = append([]string{value}, enabled...)
	}
	require.NoError(t, rows.Err())
	require.Len(t, enabled, 2, "the catalogue holds the capabilities")
	ask := func(actor, user uuid.UUID) *[]string {
		t.Helper()
		body, err := json.Marshal(map[string]any{"query": `query($id: UUID!){node(id: $id){... on User{assistantCapabilities}}}`,
			"variables": map[string]any{"id": user}})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor}),
			http.MethodPost, "/api/private/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, request)
		var result struct {
			Data struct {
				Node *struct{ AssistantCapabilities *[]string }
			}
			Errors []json.RawMessage
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		require.Empty(t, result.Errors)
		require.NotNil(t, result.Data.Node, "the user's face is readable")
		return result.Data.Node.AssistantCapabilities
	}
	// The read field is the rules' declaration, folded with this read: until the user type declares
	// it, every read fails closed to null; once declared, the privilege decides.
	var declared bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM entity_type_config c
 CROSS JOIN LATERAL unnest(c.read_field_privileges) f(field,privilege) WHERE c.entity_type='user' AND f.field::text='assistant_capabilities')`).Scan(&declared))
	if !declared {
		require.Nil(t, ask(f.member, f.member), "an undeclared read field fails closed, even for the user")
		require.Nil(t, ask(f.outsider, f.member))
		return
	}
	own := ask(f.member, f.member)
	require.NotNil(t, own, "the user reads their own selection")
	require.Equal(t, enabled, *own, "in the selection's order")
	none := ask(f.outsider, f.outsider)
	require.NotNil(t, none, "a user with nothing enabled reads []")
	require.Empty(t, *none)
	require.Nil(t, ask(f.outsider, f.member), "without READ_USER_SETTINGS another user's selection is null, never []")
}

// The client's V2DashboardHostedResources with the fragments it spreads, verbatim (client-web
// src/main/crdPages/dashboard/v2/V2Dashboard.v2.graphql, src/domain/common/visual/v2/V2FileRef.v2.graphql).
const dashboardHostedResourcesDocument = `query V2DashboardHostedResources {
  viewer {
    id
    account {
      id
      canCreate {
        kind
        allowed
        reason
        byEntitlement {
          name
          allowed
        }
      }
      hosted {
        spaces {
          ...V2DashboardSpaceCard
          activityScore
        }
        agents {
          id
          url
          about {
            displayName
            facets { namespace name value }
          }
        }
        packs {
          id
          url
          about {
            displayName
            facets { namespace name value }
          }
        }
        homepages {
          id
          url
          about {
            displayName
            facets { namespace name value }
          }
        }
      }
    }
  }
}

fragment V2DashboardSpaceCard on Space {
  id
  url
  depth
  isContentPublic
  about {
    displayName
    tagline
    facets { namespace name value }
  }
}

`

// AccountSummary.hosted as /home's V2DashboardHostedResources reads it: the account's hosted spaces
// (space.account_id) as space cards with their activity score, and its child packs and hubs, read under the account's
// declared hosted privilege (READ) by the page statement; here the organisation's admin acting for it reads its account.
// A pack and a hub are each read by their declared face (read_meta_fields {about,displayName}).
func TestViewerAccountHostedOverHTTP(t *testing.T) {
	t.Parallel()
	f := newCreateSpaceFixture(t)
	created := f.create(t, f.admin, map[string]any{"account": f.account.String(), "blueprint": blueprint("Hosted space", nil)})
	require.Empty(t, created.Errors)
	space := created.Data.CreateSpace.Node.ID
	var pack, hub uuid.UUID
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	require.NoError(t, tx.QueryRow(t.Context(), `INSERT INTO innovation_pack(id) VALUES(create_entity_with_profile('innovation_pack',$1,$2,'Hosted pack',NULL,NULL,$3)) RETURNING id`,
		f.account, "hosted-pack-"+uuid.NewString()[:8], f.admin).Scan(&pack))
	require.NoError(t, tx.QueryRow(t.Context(), `INSERT INTO innovation_hub(id,subdomain) VALUES(create_entity_with_profile('innovation_hub',$1,$2,'Hosted hub',NULL,NULL,$3),$4) RETURNING id`,
		f.account, "hosted-hub-"+uuid.NewString()[:8], f.admin, "hosted"+strings.ReplaceAll(uuid.NewString()[:8], "-", "")).Scan(&hub))
	require.NoError(t, tx.Commit(t.Context()))
	store := postgres.NewStore(pgscope.New(f.pool), deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), pgscope.New(f.pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	server := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Viewer: &app.ViewerService{Reader: store, Accounts: store}}}}), true, false)
	type face struct {
		ID    uuid.UUID
		About struct{ DisplayName string }
	}
	var result struct {
		Data struct {
			Viewer struct {
				Account *struct {
					ID     uuid.UUID
					Hosted *struct {
						Spaces []struct {
							ID            uuid.UUID
							ActivityScore *int
						}
						Agents, Packs, Homepages []face
					}
				}
			}
		}
		Errors []json.RawMessage
	}
	body, err := json.Marshal(map[string]any{"query": dashboardHostedResourcesDocument, "operationName": "V2DashboardHostedResources"})
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.org}),
		http.MethodPost, "/api/private/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
	require.Empty(t, result.Errors, response.Body.String())
	account := result.Data.Viewer.Account
	require.NotNil(t, account)
	require.Equal(t, f.account, account.ID)
	require.NotNil(t, account.Hosted)
	require.Len(t, account.Hosted.Spaces, 1)
	require.Equal(t, space, account.Hosted.Spaces[0].ID)
	require.Equal(t, []face{{ID: pack, About: struct{ DisplayName string }{"Hosted pack"}}}, account.Hosted.Packs)
	require.Equal(t, []face{{ID: hub, About: struct{ DisplayName string }{"Hosted hub"}}}, account.Hosted.Homepages)
	require.Empty(t, account.Hosted.Agents)
}
