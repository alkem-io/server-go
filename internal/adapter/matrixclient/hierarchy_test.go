package matrixclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type hierarchyReadFunc func(context.Context, app.HierarchyQuery) (*app.HierarchyPage, error)

func (f hierarchyReadFunc) Hierarchy(ctx context.Context, q app.HierarchyQuery) (*app.HierarchyPage, error) {
	return f(ctx, q)
}

func TestHierarchyMountUsesVisibleEdgesAndBindsContinuation(t *testing.T) {
	actor, root, child, hidden := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	ids := MatrixIDs{Server: "test", System: systemActor}
	tokens, err := NewSyncTokens([]byte(strings.Repeat("k", 32)))
	require.NoError(t, err)
	routes := &SyncRoutes{Envelopes: Envelopes{IDs: ids}, Tokens: tokens, Logger: zap.NewNop()}
	var calls int
	reader := hierarchyReadFunc(func(_ context.Context, q app.HierarchyQuery) (*app.HierarchyPage, error) {
		calls++
		require.Equal(t, actor, q.ActorID)
		require.Equal(t, root, q.RootID)
		require.Equal(t, 1, q.MaxDepth)
		require.Equal(t, 1, q.Limit)
		if q.After != nil {
			require.Equal(t, root, *q.After)
			return &app.HierarchyPage{Rooms: []app.HierarchyRoom{{Node: app.ProjectedNode{
				ID: child, Name: "Visible discussion", Topic: "Discussion topic",
				AvatarReadable: true, AvatarLocatorID: &hidden,
			}}}}, nil
		}
		return &app.HierarchyPage{Rooms: []app.HierarchyRoom{{
			Node:    app.ProjectedNode{ID: root, Name: "Forum", AvatarLocatorID: &hidden, CreatedAt: time.Unix(1, 0)},
			IsSpace: true, JoinedCount: 2, WorldReadable: true, Children: []uuid.UUID{child},
		}}, Next: &root}, nil
	})
	mount := func(viewer uuid.UUID) http.Handler {
		router := chi.NewRouter()
		Mount(router, RouteGroup{
			Authenticate: entryMiddleware(WithSession(t.Context(), Session{ActorID: viewer})),
			Routes:       routes.HierarchyRoutes(reader),
		})
		return router
	}
	router := mount(actor)
	pathFor := func(wireID string) string {
		return "/_matrix/client/v1/rooms/" + url.PathEscape(wireID) + "/hierarchy?limit=1"
	}
	path := pathFor(ids.Room(root))
	status, first := call(t, router, path+"&max_depth=1")
	require.Equal(t, http.StatusOK, status)
	require.Len(t, first["rooms"], 1)
	summary := first["rooms"].([]any)[0].(map[string]any)
	require.Equal(t, "m.space", summary["room_type"])
	require.Equal(t, true, summary["world_readable"])
	require.Equal(t, float64(2), summary["num_joined_members"])
	require.NotContains(t, summary, "avatar_url")
	require.Equal(t, []any{map[string]any{
		"type": "m.space.child", "state_key": ids.Room(child), "sender": ids.User(systemActor),
		"origin_server_ts": float64(1000), "content": map[string]any{"via": []any{ids.Server}},
	}}, summary["children_state"])
	from := url.QueryEscape(first["next_batch"].(string))
	for _, tc := range []struct {
		name string
		path string
	}{
		{"changed depth", path + "&max_depth=0&from=" + from},
		{"changed suggested filter", path + "&max_depth=1&suggested_only=true&from=" + from},
		{"different root", pathFor(ids.Room(child)) + "&max_depth=1&from=" + from},
		{"foreign room", pathFor((MatrixIDs{Server: "foreign.test"}).Room(root))},
		{"malformed continuation", path + "&max_depth=1&from=malformed"},
		{"negative depth", path + "&max_depth=-1"},
		{"invalid limit", strings.Replace(path, "limit=1", "limit=0", 1)},
		{"invalid suggestion flag", path + "&suggested_only=invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := call(t, router, tc.path)
			require.Equal(t, http.StatusBadRequest, status)
			require.Equal(t, "M_INVALID_PARAM", body["errcode"])
			require.NotContains(t, body, "rooms")
		})
	}
	status, body := call(t, mount(uuid.New()), path+"&max_depth=1&from="+from)
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, "M_INVALID_PARAM", body["errcode"])
	status, second := call(t, router, path+"&max_depth=1&from="+from)
	require.Equal(t, http.StatusOK, status)
	require.Len(t, second["rooms"], 1)
	childSummary := second["rooms"].([]any)[0].(map[string]any)
	require.Equal(t, ids.Room(child), childSummary["room_id"])
	require.Equal(t, nativeRoomVersion, childSummary["room_version"])
	require.Equal(t, "Discussion topic", childSummary["topic"])
	require.Equal(t, ids.Media(hidden), childSummary["avatar_url"])
	require.NotContains(t, second, "next_batch")
	require.Equal(t, 2, calls)
}

func TestHierarchyMountRefusesUnavailableRootAndGoneAnchor(t *testing.T) {
	ctx, session := platformEntryContext()
	root, anchor := uuid.New(), uuid.New()
	ids := MatrixIDs{Server: "test"}
	tokens, err := NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	routes := &SyncRoutes{Envelopes: Envelopes{IDs: ids}, Tokens: tokens, Logger: zap.NewNop()}
	pageError := app.ErrHierarchyAnchorGone
	reader := hierarchyReadFunc(func(_ context.Context, q app.HierarchyQuery) (*app.HierarchyPage, error) {
		require.Equal(t, root, q.RootID)
		if q.After == nil {
			return nil, fmt.Errorf("hierarchy: %w", domain.ErrForbidden)
		}
		require.Equal(t, anchor, *q.After)
		return nil, pageError
	})
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: entryMiddleware(ctx), Routes: routes.HierarchyRoutes(reader)})
	path := "/_matrix/client/v1/rooms/" + url.PathEscape(ids.Room(root)) + "/hierarchy"
	status, body := call(t, router, path)
	require.Equal(t, http.StatusNotFound, status)
	require.Equal(t, map[string]any{"errcode": "M_NOT_FOUND", "error": "room not found"}, body)

	from, err := tokens.seal(tokenHierarchy, hierarchyCursor{
		hierarchySelection: hierarchySelection{Actor: session.ActorID, Root: root, Depth: -1},
		After:              anchor,
	})
	require.NoError(t, err)
	status, body = call(t, router, path+"?from="+url.QueryEscape(from))
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, "M_INVALID_PARAM", body["errcode"])
	require.NotContains(t, body, "rooms")

	pageError = errors.New("private repository failure")
	status, body = call(t, router, path+"?from="+url.QueryEscape(from))
	require.Equal(t, http.StatusInternalServerError, status)
	require.Equal(t, "M_UNKNOWN", body["errcode"])
	require.NotContains(t, body["error"], pageError.Error())
}
