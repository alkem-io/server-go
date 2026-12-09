package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBootstrapDeploymentConfig(t *testing.T) {
	t.Setenv("FILE_STORAGE_CONFIG", "")
	t.Setenv("BOOTSTRAP_EXTRA_USERS_CONFIG", "")
	var cfg Bootstrap
	require.NoError(t, loadBootstrap(&cfg, false, &Inputs{}))
	require.Empty(t, cfg.StorageTargets)
	require.Empty(t, cfg.ExtraUsers)

	dir := t.TempDir()
	storage := filepath.Join(dir, "storage.json")
	users := filepath.Join(dir, "users.json")
	require.NoError(t, os.WriteFile(storage, []byte(`[{"name":"dev","kind":"fs","endpoint":"/storage"}]`), 0600))
	require.NoError(t, os.WriteFile(users, []byte(`[{"email":"dev@example.test","first_name":"Dev","last_name":"User","display_name":"Dev User","platform_roles":["roles-admin"]}]`), 0600))
	t.Setenv("FILE_STORAGE_CONFIG", storage)
	t.Setenv("BOOTSTRAP_EXTRA_USERS_CONFIG", users)
	require.NoError(t, loadBootstrap(&cfg, false, &Inputs{}))
	require.Equal(t, []BootstrapStorageTarget{{Name: "dev", Kind: "fs", Endpoint: "/storage"}}, cfg.StorageTargets)
	require.Equal(t, []BootstrapUser{{Email: "dev@example.test", FirstName: "Dev", LastName: "User",
		DisplayName: "Dev User", PlatformRoles: []string{"roles-admin"}}}, cfg.ExtraUsers)
	require.ErrorContains(t, loadBootstrap(&cfg, true, &Inputs{}), "development users in production")
	t.Setenv("BOOTSTRAP_EXTRA_USERS_CONFIG", dir)
	require.ErrorContains(t, loadBootstrap(&cfg, false, &Inputs{}), "BOOTSTRAP_EXTRA_USERS_CONFIG")
	t.Setenv("BOOTSTRAP_EXTRA_USERS_CONFIG", "")
	require.NoError(t, os.WriteFile(storage, []byte("null"), 0600))
	require.ErrorContains(t, loadBootstrap(&cfg, false, &Inputs{}), "must contain a JSON array")
}
