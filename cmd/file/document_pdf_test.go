package main

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mgilbir/pdf0"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/imaging"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
)

// TestDocumentDownloadServesEachKindsOnePath is the one path per kind, which a reader's download and signing share:
// a PDF document's stored bytes unchanged, an Office document converted by Collabora from its content, a whiteboard from collab's
// private listener, a memo through collab's HTML and the paged layout; an unknown document or one with nothing to render 404, legacy's
// refusal 422 with its message, a path that cannot answer 503; under READ.
func TestDocumentDownloadServesEachKindsOnePath(t *testing.T) {
	pool := testkitPool(t)
	actor := uploadingUser(t, pool)
	ctx := t.Context()
	root := t.TempDir()
	port := fileContainerEnv(t, pool, root, t.TempDir())
	target, err := storage.OpenLocal(ctx, root)
	require.NoError(t, err)
	document := func(kind, name string) uuid.UUID {
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 VALUES(create_entity_with_profile('document',$1,NULL,$2,NULL,NULL,$1,$3),$3,'standalone') RETURNING id`, actor, name, kind).Scan(&id))
		return id
	}
	plant := func(kind, name, mime string, content []byte) uuid.UUID {
		id := document(kind, name)
		file := plantLegacyRepairFile(t, pool, id, target, name, mime, content, true)
		_, err := pool.Exec(ctx, `UPDATE document SET content_file_id=$2 WHERE id=$1`, id, file)
		require.NoError(t, err)
		return id
	}
	stored, plan := []byte("%PDF-1.7\nstored bytes\n%%EOF\n"), previewOfficeBytes(t, "the plan")
	pdf := plant("pdf", "stored.pdf", "application/pdf", stored)
	office := plant("office_text", "plan.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", plan)
	board, failing, unsaved := document("excalidraw", "Board"), document("excalidraw", "Failing board"), document("excalidraw", "Unsaved")
	cut := document("excalidraw", "Cut board")
	long, crowded, foreign, huge := document("richtext", "Long memo"), document("richtext", "Crowded"), document("richtext", "Foreign"), document("richtext", "Huge")
	imaged := document("richtext", "Imaged memo")
	var picture bytes.Buffer
	require.NoError(t, png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 40, 20))))
	own := plantLegacyRepairFile(t, pool, imaged, target, "own.png", "image/png", picture.Bytes(), true)
	_, err = pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, imaged, own) // an image in the memo is the memo's file
	require.NoError(t, err)
	var lines strings.Builder
	for i := range 150 {
		fmt.Fprintf(&lines, "<p>Line %03d of the memo</p>", i)
	}
	memoHTML := map[uuid.UUID]string{
		long: `<h1 level="1">Memo ==legacy== 🎉 ☑</h1><p><a href="https://example.org/doc">link</a><img alt="outside" src="https://example.org/x.png">` +
			`<img alt="broken" src="https://example.org/%zz.png"></p><iframe src="https://example.org/embed"></iframe><p></p><p>img</p><p>iframe</p>` +
			`<p><a href="https://example.org/` + strings.Repeat("x", 256) + `">` + strings.Repeat("x", 256) + `</a></p>` + lines.String() +
			`<ul><li><p>listed item</p></li></ul><table><tr><th><p>Cell head</p></th><td><p>Cell body</p></td></tr></table>`,
		crowded: strings.Repeat(`<img alt="x" src="https://example.org/x.png">`, 21),
		foreign: `<img alt="x" src="/api/files/` + uuid.NewString() + `">`,
		imaged:  `<p><img alt="own" src="/api/files/` + own.String() + `"></p>`,
	}
	memo, blank := document("richtext", "Memo"), document("office_sheet", "Blank sheet")
	odd := plant("office_text", "odd.bin", "application/octet-stream", []byte("no Office format"))
	var closed, hidden uuid.UUID // a document in a space only its host's members read
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Closed documents','{"allow_subspaces":false,
 "allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed",
 "allow_platform_support_as_admin":false,"visibility":"active"}',(SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`,
		"closed-"+uuid.NewString(), actor).Scan(&closed))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 VALUES(create_entity_with_profile('document',$1,NULL,'Hidden',NULL,NULL,$2,'pdf'),'pdf','standalone') RETURNING id`, closed, actor).Scan(&hidden))
	_, err = pool.Exec(ctx, `UPDATE document SET content_file_id=$2 WHERE id=$1`, hidden,
		plantLegacyRepairFile(t, pool, hidden, target, "hidden.pdf", "application/pdf", stored, true))
	require.NoError(t, err)

	collabora := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hosting/discovery":
			_, _ = io.WriteString(w, `<wopi-discovery><net-zone name="external-https"/></wopi-discovery>`)
		case "/cool/get-thumbnail": // the startup preview repair of the planted documents
			w.Header().Set("Content-Type", "image/png")
			assert.NoError(t, png.Encode(w, image.NewRGBA(image.Rect(0, 0, 2, 2))))
		case "/cool/convert-to/pdf":
			source, header, err := r.FormFile("data")
			if !assert.NoError(t, err) {
				return
			}
			body, _ := io.ReadAll(source)
			assert.Equal(t, "source.docx", header.Filename)
			assert.Equal(t, plan, body, "Collabora converts the document's content")
			w.Header().Set("Content-Type", "application/octet-stream") // as Collabora CODE 26.04 answers its conversions
			_, _ = io.WriteString(w, "%PDF-converted")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(collabora.Close)
	answer := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	routes := map[string]http.HandlerFunc{
		"/internal/whiteboards/" + board.String() + "/pdf":   answer(http.StatusOK, "%PDF-board"),
		"/internal/whiteboards/" + failing.String() + "/pdf": answer(http.StatusServiceUnavailable, ""),
		"/internal/memos/" + huge.String() + "/html": answer(http.StatusUnprocessableEntity,
			`{"error":"memo PDF supports at most 1,000,000 bytes of memo editor content"}`),
		"/internal/whiteboards/" + cut.String() + "/pdf": func(w http.ResponseWriter, _ *http.Request) { // the render dies mid-stream
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, "%PDF-part")
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		},
	}
	for id, html := range memoHTML {
		routes["/internal/memos/"+id.String()+"/html"] = answer(http.StatusOK, html)
	}
	var boards atomic.Int32
	collab := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, 2, r.ProtoMajor, "collab's private listener speaks h2c")
		boards.Add(1)
		route, ok := routes[r.URL.Path]
		if !ok {
			route = http.NotFound
		}
		route(w, r)
	}))
	collab.Config.Protocols = new(http.Protocols)
	collab.Config.Protocols.SetUnencryptedHTTP2(true)
	collab.Start()
	t.Cleanup(collab.Close)
	t.Setenv("WOPI_COLLABORA_URL", collabora.URL)
	t.Setenv("WOPI_BASE_URL", "https://editor.example.test")
	t.Setenv("WOPI_TOKEN_SECRET", "document-pdf-fixture")
	t.Setenv("WOPI_PROOF_VALIDATION", "false")
	t.Setenv("COLLAB_INTERNAL_URL", collab.URL)
	serveFileTestContainer(t, port)
	// the reader's download as its forwarded actor, legacy's memo download
	fetch := func(as uuid.UUID, id string) (int, http.Header, []byte) {
		return download(t, "http://127.0.0.1:"+port+"/api/private/rest/document/"+id+"/pdf",
			map[string]string{middleware.ForwardedActorIDHeader: as.String()})
	}
	reader := func(as uuid.UUID, id uuid.UUID) (int, http.Header, []byte) { return fetch(as, id.String()) }
	for id, want := range map[uuid.UUID][]byte{pdf: stored, office: []byte("%PDF-converted"), board: []byte("%PDF-board")} {
		status, _, body := reader(actor, id)
		require.Equal(t, http.StatusOK, status, "%s %s", map[uuid.UUID]string{pdf: "pdf", office: "office", board: "board"}[id], body)
		require.True(t, bytes.Equal(want, body), "%s answered %q", id, body)
	}
	for id, want := range map[string]int{memo.String(): http.StatusNotFound, uuid.NewString(): http.StatusNotFound,
		"not-a-document": http.StatusNotFound, unsaved.String(): http.StatusNotFound,
		blank.String(): http.StatusNotFound, odd.String(): http.StatusServiceUnavailable,
		cut.String(): http.StatusServiceUnavailable} { // a render cut mid-stream is never a whole PDF
		status, _, body := fetch(actor, id)
		require.Equal(t, []any{want, 0}, []any{status, len(body)}, id)
	}
	require.Equal(t, int32(4), boards.Load(), "the whiteboard's and the memo's paths are collab's")

	status, header, body := reader(actor, pdf)
	require.Equal(t, http.StatusOK, status)
	require.True(t, bytes.Equal(stored, body))
	require.Equal(t, []string{`attachment; filename="stored-pdf-` + time.Now().UTC().Format(time.DateOnly) + `.pdf"`, "private, no-store", "nosniff"},
		[]string{header.Get("Content-Disposition"), header.Get("Cache-Control"), header.Get("X-Content-Type-Options")})
	status, _, body = reader(uploadingUser(t, pool), hidden)
	require.Equal(t, []any{http.StatusNotFound, 0}, []any{status, len(body)}, "no READ: answered as a missing document, with no bytes")
	status, _, body = reader(actor, hidden)
	require.Equal(t, []any{http.StatusOK, true}, []any{status, bytes.Equal(stored, body)}, "its space's host reads it")
	status, _, _ = reader(actor, uuid.New())
	require.Equal(t, http.StatusNotFound, status, "a missing document")
	status, _, _ = reader(uuid.Nil, pdf)
	require.Equal(t, http.StatusUnauthorized, status, "legacy's download needs an actor")
	// the memo: legacy's page of collab's HTML, a page per column, each page's text its own lines only
	status, _, body = reader(actor, long)
	require.Equal(t, http.StatusOK, status, "%s", body)
	printed, err := pdf0.Read(bytes.NewReader(body), int64(len(body)))
	require.NoError(t, err)
	require.Greater(t, printed.PageCount(), 3)
	want := make([]string, 0, 150)
	for i := range 150 {
		want = append(want, fmt.Sprintf("Line %03d", i))
	}
	pages := pdftotextPages(t, body, printed.PageCount())
	whole := strings.Join(pages, "")
	require.Equal(t, want, regexp.MustCompile(`Line \d{3}`).FindAllString(whole, -1), "each page's lines its own: every line once, in order")
	for _, part := range []string{"Memo legacy", "link", "Image: outside", "Image: broken", "Embedded content: https://example.org/embed",
		"listed item", "Cell head", "Cell body", "img", "iframe"} {
		require.Equal(t, 1, strings.Count(whole, part), part)
	}
	require.Contains(t, strings.ReplaceAll(whole, "\n", ""), strings.Repeat("x", 256), "an unbroken word wraps, whole")
	status, header, body = reader(actor, imaged)
	processor, _ := imaging.New(t.Context(), zap.NewNop(), deploymentconfig.FileImaging{PixelBudget: 100_000_000}) // the build's imaging, as run's
	if _, libvips := any(processor).(memoImaging); libvips {
		require.Equal(t, []any{http.StatusOK, "application/pdf"}, []any{status, header.Get("Content-Type")}, "the memo's own image embeds")
	} else {
		require.Equal(t, []any{http.StatusServiceUnavailable, "5", 0}, []any{status, header.Get("Retry-After"), len(body)}, "no libvips")
	}
	status, header, body = reader(actor, crowded) // 21 images: above the removed 20-image limit, each a labelled link
	require.Equal(t, []any{http.StatusOK, "application/pdf"}, []any{status, header.Get("Content-Type")}, "%s", body)
	printed, err = pdf0.Read(bytes.NewReader(body), int64(len(body)))
	require.NoError(t, err)
	require.Equal(t, 21, strings.Count(strings.Join(pdftotextPages(t, body, printed.PageCount()), ""), "Image:"), "every image's label")
	for id, message := range map[uuid.UUID]string{foreign: "Memo PDF image does not belong to the memo bucket",
		huge: "memo PDF supports at most 1,000,000 bytes of memo editor content"} {
		status, _, body = reader(actor, id)
		require.Equal(t, []any{http.StatusUnprocessableEntity, `{"message":"` + message + `"}` + "\n"}, []any{status, string(body)})
	}
	status, header, _ = reader(actor, failing)
	require.Equal(t, []any{http.StatusServiceUnavailable, "5"}, []any{status, header.Get("Retry-After")})
}

// pdftotextPages is each page's text as pdftotext reads it, as a reader's search and copy see that page.
func pdftotextPages(t *testing.T, pdf []byte, count int) []string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "memo.pdf")
	require.NoError(t, os.WriteFile(file, pdf, 0o600))
	pages := make([]string, 0, count)
	for page := 1; page <= count; page++ {
		text, err := exec.CommandContext(t.Context(), "pdftotext", "-f", strconv.Itoa(page), "-l", strconv.Itoa(page), file, "-").Output() // #nosec G204 -- the fixed tool on the test's own file
		require.NoError(t, err)
		pages = append(pages, string(text))
	}
	return pages
}
