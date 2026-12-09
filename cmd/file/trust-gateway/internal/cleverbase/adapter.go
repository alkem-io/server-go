//go:build vips

// Package cleverbase adapts the cgo Go binding to the flow.SDK interface (so the flow package stays
// cgo-free and unit-testable). It re-implements no protocol or crypto; all of that remains in the
// released SDK binding. See docs/trust-gateway-api.md for the gateway boundary.
package cleverbase

import (
	"crypto/rand"
	"fmt"
	"time"

	bindings "github.com/alkem-io/cleverbase-sdk/bindings/go"
	"github.com/fxamacker/cbor/v2"

	"github.com/alkem-io/server-go/cmd/file/trust-gateway/internal/config"
	"github.com/alkem-io/server-go/cmd/file/trust-gateway/internal/flow"
)

// Adapter wraps the binding with a fixed trust-service config.
type Adapter struct {
	cfg bindings.Config
}

// New builds an adapter from the run profile.
func New(p *config.Profile) *Adapter {
	return &Adapter{cfg: bindings.Config{
		Environment:  p.Environment,
		CscAPI:       p.CSCAPI,
		ClientID:     p.ClientID,
		ClientSecret: p.ClientSecret,
		RedirectURI:  p.RedirectURI,
		// UpstreamBaseURL is the SDK's endpoint selector. It is deliberately distinct from the
		// gateway's fixture-only BASE_URL/PUBLIC_BASE_URL rewrite pair.
		UpstreamBaseURL: p.SDKUpstreamBaseURL,
		TsaURL:          p.TSAURL,
		TsaAuth:         p.TSAAuth,
		TsaPolicy:       p.TSAPolicy,
	}}
}

// Validate checks the fixed SDK configuration without starting a signing session. The binding is
// the single source of truth for these rules; the gateway adds no parallel validation here.
func (a *Adapter) Validate() error { return a.cfg.Validate() }

func now() int64 { return time.Now().Unix() }

// randRead is the entropy source, indirected so tests can exercise the RNG-failure path. It defaults
// to crypto/rand.Reader.
var randRead = rand.Read

// entropy draws 16 bytes of per-call randomness for the signing flow. A failed RNG read MUST fail
// the request: returning zeroed "entropy" would feed predictable bytes into BeginSigning/Resume* (a
// degraded RNG must never silently produce signatures with guessable nonces).
func entropy() ([]byte, error) {
	b := make([]byte, 16)
	if _, err := randRead(b); err != nil {
		return nil, fmt.Errorf("generate signing entropy: %w", err)
	}
	return b, nil
}

func toResult(s *bindings.Session) flow.Result {
	return flow.Result{Handle: []byte(s.Handle), Step: s.Step}
}

func toBindingOptions(opts *flow.Options) *bindings.RequestOptions {
	if opts == nil || opts.ExpectedSignerValue == "" {
		return nil
	}
	return &bindings.RequestOptions{ExpectedSigner: &bindings.ExpectedSigner{
		MatchOn: opts.ExpectedSignerMatchOn,
		Value:   opts.ExpectedSignerValue,
	}}
}

func toVerification(result *bindings.PDFVerification) flow.PDFVerification {
	verification := flow.PDFVerification{
		Integrity: result.Integrity,
		Profile:   result.Profile,
		// Always emit a JSON array. The reason strings themselves pass through verbatim from the SDK.
		Reasons: append([]string{}, result.Reasons...),
	}
	if result.Signer != nil {
		verification.Signer = &flow.PDFSigner{Serial: result.Signer.Serial, CN: result.Signer.CN}
	}
	return verification
}

// VerifyPDF returns the binding's stateless PDF integrity verdict.
func (*Adapter) VerifyPDF(document []byte) (flow.PDFVerification, error) {
	result, err := bindings.VerifyPDF(document)
	if err != nil {
		return flow.PDFVerification{}, err
	}
	return toVerification(result), nil
}

// Begin starts a signing session.
func (a *Adapter) Begin(document []byte, conformance string, opts *flow.Options) (flow.Result, error) {
	if err := opts.Validate(); err != nil {
		return flow.Result{}, err
	}
	ent, err := entropy()
	if err != nil {
		return flow.Result{}, err
	}
	s, err := bindings.BeginSigning(document, a.cfg, conformance, toBindingOptions(opts), now(), ent)
	if err != nil {
		return flow.Result{}, err
	}
	return toResult(s), nil
}

// ResumeRedirect advances after a redirect return with code+state.
func (*Adapter) ResumeRedirect(handle []byte, code, state string) (flow.Result, error) {
	ent, err := entropy()
	if err != nil {
		return flow.Result{}, err
	}
	s, err := bindings.ResumeRedirect(cbor.RawMessage(handle), code, state, now(), ent)
	if err != nil {
		return flow.Result{}, err
	}
	return toResult(s), nil
}

// ResumeRedirectError advances after a redirect return carrying an OAuth error.
func (*Adapter) ResumeRedirectError(handle []byte, oauthError, state string) (flow.Result, error) {
	ent, err := entropy()
	if err != nil {
		return flow.Result{}, err
	}
	s, err := bindings.ResumeRedirectError(cbor.RawMessage(handle), oauthError, state, now(), ent)
	if err != nil {
		return flow.Result{}, err
	}
	return toResult(s), nil
}

// ResumeHTTP advances after performing an HTTP effect.
func (*Adapter) ResumeHTTP(handle []byte, status int, body []byte) (flow.Result, error) {
	ent, err := entropy()
	if err != nil {
		return flow.Result{}, err
	}
	s, err := bindings.ResumeHTTP(cbor.RawMessage(handle), status, body, now(), ent)
	if err != nil {
		return flow.Result{}, err
	}
	return toResult(s), nil
}
