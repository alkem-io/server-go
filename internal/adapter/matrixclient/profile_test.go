package matrixclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type actorProfileRead func(context.Context, uuid.UUID, []uuid.UUID) (map[uuid.UUID]app.SyncProfile, error)

func (f actorProfileRead) Profiles(ctx context.Context, viewer uuid.UUID, actors []uuid.UUID) (map[uuid.UUID]app.SyncProfile, error) {
	return f(ctx, viewer, actors)
}

func TestMatrixProfileUsesVerifiedViewerAndCanonicalFace(t *testing.T) {
	auth, provider := newAuthFixture()
	viewer := provider.principal.EffectiveID
	peer, hidden, unavailable, avatar := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	denied := uuid.New()
	ids := MatrixIDs{Server: "example.test"}
	reads := 0
	profiles := actorProfileRead(func(ctx context.Context, who uuid.UUID, targets []uuid.UUID) (map[uuid.UUID]app.SyncProfile, error) {
		reads++
		require.Equal(t, viewer, who)
		require.Equal(t, viewer, app.VerdictActor(ctx))
		require.Len(t, targets, 1)
		switch targets[0] {
		case viewer:
			return map[uuid.UUID]app.SyncProfile{viewer: {DisplayName: "Element user", AvatarLocatorID: &avatar}}, nil
		case peer:
			return map[uuid.UUID]app.SyncProfile{peer: {DisplayName: "Peer"}}, nil
		case denied:
			return nil, domain.ErrForbidden
		case unavailable:
			return nil, errors.New("database unavailable")
		default:
			return nil, nil
		}
	})
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: testBearer(auth), Routes: ProfileRoutes(ids, profiles, zap.NewNop())})
	for _, tc := range []struct {
		name, user, token, want string
		status                  int
		lookup                  bool
	}{
		{"self", ids.User(viewer), "fixture", `{"displayname":"Element user","avatar_url":"` + ids.Media(avatar) + `"}`, http.StatusOK, true},
		{"peer", ids.User(peer), "fixture", `{"displayname":"Peer"}`, http.StatusOK, true},
		{"hidden or absent", ids.User(hidden), "fixture", `{"errcode":"M_NOT_FOUND","error":"profile not found"}`, http.StatusNotFound, true},
		{"actor permission denied", ids.User(denied), "fixture", `{"errcode":"M_NOT_FOUND","error":"profile not found"}`, http.StatusNotFound, true},
		{"foreign", "@" + peer.String() + ":elsewhere.test", "fixture", `{"errcode":"M_NOT_FOUND","error":"profile not found"}`, http.StatusNotFound, false},
		{"outage", ids.User(unavailable), "fixture", `{"errcode":"M_UNKNOWN","error":"internal error"}`, http.StatusInternalServerError, true},
		{"unauthenticated", ids.User(viewer), "", `{"errcode":"M_MISSING_TOKEN","error":"missing access token"}`, http.StatusUnauthorized, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads = 0
			r := httptest.NewRequest(http.MethodGet, "/_matrix/client/v3/profile/"+url.PathEscape(tc.user), nil)
			if tc.token != "" {
				r.Header.Set("Authorization", "Bearer "+tc.token)
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			require.JSONEq(t, tc.want, w.Body.String())
			require.Equal(t, tc.lookup, reads == 1)
		})
	}
}

func TestMatrixProfileRefusesARequestWithoutAnAdmittedSession(t *testing.T) {
	ids := MatrixIDs{Server: "example.test"}
	profiles := actorProfileRead(func(context.Context, uuid.UUID, []uuid.UUID) (map[uuid.UUID]app.SyncProfile, error) {
		t.Fatal("profile lookup without an admitted session")
		return nil, nil
	})
	router := chi.NewRouter()
	Mount(router, RouteGroup{
		Authenticate: func(next http.Handler) http.Handler { return next },
		Routes:       ProfileRoutes(ids, profiles, zap.NewNop()),
	})
	w := callRaw(t, router, "/_matrix/client/v3/profile/"+url.PathEscape(ids.User(uuid.New())))
	require.Equal(t, http.StatusUnauthorized, w.Code, w.Body.String())
	require.JSONEq(t, `{"errcode":"M_UNKNOWN_TOKEN","error":"unknown access token","soft_logout":false}`, w.Body.String())
}
