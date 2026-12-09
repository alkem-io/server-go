//go:build vips

package cleverbase

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	bindings "github.com/alkem-io/cleverbase-sdk/bindings/go"

	"github.com/alkem-io/server-go/cmd/file/trust-gateway/internal/config"
	"github.com/alkem-io/server-go/cmd/file/trust-gateway/internal/flow"
)

// TestEntropyFailureFailsEveryEntryPoint proves a degraded RNG fails the request on every flow entry
// point instead of signing with predictable (zeroed) entropy: each Adapter method must surface the
// error and must NOT reach the binding. Without this, a failed crypto/rand.Read would feed all-zero
// "entropy" into BeginSigning/Resume*.
func TestEntropyFailureFailsEveryEntryPoint(t *testing.T) {
	rngErr := errors.New("rng unavailable")
	orig := randRead
	randRead = func([]byte) (int, error) { return 0, rngErr }
	t.Cleanup(func() { randRead = orig })

	a := New(&config.Profile{Mode: config.ModeFixtures, Environment: "acceptance", CSCAPI: "v1_rsa",
		ClientID: "x", ClientSecret: "y", RedirectURI: "http://app/cb", UpstreamBaseURL: "http://mock:9000"})

	checks := map[string]func() (flow.Result, error){
		"Begin":               func() (flow.Result, error) { return a.Begin([]byte("%PDF"), "B-B", nil) },
		"ResumeRedirect":      func() (flow.Result, error) { return a.ResumeRedirect([]byte("h"), "c", "s") },
		"ResumeRedirectError": func() (flow.Result, error) { return a.ResumeRedirectError([]byte("h"), "e", "s") },
		"ResumeHTTP":          func() (flow.Result, error) { return a.ResumeHTTP([]byte("h"), 200, []byte("{}")) },
	}
	for name, call := range checks {
		_, err := call()
		if !errors.Is(err, rngErr) {
			t.Fatalf("%s: expected the RNG error to propagate, got %v", name, err)
		}
	}
}

// TestAdapterBeginAndResumeGlue exercises the cgo adapter: a real begin (which produces the service
// authorization redirect) plus the resume wrappers. The resume results are not asserted — the point
// is to cover the thin glue that converts binding sessions to flow.Result. The black-box E2E added
// in the next delivery slice will validate the full journey against the published mock image.
func TestAdapterBeginAndResumeGlue(t *testing.T) { //nolint:gocyclo // One linear adapter journey covers every FFI entry point.
	sample, err := os.ReadFile(filepath.Join("testdata", "sample.pdf"))
	if err != nil {
		t.Fatalf("read sample: %v", err)
	}
	p := &config.Profile{
		Mode: config.ModeFixtures, Environment: "acceptance", CSCAPI: "v1_rsa",
		ClientID: "trust-gateway-fixtures", ClientSecret: "fixtures", RedirectURI: "http://app/cb",
		UpstreamBaseURL: "http://mock:9000",
	}
	a := New(p)

	res, err := a.Begin(sample, "B-B", nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if res.Step["kind"] != "redirect" {
		t.Fatalf("expected a redirect step, got %v", res.Step["kind"])
	}
	state, ok := res.Step["state"].(string)
	if !ok || state == "" {
		t.Fatalf("redirect step has no usable state, resume paths would not be exercised: %v", res.Step)
	}

	// Begin with the expected-signer option (covers the opts path).
	if _, err := a.Begin(sample, "B-B", &flow.Options{ExpectedSignerMatchOn: "certificate_serial_number", ExpectedSignerValue: "X"}); err != nil {
		t.Fatalf("begin with opts: %v", err)
	}

	garbage := []byte("not-a-handle")

	// ResumeRedirect — success advances to the token effect; a bad handle errors.
	r2, err := a.ResumeRedirect(res.Handle, "svc", state)
	if err != nil {
		t.Fatalf("resume redirect: %v", err)
	}
	if _, err := a.ResumeRedirect(garbage, "x", "y"); err == nil {
		t.Fatal("resume redirect with garbage handle should error")
	}

	// ResumeHTTP — feed the token response (success); a bad handle errors.
	if _, err := a.ResumeHTTP(r2.Handle, 200, []byte(`{"access_token":"bearer","token_type":"Bearer"}`)); err != nil {
		t.Fatalf("resume http: %v", err)
	}
	if _, err := a.ResumeHTTP(garbage, 200, []byte("{}")); err == nil {
		t.Fatal("resume http with garbage handle should error")
	}

	// ResumeRedirectError — a decline on a fresh session (success); a bad handle errors.
	fresh, err := a.Begin(sample, "B-B", nil)
	if err != nil {
		t.Fatalf("fresh begin: %v", err)
	}
	freshState, ok := fresh.Step["state"].(string)
	if !ok || freshState == "" {
		t.Fatalf("fresh redirect step has no usable state: %v", fresh.Step)
	}
	if _, err := a.ResumeRedirectError(fresh.Handle, "access_denied", freshState); err != nil {
		t.Fatalf("resume redirect error: %v", err)
	}
	if _, err := a.ResumeRedirectError(garbage, "x", "y"); err == nil {
		t.Fatal("resume redirect error with garbage handle should error")
	}
}

func TestAdapterRejectsIncompleteExpectedSigner(t *testing.T) {
	sample, err := os.ReadFile(filepath.Join("testdata", "sample.pdf"))
	if err != nil {
		t.Fatalf("read sample: %v", err)
	}
	a := New(&config.Profile{
		Environment: "acceptance", CSCAPI: "v1_rsa", ClientID: "client", ClientSecret: "secret",
		RedirectURI: "http://app/cb",
	})
	for _, options := range []*flow.Options{
		{ExpectedSignerMatchOn: "certificate_serial_number"},
		{ExpectedSignerValue: "PNONL-123"},
	} {
		if _, err := a.Begin(sample, "B-B", options); err == nil {
			t.Fatalf("Begin() accepted incomplete expected signer: %+v", options)
		}
	}
}

func TestToBindingOptions(t *testing.T) {
	tests := []struct {
		name  string
		input *flow.Options
		want  *bindings.RequestOptions
	}{
		{name: "nil", input: nil, want: nil},
		{name: "empty", input: &flow.Options{}, want: nil},
		{
			name: "expected signer",
			input: &flow.Options{
				ExpectedSignerMatchOn: "certificate_serial_number",
				ExpectedSignerValue:   "PNONL-123",
			},
			want: &bindings.RequestOptions{ExpectedSigner: &bindings.ExpectedSigner{
				MatchOn: "certificate_serial_number",
				Value:   "PNONL-123",
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := toBindingOptions(tt.input); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("toBindingOptions() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestNewForwardsSDKUpstreamBaseURL(t *testing.T) {
	const stubURL = "https://trust-driver-stub-hash-signing.cleverbase.com"
	adapter := New(&config.Profile{SDKUpstreamBaseURL: stubURL})
	if adapter.cfg.UpstreamBaseURL != stubURL {
		t.Fatalf("binding UpstreamBaseURL = %q, want %q", adapter.cfg.UpstreamBaseURL, stubURL)
	}
}

func TestNewForwardsUanatacaTSAConfigurationVerbatim(t *testing.T) {
	const (
		tsaURL    = "https://tsa.sandbox.uanataca.com/tsa/tss03"
		tsaAuth   = "Basic dXNlcjpwYXNzd29yZA=="
		tsaPolicy = "0.4.0.2023.1.1"
	)
	adapter := New(&config.Profile{TSAURL: tsaURL, TSAAuth: tsaAuth, TSAPolicy: tsaPolicy})
	if adapter.cfg.TsaURL != tsaURL || adapter.cfg.TsaAuth != tsaAuth || adapter.cfg.TsaPolicy != tsaPolicy {
		t.Fatalf("binding TSA config = {%q, %q, %q}, want {%q, %q, %q}",
			adapter.cfg.TsaURL, adapter.cfg.TsaAuth, adapter.cfg.TsaPolicy,
			tsaURL, tsaAuth, tsaPolicy)
	}
}

func TestAdapterValidateRejectsInvalidSDKConfiguration(t *testing.T) {
	adapter := New(&config.Profile{
		Environment: "acceptance", CSCAPI: "v1_rsa", ClientID: "client", ClientSecret: "secret",
		RedirectURI: "http://localhost:3000/oauth/cleverbase/callback",
		// Gateway policy permits overrides outside production; the SDK owns the stricter endpoint
		// rule and must reject non-HTTPS, non-loopback upstreams before the gateway listens.
		SDKUpstreamBaseURL: "http://example.com",
	})
	if err := adapter.Validate(); err == nil {
		t.Fatal("Validate() accepted a non-HTTPS, non-loopback SDK upstream")
	}
}

func TestAdapterVerifyPDFPassesThroughTheSDKVerdict(t *testing.T) {
	adapter := New(&config.Profile{})
	verdict, err := adapter.VerifyPDF([]byte("not a PDF"))
	if err != nil {
		t.Fatalf("VerifyPDF() error = %v", err)
	}
	if verdict.Integrity || verdict.Profile != nil || verdict.Signer != nil ||
		!reflect.DeepEqual(verdict.Reasons, []string{"not_pdf"}) {
		t.Fatalf("VerifyPDF() = %#v, want not_pdf integrity verdict", verdict)
	}
}

func TestToVerificationPreservesSDKValues(t *testing.T) {
	profile := "B-T"
	want := flow.PDFVerification{
		Integrity: true,
		Profile:   &profile,
		Signer:    &flow.PDFSigner{Serial: "07FB", CN: "Jane Doe"},
		Reasons:   []string{},
	}
	got := toVerification(&bindings.PDFVerification{
		Integrity: true,
		Profile:   &profile,
		Signer:    &bindings.PDFSigner{Serial: "07FB", CN: "Jane Doe"},
		Reasons:   nil,
	})
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("toVerification() = %#v, want %#v", got, want)
	}
}
