package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

// TestDeleteFileIsServedWithItsParent drives deleteFile over core's served GraphQL handler, through the admitted-selection
// gate, with core's composition: a space administrator deletes a member's file and gets the space back as the parent Node;
// a caller who cannot read the file gets the masked NOT_FOUND and the file stays.
func TestDeleteFileIsServedWithItsParent(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	cfg := &config.Config{}
	coreUploadKey(t, cfg)
	cfg.Public.KratosPublicBaseURL = "https://example.test/ory/kratos/public"
	cfg.Public.Boot.AuthProviders = []string{}
	cfg.Public.Boot.Links = []byte(`[{"key":"terms","url":"https://example.test/terms"},{"key":"privacy","url":"https://example.test/privacy"},{"key":"support","url":"https://example.test/support"},{"key":"documentation","url":"https://example.test/docs"},{"key":"domain","url":"https://example.test"}]`)
	cfg.Public.Boot.Storage.MaxFileSize = 1 << 20
	services, err := buildSpacesServices(t.Context(), pool, postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy()), cfg, zap.NewNop())
	require.NoError(t, err)
	users := make([]uuid.UUID, 3)
	var space uuid.UUID
	file := uuid.New()
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		for i := range users {
			name := "deleter-" + uuid.NewString()
			if err := tx.QueryRow(t.Context(), `SELECT (create_user_graph($1,$2,'De','Leter','De Leter')->>'user_id')::uuid`, name, name+"@test.invalid").Scan(&users[i]); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),$1,'Files','{"allow_subspaces":false,"allow_callouts":false,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "files-"+uuid.NewString(), users[0]).Scan(&space); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, users[1], space)
		return err
	}))
	admin, member, outsider := users[0], users[1], users[2]
	hash := sha256.Sum256([]byte("served deletion " + uuid.NewString()))
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		for _, statement := range []struct {
			sql  string
			args []any
		}{
			{`SET LOCAL session_replication_role=replica`, nil},
			{`INSERT INTO blob(content_hash,name,size,committed) VALUES($1,replace(gen_random_uuid()::text,'-','')||replace(gen_random_uuid()::text,'-',''),1,true)`, []any{hash[:]}},
			{`INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 VALUES($1,$2,$3,'application/pdf',1,'upload.pdf','{"format":"application/pdf","format_version":1}',$4,'attached')`, []any{file, space, hash[:], member}},
			{`UPDATE file SET owner_entity_id=$1 WHERE id=$2`, []any{space, file}},
		} {
			if _, err := tx.Exec(t.Context(), statement.sql, statement.args...); err != nil {
				return err
			}
		}
		return nil
	}))

	served := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: services.Services, Cfg: cfg},
		Directives: resolver.Directives()}), false, false)
	remove := func(actor uuid.UUID) (data struct {
		DeleteFile *struct {
			DeletedID uuid.UUID `json:"deletedId"`
			Parent    *struct{ ID uuid.UUID }
		}
	}, codes []string) {
		body, err := json.Marshal(map[string]any{"query": `mutation($id:UUID!){deleteFile(id:$id){deletedId parent{id}}}`, "variables": map[string]any{"id": file}})
		require.NoError(t, err)
		request := httptest.NewRequest(http.MethodPost, "/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		served.ServeHTTP(response, request.WithContext(app.WithActor(request.Context(), app.ActorContext{Requester: actor, Effective: actor})))
		var result struct {
			Data   json.RawMessage
			Errors []struct{ Extensions struct{ Code string } }
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		if len(result.Data) > 0 && string(result.Data) != "null" {
			require.NoError(t, json.Unmarshal(result.Data, &data), response.Body.String())
		}
		for _, e := range result.Errors {
			codes = append(codes, e.Extensions.Code)
		}
		return data, codes
	}
	_, codes := remove(outsider)
	require.Equal(t, []string{"NOT_FOUND"}, codes)
	data, codes := remove(admin)
	require.Empty(t, codes)
	require.Equal(t, file, data.DeleteFile.DeletedID)
	require.NotNil(t, data.DeleteFile.Parent)
	require.Equal(t, space, data.DeleteFile.Parent.ID, "the item the file was listed under")
	var remaining int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE id=$1`, file).Scan(&remaining))
	require.Zero(t, remaining, "the deletion removes the row")
	_, codes = remove(member)
	require.Equal(t, []string{"NOT_FOUND"}, codes, "a deleted file is closed to its creator too")
}
