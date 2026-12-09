package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFileStorageCredentialsAreExplicitOnly(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "must-not-be-used")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "must-not-be-used")
	t.Setenv("FILE_STORAGE_CREDENTIALS", "")
	credentials, err := LoadFileStorageCredentials()
	require.NoError(t, err)
	require.Empty(t, credentials)
	t.Setenv("FILE_STORAGE_CREDENTIALS", `{"remote":{"access_key":"named","secret_key":"secret","region":"eu-west-1"}}`)
	credentials, err = LoadFileStorageCredentials()
	require.NoError(t, err)
	require.Equal(t, "named", credentials["remote"].AccessKey)
	require.Equal(t, "eu-west-1", credentials["remote"].Region)
	for _, raw := range []string{`null`, `[]`, `{"remote":"secret-input"}`, `secret-input`} {
		t.Setenv("FILE_STORAGE_CREDENTIALS", raw)
		_, err = LoadFileStorageCredentials()
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret-input")
	}
}
