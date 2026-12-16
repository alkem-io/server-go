package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
)

func TestFileStartupRepairsMissingOfficeAndPDFPreviews(t *testing.T) {
	pool := testkitPool(t)
	actor := uploadingUser(t, pool)
	ctx := t.Context()
	root := t.TempDir()
	port := fileContainerEnv(t, pool, root, t.TempDir())
	target, err := storage.OpenLocal(ctx, root)
	require.NoError(t, err)
	const officeMIME = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	plant := func(kind, name, mime string, bytes []byte, committed bool) uuid.UUID {
		var document uuid.UUID
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 VALUES(create_entity_with_profile('document',$1,NULL,$2,NULL,NULL,$1,$3),$3,'standalone') RETURNING id`, actor, name, kind).Scan(&document))
		file := plantLegacyRepairFile(t, pool, document, target, name, mime, bytes, true)
		_, err := pool.Exec(ctx, `UPDATE document SET content_file_id=$2 WHERE id=$1`, document, file)
		require.NoError(t, err)
		if !committed {
			_, err := pool.Exec(ctx, `UPDATE blob SET committed=false WHERE content_hash=(SELECT content_hash FROM file WHERE id=$1)`, file)
			require.NoError(t, err)
		}
		return document
	}
	failed := plant("office_text", "failed.docx", officeMIME, previewOfficeBytes(t, "failed render"), true)
	office := plant("office_text", "imported.docx", officeMIME, previewOfficeBytes(t, "imported Office"), true)
	pdf := plant("pdf", "imported.pdf", "application/pdf", []byte("%PDF-1.7\nimported PDF\n%%EOF\n"), true)
	untouched := plant("office_text", "existing.docx", officeMIME, previewOfficeBytes(t, "existing preview"), true)
	uncommitted := plant("office_text", "prepared.docx", officeMIME, previewOfficeBytes(t, "not yet committed"), false)
	var retainedPNG bytes.Buffer
	require.NoError(t, png.Encode(&retainedPNG, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	retained := plantLegacyRepairFile(t, pool, untouched, target, "retained.png", "image/png", retainedPNG.Bytes(), true)
	_, err = pool.Exec(ctx, `WITH pointed AS (UPDATE document SET preview_file_id=$2 WHERE id=$1 RETURNING id)
 UPDATE file f SET owner_entity_id=pointed.id FROM pointed WHERE f.id=$2`, untouched, retained)
	require.NoError(t, err)

	var renders, pdfs atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hosting/discovery" {
			_, _ = io.WriteString(w, `<wopi-discovery><net-zone name="external-https"/></wopi-discovery>`)
			return
		}
		assert.Equal(t, "/cool/get-thumbnail", r.URL.Path)
		renders.Add(1)
		source, header, err := r.FormFile("data")
		if !assert.NoError(t, err) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer func() { assert.NoError(t, source.Close()) }()
		if strings.HasSuffix(header.Filename, ".pdf") {
			pdfs.Add(1)
		}
		body, err := io.ReadAll(source)
		assert.NoError(t, err)
		if bytes.Contains(body, []byte("failed render")) {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		assert.NoError(t, png.Encode(w, image.NewRGBA(image.Rect(0, 0, 2, 2))))
	}))
	t.Cleanup(renderer.Close)
	t.Setenv("WOPI_COLLABORA_URL", renderer.URL)
	t.Setenv("WOPI_BASE_URL", "https://editor.example.test")
	t.Setenv("WOPI_TOKEN_SECRET", "mounted-startup-preview-fixture")
	t.Setenv("WOPI_PROOF_VALIDATION", "false")
	preview := func(id uuid.UUID) (*uuid.UUID, int) {
		var file *uuid.UUID
		var uses int
		require.NoError(t, pool.QueryRow(ctx, `SELECT d.preview_file_id,
 (SELECT count(*) FROM file f WHERE f.id=d.preview_file_id AND f.owner_entity_id=d.id)
 FROM document d WHERE d.id=$1`, id).Scan(&file, &uses))
		return file, uses
	}
	var officeID, pdfID uuid.UUID
	wait := func(t *testing.T, logs *observer.ObservedLogs) {
		t.Helper()
		require.Eventually(t, func() bool {
			return logs.FilterMessage("Office preview repair completed").Len() == 1
		}, 5*time.Second, 20*time.Millisecond)
	}
	t.Run("startup", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		base := serveFileTestContainerLogged(t, port, zap.New(core))
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("startup did not reach the renderer")
		}
		require.Equal(t, http.StatusOK, get(base+"/health"), "File serves while the renderer is blocked")
		close(release)
		wait(t, logs)
		require.EqualValues(t, 3, renders.Load())
		require.EqualValues(t, 1, pdfs.Load())
		failures := logs.FilterMessage("repair Office preview").All()
		require.Len(t, failures, 1)
		require.Equal(t, failed.String(), failures[0].ContextMap()["document_id"])
		require.NotEmpty(t, failures[0].ContextMap()["error"])
		for document, destination := range map[uuid.UUID]*uuid.UUID{office: &officeID, pdf: &pdfID} {
			id, uses := preview(document)
			require.NotNil(t, id)
			require.Equal(t, 1, uses)
			*destination = *id
			status, _, pngBytes := fetch(t, base+"/api/files/"+id.String())
			require.Equal(t, http.StatusOK, status)
			_, err := png.Decode(bytes.NewReader(pngBytes))
			require.NoError(t, err)
		}
		id, uses := preview(untouched)
		require.Equal(t, &retained, id)
		require.Equal(t, 1, uses)
		status, _, original := fetch(t, base+"/api/files/"+retained.String())
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, retainedPNG.Bytes(), original)
		id, _ = preview(uncommitted)
		require.Nil(t, id)
	})
	_, err = pool.Exec(ctx, `UPDATE document SET content_file_id=NULL WHERE id=$1`, failed)
	require.NoError(t, err)
	t.Run("second startup", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		serveFileTestContainerLogged(t, port, zap.New(core))
		wait(t, logs)
		require.EqualValues(t, 3, renders.Load())
		for doc, want := range map[uuid.UUID]uuid.UUID{office: officeID, pdf: pdfID, untouched: retained} {
			id, uses := preview(doc)
			require.Equal(t, &want, id)
			require.Equal(t, 1, uses)
		}
	})
	t.Run("scan error leaves File available", func(t *testing.T) {
		_, err := pool.Exec(ctx, `ALTER TABLE document RENAME COLUMN preview_file_id TO unavailable_preview_id`)
		require.NoError(t, err)
		core, logs := observer.New(zap.ErrorLevel)
		base := serveFileTestContainerLogged(t, port, zap.New(core))
		require.Eventually(t, func() bool {
			return logs.FilterMessage("Office preview repair ended before the scan completed").Len() == 1
		}, 5*time.Second, 20*time.Millisecond)
		require.Equal(t, http.StatusOK, get(base+"/health"))
	})
}

func TestOfficeReplacementPublishesAnOrdinaryPreviewFile(t *testing.T) {
	pool := testkitPool(t)
	actor := uploadingUser(t, pool)
	signer := fileEnv(t)
	ctx := t.Context()
	var requests atomic.Int32
	failed := make(chan struct{}, 1)
	entered := make(chan struct{}, 1)
	finished := make(chan struct{}, 1)
	release := make(chan struct{}, 1)
	renderer := httptest.NewServer(previewTestRenderer(t, &requests, failed, entered, finished, release))
	t.Cleanup(renderer.Close)
	t.Setenv("WOPI_COLLABORA_URL", renderer.URL)
	t.Setenv("WOPI_BASE_URL", "https://editor.example.test")
	t.Setenv("WOPI_TOKEN_SECRET", "mounted-preview-fixture")
	t.Setenv("WOPI_PROOF_VALIDATION", "false")
	base := startFileContainer(t, pool, t.TempDir())

	var doc uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Office Preview',NULL,NULL,$1,'office_text'),'office_text','standalone'
 RETURNING id`, actor).Scan(&doc))
	file := uuid.New()
	original := previewOfficeBytes(t, "original")
	hash := sha256.Sum256(original)
	const mime = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	_, err := pool.Exec(ctx, `WITH b AS (INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,$3,true) RETURNING content_hash)
 INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 SELECT $4,$5,b.content_hash,$6,$3,'Office Preview.docx',jsonb_build_object('format',$6::text,'format_version',1),$7,'attached' FROM b`,
		hash[:], hex.EncodeToString(hash[:]), len(original), file, doc, mime, actor)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE document SET content_file_id=$2 WHERE id=$1`, doc, file)
	require.NoError(t, err)

	claims := app.UploadClaims{Action: app.UploadReplaceContent, Owner: doc, Bucket: doc, FileID: file,
		Effective: actor, Attributed: actor, Requester: actor, MaxSize: 4096, AllowedMIME: []string{mime}}
	grant, err := signer.SignUpload(ctx, claims, time.Now())
	require.NoError(t, err)
	save := func(body string) {
		t.Helper()
		stored := putFile(t, base+"/api/storage/"+doc.String()+"/files", grant, mime, previewOfficeBytes(t, body))
		require.Equal(t, http.StatusOK, stored.status, stored.body)
		require.Equal(t, file.String(), stored.body["id"])
	}
	waitForPreview := func(previous []byte) (uuid.UUID, []byte) {
		t.Helper()
		var id uuid.UUID
		var content []byte
		require.Eventually(t, func() bool {
			var preview *uuid.UUID
			require.NoError(t, pool.QueryRow(ctx, `SELECT preview_file_id FROM document WHERE id=$1`, doc).Scan(&preview))
			if preview == nil {
				return false
			}
			status, headers, body := fetch(t, base+"/api/files/"+preview.String())
			require.Equal(t, http.StatusOK, status)
			require.Equal(t, "image/png", headers.Get("Content-Type"))
			if bytes.Equal(body, previous) {
				return false
			}
			_, err := png.Decode(bytes.NewReader(body))
			require.NoError(t, err)
			id, content = *preview, body
			return true
		}, 5*time.Second, 20*time.Millisecond)
		return id, content
	}

	save("first")
	id, first := waitForPreview(nil)
	var reference bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM file WHERE id=$2 AND owner_entity_id=$1)`, doc, id).Scan(&reference))
	require.True(t, reference)

	save("failed render")
	select {
	case <-failed:
	case <-time.After(5 * time.Second):
		t.Fatal("renderer never received the committed save")
	}
	_, _, unchanged := fetch(t, base+"/api/files/"+id.String())
	require.Equal(t, first, unchanged)

	client := httpadapter.NewWOPIEditorClient("http://" + os.Getenv("FILE_INTERNAL_ADDRESS"))
	require.ErrorContains(t, client.SchedulePreview(ctx, uuid.Nil), "HTTP 400")
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, client.SchedulePreview(canceled, doc), context.Canceled)
	token, err := client.IssueToken(ctx, app.WOPITokenRequest{Actor: actor, File: file, Editable: true})
	require.NoError(t, err)
	callback := base + "/wopi/files/" + file.String() + "/contents?access_token=" + url.QueryEscape(token.AccessToken)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, callback, bytes.NewReader(previewOfficeBytes(t, "from real PutFile route")))
	require.NoError(t, err)
	request.Header.Set("X-WOPI-Override", "PUT")
	status, message := wopiTestResponse(t, request)
	require.Equal(t, http.StatusOK, status, message)
	refreshed, adopted := waitForPreview(first)
	require.Equal(t, id, refreshed)
	require.NotEqual(t, first, adopted)

	// Another write to the document during the render, as a post adopting a fresh draft makes, keeps the render.
	save("adopted held render")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the adopted document's preview did not start")
	}
	_, err = pool.Exec(ctx, `UPDATE document SET updated_at=now() WHERE id=$1`, doc)
	require.NoError(t, err)
	release <- struct{}{}
	refreshed, kept := waitForPreview(adopted)
	require.Equal(t, id, refreshed)
	<-finished

	// A content save committed during the render discards it, and the save's own render is published.
	save("superseded held render")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the superseded preview did not start")
	}
	save("newer content")
	release <- struct{}{}
	<-finished
	newer := sha256.Sum256(previewOfficeBytes(t, "newer content"))
	refreshed, second := waitForPreview(kept)
	require.Equal(t, id, refreshed)
	require.Eventually(t, func() bool {
		_, _, second = fetch(t, base+"/api/files/"+id.String())
		img, err := png.Decode(bytes.NewReader(second))
		require.NoError(t, err)
		pixel := color.RGBAModel.Convert(img.At(0, 0)).(color.RGBA)
		return [3]byte{pixel.R, pixel.G, pixel.B} == [3]byte(newer[:3])
	}, 5*time.Second, 20*time.Millisecond)

	save("stale held render")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the last automatic preview did not start")
	}
	_, err = pool.Exec(ctx, `WITH touched AS (UPDATE document SET updated_at=now() WHERE id=$1 RETURNING id)
 INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT touched.id,t.id,'{"mode":"custom","coordinates":{"x":0,"y":0,"width":1,"height":1}}'::jsonb,$2
 FROM attribute_type t CROSS JOIN touched WHERE t.namespace='core' AND t.name='preview_settings'`, doc, actor)
	require.NoError(t, err)
	release <- struct{}{}
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("the last automatic preview did not finish")
	}
	before := requests.Load()
	save("custom preview stays")
	require.Never(t, func() bool { return requests.Load() != before }, 250*time.Millisecond, 20*time.Millisecond)
	var current uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT preview_file_id FROM document WHERE id=$1`, doc).Scan(&current))
	require.Equal(t, id, current)
	_, _, unchanged = fetch(t, base+"/api/files/"+id.String())
	require.Equal(t, second, unchanged)

	status, _, _ = fetch(t, base+"/wopi-private/files/"+file.String()+"/preview")
	require.Equal(t, http.StatusNotFound, status)
}

func previewOfficeBytes(t *testing.T, text string) []byte {
	t.Helper()
	var body bytes.Buffer
	archive := zip.NewWriter(&body)
	document, err := archive.CreateHeader(&zip.FileHeader{Name: "word/document.xml", Method: zip.Store})
	require.NoError(t, err)
	_, err = io.WriteString(document, "<document>"+text+"</document>")
	require.NoError(t, err)
	require.NoError(t, archive.Close())
	return body.Bytes()
}

func previewTestRenderer(t *testing.T, requests *atomic.Int32, failed, entered, finished, release chan struct{}) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hosting/discovery" {
			_, _ = io.WriteString(w, `<wopi-discovery><net-zone name="external-https"><app name="Writer">
 <action name="edit" ext="docx" urlsrc="https://editor.example.test/edit"/>
 </app></net-zone></wopi-discovery>`)
			return
		}
		if r.URL.Path != "/cool/get-thumbnail" {
			http.NotFound(w, r)
			return
		}
		requests.Add(1)
		data, header, err := r.FormFile("data")
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer func() { assert.NoError(t, data.Close()) }()
		if header.Filename != "source.docx" {
			t.Errorf("thumbnail source name = %s", header.Filename)
		}
		body, err := io.ReadAll(data)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if bytes.Contains(body, []byte("failed render")) {
			w.WriteHeader(http.StatusBadGateway)
			failed <- struct{}{}
			return
		}
		if bytes.Contains(body, []byte("held render")) {
			entered <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			defer func() { finished <- struct{}{} }()
		}
		hash := sha256.Sum256(body)
		img := image.NewRGBA(image.Rect(0, 0, 2, 2))
		img.Set(0, 0, color.RGBA{R: hash[0], G: hash[1], B: hash[2], A: 255})
		w.Header().Set("Content-Type", "image/png")
		if err := png.Encode(w, img); err != nil {
			t.Error(err)
		}
	}
}
