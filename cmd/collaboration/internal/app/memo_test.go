package app

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ycrdt "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
	"go.uber.org/zap"

	httpAdapter "github.com/alkem-io/server-go/cmd/collaboration/internal/adapter/inbound/http"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/config"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/service"
)

const testSavedMemo = "76beed5a-307a-4baf-8f23-b350efc6ea94"
const testMemoRoute = "/internal/memos/" + testSavedMemo + "/markdown"

func TestMemoReaderCapsBlobBeforeDecoding(t *testing.T) {
	released := make(chan struct{})
	defer close(released)
	deps, cfg := memoFixtureDeps(t, func(w http.ResponseWriter, r *http.Request) {
		// A chunked stream that never ends would stall any reader that tries
		// to buffer the blob before checking its size.
		_, _ = w.Write(make([]byte, standaloneConfig().Limits.MaxDocBytes+1))
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
			return
		}
		select {
		case <-r.Context().Done():
		case <-released:
		}
	})
	handler := buildMemoHandler(deps, nil, cfg.Limits.MaxDocBytes)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequestWithContext(ctx, http.MethodGet, testMemoRoute, nil))
	if resp.Code != http.StatusBadGateway || bytes.Contains(resp.Body.Bytes(), []byte("test-file")) {
		t.Fatalf("large checkpoint did not get a generic 502: %d %q", resp.Code, resp.Body)
	}
	if cfg.FileService.MaxUploadSize != 30<<20 {
		t.Fatal("memo reader changed the room checkpoint configuration")
	}
}

// TestLargeMemoInitializesAndReadsBack: rendered Markdown has one bound, MAX_DOC_BYTES. A memo initialized within it reads
// back whole above the former 2 MiB budget; output past it (quoted lines repeat their prefixes, a link repeats its href in
// every run) is refused with 502 instead of growing.
func TestLargeMemoInitializesAndReadsBack(t *testing.T) {
	paragraph, href := strings.Repeat("large memo text ", 2<<10), "https://example.test/"+strings.Repeat("h", 16<<10)
	for _, tc := range []struct {
		markdown      string
		limit, status int
	}{
		{strings.Repeat(paragraph+"\n\n", 96), 30 << 20, http.StatusOK},
		{strings.Repeat("> ", 24) + strings.Repeat("x\\\n", 5000) + "x", 128 << 10, http.StatusBadGateway},
		{"[" + strings.Repeat("**b** p ", 100) + "](" + href + ")", 128 << 10, http.StatusBadGateway},
	} {
		var saved atomic.Pointer[[]byte]
		deps, _ := memoFixtureDeps(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(*saved.Load()) })
		handler := buildMemoHandler(deps, nil, tc.limit)
		httpAdapter.MountMemoInitialization(handler, func(uuid.UUID) {}, tc.limit)
		initial := httptest.NewRecorder()
		handler.ServeHTTP(initial, httptest.NewRequest(http.MethodPost, "/internal/memos/initial-state", strings.NewReader(tc.markdown)))
		if initial.Code != http.StatusOK {
			t.Fatalf("memo initialization within %d bytes: %d", tc.limit, initial.Code)
		}
		update := initial.Body.Bytes()
		saved.Store(&update)
		read := httptest.NewRecorder()
		handler.ServeHTTP(read, httptest.NewRequest(http.MethodGet, testMemoRoute, nil))
		if read.Code != tc.status || tc.status == http.StatusOK && strings.Count(read.Body.String(), "large memo text") != 96*(2<<10) {
			t.Fatalf("initialized memo read back: %d, %d bytes; want %d", read.Code, read.Body.Len(), tc.status)
		}
	}
}

func BenchmarkMemoHTTPCollaborationService(b *testing.B) {
	fixture := os.Getenv("COLLAB_MEMO_BENCHMARK_SNAPSHOT")
	if fixture == "" {
		b.Skip("set COLLAB_MEMO_BENCHMARK_SNAPSHOT to a representative saved memo")
	}
	snapshot, err := os.ReadFile(fixture) // #nosec G304 G703 -- local benchmark operator selects the input fixture.
	if err != nil {
		b.Fatal(err)
	}
	deps, cfg := memoFixtureDeps(b, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(snapshot) })
	handler := buildMemoHandler(deps, nil, cfg.Limits.MaxDocBytes)
	srv := httptest.NewServer(handler)
	b.Cleanup(srv.Close)
	client := srv.Client()
	measure := func() int64 {
		resp, err := client.Get(srv.URL + testMemoRoute)
		if err != nil {
			b.Error(err)
			return 0
		}
		defer func() { _ = resp.Body.Close() }()
		n, err := io.Copy(io.Discard, resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK {
			b.Errorf("memo read: status=%d error=%v", resp.StatusCode, err)
		}
		return n
	}
	b.ReportAllocs()
	b.SetBytes(2 * int64(len(snapshot)))
	for b.Loop() {
		result := make(chan int64, 1)
		go func() { result <- measure() }()
		n := measure() + <-result
		b.ReportMetric(float64(n)/2, "markdown-B/read")
	}
}

func memoFixtureDeps(t testing.TB, reply http.HandlerFunc) (service.Deps, *config.Config) {
	t.Helper()
	fs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/internal/file/test-file/content" {
			t.Errorf("unexpected file-service request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reply(w, r)
	}))
	t.Cleanup(fs.Close)
	cfg := standaloneConfig()
	cfg.CheckpointStore = config.CheckpointStoreFileService
	cfg.FileService = config.FileServiceConfig{BaseURL: fs.URL, MaxUploadSize: 30 << 20}
	deps, cleanup, err := buildDeps(t.Context(), cfg, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	if err := deps.Metadata.Save(t.Context(), model.Metadata{
		ID: testSavedMemo, ContentType: model.ContentTypeMemo, ContentPointer: "test-file",
	}); err != nil {
		t.Fatal(err)
	}
	return deps, cfg
}

// TestWhiteboardPDFServesTheSavedScene is the whiteboard and memo paths on the private listener:
// with no room open, the saved scene as one PDF page and the saved memo as HTML; a memo is no whiteboard (404),
// unreadable saved content is 502.
func TestWhiteboardPDFServesTheSavedScene(t *testing.T) {
	scene := ycrdt.NewDoc("saved-board")
	scene.GetMap("appState").Set("viewBackgroundColor", "#ffffff")
	shape := ycrdt.NewYMap(nil)
	scene.GetMap("elements").Set("shape", shape)
	for key, value := range map[string]any{"id": "shape", "index": "a0", "type": "rectangle", "x": 0., "y": 0., "width": 200.,
		"height": 80., "opacity": 100., "strokeWidth": 1., "strokeStyle": "solid", "fillStyle": "solid", "strokeColor": "#ff0000",
		"backgroundColor": "#ff0000", "seed": 3.} {
		shape.Set(key, value)
	}
	saved, err := ycrdt.EncodeStateAsUpdateV2(scene, nil)
	scene.Destroy()
	if err != nil {
		t.Fatal(err)
	}
	reply := saved
	deps, cfg := memoFixtureDeps(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(reply) })
	if err := deps.Metadata.Save(t.Context(), model.Metadata{ID: testSavedBoard, ContentType: model.ContentTypeWhiteboard,
		ContentPointer: "test-file"}); err != nil {
		t.Fatal(err)
	}
	manager := service.NewManager(t.Context(), deps, service.RoomConfig{}, nil, zap.NewNop())
	t.Cleanup(manager.Close)
	handler := buildMemoHandler(deps, manager, cfg.Limits.MaxDocBytes)
	read := func(id string) *httptest.ResponseRecorder {
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/internal/whiteboards/"+id+"/pdf", nil))
		return resp
	}
	resp := read(testSavedBoard)
	if resp.Code != http.StatusOK || resp.Header().Get("Content-Type") != "application/pdf" || !bytes.HasPrefix(resp.Body.Bytes(), []byte("%PDF-")) {
		t.Fatalf("saved board: %d %v", resp.Code, resp.Header())
	}
	if code := read(testSavedMemo).Code; code != http.StatusNotFound {
		t.Fatalf("a memo answered %d as a whiteboard", code)
	}
	broken := ycrdt.NewDoc("broken-board")
	arrow := ycrdt.NewYMap(nil)
	broken.GetMap("elements").Set("arrow", arrow)
	for key, value := range map[string]any{"id": "arrow", "index": "a0", "type": "arrow", "points": ycrdt.ArrayAny{ycrdt.ArrayAny{0., 0.}}} {
		arrow.Set(key, value)
	}
	unrenderable, err := ycrdt.EncodeStateAsUpdateV2(broken, nil)
	broken.Destroy()
	if err != nil {
		t.Fatal(err)
	}
	for _, saved := range [][]byte{[]byte("not a saved update"), unrenderable} {
		reply = saved
		if code := read(testSavedBoard).Code; code != http.StatusBadGateway {
			t.Fatalf("unreadable or unrenderable saved content answered %d", code)
		}
	}
	memo := ycrdt.NewDoc("saved-memo")
	paragraph, text := ycrdt.NewYXmlElement("paragraph"), ycrdt.NewYXmlText()
	memo.GetXMLFragment("default").Push(ycrdt.ArrayAny{paragraph})
	paragraph.Push(ycrdt.ArrayAny{text})
	text.Insert(0, "saved", ycrdt.Object{})
	reply, err = ycrdt.EncodeStateAsUpdateV2(memo, nil)
	memo.Destroy()
	if err != nil {
		t.Fatal(err)
	}
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/internal/memos/"+testSavedMemo+"/html", nil))
	if resp.Code != http.StatusOK || resp.Body.String() != "<p>saved</p>" {
		t.Fatalf("saved memo HTML: %d %q", resp.Code, resp.Body)
	}
}

const testSavedBoard = "4f6c0a8e-6f0b-4d3e-9a36-1f2b4c5d6e7f"
