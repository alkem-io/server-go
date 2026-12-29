package collabora

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

const testDiscoveryXML = `<?xml version="1.0" encoding="utf-8"?>
<wopi-discovery>
  <net-zone name="external-https">
    <app name="Word" favIconUrl="https://collabora/favicon.ico">
      <action name="edit" ext="docx" urlsrc="https://collabora/edit?WOPISrc="/>
      <action name="view" ext="docx" urlsrc="https://collabora/view?WOPISrc="/>
    </app>
    <app name="Calc">
      <action name="edit" ext="xlsx" urlsrc="https://collabora/edit?WOPISrc="/>
    </app>
  </net-zone>
  <proof-key modulus="abc" exponent="def" oldmodulus="old-abc" oldexponent="old-def"/>
</wopi-discovery>`

func TestDiscoveryClient_FetchDiscovery_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hosting/discovery" {
			t.Errorf("path = %q, want /hosting/discovery", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(testDiscoveryXML))
	}))
	defer srv.Close()

	client := NewDiscoveryClient(srv.URL)
	data, err := client.FetchDiscovery(context.Background())
	if err != nil {
		t.Fatalf("error: %v", err)
	}

	if len(data.Actions) != 3 {
		t.Fatalf("expected 3 actions, got %d", len(data.Actions))
	}

	// Check first action
	if data.Actions[0].App != "Word" || data.Actions[0].Ext != "docx" || data.Actions[0].Name != "edit" {
		t.Errorf("action[0] = %+v", data.Actions[0])
	}

	// Check proof keys
	if data.ProofKey.Modulus != "abc" {
		t.Errorf("Modulus = %q", data.ProofKey.Modulus)
	}
	if data.ProofKey.OldModulus != "old-abc" {
		t.Errorf("OldModulus = %q", data.ProofKey.OldModulus)
	}
}

func TestDiscoveryClient_FetchDiscovery_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	client := NewDiscoveryClient(srv.URL)
	_, err := client.FetchDiscovery(context.Background())
	if err == nil {
		t.Error("expected error for 500 response")
	}
}

func TestDiscoveryClient_FetchDiscovery_InvalidXML(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("not xml"))
	}))
	defer srv.Close()

	client := NewDiscoveryClient(srv.URL)
	_, err := client.FetchDiscovery(context.Background())
	if err == nil {
		t.Error("expected error for invalid XML")
	}
}

func TestDiscoveryClient_FetchDiscovery_Unreachable(t *testing.T) {
	client := NewDiscoveryClient("http://127.0.0.1:1") // nothing listening
	_, err := client.FetchDiscovery(context.Background())
	if err == nil {
		t.Error("expected error for unreachable server")
	}
}

// A reverse proxy can return 200 with a placeholder page (well-formed XML/HTML
// but NOT a <wopi-discovery> root) while coolwsd is still warming up. That must
// count as unreachable — a 2xx alone is not "serving WOPI" (clarification).
func TestDiscoveryClient_FetchDiscovery_PlaceholderBody_Unreachable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<html><body>default site</body></html>`))
	}))
	defer srv.Close()

	client := NewDiscoveryClient(srv.URL)
	if _, err := client.FetchDiscovery(context.Background()); err == nil {
		t.Error("expected error: a 200 with a non-wopi-discovery body must be treated as unreachable")
	}
}

// A discovery document above the removed 1 MiB read cap is read whole and parsed.
func TestDiscoveryClient_FetchDiscovery_LargeDocument(t *testing.T) {
	padding := "<!--" + string(bytes.Repeat([]byte("A"), 2<<20)) + "-->"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(testDiscoveryXML + padding))
	}))
	defer srv.Close()

	data, err := NewDiscoveryClient(srv.URL).FetchDiscovery(context.Background())
	if err != nil {
		t.Fatalf("a 2 MiB discovery document must parse: %v", err)
	}
	if len(data.Actions) != 3 || data.ProofKey.Modulus != "abc" {
		t.Errorf("parsed discovery = %+v", data)
	}
}

// A Collabora that never finishes its answer holds the fetch until the caller's own deadline, not a private one.
func TestDiscoveryClient_FetchDiscovery_CallerDeadline(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-release // hold the connection open; never send EOF
	}))
	// close(release) must run before srv.Close(), which waits for the parked handler.
	defer srv.Close()
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := NewDiscoveryClient(srv.URL).FetchDiscovery(ctx); err == nil || ctx.Err() == nil {
		t.Fatalf("FetchDiscovery error = %v (caller context %v), want it ended by the caller's deadline", err, ctx.Err())
	}
}
