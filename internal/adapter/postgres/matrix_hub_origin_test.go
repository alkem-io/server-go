package postgres

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

// A registered innovation hub's own HTTPS address carries the browser chat as the platform's does (#327), so the
// session checks follow. Every other origin is refused before them: an unregistered subdomain, plain HTTP, another
// port, another domain and the hub's subdomain alone. The address the edge names is held to the same rule, so an
// unregistered subdomain's request without an Origin is refused too, and each origin is admitted only on its own
// address, where it needs no CORS grant.
func TestMatrixGatewayAdmitsRegisteredHubOrigins(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool))
	var owner, hub uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph('hub-origin','hub-origin@test.invalid','Hub','Origin','Hub Origin')->>'user_id')::uuid`).Scan(&owner))
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_entity_with_profile('innovation_hub',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),'demo-hub','Demo hub',p_created_by=>$1)`, owner).Scan(&hub))
	_, err := pool.Exec(ctx, `INSERT INTO innovation_hub(id,subdomain) VALUES($1,'demo')`, hub)
	require.NoError(t, err)
	boot := &app.BootService{Reader: &app.SubtreeService{Repository: store}, Domain: "platform.test"}
	gateway, err := matrixclient.NewGateway(&matrixclient.SessionAuth{Resolver: typingSessionAbsent{}}, nil, "https://platform.test", boot)
	require.NoError(t, err)
	admit := gateway.Admit(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("a request without a session reached the API") }), false)
	for origin, status := range map[string]int{
		"https://platform.test":          http.StatusUnauthorized,
		"https://demo.platform.test":     http.StatusUnauthorized,
		"https://other.platform.test":    http.StatusForbidden,
		"http://demo.platform.test":      http.StatusForbidden,
		"https://demo.platform.test:444": http.StatusForbidden,
		"https://demo.elsewhere.test":    http.StatusForbidden,
		"https://demo":                   http.StatusForbidden,
		"https://demo.platform.test.":    http.StatusForbidden,
	} {
		req := httptest.NewRequestWithContext(ctx, http.MethodPut, "/_matrix/client/v3/rooms/room/send/m.room.message/txn", nil)
		_, host, _ := strings.Cut(origin, "://")
		req.Header.Set("X-Forwarded-Host", host) // same-origin: the edge names the origin's own address
		req.Header.Set("Origin", origin)
		req.Header.Set("X-Alkemio-Client", "web")
		res := httptest.NewRecorder()
		admit.ServeHTTP(res, req)
		require.Equal(t, status, res.Code, "%s: %s", origin, res.Body.String())
	}
	for _, tc := range []struct {
		host, origin string
		status       int
	}{
		{"demo.platform.test", "", http.StatusUnauthorized},
		{"demo.platform.test", "https://demo.platform.test", http.StatusUnauthorized},
		{"other.platform.test", "", http.StatusForbidden},
		{"other.platform.test", "https://other.platform.test", http.StatusForbidden},
		{"grafana.platform.test", "", http.StatusForbidden},
		{"grafana.platform.test", "https://grafana.platform.test", http.StatusForbidden},
		{"identity.platform.test", "", http.StatusForbidden},
		{"identity.platform.test", "https://identity.platform.test", http.StatusForbidden},
		{"platform.test", "https://demo.platform.test", http.StatusForbidden},
		{"demo.platform.test", "https://platform.test", http.StatusForbidden},
	} {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/_matrix/client/v3/sync", nil)
		req.Header.Set("X-Forwarded-Host", tc.host)
		req.Header.Set("X-Alkemio-Client", "web")
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		res := httptest.NewRecorder()
		admit.ServeHTTP(res, req)
		require.Equal(t, tc.status, res.Code, "%s %s: %s", tc.host, tc.origin, res.Body.String())
	}
}
