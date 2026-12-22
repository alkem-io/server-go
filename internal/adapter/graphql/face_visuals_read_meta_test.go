package graphql_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// TestAFaceTierVisitorReadsTheSpacesProfileImagesOnly: over core's file check, the route the file
// container asks for every /api/files download: a visitor who sees a private space only at its face tier reads the files in
// its avatar and card slots, with or without the slot named, and not another file the space owns.
func TestAFaceTierVisitorReadsTheSpacesProfileImagesOnly(t *testing.T) {
	t.Parallel()
	f := newNodeAboutFixture(t, true)
	plant := func(ctx context.Context, tx pgx.Tx) uuid.UUID {
		t.Helper()
		id := uuid.New()
		hash := sha256.Sum256([]byte(id.String()))
		for _, statement := range []struct {
			sql  string
			args []any
		}{
			{`SET LOCAL session_replication_role=replica`, nil},
			{`INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,1,true)`, []any{hash[:], hex.EncodeToString(hash[:])}},
			{`INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,attachment_state)
 VALUES($1,entity_bucket($2),$3,'image/png',1,'i.png','{"format":"image/png","format_version":1}','attached')`, []any{id, f.privateRoot, hash[:]}},
			{`UPDATE file SET owner_entity_id=$1 WHERE id=$2`, []any{f.privateRoot, id}},
		} {
			_, err := tx.Exec(ctx, statement.sql, statement.args...)
			require.NoError(t, err)
		}
		return id
	}
	var avatar, card, attachment uuid.UUID
	f.write(t, func(ctx context.Context, tx pgx.Tx) {
		avatar, card, attachment = plant(ctx, tx), plant(ctx, tx), plant(ctx, tx)
		_, err := tx.Exec(ctx, `UPDATE profile SET avatar_file_id=$2,card_file_id=$3 WHERE entity_id=$1`, f.privateRoot, avatar, card)
		require.NoError(t, err)
	})
	router := chi.NewRouter()
	visitor := func(next http.Handler) http.Handler { return next }
	httpadapter.AuthzCheckRoutes(router, &app.FileAccessService{Repository: postgres.NewStore(pgscope.New(f.runtime), deploymentconfig.DefaultCorePolicy())}, visitor)
	allowed := func(body string) bool {
		t.Helper()
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/authz/file", strings.NewReader(`{"actor":"`+entity.AnonymousActorID.String()+`",`+body[1:])))
		if response.Code != http.StatusOK {
			return false
		}
		var answer struct {
			Allowed bool `json:"allowed"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer))
		return answer.Allowed
	}
	for name, file := range map[string]uuid.UUID{"avatar": avatar, "card": card} {
		require.True(t, allowed(`{"file":"`+file.String()+`"}`), "the %s is part of the face", name)
		require.True(t, allowed(`{"file":"`+file.String()+`","occurrence":{"owner":"`+f.privateRoot.String()+`","slot":"`+name+`"}}`), name)
	}
	require.False(t, allowed(`{"file":"`+attachment.String()+`"}`), "another file of the space needs READ")
	require.False(t, allowed(`{"file":"`+attachment.String()+`","occurrence":{"owner":"`+f.privateRoot.String()+`","slot":"attachment"}}`))
}
