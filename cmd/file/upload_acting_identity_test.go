package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestUploadGrantUsesTheResolvedActingIdentity(t *testing.T) {
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	requester := uploadingUser(t, pool)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	var effective uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `WITH e AS (
 SELECT create_entity_with_profile('organization',platform_id(),NULL,'Delegated upload owner',
 p_created_by=>'00000000-0000-0000-0000-00000000000b') AS id
) INSERT INTO organization(id) SELECT id FROM e RETURNING id`).Scan(&effective))
	var owner uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Delegated uploads',
 '{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"parent_rights_policy":"closed","visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`,
		"delegated-"+uuid.NewString(), requester).Scan(&owner))
	_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, effective, owner)
	require.NoError(t, err)

	signer := fileEnv(t)
	base, _ := startFileContainer(t, pool, t.TempDir())
	uploads := &app.UploadService{Repository: store, Signer: signer, MaxFileSize: 1 << 20}
	served := middleware.ForwardedActor(graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: &app.Services{Upload: uploads}}, Directives: resolver.Directives(),
	}), false, false))
	content := []byte("%PDF-1.4\n% delegated grant\n%%EOF\n")
	body, err := json.Marshal(map[string]any{"query": `mutation($owner:UUID!,$size:Long!,$effective:UUID!){
 requestUpload(owner:$owner,mime:"application/pdf",size:$size,action:"CREATE_AND_ATTACH",
  destination:"attachment",onBehalfOf:$effective){token url}
}`, "variables": map[string]any{"owner": owner, "size": len(content), "effective": effective}})
	require.NoError(t, err)
	// The private gateway assertion names the authenticated requester. The upload
	// mutation admits its own acting pair through the generic per-intent seam.
	actor := app.ActorContext{Requester: requester, Effective: requester, Authentication: app.SessionInfo{Authenticated: true}}
	assertion := httptest.NewRecorder()
	middleware.WriteForwardedActor(assertion, httptest.NewRequestWithContext(app.WithActor(ctx, actor), http.MethodPost, "/graphql", nil), zap.NewNop())
	actorHeader := assertion.Header().Get(middleware.ForwardedActorHeader)

	type uploadGrantResult struct {
		Data struct {
			RequestUpload struct{ Token, URL string }
		}
		Errors []struct{ Extensions struct{ Code string } }
	}
	requestGrant := func(t *testing.T) uploadGrantResult {
		t.Helper()
		request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set(middleware.ForwardedActorHeader, actorHeader)
		response := httptest.NewRecorder()
		served.ServeHTTP(response, request)
		var result uploadGrantResult
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		return result
	}
	_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) SELECT $1,$2,r.role
 FROM (VALUES('associate'::public.authz_credential_role),('admin'::public.authz_credential_role)) r(role)`, requester, effective)
	require.NoError(t, err)
	result := requestGrant(t)
	require.Empty(t, result.Errors)
	grant := result.Data.RequestUpload
	claims, err := signer.VerifyUpload(ctx, grant.Token, time.Now())
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{requester, effective, effective, owner},
		[]uuid.UUID{claims.Requester, claims.Effective, claims.Attributed, claims.Owner})

	_, err = pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2`, requester, effective)
	require.NoError(t, err)
	denied := requestGrant(t)
	require.Len(t, denied.Errors, 1)
	require.Equal(t, "FORBIDDEN", denied.Errors[0].Extensions.Code, "a new intent must check current agency")

	complete := func(t *testing.T, token string, id, attributed uuid.UUID) {
		t.Helper()
		file := putFile(t, base+grant.URL, token, "application/pdf", content)
		require.Equal(t, http.StatusCreated, file.status, file.body)
		require.Equal(t, id.String(), file.body["id"])
		var creator uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `SELECT created_by FROM file WHERE id=$1 AND owner_entity_id=$2`, id, owner).Scan(&creator))
		require.Equal(t, attributed, creator)
		replay := putFile(t, base+grant.URL, token, "application/pdf", content)
		require.Equal(t, http.StatusOK, replay.status, replay.body)
		require.Equal(t, file.body["id"], replay.body["id"])
	}
	t.Run("organization", func(t *testing.T) {
		complete(t, grant.Token, claims.FileID, effective)
	})
	t.Run("signed requester attribution", func(t *testing.T) {
		// Explicit act-as grants are deferred (e98063270). This signed wire fixture
		// verifies the completion path independently of that future issuer.
		claims.FileID, err = uuid.NewV7()
		require.NoError(t, err)
		claims.Attributed = requester
		token, err := signer.SignUpload(ctx, claims, time.Now())
		require.NoError(t, err)
		complete(t, token, claims.FileID, requester)
	})
}
