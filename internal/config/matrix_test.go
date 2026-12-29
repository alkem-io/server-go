package config

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func matrixEnvironment(t *testing.T) {
	t.Helper()
	t.Setenv("MATRIX_MAX_REQUEST_BYTES", "1048576")
	t.Setenv("MATRIX_SERVER_NAME", "matrix.example.test")
	t.Setenv("MATRIX_HOMESERVER_URL", "https://matrix.example.test")
	t.Setenv("MATRIX_SYNC_TOKEN_KEY", testKey)
	t.Setenv("MATRIX_SYNC_MAX_WAIT", "30s")
	t.Setenv("MATRIX_SYNC_POLL", "1s")
	t.Setenv("MATRIX_SYNC_TYPING_HORIZON", "10m")
}

func TestMatrixRequestLimitIsRequiredWithoutAnEnableFlag(t *testing.T) {
	spacesCoreEnvironment(t)
	matrixEnvironment(t)
	t.Setenv("PUBLIC_BASE_URL", "https://public.example.test")
	t.Setenv("MATRIX_SERVER_NAME", "matrix.example.test:8448")
	t.Setenv("MATRIX_HOMESERVER_URL", "https://matrix.example.test")
	for _, raw := range []string{"", "0", "-1", "invalid", "1.5", "9223372036854775808"} {
		t.Setenv("MATRIX_MAX_REQUEST_BYTES", raw)
		cfg, err := LoadCore()
		require.ErrorContains(t, err, "MATRIX_MAX_REQUEST_BYTES", raw)
		require.Nil(t, cfg)
	}

	t.Setenv("MATRIX_MAX_REQUEST_BYTES", "8589934592")
	cfg, err := LoadCore()
	require.NoError(t, err)
	require.Equal(t, int64(8589934592), cfg.Matrix.MaxRequestBytes)
	require.Equal(t, "matrix.example.test:8448", cfg.Matrix.ServerName)
	require.Equal(t, "https://matrix.example.test", cfg.Matrix.PublicHomeserverURL)
	require.Equal(t, "https://public.example.test", cfg.MatrixSessionBaseURL())
	for _, tc := range []struct{ key, value string }{
		{"MATRIX_HOMESERVER_URL", ""},
		{"MATRIX_HOMESERVER_URL", "matrix.example.test"},
		{"MATRIX_HOMESERVER_URL", "ftp://matrix.example.test"},
		{"MATRIX_HOMESERVER_URL", "http://%invalid"},
		{"MATRIX_HOMESERVER_URL", "https://:443"},
		{"MATRIX_HOMESERVER_URL", "https://user:secret@matrix.example.test"},
		{"MATRIX_SERVER_NAME", ""},
		{"MATRIX_SERVER_NAME", "https://matrix.example.test"},
		{"MATRIX_SERVER_NAME", "matrix.example.test/path"},
		{"MATRIX_SERVER_NAME", "user@matrix.example.test"},
		{"MATRIX_SERVER_NAME", "bad host"},
		{"MATRIX_SERVER_NAME", ":8448"},
		{"MATRIX_SERVER_NAME", "matrix.example.test:"},
		{"MATRIX_SERVER_NAME", "matrix_name"},
		{"MATRIX_SERVER_NAME", "[bad]"},
		{"MATRIX_SERVER_NAME", "[127.0.0.1]"},
	} {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			t.Setenv(tc.key, tc.value)
			_, err := LoadCore()
			require.ErrorContains(t, err, tc.key)
		})
	}
	t.Setenv("MATRIX_SERVER_NAME", "[::1]:8448")
	cfg, err = LoadCore()
	require.NoError(t, err)
	require.Equal(t, "[::1]:8448", cfg.Matrix.ServerName)
}

// The sync reads' database slots default to half the pool, at least 1, and Core refuses to start with fewer than 1 or
// more than DATABASE_POOL_MAX - 1, so a wake burst always leaves the rest of Core a connection (user, 2026-12-29).
func TestMatrixSyncDBSlotsStayBelowThePool(t *testing.T) {
	spacesCoreEnvironment(t)
	matrixEnvironment(t)
	for pool, slots := range map[string]int{"16": 8, "3": 1, "2": 1} {
		t.Setenv("DATABASE_POOL_MAX", pool)
		cfg, err := LoadCore()
		require.NoError(t, err)
		require.Equal(t, slots, cfg.Matrix.Sync.DBSlots, "pool %s", pool)
	}
	t.Setenv("DATABASE_POOL_MAX", "16")
	for _, raw := range []string{"0", "-1", "16", "17", "many"} {
		t.Setenv("MATRIX_SYNC_DB_SLOTS", raw)
		_, err := LoadCore()
		require.ErrorContains(t, err, "MATRIX_SYNC_DB_SLOTS", raw)
	}
	for _, raw := range []string{"1", "15"} {
		t.Setenv("MATRIX_SYNC_DB_SLOTS", raw)
		cfg, err := LoadCore()
		require.NoError(t, err)
		require.Equal(t, raw, strconv.Itoa(cfg.Matrix.Sync.DBSlots))
	}
}

// A malformed sync duration is refused at load even before identity decides whether the sync runtime is required.
func TestMatrixSyncDurationsMustParse(t *testing.T) {
	for _, key := range []string{"MATRIX_SYNC_MAX_WAIT", "MATRIX_SYNC_POLL", "MATRIX_SYNC_TYPING_HORIZON"} {
		t.Setenv("MATRIX_MAX_REQUEST_BYTES", "1048576")
		t.Setenv("MATRIX_SERVER_NAME", "matrix.example.test")
		t.Setenv("MATRIX_HOMESERVER_URL", "https://matrix.example.test")
		t.Setenv("MATRIX_SYNC_MAX_WAIT", "30s")
		t.Setenv("MATRIX_SYNC_POLL", "1s")
		t.Setenv("MATRIX_SYNC_TYPING_HORIZON", "10m")
		m, err := loadMatrix(&Inputs{})
		require.NoError(t, err)
		require.Equal(t, MatrixSync{MaxWait: 30 * time.Second, Poll: time.Second, TypingHorizon: 10 * time.Minute}, m.Sync)
		t.Setenv(key, "thirty")
		_, err = loadMatrix(&Inputs{})
		require.ErrorContains(t, err, key)
	}
}

func TestMatrixCallingConfigurationRequiresAUsableEndpoint(t *testing.T) {
	matrixEnvironment(t)
	t.Setenv("MATRIX_LIVEKIT_SERVICE_URL", "")
	t.Setenv("MATRIX_TURN_URIS", "[]")
	t.Setenv("MATRIX_TURN_SHARED_SECRET", "")
	m, err := loadMatrix(&Inputs{})
	require.NoError(t, err)
	require.Empty(t, m.Calling.LiveKitServiceURL)
	require.Empty(t, m.Calling.TURNURIs)

	path := filepath.Join(t.TempDir(), "alkemio.yml")
	require.NoError(t, os.WriteFile(path, []byte(`core:
  matrix_livekit_service_url: https://rtc.example.test/livekit/jwt/
  matrix_turn_uris: ['turns:turn.example.test:443?transport=tcp']
`), 0o600))
	t.Setenv("ALKEMIO_CONFIG_PATH", path)
	require.NoError(t, os.Unsetenv("MATRIX_LIVEKIT_SERVICE_URL"))
	require.NoError(t, os.Unsetenv("MATRIX_TURN_URIS"))
	t.Setenv("MATRIX_TURN_SHARED_SECRET", "fixture-secret")
	inputs, err := OpenInputs("core")
	require.NoError(t, err)
	m, err = loadMatrix(inputs)
	require.NoError(t, err)
	require.Equal(t, "https://rtc.example.test/livekit/jwt", m.Calling.LiveKitServiceURL)
	require.Equal(t, []string{"turns:turn.example.test:443?transport=tcp"}, m.Calling.TURNURIs)
	require.Equal(t, "fixture-secret", m.Calling.TURNSharedSecret)

	t.Setenv("MATRIX_LIVEKIT_SERVICE_URL", "http://localhost:7843")
	m, err = loadMatrix(inputs)
	require.NoError(t, err)
	require.Equal(t, "http://localhost:7843", m.Calling.LiveKitServiceURL)
	for _, value := range []string{"http://rtc.example.test", "http://localhost.example.test", "ws://localhost:7843", "https://name:pass@rtc.example.test", "https://rtc.example.test/?token=x"} {
		t.Setenv("MATRIX_LIVEKIT_SERVICE_URL", value)
		_, err := loadMatrix(inputs)
		require.ErrorContains(t, err, "MATRIX_LIVEKIT_SERVICE_URL")
	}
	t.Setenv("MATRIX_LIVEKIT_SERVICE_URL", "")
	t.Setenv("MATRIX_TURN_URIS", "https://turn.example.test")
	_, err = loadMatrix(inputs)
	require.ErrorContains(t, err, "MATRIX_TURN_URIS")
	t.Setenv("MATRIX_TURN_URIS", "turn:turn.example.test")
	t.Setenv("MATRIX_TURN_SHARED_SECRET", "")
	_, err = loadMatrix(inputs)
	require.ErrorContains(t, err, "MATRIX_TURN_SHARED_SECRET")
}
