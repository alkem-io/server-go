package postgres

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestMatrixJoinedRoomsAreTheRoomsAFullSyncJoins(t *testing.T) {
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	viewer, peer, third := creationTestActors(t, pool)
	conversations := app.ConversationService{Rooms: store}
	create := func(creator uuid.UUID, input app.CreateConversationInput) uuid.UUID {
		t.Helper()
		room, err := conversations.CreateConversation(conversationCreateActor(ctx, creator), input)
		require.NoError(t, err)
		return room
	}
	direct := create(viewer, app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{peer}})
	group := create(viewer, app.CreateConversationInput{Invitees: []uuid.UUID{peer, third}, Name: "Joined rooms group"})
	foreign := create(peer, app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{third}})
	var space, forum, system uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'joined-rooms-'||gen_random_uuid(),
 'Joined rooms space', jsonb_build_object('allow_subspaces',false,'allow_callouts',false,'inherit_membership',false,
 'subspace_invites',false,'parent_rights_policy','inherit','allow_platform_support_as_admin',false,'visibility','active'),
 (SELECT e.id FROM entity e WHERE e.parent_id=$1 AND e.entity_type='account'),$1),
 (SELECT id FROM entity WHERE entity_type='forum'), (SELECT id FROM entity WHERE entity_type='service_actor' LIMIT 1)`,
		viewer).Scan(&space, &forum, &system))

	ids := matrixclient.MatrixIDs{Server: "joined.test", System: system}
	tokens, err := matrixclient.NewSyncTokens([]byte(strings.Repeat("k", 32)))
	require.NoError(t, err)
	wire := &matrixclient.SyncRoutes{Tokens: tokens, Logger: zap.NewNop(), Envelopes: matrixclient.Envelopes{IDs: ids}}
	router := chi.NewRouter()
	router.Route("/_matrix/client", wire.ConversationStrictRoutes(store, nil))
	get := func(sess matrixclient.Session, path string, out any) {
		t.Helper()
		requestCtx := app.WithActor(ctx, app.ActorContext{Requester: viewer, Effective: viewer})
		requestCtx = matrixclient.WithSession(requestCtx, sess)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(requestCtx, http.MethodGet, "/_matrix/client"+path, nil))
		require.Equal(t, http.StatusOK, w.Code, "%s: %s", path, w.Body)
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), out))
	}
	joinedOf := func(sess matrixclient.Session) []string {
		t.Helper()
		var sync struct {
			Rooms struct{ Join map[string]json.RawMessage }
		}
		get(sess, "/v3/sync", &sync)
		var joined struct {
			JoinedRooms []string `json:"joined_rooms"`
		}
		get(sess, "/v3/joined_rooms", &joined)
		require.ElementsMatch(t, slices.Collect(maps.Keys(sync.Rooms.Join)), joined.JoinedRooms)
		return joined.JoinedRooms
	}

	joined := joinedOf(matrixclient.Session{ActorID: viewer})
	for _, room := range []uuid.UUID{direct, group, space, forum} {
		require.Contains(t, joined, ids.Room(room))
	}
	require.NotContains(t, joined, ids.Room(foreign), "a conversation the user is not in")

	// The web client's platform session syncs the viewer's conversations only, so joined_rooms answers those too.
	web := joinedOf(matrixclient.Session{ActorID: viewer, Authority: app.MessageAuthorityPlatformSession})
	require.ElementsMatch(t, []string{ids.Room(direct), ids.Room(group)}, web)
}
