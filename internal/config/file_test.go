package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFileConfigurationRequiresKeysStorageAndCore(t *testing.T) {
	public, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	raw, err := json.Marshal(map[string]string{"fixture": base64.StdEncoding.EncodeToString(public)})
	require.NoError(t, err)
	t.Setenv("UPLOAD_PUBLIC_KEYS", string(raw))
	t.Setenv("DATABASE_URL", "postgres://file@db.example/alkemio")
	t.Setenv("DB_TRANSACTION_TIMEOUT", "30s")
	t.Setenv("CORE_INTERNAL_URL", "http://core.example:8081")
	t.Setenv("FILE_CACHE_DIR", t.TempDir())
	t.Setenv("FILE_CACHE_BYTES", "4096")
	t.Setenv("FILE_PORT", "4003")
	t.Setenv("FILE_UPLOAD_STALL_TIMEOUT", "5s")
	t.Setenv("FILE_REPLICA_INTERVAL", "10s")
	cfg, err := LoadFile()
	require.NoError(t, err)
	require.Equal(t, public, cfg.UploadPublicKeys["fixture"])
	require.EqualValues(t, 4096, cfg.CacheBytes)
	require.Equal(t, 5*time.Second, cfg.UploadStallTimeout)
	require.Equal(t, ":8443", cfg.InternalAddress)
	require.Equal(t, 10*time.Second, cfg.ReplicaInterval)
	t.Setenv("WOPI_COLLABORA_URL", "http://collabora.example:9980")
	t.Setenv("WOPI_BASE_URL", "https://editor.example.test")
	t.Setenv("WOPI_TOKEN_SECRET", "fixture-secret")
	t.Setenv("NATS_URL", "")
	_, err = LoadFile()
	require.ErrorContains(t, err, "NATS_URL", "Office tokens are revoked over the broker, so a default of localhost is no answer")
	t.Setenv("NATS_URL", "nats://nats.example:4222")
	cfg, err = LoadFile()
	require.NoError(t, err)
	require.Equal(t, "nats://nats.example:4222", cfg.NATSURL)
	t.Setenv("WOPI_COLLABORA_URL", "")
	t.Setenv("NATS_URL", "")
	t.Setenv("COLLAB_INTERNAL_URL", "http://collaboration:4016/")
	t.Setenv("PUBLIC_BASE_URL", "")
	_, err = LoadFile()
	require.ErrorContains(t, err, "PUBLIC_BASE_URL")
	t.Setenv("PUBLIC_BASE_URL", "https://example.test")
	cfg, err = LoadFile()
	require.NoError(t, err)
	require.Equal(t, "http://collaboration:4016", cfg.CollabInternalURL)
	require.Equal(t, "https://example.test", cfg.PublicFileOrigin)
	t.Run("UPLOAD_PUBLIC_KEYS", func(t *testing.T) {
		for _, value := range []string{"", `{}`, `{"fixture":"bad"}`, `{"":"YQ=="}`} {
			t.Setenv("UPLOAD_PUBLIC_KEYS", value)
			_, err := LoadFile()
			require.ErrorContains(t, err, "UPLOAD_PUBLIC_KEYS")
		}
	})
	for _, name := range []string{"CORE_INTERNAL_URL", "FILE_CACHE_DIR", "FILE_CACHE_BYTES", "FILE_PORT", "FILE_UPLOAD_STALL_TIMEOUT", "FILE_REPLICA_INTERVAL", "DATABASE_URL", "COLLAB_INTERNAL_URL"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "invalid")
			if name == "CORE_INTERNAL_URL" || name == "DATABASE_URL" {
				t.Setenv(name, "")
			}
			_, err := LoadFile()
			require.ErrorContains(t, err, name)
		})
	}
}

// TestFileDeploymentIgnoresRemovedLimitKeys: a deployment file still naming a removed limit starts, and the key is
// recorded for the service to warn about once.
func TestFileDeploymentIgnoresRemovedLimitKeys(t *testing.T) {
	for _, key := range []string{"file_core_timeout", "max_upload_size", "wopi_max_lock_lifetime", "wopi_preview_render_queue_capacity"} {
		t.Run(key, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "alkemio.yml")
			require.NoError(t, os.WriteFile(path, []byte("file:\n  "+key+": 1\n"), 0o600))
			t.Setenv("ALKEMIO_CONFIG_PATH", path)
			inputs, err := OpenInputs("file")
			require.NoError(t, err)
			require.Equal(t, []string{key}, inputs.UnknownSettings().Keys)
		})
	}
}
