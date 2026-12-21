package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

func TestCoreMetrics(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	scrape := func() string {
		response := httptest.NewRecorder()
		coreMetrics(t.Context(), pool).ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody))
		require.Equal(t, http.StatusOK, response.Code)
		return response.Body.String()
	}
	_, err := pool.Exec(t.Context(), "UPDATE outbox SET published_at=now() WHERE published_at IS NULL")
	require.NoError(t, err)
	body := scrape()
	require.Contains(t, body, "\ncore_outbox_oldest_pending_seconds 0\n")
	require.Contains(t, body, "\ncore_db_pool_max_connections ")
	require.Contains(t, body, "\ngo_goroutines ")

	_, err = pool.Exec(t.Context(), "INSERT INTO outbox(kind,aggregate_id,payload,created_at) VALUES ('test',gen_random_uuid(),'{}',now()-interval '1 hour')")
	require.NoError(t, err)
	require.Regexp(t, `\ncore_outbox_oldest_pending_seconds 36\d\d\.`, scrape())
}
