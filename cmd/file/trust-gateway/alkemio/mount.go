//go:build vips

package alkemio

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/cmd/file/trust-gateway/internal/cleverbase"
	"github.com/alkem-io/server-go/cmd/file/trust-gateway/internal/config"
	"github.com/alkem-io/server-go/cmd/file/trust-gateway/internal/flow"
	"github.com/alkem-io/server-go/cmd/file/trust-gateway/internal/httpapi"
	"github.com/alkem-io/server-go/cmd/file/trust-gateway/internal/upstream"
	"github.com/alkem-io/server-go/internal/app"
	internalconfig "github.com/alkem-io/server-go/internal/config"
)

// Mount builds the gateway as its imported cmd/server did (cmd/server/main.go:61-94 at v0.2.2), over the given session store;
// nil when the deployment has no signer, an error when settings are present but invalid.
func Mount(trust internalconfig.Trust, store *Store, logger *slog.Logger) (*Signer, error) {
	if !trust.Present {
		return nil, nil
	}
	config.Getenv = trust.Lookup
	p, err := config.Load()
	if err = errors.Join(err, trust.Err()); err != nil { // an input Lookup could not read refuses startup too
		return nil, fmt.Errorf("trust gateway config: %w", err)
	}
	sdk := cleverbase.New(p)
	if err := sdk.Validate(); err != nil {
		return nil, fmt.Errorf("trust gateway SDK config: %w", err)
	}
	if p.AuthEnabled { // no key between core and cmd/file; the gateway's own middleware stays unchanged
		return nil, errors.New("trust gateway: set TRUST_GATEWAY_AUTH_DISABLED=true and no API key, its in-cluster mode")
	}
	if store.Keys, err = trust.SecretBox(); err != nil {
		return nil, fmt.Errorf("trust gateway session keys: %w", err)
	}
	if p.SDKUpstreamBaseURL != "" {
		logger.Warn("Cleverbase upstream endpoint is overridden; production use is refused", "environment", p.Environment)
	}
	var internalRewrite, publicRewrite string
	if p.Mode == config.ModeFixtures {
		internalRewrite, publicRewrite = p.UpstreamBaseURL, p.PublicUpstreamBaseURL
	}
	engine := &flow.Engine{SDK: sdk, Up: upstream.New(internalRewrite), Store: store, Log: logger, TTL: p.SessionTTL,
		RedirectRewrite: upstream.New(publicRewrite).Rewrite}
	handler := (&httpapi.Service{Engine: engine, Store: store, Profile: p, Log: logger}).Handler()
	signer := &Signer{Handler: handler,
		Start: func(start app.SigningStart, preview uuid.UUID, pdf []byte) (string, time.Time, error) {
			return engine.Begin(rand.Text(), pdf, "B-T", fmt.Sprintf("%s.%s.%x.%s", start.Attestation, preview, sha256.Sum256(pdf), start.Page),
				&flow.Options{ExpectedSignerMatchOn: "cleverbase_subject", ExpectedSignerValue: start.Signer})
		},
		Verify: func(pdf []byte) (bool, []string, error) {
			answer, err := sdk.VerifyPDF(pdf)
			return answer.Integrity, answer.Reasons, err
		}}
	if p.ReturnURL == nil { // no redirect to land
		return signer, nil
	}
	signer.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(&landing{ResponseWriter: w, returnURL: p.ReturnURL}, r)
	})
	return signer, nil
}

// landing lands the gateway's final redirect to its one configured return URL on the document's page, which its client
// state carries (clientState): <origin><page>?signingAttemptId=<attestation>. Every other answer is the gateway's own; a page that is no
// local path is refused.
type landing struct {
	http.ResponseWriter
	returnURL *url.URL
}

func (l *landing) WriteHeader(code int) {
	target, err := url.Parse(l.Header().Get("Location"))
	if code == http.StatusFound && err == nil && target.Scheme == l.returnURL.Scheme && target.Host == l.returnURL.Host && target.Path == l.returnURL.Path {
		state, err := parseClientState(target.Query().Get("clientState"))
		if err != nil || !strings.HasPrefix(state.page, "/") || strings.HasPrefix(state.page, "//") || strings.ContainsAny(state.page, "?#\\") {
			l.Header().Del("Location")
			l.ResponseWriter.WriteHeader(http.StatusInternalServerError)
			return
		}
		landed := url.URL{Scheme: target.Scheme, Host: target.Host}
		l.Header().Set("Location", landed.String()+state.page+"?signingAttemptId="+state.attestation.String())
	}
	l.ResponseWriter.WriteHeader(code)
}
