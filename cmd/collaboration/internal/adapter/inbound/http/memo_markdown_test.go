package http

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/service"
)

const memoFixtureID = "bd9c8903-ab3e-49ae-8f47-bb42f2883d37"
const memoFixturePath = "/internal/memos/" + memoFixtureID + "/markdown"

func TestMemoMarkdownHTTPContract(t *testing.T) {
	for _, tt := range []struct {
		name, id, markdown string
		err                error
		status, calls      int
	}{
		{"saved", memoFixtureID, "# Saved\n", nil, 200, 1},
		{"empty", memoFixtureID, "", nil, 200, 1},
		{"bad ID", "bad", "", nil, 400, 0},
		{"nil ID", "00000000-0000-0000-0000-000000000000", "", nil, 400, 0},
		{"not a memo", memoFixtureID, "", model.ErrNotFound, 404, 1},
		{"bad checkpoint", memoFixtureID, "secret text", fmt.Errorf("secret pointer: %w", service.ErrSavedContent), 502, 1},
		{"unreachable", memoFixtureID, "secret text", errors.New("secret upstream"), 503, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			router := NewMemoMarkdownRouter(func(ctx context.Context, id model.DocumentID) (string, error) {
				calls++
				// The request carries no deadline, and the route adds none of its own.
				if _, ok := ctx.Deadline(); ok || id != memoFixtureID {
					t.Fatalf("reader: id=%s or a private deadline", id)
				}
				return tt.markdown, tt.err
			})
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/internal/memos/"+tt.id+"/markdown", nil))
			if resp.Code != tt.status || calls != tt.calls || resp.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d reader calls=%d Cache-Control=%q; want %d, %d, no-store", resp.Code, calls, resp.Header().Get("Cache-Control"), tt.status, tt.calls)
			}
			if tt.status == 200 {
				if resp.Body.String() != tt.markdown || resp.Header().Get("Content-Type") != "text/markdown; charset=utf-8" {
					t.Fatalf("unexpected markdown response %v %q", resp.Header(), resp.Body.String())
				}
			} else if strings.Contains(resp.Body.String(), "secret") {
				t.Fatalf("private content or error detail leaked: %q", resp.Body.String())
			}
		})
	}
}

func TestMemoMarkdownPublicRouterNeverReachesPrivateReader(t *testing.T) {
	public := newTestRouter(t)
	resp := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, memoFixturePath, nil)
	request.Header.Set("X-Alkemio-Actor-Id", memoFixtureID)
	public.ServeHTTP(resp, request)
	if resp.Code != http.StatusNotFound {
		t.Fatalf("memo path on the public mux returned %d", resp.Code)
	}
}

// TestMemoMarkdownConcurrencyAndCancellation: there is no cap on concurrent saved
// reads. Twenty readers run at once — each waits until all twenty have started —
// and every one answers 200; a cancelled caller's read ends with its request.
func TestMemoMarkdownConcurrencyAndCancellation(t *testing.T) {
	const readers = 20
	var arrived sync.WaitGroup
	arrived.Add(readers)
	all := make(chan struct{})
	go func() { arrived.Wait(); close(all) }()
	router := NewMemoMarkdownRouter(func(ctx context.Context, _ model.DocumentID) (string, error) {
		if ctx.Value(cancelledRead{}) != nil {
			<-ctx.Done()
			return "", ctx.Err()
		}
		arrived.Done()
		select {
		case <-all:
			return "# Saved\n", nil
		case <-time.After(5 * time.Second):
			return "", errors.New("the readers did not run concurrently")
		}
	})
	codes := make(chan int, readers)
	for range readers {
		go func() {
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, memoFixturePath, nil))
			codes <- resp.Code
		}()
	}
	for range readers {
		if code := <-codes; code != http.StatusOK {
			t.Fatalf("a concurrent saved read answered %d, want 200", code)
		}
	}

	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), cancelledRead{}, true))
	done := make(chan struct{})
	go func() {
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, memoFixturePath, nil))
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("client cancellation did not reach the memo reader")
	}
}

type cancelledRead struct{}

// TestCurrentReadsHTTPContract: the whiteboard PDF and memo HTML routes answer as the memo route.
func TestCurrentReadsHTTPContract(t *testing.T) {
	read := func(body string, err error) func(context.Context, model.DocumentID) ([]byte, error) {
		return func(context.Context, model.DocumentID) ([]byte, error) { return []byte(body), err }
	}
	for _, tt := range []struct {
		path, mime string
		read       func(context.Context, model.DocumentID) ([]byte, error)
		status     int
	}{
		{"/internal/whiteboards/" + memoFixtureID + "/pdf", "application/pdf", read("%PDF-", nil), 200},
		{"/internal/memos/" + memoFixtureID + "/html", "text/html; charset=utf-8", read("<p>memo</p>", nil), 200},
		{"/internal/memos/" + memoFixtureID + "/html", "application/json", read("", service.ErrSavedContent), 502},
	} {
		router := NewMemoMarkdownRouter(nil)
		MountCurrentReads(router, tt.read, tt.read)
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, tt.path, nil))
		if resp.Code != tt.status || !strings.HasPrefix(resp.Header().Get("Content-Type"), tt.mime) {
			t.Fatalf("%s: %d %q", tt.path, resp.Code, resp.Header().Get("Content-Type"))
		}
	}
}

// TestCurrentReadsUseCallerDeadline: the PDF and the memo HTML read under the
// caller's own deadline; neither route substitutes a private one.
func TestCurrentReadsUseCallerDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	read := func(ctx context.Context, _ model.DocumentID) ([]byte, error) {
		if got, _ := ctx.Deadline(); !got.Equal(deadline) {
			t.Fatalf("read replaced the caller deadline: %v", got)
		}
		return nil, service.ErrSavedContent
	}
	router := NewMemoMarkdownRouter(nil)
	MountCurrentReads(router, read, read)
	for _, path := range []string{"/internal/whiteboards/" + memoFixtureID + "/pdf", "/internal/memos/" + memoFixtureID + "/html"} {
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
		if resp.Code != http.StatusBadGateway {
			t.Fatalf("%s: storage error returned %d, want 502", path, resp.Code)
		}
	}
}
