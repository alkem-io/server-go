package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A 32-byte hex key satisfies the decode-length gate.
const testKey = "0000000000000000000000000000000000000000000000000000000000000000"

func TestCoreStartupGates(t *testing.T) {
	for _, tc := range []struct {
		name, setting, value, wantErr string
		production                    bool
	}{
		{name: "dev cookie"},
		{name: "production needs secure cookie", production: true, wantErr: "OIDC_SESSION_COOKIE_SECURE"},
		{name: "production secure cookie", setting: "OIDC_SESSION_COOKIE_SECURE", value: "true", production: true},
		{name: "non-interactive login refused", setting: "ENABLE_NON_INTERACTIVE_LOGIN", value: "true", production: true, wantErr: "non-interactive login"},
		{name: "short session key", setting: "SESSION_SIGNING_KEY", value: "deadbeef", wantErr: "SESSION_SIGNING_KEY"},
		{name: "short Matrix key", setting: "MATRIX_SYNC_TOKEN_KEY", value: "deadbeef", wantErr: "MATRIX_SYNC_TOKEN_KEY"},
		{name: "missing long-poll cap", setting: "MATRIX_SYNC_MAX_WAIT", wantErr: "MATRIX_SYNC_MAX_WAIT"},
		{name: "negative long-poll cap", setting: "MATRIX_SYNC_MAX_WAIT", value: "-1s", wantErr: "MATRIX_SYNC_MAX_WAIT"},
		{name: "shorter long-poll cap", setting: "MATRIX_SYNC_MAX_WAIT", value: "25s"},
		{name: "missing Matrix poll interval", setting: "MATRIX_SYNC_POLL", wantErr: "MATRIX_SYNC_POLL"},
		{name: "Matrix poll equal to the cap", setting: "MATRIX_SYNC_POLL", value: "30s", wantErr: "MATRIX_SYNC_POLL"},
		{name: "missing Matrix typing horizon", setting: "MATRIX_SYNC_TYPING_HORIZON", wantErr: "MATRIX_SYNC_TYPING_HORIZON"},
		{name: "missing OIDC timeout", setting: "OIDC_HTTP_TIMEOUT", wantErr: "OIDC_HTTP_TIMEOUT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spacesCoreEnvironment(t)
			matrixEnvironment(t)
			t.Setenv("OIDC_SESSION_COOKIE_SECURE", "false")
			if tc.production {
				t.Setenv("ENVIRONMENT", "production")
			}
			if tc.setting != "" {
				t.Setenv(tc.setting, tc.value)
			}
			_, err := LoadCore()
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}
