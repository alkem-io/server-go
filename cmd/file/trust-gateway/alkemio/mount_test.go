//go:build vips

package alkemio_test

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/file/trust-gateway/alkemio"
	"github.com/alkem-io/server-go/internal/config"
)

func settings(values map[string]string) config.Trust {
	return config.Trust{Present: len(values) > 0, Lookup: func(key string) string { return values[key] }, Err: func() error { return nil },
		SecretBox: func() (config.SecretBox, error) { return testKeys(7), nil }}
}

// The quickstart's dev settings (legacy's quickstart-services.yml:56-69).
var dev = map[string]string{"TRUST_GATEWAY_MODE": "fixtures", "TRUST_GATEWAY_ENV": "acceptance", "TRUST_GATEWAY_CSC_API": "v1_rsa",
	"TRUST_GATEWAY_CLIENT_ID": "trust-gateway-fixtures", "TRUST_GATEWAY_CLIENT_SECRET": "fixtures",
	"TRUST_GATEWAY_REDIRECT_URI": "http://localhost:3080/oauth/cleverbase/callback",
	"TRUST_GATEWAY_RETURN_URL":   "http://localhost:3080/api/public/rest/content-signing/complete", "TRUST_GATEWAY_SESSION_TTL": "15m",
	"TRUST_GATEWAY_BASE_URL": "http://cleverbase-refmock:9000", "TRUST_GATEWAY_PUBLIC_BASE_URL": "http://localhost:9000",
	"TRUST_GATEWAY_TSA_URL": "http://cleverbase-refmock:9000/tsr", "TRUST_GATEWAY_AUTH_DISABLED": "true"}

func TestATaggedBuildMountsTheGatewayOnlyWithItsSettings(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	handler, err := alkemio.Mount(settings(nil), &alkemio.Store{}, logger)
	require.NoError(t, err)
	require.Nil(t, handler, "no setting: no signer, no trust route")

	_, err = alkemio.Mount(settings(map[string]string{"TRUST_GATEWAY_MODE": "live"}), &alkemio.Store{}, logger)
	require.Error(t, err, "settings present but invalid refuse startup")
	keyed := map[string]string{"TRUST_GATEWAY_API_KEY": "key"}
	for key, value := range dev {
		if key != "TRUST_GATEWAY_AUTH_DISABLED" {
			keyed[key] = value
		}
	}
	_, err = alkemio.Mount(settings(keyed), &alkemio.Store{}, logger)
	require.ErrorContains(t, err, "TRUST_GATEWAY_AUTH_DISABLED", "no key between core and cmd/file")

	handler, err = alkemio.Mount(settings(dev), &alkemio.Store{}, logger)
	require.NoError(t, err)
	require.NotNil(t, handler)
	status := httptest.NewRecorder()
	handler.ServeHTTP(status, httptest.NewRequest(http.MethodGet, alkemio.CallbackPath, nil))
	require.Equal(t, http.StatusBadRequest, status.Code, "the gateway answers with no Authorization header (its in-cluster mode)")

	keyless := settings(dev)
	keyless.SecretBox = func() (config.SecretBox, error) { return config.SecretBox{}, errors.New("no keys") }
	_, err = alkemio.Mount(keyless, &alkemio.Store{}, logger)
	require.ErrorContains(t, err, "session keys", "a signer without keys to seal its sessions refuses startup")
}
