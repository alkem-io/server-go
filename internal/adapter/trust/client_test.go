package trust_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/trust"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestStartPreservesPDFSigningRefusals(t *testing.T) {
	for _, code := range []app.PDFSigningRefusal{app.PDFCertifiedNoChanges, app.PDFCosigningNotAvailable} {
		t.Run(string(code), func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"code":"` + string(code) + `","message":"File refusal"}`))
			}))
			server.Config.Protocols = new(http.Protocols)
			server.Config.Protocols.SetUnencryptedHTTP2(true)
			server.Start()
			defer server.Close()

			_, err := trust.New(server.URL).Start(t.Context(), uuid.New(), app.SigningStart{})
			require.ErrorIs(t, err, code)
			require.ErrorIs(t, err, app.ErrValidation)
		})
	}
}

// TestVerifyFailsWithoutAReachableGateway: a malformed origin never sends, and an unreachable gateway is UNAVAILABLE; the
// gateway's answers are witnessed through core's verifyAttestation (cmd/core/signing_test.go).
func TestVerifyFailsWithoutAReachableGateway(t *testing.T) {
	_, _, err := trust.New("http://bad\x7fhost").Verify(t.Context(), uuid.New())
	require.Error(t, err)
	_, _, err = trust.New("http://127.0.0.1:1").Verify(t.Context(), uuid.New())
	require.ErrorIs(t, err, domain.ErrUnavailable)
}
