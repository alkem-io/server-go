package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

// TestMain gives the test process an upload signing key before any test runs. Core reads the key from the environment,
// and a test that sets the environment itself cannot run in parallel; the tests built on the file fixture use this key
// and can. A test that needs a key of its own still sets one with coreUploadKey, which restores this one when it ends.
func TestMain(m *testing.M) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	for name, value := range map[string]string{"UPLOAD_KEY_ID": "core-upload-test", "UPLOAD_PRIVATE_KEY": base64.StdEncoding.EncodeToString(private)} {
		if err := os.Setenv(name, value); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}

// coreUploadKey gives core the dedicated upload signing key requestUpload needs.
func coreUploadKey(t *testing.T) ed25519.PublicKey {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	t.Setenv("UPLOAD_KEY_ID", "core-upload-test")
	t.Setenv("UPLOAD_PRIVATE_KEY", base64.StdEncoding.EncodeToString(private))
	return public
}

// coreUploadPublicKeys is the file container's UPLOAD_PUBLIC_KEYS for the key coreUploadKey gave core.
func coreUploadPublicKeys(t *testing.T) string {
	t.Helper()
	private, err := base64.StdEncoding.DecodeString(os.Getenv("UPLOAD_PRIVATE_KEY"))
	require.NoError(t, err)
	keys, err := json.Marshal(map[string]string{os.Getenv("UPLOAD_KEY_ID"): base64.StdEncoding.EncodeToString(ed25519.PrivateKey(private).Public().(ed25519.PublicKey))})
	require.NoError(t, err)
	return string(keys)
}

// TestRequestUploadSignsATokenTheFileContainerAccepts drives requestUpload over core's served GraphQL handler, through the
// admitted-selection gate, with core's composition: the token verifies with the published key, names the owner's bucket and
// the caller, and points at the file container's PUT; the admission refusals follow through the resolver.
func TestRequestUploadSignsATokenTheFileContainerAccepts(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	cfg := &config.Config{}
	public := coreUploadKey(t)
	cfg.Public.KratosPublicBaseURL = "https://example.test/ory/kratos/public"
	cfg.Public.Boot.AuthProviders = []string{}
	cfg.Public.Boot.Links = []byte(`[{"key":"terms","url":"https://example.test/terms"},{"key":"privacy","url":"https://example.test/privacy"},{"key":"support","url":"https://example.test/support"},{"key":"documentation","url":"https://example.test/docs"},{"key":"domain","url":"https://example.test"}]`)
	cfg.Public.Boot.Storage.MaxFileSize = 1 << 20
	services, err := buildSpacesServices(t.Context(), pool, postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy()), cfg, zap.NewNop())
	require.NoError(t, err)
	users := make([]uuid.UUID, 2)
	for i := range users {
		name := "requester-" + uuid.NewString()
		require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
			return tx.QueryRow(t.Context(), `SELECT (create_user_graph($1,$2,'Re','Quester','Re Quester')->>'user_id')::uuid`, name, name+"@test.invalid").Scan(&users[i])
		}))
	}
	owner, stranger := users[0], users[1]
	resolvers := &resolver.Resolver{Svc: services.Services, Cfg: cfg}
	mutation := resolvers.Mutation()

	// The served path: the whole operation passes the explorer's admitted-selection gate and executes.
	served := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Resolvers: resolvers, Directives: resolver.Directives()}), false, false)
	body, err := json.Marshal(map[string]any{"query": `mutation($owner:UUID!){requestUpload(owner:$owner,mime:"application/pdf",size:100,action:"CREATE_AND_ATTACH",destination:"attachment",displayName:"Report"){token url expiresAt maxSize allowedMime}}`,
		"variables": map[string]any{"owner": owner}})
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	served.ServeHTTP(response, request.WithContext(app.WithActor(request.Context(), app.ActorContext{Requester: owner, Effective: owner})))
	var result struct {
		Data struct {
			RequestUpload struct {
				Token, URL  string
				ExpiresAt   time.Time
				MaxSize     int64
				AllowedMime []string
			}
		}
		Errors []json.RawMessage
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
	require.Empty(t, result.Errors, response.Body.String())
	token := result.Data.RequestUpload
	require.Equal(t, "/api/storage/"+owner.String()+"/files", token.URL)
	require.Contains(t, token.AllowedMime, "application/pdf")
	require.Equal(t, int64(1<<20), token.MaxSize)
	require.WithinDuration(t, time.Now().Add(5*time.Minute), token.ExpiresAt, time.Minute)
	verifier, err := httpadapter.NewUploadTokenVerifier(map[string]ed25519.PublicKey{"core-upload-test": public})
	require.NoError(t, err)
	claims, err := verifier.VerifyUpload(t.Context(), token.Token, time.Now())
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{owner, owner, owner, owner, owner}, []uuid.UUID{claims.Bucket, claims.Owner, claims.Requester, claims.Effective, claims.Attributed})
	require.Equal(t, app.UploadCreateAndAttach, claims.Action)
	require.Equal(t, "attachment", claims.Destination.Slot)
	require.Equal(t, "Report", claims.Destination.DisplayName)
	require.NotEqual(t, uuid.Nil, claims.FileID)

	removed, err := json.Marshal(map[string]any{"query": `mutation($owner:UUID!){requestUpload(owner:$owner,mime:"application/pdf",size:100,action:"CREATE_AND_ATTACH",destination:"attachment",role:"attachment"){token}}`,
		"variables": map[string]any{"owner": owner}})
	require.NoError(t, err)
	oldRequest := httptest.NewRequest(http.MethodPost, "/graphql", bytes.NewReader(removed))
	oldRequest.Header.Set("Content-Type", "application/json")
	oldResponse := httptest.NewRecorder()
	served.ServeHTTP(oldResponse, oldRequest.WithContext(app.WithActor(oldRequest.Context(), app.ActorContext{Requester: owner, Effective: owner})))
	require.Contains(t, oldResponse.Body.String(), `"code":"VALIDATION"`, "requestUpload rejects the removed role argument")

	destination := "attachment"
	_, err = mutation.RequestUpload(app.WithActor(t.Context(), app.ActorContext{Requester: stranger, Effective: stranger}), owner, "application/pdf", 100, string(app.UploadCreateAndAttach), &destination, nil, nil, nil, nil, nil)
	require.ErrorIs(t, err, domain.ErrForbidden, "FILE_UPLOAD is checked on the owner")

	ownerCtx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	_, err = pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=150 WHERE entity_id=$1`, owner)
	require.NoError(t, err)
	for label, refused := range map[string]struct {
		mime, reason string
		size         int64
	}{
		"a type outside the allow-lists": {"text/x-shellscript", "MIME_NOT_ALLOWED", 100},
		"a size above the maximum":       {"application/pdf", "FILE_TOO_LARGE", 1<<20 + 1},
		"no quota headroom":              {"application/pdf", "QUOTA_EXCEEDED", 151},
	} {
		_, err = mutation.RequestUpload(ownerCtx, owner, refused.mime, refused.size, string(app.UploadCreateAndAttach), &destination, nil, nil, nil, nil, nil)
		var validation *app.ValidationError
		require.ErrorAs(t, err, &validation, label)
		require.Equal(t, refused.reason, validation.Message, label)
	}
	_, err = mutation.RequestUpload(ownerCtx, owner, "application/pdf", 150, string(app.UploadCreateAndAttach), &destination, nil, nil, nil, nil, nil)
	require.NoError(t, err, "exactly the remaining headroom is admitted")
	_, err = pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=0 WHERE entity_id=$1`, owner)
	require.NoError(t, err)
	_, err = mutation.RequestUpload(ownerCtx, owner, "application/pdf", 0, string(app.UploadCreateAndAttach), &destination, nil, nil, nil, nil, nil)
	var closed *app.ValidationError
	require.ErrorAs(t, err, &closed, "a zero quota admits nothing, not even an empty file")
	require.Equal(t, "QUOTA_EXCEEDED", closed.Message)
	_, err = pool.Exec(t.Context(), `UPDATE entity_type_config SET options=jsonb_set(options,'{visual_constraints}','{}')
 WHERE entity_type='platform'`)
	require.NoError(t, err)
	avatar := "avatar"
	_, err = mutation.RequestUpload(ownerCtx, owner, "image/png", 100, string(app.UploadCreateAndAttach), &avatar, nil, nil, nil, nil, nil)
	require.ErrorContains(t, err, "cannot unmarshal object")
}
