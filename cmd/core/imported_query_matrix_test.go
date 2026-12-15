//go:build legacy_importer

package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/devtoken"
	"github.com/alkem-io/server-go/internal/testkit"
)

// Published ExplorerRootSpaces document from client fc35b3e62.
const importedExplorerQuery = `query ExplorerRootSpaces($first: Int!, $after: String) {
  spaces(filter: { kind: SPACE, depths: [0], status: [ACTIVE] }, first: $first, after: $after) {
    edges {
      node {
        id
        depth
        status
        url
        about {
          displayName
          tagline
        }
        can {
          read
        }
      }
    }
    pageInfo {
      hasNextPage
      endCursor
    }
  }
}
`

func TestImportedSpacesAndConfigHTTPMatrix(t *testing.T) {
	f := testkit.NewPublicImportFixture(t, "Imported matrix member", "Imported matrix host")
	public, private, member := f.Spaces[0], f.Spaces[3], f.Users[0].ID
	_, err := f.Source.Exec(t.Context(), `UPDATE space SET settings=jsonb_set(settings,'{privacy,mode}','"public"') WHERE id=$1`, public)
	require.NoError(t, err)
	_, err = f.Source.Exec(t.Context(), `INSERT INTO credential(id,version,type,"resourceID","actorId",issuer)
 VALUES($1,1,'space-member',$2::uuid::text,$3,$4)`, uuid.New(), private, member, f.Users[1].ID)
	require.NoError(t, err)
	for name, pool := range map[string]*pgxpool.Pool{"source.dsn": f.Source, "target.dsn": f.Target} {
		testkit.WriteImportFixtureDSN(t, filepath.Join(f.Dir, name), pool)
	}
	command := exec.CommandContext(t.Context(), f.Binary, "import", "--source-dsn-file", filepath.Join(f.Dir, "source.dsn"),
		"--target-dsn-file", filepath.Join(f.Dir, "target.dsn"), "--kratos-database", f.KratosDSN, "--out", f.Output,
		"--file-storage-config", filepath.Join(f.Dir, "storage.json"), "--legacy-storage-file", filepath.Join(f.Dir, "legacy-storage.json")) // #nosec G204 -- built repository importer with isolated synthetic source and empty target.
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
	// Imported spaces get new ids; the legacy-to-new map stays in the migration database.
	for _, id := range []*uuid.UUID{&public, &private} {
		require.NoError(t, f.Source.QueryRow(t.Context(), `SELECT target_id FROM import_mapping.entity_ids
 WHERE source_table='space' AND source_id=$1`, *id).Scan(id))
	}

	var unrecordedIssuer uuid.UUID
	require.NoError(t, f.Target.QueryRow(t.Context(), `SELECT entity_id FROM entity_marker WHERE name='legacy-unrecorded-issuer'`).Scan(&unrecordedIssuer))
	type heldGrant struct {
		Actor, Resource uuid.UUID
		Role            string
		Issuer          uuid.UUID
		Expiry          *time.Time
		GrantedVia      *uuid.UUID
	}
	rows, err := f.Target.Query(t.Context(), `SELECT actor_id,resource_id,role::text,issued_by,expires_at,granted_via FROM credential WHERE actor_id=$1`, member)
	require.NoError(t, err)
	grants, err := pgx.CollectRows(rows, pgx.RowToStructByPos[heldGrant])
	require.NoError(t, err)
	require.ElementsMatch(t, []heldGrant{
		{Actor: member, Resource: member, Role: "owner", Issuer: unrecordedIssuer},
		{Actor: member, Resource: f.Users[0].AccountID, Role: "admin", Issuer: unrecordedIssuer},
		{Actor: member, Resource: f.Users[0].AccountID, Role: "owner", Issuer: unrecordedIssuer},
		{Actor: member, Resource: private, Role: "member", Issuer: f.Users[1].ID},
	}, grants)
	type rootHost struct{ ID, AccountID uuid.UUID }
	rows, err = f.Target.Query(t.Context(), `SELECT id,account_id FROM space WHERE id=ANY($1::uuid[])`, []uuid.UUID{public, private})
	require.NoError(t, err)
	hosts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[rootHost])
	require.NoError(t, err)
	require.NotEqual(t, f.Users[0].AccountID, f.Users[1].AccountID)
	require.ElementsMatch(t, []rootHost{{public, f.Users[1].AccountID}, {private, f.Users[1].AccountID}}, hosts)

	d := spacesRouterFixture(t)
	logging, logs := observer.New(zap.WarnLevel)
	d.logger = zap.New(logging)
	d.cfg.DB = config.DB{URL: runtimeStartupDatabase(t, f.Target), TransactionTimeout: 30 * time.Second}
	d.cfg.Server.DevMode = true
	d.cfg.NonInteractive = config.NonInteractive{Enabled: true, SigningKey: strings.Repeat("ab", 32)}
	d.cfg.Public.Domain = "https://platform.test"
	d.cfg.Public.KratosPublicBaseURL = "https://identity.example.test"
	d.cfg.Public.Boot.AuthProviders = []string{}
	d.cfg.Public.Boot.Links = json.RawMessage(`[{"key":"terms","url":"https://example.test/terms"},{"key":"privacy","url":"https://example.test/privacy"},{"key":"support","url":"https://example.test/support"},{"key":"documentation","url":"https://example.test/docs"},{"key":"domain","url":"https://example.test"}]`)
	d.cfg.Identity.Session.SigningKey = strings.Repeat("cd", 32)
	d.cfg.Identity.Session.CookieName = "matrix-session"
	d.cfg.Identity.Session.IdleTTLS = 3600
	host, port, err := net.SplitHostPort(config.IntegrationRedisAddr())
	require.NoError(t, err)
	redisPort, err := strconv.Atoi(port)
	require.NoError(t, err)
	d.cfg.Identity.Redis = config.Redis{Host: host, Port: redisPort}
	d.pool, err = openDatabase(t.Context(), d.cfg.DB)
	require.NoError(t, err)
	t.Cleanup(d.pool.Close)
	source := pgscope.New(d.pool)
	store := postgres.NewStore(source, config.DefaultCorePolicy())
	configureCoreNotificationFixture(t, d.cfg, "")
	coreUploadKey(t)
	services, err := buildSpacesServices(t.Context(), d.pool, store, d.cfg, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, services.loadPublicConfig(t.Context(), store, d.cfg))
	actor := app.ActorContext{Requester: services.CoreServiceActor, Effective: services.CoreServiceActor}
	lookups := postgres.NewIdentityLookups(pgscope.NewIdentityQueries(source), store)
	d.identity.provider.Identity = app.NewLinkedIdentityService(lookups)
	d.rdb, d.sessionCfg, err = identityInfra(app.WithActor(t.Context(), actor), d.cfg, lookups, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.rdb.Close()) })
	executable := generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: services.Services, Cfg: d.cfg}})
	d.private = middleware.RequestID(d.logger, middleware.Auth(buildAuthConfig(t.Context(), d.cfg, store, d.sessionCfg),
		d.logger, graphadapter.NewServer(executable, true, false)))
	router, err := buildRouter(t.Context(), d)
	require.NoError(t, err)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	token, err := devtoken.Mint(member, d.cfg.NonInteractive.SigningKey, time.Hour)
	require.NoError(t, err)
	expected := []uuid.UUID{public, private}
	slices.SortFunc(expected, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	for _, actor := range []struct{ name, token string }{{"anonymous", ""}, {"imported member", token}} {
		// the client's space About page on the imported spaces, with the field contract of the synthetic witness
		for _, space := range []struct {
			id               uuid.UUID
			url, displayName string
		}{{public, "/source-space-00", "Imported space 00"}, {private, "/source-space-03", "Imported space 03"}} {
			t.Run(actor.name+"/about "+space.url, func(t *testing.T) {
				requireImportedAbout(t, server, f.Target, logs, actor.token, space.id, space.url, space.displayName)
			})
		}
		for _, root := range []string{"spaces", "config"} {
			t.Run(actor.name+"/"+root, func(t *testing.T) {
				operation := map[string]any{"query": `{config{platformId languages defaultLanguage links{key url}}}`}
				if root == "spaces" {
					operation["query"] = importedExplorerQuery
					operation["variables"] = map[string]any{"first": 500, "after": nil}
				}
				body, err := json.Marshal(operation)
				require.NoError(t, err)
				request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/private/graphql", bytes.NewReader(body))
				require.NoError(t, err)
				request.Header.Set("Content-Type", "application/json")
				if actor.token != "" {
					request.Header.Set("Authorization", "Bearer "+actor.token)
				}
				response, err := server.Client().Do(request)
				require.NoError(t, err)
				defer func() { require.NoError(t, response.Body.Close()) }()
				require.Equal(t, http.StatusOK, response.StatusCode)
				var result struct {
					Data *struct {
						Config *app.ConfigDocument
						Spaces *struct {
							Edges []struct {
								Node struct {
									ID     uuid.UUID
									Depth  int
									Status string
									URL    *string
									About  struct {
										DisplayName string
										Tagline     *string
									}
									Can struct{ Read *bool }
								}
							}
							PageInfo struct {
								HasNextPage bool
								EndCursor   *string
							}
						}
					}
					Errors []json.RawMessage
				}
				require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
				for _, entry := range logs.TakeAll() {
					if entry.Message == "graphql request failed" {
						t.Log(entry.ContextMap()["error"])
					}
				}
				require.Empty(t, result.Errors)
				require.NotNil(t, result.Data)
				if root == "config" {
					require.NotNil(t, result.Data.Config)
					require.Equal(t, "en", result.Data.Config.DefaultLanguage)
					require.Contains(t, result.Data.Config.Languages, "nl")
					require.Contains(t, string(result.Data.Config.Links), "https://example.test/terms")
					return
				}
				page := result.Data.Spaces
				require.NotNil(t, page)
				require.Len(t, page.Edges, len(expected))
				for i, edge := range page.Edges {
					require.Equal(t, expected[i], edge.Node.ID)
					require.Zero(t, edge.Node.Depth)
					require.Equal(t, "ACTIVE", edge.Node.Status)
					require.Nil(t, edge.Node.About.Tagline)
					require.NotNil(t, edge.Node.Can.Read)
					require.NotNil(t, edge.Node.URL)
					if edge.Node.ID == public {
						require.Equal(t, "Imported space 00", edge.Node.About.DisplayName)
						require.True(t, *edge.Node.Can.Read)
						require.Equal(t, "/source-space-00", *edge.Node.URL)
					} else {
						require.Equal(t, "Imported space 03", edge.Node.About.DisplayName)
						require.Equal(t, actor.token != "", *edge.Node.Can.Read)
						require.Equal(t, "/source-space-03", *edge.Node.URL)
					}
				}
				require.False(t, page.PageInfo.HasNextPage)
				require.NotNil(t, page.PageInfo.EndCursor)
				require.NotEmpty(t, *page.PageInfo.EndCursor)
			})
		}
	}
}

// requireImportedAbout sends the client's NativeSpaceAbout for one imported space through the mounted router and checks
// the synthetic witness's field contract, the description as the import stored it.
func requireImportedAbout(t *testing.T, server *httptest.Server, target *pgxpool.Pool, logs *observer.ObservedLogs, token string, id uuid.UUID, url, displayName string) {
	t.Helper()
	var description *string
	require.NoError(t, target.QueryRow(t.Context(), `SELECT description FROM profile WHERE entity_id=$1`, id).Scan(&description))
	body, err := json.Marshal(map[string]any{"query": testkit.NativeSpaceAboutDocument, "variables": map[string]any{"id": id}})
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/private/graphql", bytes.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := server.Client().Do(request)
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	require.Equal(t, http.StatusOK, response.StatusCode)
	var result testkit.SpaceAboutResponse
	require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
	for _, entry := range logs.TakeAll() {
		if entry.Message == "graphql request failed" {
			t.Log(entry.ContextMap()["error"])
		}
	}
	result.RequireTopSpace(t, id, url, [3]*string{&displayName, nil, description})
}
