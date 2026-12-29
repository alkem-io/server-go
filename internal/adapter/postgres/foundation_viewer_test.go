package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/devtoken"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

const foundationViewerOperation = `{viewer{id actor{id actorType url about{displayName tagline}} session{authenticated issuedAt fresh authMethods}}}`

// Supported Space-actor metadata; User/settings/home activation remains separate.

// registeredStore is a store with the startup declarations installed, as core builds it (ReadMeta's definitions with them).
func registeredStore(t *testing.T, source *pgscope.Source) *Store {
	t.Helper()
	store := NewStore(source, config.DefaultCorePolicy())
	registry, err := LoadRegistryDeclarations(t.Context(), source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	return store
}
func TestFoundationViewerRestrictedRuntime(t *testing.T) {
	t.Parallel()
	ctx, owner, _, binding, email := captureFixture(t)
	var account uuid.UUID
	require.NoError(t, owner.QueryRow(ctx, `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, binding.ActorID).Scan(&account))
	tx, err := owner.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, captureCore.String())
	require.NoError(t, err)
	var root, public uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Viewer bound root','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',$1,'00000000-0000-0000-0000-00000000000b')`, account).Scan(&root))
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Viewer public root','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',$1,'00000000-0000-0000-0000-00000000000b')`, account).Scan(&public))
	require.NoError(t, tx.Commit(ctx))
	var handle string
	require.NoError(t, owner.QueryRow(ctx, `SELECT handle FROM entity WHERE id=$1`, root).Scan(&handle))
	// One database role: the server runs on the owner's connection.
	configuration := owner.Config().Copy()
	configuration.ConnConfig.Tracer = SQLTracer{}
	configuration.MaxConns = 1
	configuration.MinConns = 0
	runtime, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	defer runtime.Close()
	store := registeredStore(t, pgscope.New(runtime))
	executable := generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: &app.Services{Viewer: &app.ViewerService{Reader: store}}}, Directives: resolver.Directives(),
	})
	handler := graphadapter.NewServer(executable, true, false)
	payload, err := json.Marshal(map[string]string{"query": foundationViewerOperation})
	require.NoError(t, err)
	for _, tc := range []struct {
		name  string
		actor app.ActorContext
	}{
		{"space actor", app.ActorContext{Requester: root, Effective: root, Authentication: app.SessionInfo{Authenticated: true}}},
		{"anonymous", app.ActorContext{Requester: entity.AnonymousActorID, Effective: entity.AnonymousActorID, Anonymous: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			actor := tc.actor
			ctx := app.WithRequestLogger(app.WithActor(t.Context(), actor), zaptest.NewLogger(t))
			requests := 1
			if !actor.Anonymous {
				requests = 2
			}
			for requestIndex := range requests {
				request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/private/graphql", bytes.NewReader(payload))
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				require.Equal(t, http.StatusOK, response.Code)
				var result struct {
					Data *struct {
						Viewer struct {
							ID      uuid.UUID
							Actor   json.RawMessage
							Session struct{ Authenticated bool }
						}
					}
					Errors     []json.RawMessage
					Extensions struct{ SQLQueries int }
				}
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
				require.Empty(t, result.Errors, response.Body.String())
				require.NotNil(t, result.Data)
				require.NotContains(t, response.Body.String(), email)
				require.NotContains(t, response.Body.String(), binding.ActorID.String())
				if !actor.Anonymous && requestIndex == 0 {
					t.Logf("Viewer cold codec-loading request: SQL=%d", result.Extensions.SQLQueries)
				} else {
					t.Logf("Viewer warm request: SQL=%d", result.Extensions.SQLQueries)
					require.LessOrEqual(t, result.Extensions.SQLQueries, testkit.Budget(t, foundationViewerOperation).MaxSQL)
				}
				if actor.Anonymous {
					require.Equal(t, uuid.Nil, result.Data.Viewer.ID)
					require.JSONEq(t, `null`, string(result.Data.Viewer.Actor))
					require.False(t, result.Data.Viewer.Session.Authenticated)
					require.Zero(t, result.Extensions.SQLQueries)
					return
				}
				require.Equal(t, root, result.Data.Viewer.ID)
				require.True(t, result.Data.Viewer.Session.Authenticated)
				require.Positive(t, result.Extensions.SQLQueries)
				expected, err := json.Marshal(map[string]any{"id": root, "actorType": "space", "url": "/" + url.PathEscape(handle),
					"about": map[string]any{"displayName": "Viewer bound root", "tagline": nil}})
				require.NoError(t, err)
				require.JSONEq(t, string(expected), string(result.Data.Viewer.Actor))
			}
		})
	}
	// A space subject's Viewer.actor.settings is its core.space_settings value through RF1's Space.settings projection,
	// at the same tier (READ on the space): the subject that reads it gets the stored value; one that does not gets none,
	// and no language, as a normal answer.
	t.Run("space subject settings", func(t *testing.T) {
		var stored json.RawMessage
		require.NoError(t, owner.QueryRow(ctx, `SELECT settings FROM space WHERE id=$1`, public).Scan(&stored))
		ask := func(t *testing.T, actor app.ActorContext) map[string]any {
			t.Helper()
			raw, err := json.Marshal(map[string]string{"query": `{viewer{actor{settings} language}}`})
			require.NoError(t, err)
			request := httptest.NewRequestWithContext(app.WithRequestLogger(app.WithActor(t.Context(), actor), zaptest.NewLogger(t)),
				http.MethodPost, "/api/private/graphql", bytes.NewReader(raw))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			var result map[string]any
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
			require.NotContains(t, result, "errors", response.Body.String())
			return result["data"].(map[string]any)["viewer"].(map[string]any)
		}
		allowed := ask(t, app.ActorContext{Requester: public, Effective: public, Authentication: app.SessionInfo{Authenticated: true}})
		settings, err := json.Marshal(allowed["actor"].(map[string]any)["settings"])
		require.NoError(t, err)
		require.JSONEq(t, string(stored), string(settings), "a public space reads its own core.space_settings")
		denied := ask(t, app.ActorContext{Requester: root, Effective: root, Authentication: app.SessionInfo{Authenticated: true}})
		require.Nil(t, denied["actor"].(map[string]any)["settings"], "a private space subject without READ on itself gets none")
		require.Nil(t, denied["language"])
	})
}

// The actual CurrentViewer document, with the homepage selection disabled on an ordinary route.
const userFoundationOperation = `query V2Foundation($origin: String!, $resolveHomepage: Boolean!) {
 resolve(url: $origin) @include(if: $resolveHomepage) { homepage { id } }
 viewer { id actor { id actorType url about { displayName tagline } settings notificationPrefs }
 session { authenticated issuedAt fresh authMethods } language homeSpace { id url } }
}`

// The client's exact NativeRouteResolution (client-web b95a4297c src/main/routing/urlResolver/native/NativeRouteResolution.v2.graphql).
const nativeRouteResolution = `query NativeRouteResolution($url: String!) {
  resolve(url: $url) {
    matchedPrefix
    remainder
    state
    node {
      id
      entityType
      __typename
      ... on Space { kind depth }
    }
    ancestors {
      id
      entityType
      __typename
      ... on Space { kind depth }
    }
    closestReadable {
      id
      entityType
      __typename
      ... on Space { url }
    }
    space { id entityType kind depth }
    homepage { id }
  }
}`

type userReadResponse struct {
	Data *struct {
		Viewer struct {
			ID    uuid.UUID
			Actor *struct {
				ID                uuid.UUID
				Settings          json.RawMessage
				NotificationPrefs json.RawMessage
				About             *struct{ DisplayName string }
			}
			Language  *string
			HomeSpace *struct{ ID uuid.UUID }
		}
		Resolve *struct{ Homepage *struct{ ID uuid.UUID } }
		Node    *struct {
			ID                uuid.UUID
			EntityType        string
			Skills            []string
			Keywords          []string
			CredentialTypes   []string
			Settings          json.RawMessage
			NotificationPrefs json.RawMessage
			About             struct{ Location map[string]any }
		}
	}
	Errors     []json.RawMessage
	Extensions struct{ SQLQueries int }
}

type userReadWitness struct {
	*Store
	lastPage atomic.Pointer[app.SubtreeListing]
}

func (w *userReadWitness) ReadSubtreePage(ctx context.Context, query app.SubtreeQuery, after *uuid.UUID, order *string, first int) (*app.SubtreeListing, error) {
	listing, err := w.Store.ReadSubtreePage(ctx, query, after, order, first)
	if listing != nil {
		w.lastPage.Store(listing)
	}
	return listing, err
}

func (w *userReadWitness) header(id uuid.UUID) *app.NodeHeader {
	if page := w.lastPage.Load(); page != nil {
		return page.Headers[id]
	}
	return nil
}

// notificationOverride is the channel a user read fixture overrides on organization_message_sender (default all true):
// notification preferences are override rows, so each value differs from the purpose default.
func notificationOverride(i int) map[string]any {
	if i == 1 {
		return map[string]any{"push": false}
	}
	return map[string]any{"email": false}
}

type actorReadTracer struct {
	SQLTracer
	cancelPage, cancelCredentials atomic.Bool
	credentialReads               atomic.Int64
}

func (tracer *actorReadTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	ctx = tracer.SQLTracer.TraceQueryStart(ctx, conn, data)
	credentials := pgscope.StatementName(data.SQL) == "ReadViewerCredentials"
	if credentials {
		tracer.credentialReads.Add(1)
	}
	if credentials && tracer.cancelCredentials.Load() ||
		tracer.cancelPage.Load() && pgscope.StatementName(data.SQL) == "ReadSubtreePage" {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		return cancelled
	}
	return ctx
}

func TestUserReadRestrictedHTTPUsesCapturedRowsAndPrivateLeaves(t *testing.T) {
	t.Parallel()
	ctx, owner, _, first, _ := captureFixture(t)
	actors := [4]uuid.UUID{first.ActorID}
	var homes [2]uuid.UUID
	tx, err := owner.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, captureCore.String())
	require.NoError(t, err)
	for i := 1; i < len(actors); i++ {
		require.NoError(t, tx.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'User','Read','User read fixture')->>'user_id')::uuid`, uuid.NewString()+"@example.test").Scan(&actors[i]))
	}
	for i := range homes {
		var account uuid.UUID
		require.NoError(t, tx.QueryRow(ctx, `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, actors[i]).Scan(&account))
		require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'User owned home','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',$1,$2)`, account, actors[i]).Scan(&homes[i]))
	}
	// Another owner's private top (a face) and its public child (hidden under it), an organization and a VC.
	var privateTop, hiddenChild, hiddenPost, organization, agent, owned uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, actors[0]).Scan(&owned))
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Private top','{"allow_subspaces":true,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',$1,$2)`, owned, actors[0]).Scan(&privateTop))
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph($1,NULL,'Child of a private top','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false}',NULL,$2)`, privateTop, actors[0]).Scan(&hiddenChild))
	require.NoError(t, tx.QueryRow(ctx, `INSERT INTO post(id,content_kind,allowed_response_types) VALUES(
 create_entity_with_profile('post',$1,NULL,'Hidden post',NULL,NULL,$2,NULL,NULL),'text',ARRAY['post']) RETURNING id`, hiddenChild, actors[0]).Scan(&hiddenPost))
	_, err = tx.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'published')::authz_scalar WHERE entity_id=$1 AND fact_id='draft_filter'`, hiddenPost)
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(ctx, `SELECT (create_organization(NULL,'Mixed fragment organization',p_created_by=>$1)->>'organization_id')::uuid`, actors[0]).Scan(&organization))
	require.NoError(t, tx.QueryRow(ctx, `SELECT (create_agent_graph($1,NULL,'Route VC','generic','{}','none',p_created_by=>$2)->>'agent_id')::uuid`, owned, actors[0]).Scan(&agent))
	// a declared homepage namespace: an innovation hub on the owner's account with its subdomain (RF1's fixture shape)
	hub := "viewerhub" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	var hubID uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `INSERT INTO innovation_hub(id,subdomain)
 VALUES(create_entity_with_profile('innovation_hub',$1,$2,'Viewer hub',NULL,NULL,$3),$2) RETURNING id`,
		owned, hub, actors[0]).Scan(&hubID))
	_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES
 ($1,platform_id(),'users-admin'),($2,platform_id(),'content-full-access')`, actors[2], actors[3])
	require.NoError(t, err)
	// Use one scale fixture for the route, Viewer, actor settings and subtree fact reads.
	// Other roots must outnumber the whole readable fixture, including its nonselected facts.
	var scaleActor, scaleAccount uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `WITH fixture AS MATERIALIZED (
 SELECT create_user_graph(NULL,$1,'Plan','Fixture','Fact scale fixture') AS result
) SELECT (result->>'user_id')::uuid,(result->>'account_id')::uuid FROM fixture`,
		uuid.NewString()+"@example.test").Scan(&scaleActor, &scaleAccount))
	_, err = tx.Exec(ctx, `SELECT create_space_graph(platform_id(),'fact-scale-'||n,'Unrelated root '||n,
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,
 "parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 $1,$2,p_creator_roles=>false) FROM generate_series(1,512) n`, scaleAccount, scaleActor)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	settingsTx, err := owner.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = settingsTx.Rollback(ctx) }()
	_, err = settingsTx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, captureCore.String())
	require.NoError(t, err)
	actorHomes := map[uuid.UUID]uuid.UUID{actors[0]: homes[0], actors[1]: homes[1]}
	for i, actor := range actors {
		settings := map[string]any{"language": "nl"}
		if home, present := actorHomes[actor]; present {
			settings["home_space"] = map[string]any{"id": home}
		}
		if i == 1 {
			settings["language"] = "bg"
		}
		raw, marshalErr := json.Marshal(settings)
		require.NoError(t, marshalErr)
		_, err = settingsTx.Exec(ctx, `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT $1::uuid,id,$2::jsonb,$1::uuid FROM attribute_type WHERE namespace='core' AND name='user_settings'
 ON CONFLICT(entity_id,attribute_type_id) DO UPDATE SET value=EXCLUDED.value,updated_by=EXCLUDED.updated_by`, actor, raw)
		require.NoError(t, err)
		override, marshalErr := json.Marshal(notificationOverride(i))
		require.NoError(t, marshalErr)
		written, writeErr := settingsTx.Exec(ctx, `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
 SELECT $1,t.id,COALESCE(($2::jsonb->>'inapp')::boolean,(t.options#>>'{defaults,inapp}')::boolean),
  COALESCE(($2::jsonb->>'email')::boolean,(t.options#>>'{defaults,email}')::boolean),
  COALESCE(($2::jsonb->>'push')::boolean,(t.options#>>'{defaults,push}')::boolean)
 FROM attribute_type t WHERE t.namespace='core' AND t.name='organization_message_sender'`, actor, override)
		require.NoError(t, writeErr)
		require.EqualValues(t, 1, written.RowsAffected())
	}
	_, err = settingsTx.Exec(ctx, `UPDATE profile SET location='{"city":"Visible city","country":"NL","addressLine1":"Private street","addressLine2":"Private unit","stateOrProvince":"Private state","postalCode":"Private postal","geoLocation":{"latitude":10,"longitude":20},"lat":11,"lng":21,"unlistedPrivate":"never disclose"}'::jsonb WHERE entity_id=$1`, actors[0])
	require.NoError(t, err)
	require.NoError(t, settingsTx.Commit(ctx))
	var unrelatedFacts, otherFacts int
	require.NoError(t, owner.QueryRow(ctx, `SELECT count(*) FILTER (WHERE e.created_by=$1),
 count(*) FILTER (WHERE e.created_by<>$1) FROM entity_fact f JOIN entity e ON e.id=f.entity_id`, scaleActor).
		Scan(&unrelatedFacts, &otherFacts))
	require.GreaterOrEqual(t, unrelatedFacts, 10*otherFacts)
	_, err = owner.Exec(ctx, `SET default_statistics_target=1000; ANALYZE space, entity_fact`)
	require.NoError(t, err)

	// One database role: the server runs on the owner's connection.
	configuration := owner.Config().Copy()
	readTracer := &actorReadTracer{}
	configuration.ConnConfig.Tracer = readTracer
	runtime, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	defer runtime.Close()
	store := registeredStore(t, pgscope.New(runtime))
	witness := &userReadWitness{Store: store}
	reader := &app.SubtreeService{Repository: witness}
	services := &app.Services{Viewer: &app.ViewerService{Reader: witness, Accounts: store}, Subtree: reader,
		Boot: &app.BootService{Reader: reader, Repository: store, Domain: "platform.test"}}
	graph := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: services}, Directives: resolver.Directives(),
	}), true, false)
	const key = "user-read-restricted-fixture-key"
	admission := &app.ActorResolver{Actors: store}
	handler := middleware.Auth(middleware.AuthConfig{Dev: config.NonInteractive{Enabled: true, SigningKey: key}, Resolve: admission.Resolve}, zap.NewNop(), graph)
	send := func(t *testing.T, query string, actor uuid.UUID, tokenOverride string, variables map[string]any) (int, []byte) {
		t.Helper()
		raw, marshalErr := json.Marshal(map[string]any{"query": query, "variables": variables})
		require.NoError(t, marshalErr)
		ctx := app.WithRequestLogger(t.Context(), zaptest.NewLogger(t))
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/private/graphql", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		if actor != uuid.Nil {
			token, mintErr := devtoken.Mint(actor, key, time.Minute)
			require.NoError(t, mintErr)
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if tokenOverride != "" {
			req.Header.Set("Authorization", "Bearer "+tokenOverride)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response.Code, response.Body.Bytes()
	}
	request := func(t *testing.T, query string, actor uuid.UUID, tokenOverride string, variables map[string]any) (int, userReadResponse) {
		t.Helper()
		code, body := send(t, query, actor, tokenOverride, variables)
		var result userReadResponse
		if code == http.StatusOK {
			require.NoError(t, json.Unmarshal(body, &result), string(body))
		}
		return code, result
	}
	for i := range homes {
		t.Run([]string{"first own Viewer", "second own Viewer"}[i], func(t *testing.T) {
			status, result := request(t, userFoundationOperation, actors[i], "", map[string]any{"origin": "/", "resolveHomepage": false})
			require.Equal(t, http.StatusOK, status)
			require.Empty(t, result.Errors)
			require.NotNil(t, result.Data)
			require.Equal(t, actors[i], result.Data.Viewer.ID)
			require.NotNil(t, result.Data.Viewer.Actor)
			require.Equal(t, actors[i], result.Data.Viewer.Actor.ID)
			require.Equal(t, []string{"nl", "bg"}[i], *result.Data.Viewer.Language)
			require.NotNil(t, result.Data.Viewer.HomeSpace)
			require.Equal(t, homes[i], result.Data.Viewer.HomeSpace.ID)
			var prefs map[string]map[string]any
			require.NoError(t, json.Unmarshal(result.Data.Viewer.Actor.NotificationPrefs, &prefs))
			require.Len(t, prefs, 41)
			sender := map[string]any{"inapp": true, "email": true, "push": true}
			maps.Copy(sender, notificationOverride(i))
			require.Equal(t, sender, prefs["organization_message_sender"])
		})
	}
	// The client's V2Foundation puts its absolute origin into resolve (NativeFoundationProvider.tsx:20-29): on the platform
	// origin homepage is null; skipped, the key is absent; a declared host adds its hub without changing the Viewer.
	for _, resolveHomepage := range []bool{true, false} {
		status, result := request(t, userFoundationOperation, actors[0], "", map[string]any{"origin": "https://platform.test", "resolveHomepage": resolveHomepage})
		require.Equal(t, http.StatusOK, status)
		require.Empty(t, result.Errors)
		require.Equal(t, actors[0], result.Data.Viewer.Actor.ID)
		require.Equal(t, "nl", *result.Data.Viewer.Language)
		require.Equal(t, resolveHomepage, result.Data.Resolve != nil)
		if resolveHomepage {
			require.Nil(t, result.Data.Resolve.Homepage)
		}
	}
	status, declared := request(t, userFoundationOperation, actors[0], "", map[string]any{"origin": "https://" + hub + ".platform.test", "resolveHomepage": true})
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, declared.Errors)
	require.Equal(t, actors[0], declared.Data.Viewer.Actor.ID)
	require.NotNil(t, declared.Data.Resolve.Homepage)
	require.Equal(t, hubID, declared.Data.Resolve.Homepage.ID)
	status, undeclared := request(t, userFoundationOperation, actors[0], "", map[string]any{"origin": "https://elsewhere.platform.test", "resolveHomepage": true})
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, undeclared.Errors, "an undeclared host has nothing to resolve: NOT_FOUND, homepage null")
	require.Nil(t, undeclared.Data.Resolve.Homepage)
	const face = `query UserFace($id: UUID!) {node(id:$id){id entityType ...on User{url about{displayName tagline description location facets{namespace name value}} settings notificationPrefs}}}`
	for _, tc := range []struct {
		name    string
		actor   uuid.UUID
		private bool
	}{
		{"owner", actors[0], true}, {"other registered", actors[1], false}, {"anonymous other profile", uuid.Nil, false},
		{"users admin", actors[2], true}, {"content full access", actors[3], true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, result := request(t, face, tc.actor, "", map[string]any{"id": actors[0]})
			require.Equal(t, http.StatusOK, status)
			require.Empty(t, result.Errors)
			require.NotNil(t, result.Data)
			require.NotNil(t, result.Data.Node)
			require.Equal(t, actors[0], result.Data.Node.ID)
			header := witness.header(actors[0])
			require.NotNil(t, header)
			require.Equal(t, tc.actor != uuid.Nil, header.Has("READ"))
			require.True(t, header.Has("READ_META"))
			require.Equal(t, tc.private, header.Has("READ_USER_SETTINGS"))
			t.Logf("activation target-User: %s READ=%t READ_META=%t READ_USER_SETTINGS=%t; private leaves follow SETTINGS", tc.name, header.Has("READ"), header.Has("READ_META"), header.Has("READ_USER_SETTINGS"))
			location := map[string]any{"city": "Visible city", "country": "NL", "lat": float64(11), "lng": float64(21)}
			if tc.private {
				require.NotEqual(t, "null", string(result.Data.Node.Settings))
				location["addressLine1"] = "Private street"
				location["addressLine2"] = "Private unit"
				location["stateOrProvince"] = "Private state"
				location["postalCode"] = "Private postal"
			} else {
				require.JSONEq(t, `null`, string(result.Data.Node.Settings))
				require.JSONEq(t, `null`, string(result.Data.Node.NotificationPrefs))
			}
			require.Equal(t, location, result.Data.Node.About.Location)
		})
	}
	status, anonymous := request(t, userFoundationOperation, uuid.Nil, "", map[string]any{"origin": "/", "resolveHomepage": false})
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, anonymous.Errors)
	require.Nil(t, anonymous.Data.Viewer.Actor)
	require.Equal(t, uuid.Nil, anonymous.Data.Viewer.ID)
	status, _ = request(t, userFoundationOperation, uuid.New(), "", map[string]any{"origin": "/", "resolveHomepage": false})
	require.Equal(t, http.StatusUnauthorized, status)
	status, _ = request(t, userFoundationOperation, uuid.Nil, "invalid", map[string]any{"origin": "/", "resolveHomepage": false})
	require.Equal(t, http.StatusUnauthorized, status)
	t.Run("user profile labels are disclosed at the declared READ_META tier", func(t *testing.T) {
		result, err := owner.Exec(ctx, `WITH sets AS (
 INSERT INTO choice_set(attribute_type_id,owner_entity_id,name)
 SELECT id,NULL,'default' FROM attribute_type WHERE namespace='core' AND name IN ('skills','keywords')
 RETURNING id,attribute_type_id
), added AS (
 INSERT INTO choice(choice_set_id,value)
 SELECT s.id,'Profile ' || a.name FROM sets s JOIN attribute_type a ON a.id=s.attribute_type_id
 RETURNING id
)
 INSERT INTO label(entity_id,value_id) SELECT $1,id FROM added`, actors[0])
		require.NoError(t, err)
		require.EqualValues(t, 2, result.RowsAffected())
		const query = `query($id: UUID!){node(id:$id){id ...on User{url skills keywords}}}`
		variables := map[string]any{"id": actors[0]}
		code, face := request(t, `query($id: UUID!){node(id:$id){id ...on User{url}}}`, actors[0], "", variables)
		require.Equal(t, http.StatusOK, code)
		require.Empty(t, face.Errors)
		code, profile := request(t, query, actors[0], "", variables)
		require.Equal(t, http.StatusOK, code)
		require.Empty(t, profile.Errors)
		require.Equal(t, []string{"Profile skills"}, profile.Data.Node.Skills)
		require.Equal(t, []string{"Profile keywords"}, profile.Data.Node.Keywords)
		require.Positive(t, face.Extensions.SQLQueries)
		require.Equal(t, face.Extensions.SQLQueries, profile.Extensions.SQLQueries, "labels travel in the same face statement")
		code, profile = request(t, query, uuid.Nil, "", map[string]any{"id": actors[0]})
		require.Equal(t, http.StatusOK, code)
		require.Empty(t, profile.Errors)
		require.NotNil(t, profile.Data.Node)
		header := witness.header(actors[0])
		require.False(t, header.Has("READ"))
		require.True(t, header.Has("READ_META"))
		require.Equal(t, []string{"Profile skills"}, profile.Data.Node.Skills)
		require.Equal(t, []string{"Profile keywords"}, profile.Data.Node.Keywords)

		readTracer.cancelPage.Store(true)
		code, profile = request(t, query, actors[0], "", map[string]any{"id": actors[0]})
		readTracer.cancelPage.Store(false)
		require.Equal(t, http.StatusOK, code)
		require.Len(t, profile.Errors, 1, "a failed page read cannot answer an empty profile")
		require.NotNil(t, profile.Data)
		require.Nil(t, profile.Data.Node)
		var refusal struct{ Extensions struct{ ErrorID uuid.UUID } }
		require.NoError(t, json.Unmarshal(profile.Errors[0], &refusal))
		require.NotEqual(t, uuid.Nil, refusal.Extensions.ErrorID)
	})
	userReadFixture{owner: owner, runtime: runtime, actors: actors, homes: homes, witness: witness, tracer: readTracer, send: send, request: request,
		privateTop: privateTop, hiddenChild: hiddenChild, hiddenPost: hiddenPost, organization: organization, agent: agent}.faceBoundaries(ctx, t)
	t.Run("missing selected attribute authority is an error", func(t *testing.T) {
		change, changeErr := owner.Begin(ctx)
		require.NoError(t, changeErr)
		defer func() { _ = change.Rollback(ctx) }()
		// core.notification_prefs is retired; the selected settings field keeps an attribute authority.
		withdrawn, changeErr := change.Exec(ctx, `UPDATE attribute_type SET read_privilege=NULL WHERE namespace='core' AND name='user_settings'`)
		require.NoError(t, changeErr)
		require.EqualValues(t, 1, withdrawn.RowsAffected())
		require.NoError(t, change.Commit(ctx))
		code, result := request(t, userFoundationOperation, actors[0], "", map[string]any{"origin": "/", "resolveHomepage": false})
		require.Equal(t, http.StatusOK, code)
		require.NotEmpty(t, result.Errors)
		require.Nil(t, result.Data)
	})
}

type userReadFixture struct {
	owner, runtime                                           *pgxpool.Pool
	actors                                                   [4]uuid.UUID
	homes                                                    [2]uuid.UUID
	witness                                                  *userReadWitness
	tracer                                                   *actorReadTracer
	send                                                     func(*testing.T, string, uuid.UUID, string, map[string]any) (int, []byte)
	request                                                  func(*testing.T, string, uuid.UUID, string, map[string]any) (int, userReadResponse)
	privateTop, hiddenChild, hiddenPost, organization, agent uuid.UUID
}

// faceBoundaries witnesses settings home masking, the per-type face boundary and actor route disclosure.
func (f userReadFixture) faceBoundaries(ctx context.Context, t *testing.T) {
	owner, actors, homes, witness, send, request := f.owner, f.actors, f.homes, f.witness, f.send, f.request
	privateTop, hiddenChild, hiddenPost, organization, agent := f.privateTop, f.hiddenChild, f.hiddenPost, f.organization, f.agent
	setHome := func(t *testing.T, actor, home uuid.UUID) {
		t.Helper()
		change, changeErr := owner.Begin(ctx)
		require.NoError(t, changeErr)
		defer func() { _ = change.Rollback(ctx) }()
		_, changeErr = change.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, captureCore.String())
		require.NoError(t, changeErr)
		_, changeErr = change.Exec(ctx, `UPDATE entity_attribute SET value=jsonb_set(value,'{home_space,id}',to_jsonb($2::text)) WHERE entity_id=$1
 AND attribute_type_id=(SELECT id FROM attribute_type WHERE namespace='core' AND name='user_settings')`, actor, home)
		require.NoError(t, changeErr)
		require.NoError(t, change.Commit(ctx))
	}
	// The home reference inside the settings value passes the same target READ as the homeSpace relation: a face-only,
	// hidden or unresolved home never appears and the answer is the normal one, with or without homeSpace selected; a
	// readable one does. Fixture-only: the qualified acceptance import has no face-only or dangling home.
	t.Run("a settings home the requester may not read never appears", func(t *testing.T) {
		queries := []struct {
			query     string
			variables map[string]any
		}{
			{userFoundationOperation, map[string]any{"origin": "https://platform.test", "resolveHomepage": true}},
			{`{viewer{actor{settings}}}`, nil},
			{`query($id: UUID!){node(id:$id){...on User{settings}}}`, map[string]any{"id": actors[1]}},
		}
		for _, tc := range []struct {
			name string
			home uuid.UUID
			face bool
		}{{"face-only home", privateTop, true}, {"hidden home", hiddenChild, false}, {"unresolved home", uuid.New(), false}} {
			setHome(t, actors[1], tc.home)
			for _, q := range queries {
				code, body := send(t, q.query, actors[1], "", q.variables)
				require.Equal(t, http.StatusOK, code)
				require.NotContains(t, string(body), `"errors"`, string(body))
				require.Contains(t, string(body), `"language":"bg"`, "the rest of the settings value stays")
				require.NotContains(t, string(body), tc.home.String(), tc.name)
			}
			home := witness.header(tc.home)
			require.Equal(t, tc.face, home.FaceVisible(), tc.name)
			require.False(t, home.Has("READ"), tc.name)
		}
		setHome(t, actors[1], homes[1])
		code, body := send(t, `{viewer{actor{settings}}}`, actors[1], "", nil)
		require.Equal(t, http.StatusOK, code)
		require.Contains(t, string(body), homes[1].String(), "a readable home stays in the settings value")
	})
	// A readable home is answered only on an affirmative reference rule: with the declaration withdrawn (an isolated fixture),
	// the leaf and the homeSpace reference are absent, never a NULL verdict that lets the id through.
	t.Run("a settings home without its reference declaration never appears", func(t *testing.T) {
		declare := func(t *testing.T, statement string, args ...any) {
			t.Helper()
			change, changeErr := owner.Begin(ctx)
			require.NoError(t, changeErr)
			defer func() { _ = change.Rollback(ctx) }()
			changed, changeErr := change.Exec(ctx, statement, args...)
			require.NoError(t, changeErr)
			require.EqualValues(t, 1, changed.RowsAffected())
			require.NoError(t, change.Commit(ctx))
		}
		var declared string
		require.NoError(t, owner.QueryRow(ctx, `SELECT read_reference_privileges::text FROM entity_type_config WHERE entity_type='user'`).Scan(&declared))
		declare(t, `UPDATE entity_type_config SET read_reference_privileges=ARRAY(SELECT r FROM unnest(read_reference_privileges) r
 WHERE (r).field<>'settings.home_space.id') WHERE entity_type='user'`)
		t.Cleanup(func() {
			declare(t, `UPDATE entity_type_config SET read_reference_privileges=$1::text::public.authz_read_reference_rule[] WHERE entity_type='user'`, declared)
		})
		setHome(t, actors[1], homes[1])
		for _, q := range []string{`{viewer{actor{settings}}}`, `query($id: UUID!){node(id:$id){...on User{settings}}}`} {
			code, body := send(t, q, actors[1], "", map[string]any{"id": actors[1]})
			require.Equal(t, http.StatusOK, code)
			require.NotContains(t, string(body), `"errors"`, string(body))
			require.Contains(t, string(body), `"language":"bg"`, "the rest of the settings value stays")
			require.NotContains(t, string(body), homes[1].String(), "no reference declaration: the home id is masked")
		}
		code, body := send(t, userFoundationOperation, actors[1], "", map[string]any{"origin": "https://platform.test", "resolveHomepage": true})
		require.Equal(t, http.StatusOK, code)
		require.NotContains(t, string(body), homes[1].String(), "nor is the homeSpace relation answered")
	})
	// The face boundary applies to the fragments of the disclosed concrete type, not to the union of fragments.
	t.Run("the face boundary follows the concrete type", func(t *testing.T) {
		mixed := `query($id: UUID!){node(id:$id){id ...on User{firstName skills credentialTypes} ...on Organization{about{displayName}}}}`
		_, org := request(t, mixed, actors[1], "", map[string]any{"id": organization})
		require.Empty(t, org.Errors)
		require.Equal(t, organization, org.Data.Node.ID)
		before := f.tracer.credentialReads.Load()
		_, user := request(t, mixed, actors[1], "", map[string]any{"id": actors[0]})
		require.Empty(t, user.Errors)
		require.Equal(t, actors[0], user.Data.Node.ID)
		require.Equal(t, []string{"Profile skills"}, user.Data.Node.Skills)
		require.Nil(t, user.Data.Node.CredentialTypes)
		require.Equal(t, before, f.tracer.credentialReads.Load(), "the denied field never reads the binding")
		_, userSettings := request(t, `query($id: UUID!){node(id:$id){id ...on User{settings} ...on Organization{about{displayName}}}}`, actors[1], "", map[string]any{"id": organization})
		require.Empty(t, userSettings.Errors, "a User-only settings fragment asks nothing of an organization")
		_, orgSettings := request(t, `query($id: UUID!){node(id:$id){id ...on Organization{settings}}}`, actors[1], "", map[string]any{"id": organization})
		require.Empty(t, orgSettings.Errors)
		require.NotNil(t, orgSettings.Data)
		require.NotNil(t, orgSettings.Data.Node)
		require.Equal(t, organization, orgSettings.Data.Node.ID)
		require.JSONEq(t, "null", string(orgSettings.Data.Node.Settings), "the organization remains visible without UPDATE")
		_, viewer := request(t, `{viewer{actor{about{displayName}}}}`, actors[0], "", nil)
		require.Empty(t, viewer.Errors, "the viewer's actor without actor.id")
		require.Equal(t, "Capture fixture", viewer.Data.Viewer.Actor.About.DisplayName)
	})
	t.Run("a failed point credential read fails the request", func(t *testing.T) {
		f.tracer.cancelCredentials.Store(true)
		defer f.tracer.cancelCredentials.Store(false)
		before := f.tracer.credentialReads.Load()
		query := `query($id:UUID!){node(id:$id){id ... on User{credentialTypes}}}`
		_, result := request(t, query, actors[2], "", map[string]any{"id": actors[0]})
		require.Len(t, result.Errors, 1)
		require.Nil(t, result.Data.Node)
		require.Equal(t, before+1, f.tracer.credentialReads.Load())

		_, viewer := request(t, `{viewer{actor{... on User{credentialTypes}}}}`, actors[0], "", nil)
		require.Len(t, viewer.Errors, 1)
		require.Nil(t, viewer.Data)
		require.Equal(t, before+2, f.tracer.credentialReads.Load())
	})
	// An image answers by its own type's tiers: an organization's avatar is the same answer with or without an unrelated User
	// fragment also asking for facets. The image carries the stored file id at its read tier.
	t.Run("an image answer follows its own type's fragment", func(t *testing.T) {
		avatar, avatarErr := owner.Begin(ctx)
		require.NoError(t, avatarErr)
		defer func() { _ = avatar.Rollback(ctx) }()
		_, avatarErr = avatar.Exec(ctx, `SET LOCAL session_replication_role=replica`)
		require.NoError(t, avatarErr)
		file := uuid.Must(uuid.NewV7())
		_, avatarErr = avatar.Exec(ctx, `INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata)
 VALUES($1,uuidv7(),'\x00','image/png',1,'org.png','{"format":"png","format_version":1}')`, file)
		require.NoError(t, avatarErr)
		if _, avatarErr = avatar.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, organization, file); avatarErr == nil {
			_, avatarErr = avatar.Exec(ctx, `UPDATE profile SET avatar_file_id=$2 WHERE entity_id=$1`, organization, file)
		}
		require.NoError(t, avatarErr)
		require.NoError(t, avatar.Commit(ctx))
		own := `query($id: UUID!){node(id:$id){id ...on Organization{about{facets{namespace name value}}}}}`
		mixed := `query($id: UUID!){node(id:$id){id ...on Organization{about{facets{namespace name value}}} ...on User{about{facets{namespace name value}}}}}`
		data := func(t *testing.T, query string) map[string]any {
			t.Helper()
			_, body := send(t, query, actors[1], "", map[string]any{"id": organization})
			var result struct {
				Data   map[string]any
				Errors []any
			}
			require.NoError(t, json.Unmarshal(body, &result))
			require.Empty(t, result.Errors, string(body))
			return result.Data
		}
		alone := data(t, own)
		facets := alone["node"].(map[string]any)["about"].(map[string]any)["facets"].([]any)
		require.Contains(t, facets, map[string]any{
			"namespace": "profile", "name": "avatar",
			"value": map[string]any{"file_id": file.String(), "alt": nil, "aspect_ratio": 1.0},
		})
		require.Equal(t, alone, data(t, mixed), "an unrelated User fragment leaves the organization's image unchanged")
	})
	// Actor routes use the declared node face. READ_META alone discloses the face and reports FORBIDDEN.
	// A hidden target and an unknown route have the same NOT_FOUND response.
	t.Run("actor routes", func(t *testing.T) {
		var routes []string
		require.NoError(t, owner.QueryRow(ctx, `SELECT ARRAY['/user/'||u.handle,'/organization/'||o.handle,'/vc/'||v.handle]
 FROM entity u,entity o,entity v WHERE u.id=$1 AND o.id=$2 AND v.id=$3`, actors[0], organization, agent).Scan(&routes))
		var hiddenRoute string
		require.NoError(t, owner.QueryRow(ctx, `SELECT '/'||top.handle||'/challenges/'||child.handle||'/collaboration/'||post.handle
 FROM entity top,entity child,entity post WHERE top.id=$1 AND child.id=$2 AND post.id=$3`, privateTop, hiddenChild, hiddenPost).Scan(&hiddenRoute))
		var deepest uuid.UUID
		require.NoError(t, owner.QueryRow(ctx, `SELECT id FROM entity_by_path(string_to_array(ltrim($1,'/'),'/')) ORDER BY depth DESC LIMIT 1`, hiddenRoute).Scan(&deepest))
		require.Equal(t, hiddenPost, deepest, "the route matches the existing post, not only its space")
		readRoute := func(actor uuid.UUID, route string) json.RawMessage {
			t.Helper()
			code, body := send(t, nativeRouteResolution, actor, "", map[string]any{"url": "https://platform.test" + route})
			require.Equal(t, http.StatusOK, code)
			var result struct {
				Data   json.RawMessage
				Errors []json.RawMessage
			}
			require.NoError(t, json.Unmarshal(body, &result))
			require.Empty(t, result.Errors, route)
			return result.Data
		}
		type routeFace struct {
			ID         uuid.UUID
			EntityType string
			Typename   string `json:"__typename"`
		}
		targets := []struct {
			face   routeFace
			states [3]string // anonymous, member, owner
		}{
			{routeFace{actors[0], "user", "User"}, [3]string{"FORBIDDEN", "OK", "OK"}},
			{routeFace{organization, "organization", "Organization"}, [3]string{"OK", "OK", "OK"}},
			{routeFace{agent, "virtual_contributor", "Agent"}, [3]string{"FORBIDDEN", "FORBIDDEN", "OK"}},
		}
		cohorts := []uuid.UUID{uuid.Nil, actors[1], actors[0]}
		for i, actor := range cohorts {
			for j, route := range routes {
				var result struct {
					Resolve struct {
						State           string
						MatchedPrefix   string
						Remainder       []string
						Node            *routeFace
						ClosestReadable *routeFace
					}
				}
				require.NoError(t, json.Unmarshal(readRoute(actor, route), &result))
				got, want := result.Resolve, targets[j]
				require.Equal(t, want.states[i], got.State, route)
				require.Equal(t, route, got.MatchedPrefix)
				require.Empty(t, got.Remainder)
				require.Equal(t, &want.face, got.Node)
				if got.State == "OK" {
					require.Equal(t, got.Node, got.ClosestReadable)
				} else {
					require.NotEqual(t, got.Node, got.ClosestReadable)
				}
			}
			notFound := func(route string) string {
				return string(readRoute(actor, route))
			}
			unknown := notFound("/user/unknown-" + uuid.NewString())
			require.JSONEq(t, `{"resolve":{"matchedPrefix":null,"remainder":[],"state":"NOT_FOUND","node":null,"ancestors":[],"closestReadable":null,"space":null,"homepage":null}}`, unknown)
			if actor != actors[0] {
				require.JSONEq(t, unknown, notFound(hiddenRoute), "a hidden post answers as an unknown route")
				continue
			}
			code, body := send(t, nativeRouteResolution, actor, "", map[string]any{"url": "https://platform.test" + hiddenRoute})
			require.Equal(t, http.StatusOK, code)
			var seen struct {
				Data struct {
					Resolve struct {
						State string
						Node  struct{ ID uuid.UUID }
						Space struct {
							ID    uuid.UUID
							Kind  string
							Depth int
						}
					}
				}
				Errors []json.RawMessage
			}
			require.NoError(t, json.Unmarshal(body, &seen))
			require.Empty(t, seen.Errors)
			require.Equal(t, "OK", seen.Data.Resolve.State, "the private top's owner sees the post")
			require.Equal(t, hiddenPost, seen.Data.Resolve.Node.ID)
			require.Equal(t, hiddenChild, seen.Data.Resolve.Space.ID, "with its containing space")
			require.Equal(t, "SPACE", seen.Data.Resolve.Space.Kind)
			require.Equal(t, 1, seen.Data.Resolve.Space.Depth, "the private top's child")
		}

		// The shipped User face is public. Narrow its ceiling only in this isolated fixture.
		_, err := owner.Exec(ctx, `UPDATE entity_type_config SET privilege_ceiling='{}' WHERE entity_type='user'`)
		require.NoError(t, err)
		f.runtime.Reset() // a type ceiling is a type-level declaration, built once per backend: ask on a fresh one
		require.NoError(t, owner.QueryRow(ctx, `SELECT id FROM entity_by_path(string_to_array(ltrim($1,'/'),'/')) ORDER BY depth DESC LIMIT 1`, routes[0]).Scan(&deepest))
		require.Equal(t, targets[0].face.ID, deepest, "the denied user still has a canonical route")
		for _, actor := range cohorts {
			unknown := readRoute(actor, "/user/unknown-"+uuid.NewString())
			require.JSONEq(t, string(unknown), string(readRoute(actor, routes[0])), "a hidden user answers as an unknown route")
		}
	})
}

func TestReadViewerPlatformReadsPlatformOnce(t *testing.T) {
	t.Parallel()
	setup, pool, store, binding, _ := captureFixture(t)
	actor := binding.ActorID
	_, err := pool.Exec(setup, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'users-admin')`, actor)
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	_, err = readValue(ctx, store, func(ctx context.Context, scoped *BoundStore) (struct{}, error) {
		_, err := scoped.db.Exec(ctx, "SET LOCAL track_functions='all'")
		require.NoError(t, err)
		const calls = `SELECT COALESCE(sum(calls),0)::bigint FROM pg_stat_xact_user_functions
 WHERE funcid='public.platform_id()'::regprocedure`
		var before, after int64
		require.NoError(t, scoped.db.QueryRow(ctx, calls).Scan(&before))
		roles, privileges, err := store.ReadViewerPlatform(ctx, actor, nil, false)
		require.NoError(t, err)
		require.Contains(t, roles, "users-admin")
		require.Contains(t, privileges, "PLATFORM_USERS_ADMIN")
		require.NoError(t, scoped.db.QueryRow(ctx, calls).Scan(&after))
		require.EqualValues(t, 1, after-before, "roles and privilege demands share one platform lookup")
		return struct{}{}, nil
	})
	require.NoError(t, err)
}

func TestFirstFoundationReusesPreparedReads(t *testing.T) {
	t.Parallel()
	_, owner, _, binding, _ := captureFixture(t)
	ctx := app.WithActor(t.Context(), app.ActorContext{
		Requester: binding.ActorID, Effective: binding.ActorID, Authentication: app.SessionInfo{Authenticated: true},
	})
	configuration := owner.Config().Copy()
	configuration.MinConns, configuration.MaxConns = 1, 1
	configuration.AfterConnect = pgscope.PrepareConnection
	pool, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	defer pool.Close()
	store := registeredStore(t, pgscope.New(pool))
	handler := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers:  &resolver.Resolver{Svc: &app.Services{Viewer: &app.ViewerService{Reader: store, Accounts: store}}},
		Directives: resolver.Directives(),
	}), true, false, store.WithQueryRead)

	plans := func() [2]int64 {
		t.Helper()
		var counts [2]int64
		err := pool.QueryRow(ctx, `SELECT
 COALESCE(sum(generic_plans) FILTER (WHERE statement LIKE '-- name: ReadViewerFace %'),0),
 COALESCE(sum(generic_plans) FILTER (WHERE statement LIKE '-- name: ReadActorSettingFacts %'),0)
FROM pg_prepared_statements`).Scan(&counts[0], &counts[1])
		require.NoError(t, err)
		return counts
	}
	before := plans()
	require.Equal(t, [2]int64{1, 1}, before, "the viewer reads hold generic plans before the first request")
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/private/graphql", strings.NewReader(
		`{"query":"query V2Foundation { viewer { id actor { id } platformRoles platformPrivileges } }"}`))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	require.Equal(t, http.StatusOK, response.Code)
	require.NotContains(t, response.Body.String(), "errors")
	require.Contains(t, response.Body.String(), binding.ActorID.String())
	require.Equal(t, [2]int64{2, 2}, plans(), "the first request executes both existing generic plans")
}
