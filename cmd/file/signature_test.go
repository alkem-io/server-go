package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/file/trust-gateway/alkemio"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/adapter/trust"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
)

// TestSigningRoutesMakeOneCallPerIntent exercises cmd/file's two internal routes, over the database and a
// storage target with a stand-in for the gateway's engine: a request renders the document, stores its preview and starts the journey on
// those bytes, each refusal before the preview storing none; verification reads the file's own bytes; no signer answers 503.
func TestSigningRoutesMakeOneCallPerIntent(t *testing.T) {
	pool := testkitPool(t)
	ctx := t.Context()
	root := t.TempDir()
	_, err := pool.Exec(ctx, `INSERT INTO storage_target(name,kind,endpoint) VALUES('upload','fs',$1)`, root)
	require.NoError(t, err)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	system, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	signer := uploadingUser(t, pool)
	target, err := storage.OpenLocal(ctx, root)
	require.NoError(t, err)
	cached := t.TempDir()
	cache, err := storage.NewCache(ctx, cached, 1<<20, app.FileCachePolicy{MaxResidence: 3600e9, ReconcileInterval: 60e9}, store)
	require.NoError(t, err)
	targets := map[string]app.BlobStorage{"upload": target}
	download := &app.FileDownloadService{Repository: store, Cache: cache, Targets: targets}
	handler := &legacyHandler{store: store, download: download, system: system, logger: zap.NewNop(),
		ingest: &app.FileIngestService{Publisher: store, Buckets: store, Contents: store, Staging: target, Targets: targets}}

	document := func(kind string) (id uuid.UUID) {
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 VALUES(create_entity_with_profile('document',$1,NULL,$3,NULL,NULL,$1,$2),$2,'standalone') RETURNING id`, signer, kind, "Signing "+kind).Scan(&id))
		return id
	}
	contract, blank, memo, board, cut := document("pdf"), document("pdf"), document("richtext"), document("excalidraw"), document("excalidraw")
	content, err := os.ReadFile("testdata/signing/unsigned-signature-field.pdf")
	require.NoError(t, err)
	content = append(content, []byte("% the contract\n")...)
	_, err = pool.Exec(ctx, `UPDATE document SET content_file_id=$2 WHERE id=$1`, contract,
		plantLegacyRepairFile(t, pool, contract, target, "contract.pdf", "application/pdf", content, true))
	require.NoError(t, err)
	pdfs := &app.DocumentPDFService{Repository: store, Files: download,
		Memo: func(context.Context, uuid.UUID) (io.ReadCloser, error) {
			return nil, &app.ValidationError{Message: "Memo PDF supports at most 20 images", Cause: app.ErrValidation}
		},
		Whiteboard: func(_ context.Context, id uuid.UUID) (io.ReadCloser, error) {
			if id == cut {
				return io.NopCloser(io.MultiReader(strings.NewReader("%PDF-part"), failingRead{})), nil
			}
			return io.NopCloser(io.MultiReader(strings.NewReader(boardPDFHead), io.LimitReader(zeros{}, 25<<20))), nil
		}}
	type started struct {
		start   app.SigningStart
		preview uuid.UUID
		pdf     []byte
	}
	var starts []started
	var refused error
	verdicts := 0
	expires := time.Now().Add(15 * time.Minute).UTC().Truncate(time.Second)
	gateway := &alkemio.Signer{
		Start: func(start app.SigningStart, preview uuid.UUID, pdf []byte) (string, time.Time, error) {
			starts = append(starts, started{start, preview, pdf})
			return "https://consent.example/authorize", expires, refused
		},
		Verify: func(pdf []byte) (bool, []string, error) {
			verdicts++
			return !bytes.Contains(pdf, []byte("tampered")), []string{"reason"}, refused
		},
	}
	routes := func(h *legacyHandler, signer *alkemio.Signer) func(path, body string) (int, string) {
		router := chi.NewRouter()
		signatureRoutes(router, h, pdfs, signer)
		return func(path, body string) (int, string) {
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body)))
			return response.Code, strings.TrimSpace(response.Body.String())
		}
	}
	call := routes(handler, gateway)
	var bucket uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT entity_bucket($1)`, contract).Scan(&bucket))
	start := app.SigningStart{Attestation: uuid.New(), Bucket: bucket, Creator: signer, Signer: "subject", Page: "/space/contract"}
	body, err := json.Marshal(start)
	require.NoError(t, err)
	sign := func(document string) (int, string) {
		return call("/internal/document/"+document+"/signature", string(body))
	}
	previews := func() (n int) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM file WHERE name='signing-preview.pdf'`).Scan(&n))
		return n
	}

	for id, want := range map[string]int{uuid.NewString(): http.StatusNotFound, "no-document": http.StatusNotFound, blank.String(): http.StatusNotFound,
		cut.String(): http.StatusServiceUnavailable} {
		status, answer := sign(id)
		require.Equal(t, []any{want, ""}, []any{status, answer}, id)
	}
	status, answer := sign(memo.String())
	require.Equal(t, []any{http.StatusUnprocessableEntity, `{"message":"Memo PDF supports at most 20 images"}`}, []any{status, answer})
	// The fixtures carry valid synthetic signatures, with DocMDP P=1 on the certified one.
	approval, err := os.ReadFile("testdata/signing/approval-signature.pdf")
	require.NoError(t, err)
	certified, err := os.ReadFile("testdata/signing/certified-no-changes.pdf")
	require.NoError(t, err)
	for _, tc := range []struct {
		pdf     []byte
		refusal app.PDFSigningRefusal
	}{
		{approval, app.PDFCosigningNotAvailable},
		{certified, app.PDFCertifiedNoChanges},
	} {
		id := document("pdf")
		file := plantLegacyRepairFile(t, pool, id, target, "signed-input.pdf", "application/pdf", tc.pdf, true)
		_, err = pool.Exec(ctx, `UPDATE document SET content_file_id=$2 WHERE id=$1`, id, file)
		require.NoError(t, err)
		status, answer := sign(id.String())
		require.Equal(t, http.StatusUnprocessableEntity, status)
		require.JSONEq(t, `{"code":"`+string(tc.refusal)+`","message":"`+tc.refusal.Error()+`"}`, answer)
	}
	_, err = pool.Exec(ctx, `UPDATE storage_bucket SET quota_bytes=0 WHERE entity_id=$1`, bucket)
	require.NoError(t, err)
	status, answer = sign(contract.String())
	require.Equal(t, []any{http.StatusUnprocessableEntity, `{"message":"QUOTA_EXCEEDED"}`}, []any{status, answer}, "the preview's bucket is full")
	_, err = pool.Exec(ctx, `UPDATE storage_bucket SET quota_bytes=NULL WHERE entity_id=$1`, bucket)
	require.NoError(t, err)
	status, _ = call("/internal/document/"+contract.String()+"/signature", "{")
	require.Equal(t, http.StatusServiceUnavailable, status, "a request that is no request of core's")
	unstaged := *handler
	unstaged.ingest = &app.FileIngestService{Staging: unstageable{}}
	status, _ = routes(&unstaged, gateway)("/internal/document/"+contract.String()+"/signature", string(body))
	require.Equal(t, http.StatusServiceUnavailable, status, "a preview that cannot be staged")
	require.Equal(t, []any{0, 0}, []any{previews(), len(starts)}, "no refusal stored a preview or started a journey")

	status, answer = sign(contract.String())
	require.Equal(t, http.StatusOK, status, answer)
	var journey app.SigningJourney
	require.NoError(t, json.Unmarshal([]byte(answer), &journey))
	require.Equal(t, app.SigningJourney{Preview: journey.Preview, Size: int64(len(content)), RedirectURL: "https://consent.example/authorize", ExpiresAt: expires}, journey)
	require.Equal(t, []started{{start, journey.Preview, content}}, starts, "the journey starts on the preview's bytes")
	var mime, attached string
	var hash []byte
	var inBucket, creator uuid.UUID
	var owner *uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT mime,attachment_state,content_hash,bucket_id,created_by,owner_entity_id FROM file WHERE id=$1`,
		journey.Preview).Scan(&mime, &attached, &hash, &inBucket, &creator, &owner))
	sum := sha256.Sum256(content)
	require.Equal(t, []any{"application/pdf", "never", sum[:], bucket, signer, (*uuid.UUID)(nil)}, []any{mime, attached, hash, inBucket, creator, owner},
		"a temporary of the signer in the document's bucket, its bytes the document's")

	signed := plantLegacyRepairFile(t, pool, contract, target, "signed.pdf", "application/pdf", []byte("%PDF- signed"), true)
	tampered := plantLegacyRepairFile(t, pool, contract, target, "tampered.pdf", "application/pdf", []byte("%PDF- tampered"), true)
	verify := func(file string) (int, string) { return call("/internal/file/"+file+"/verification", "") }
	for file, want := range map[uuid.UUID]string{signed: `{"integrity":true,"reasons":["reason"]}`, tampered: `{"integrity":false,"reasons":["reason"]}`} {
		status, answer = verify(file.String())
		require.Equal(t, http.StatusOK, status)
		require.JSONEq(t, want, answer)
	}
	for _, file := range []string{uuid.NewString(), "no-file"} {
		status, _ = verify(file)
		require.Equal(t, http.StatusNotFound, status, file)
	}
	refused = errors.New("the SDK refuses")
	status, _ = verify(tampered.String())
	require.Equal(t, http.StatusServiceUnavailable, status)
	status, _ = sign(contract.String())
	require.Equal(t, []any{http.StatusServiceUnavailable, 2}, []any{status, previews()}, "a failed start leaves its preview to the removal of temporaries")

	refused = nil

	// core's verdict over the same routes: recorded for the stored bytes, never for a warm cache copy that no longer is them
	router := chi.NewRouter()
	signatureRoutes(router, handler, pdfs, gateway)
	legacyRoutes(router, handler)
	server := httptest.NewUnstartedServer(router)
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	var attestation uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO attestation(kind_id,subject_entity_id,subject_hash,issuer_actor_id,format,payload_file_id,claims,status)
 SELECT id,$1,'\x0a0b'::bytea,$2,'pades',$3,'{}','valid' FROM attribute_type WHERE namespace='trust' AND name='content_signature' RETURNING id`,
		contract, signer, signed).Scan(&attestation))
	documents := &app.DocumentService{Signing: store, Trust: trust.New(server.URL),
		Guard: &app.AuthzGuard{Access: store.Credentials(), Logger: zap.NewNop()}}
	as := app.WithActor(ctx, app.ActorContext{Requester: signer, Effective: signer})
	recorded := func() (verification string, at time.Time) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT verification::text,verified_at FROM attestation WHERE id=$1`, attestation).Scan(&verification, &at))
		return verification, at
	}
	_, err = documents.VerifyAttestation(as, attestation)
	require.NoError(t, err)
	verdict, at := recorded()
	require.JSONEq(t, `{"status":"VERIFIED"}`, verdict)
	alter := func(from, to string) { // one warm copy, the same size
		t.Helper()
		changed := 0
		require.NoError(t, filepath.WalkDir(cached, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			content, err := os.ReadFile(path) // #nosec G304,G122 -- the test's own cache directory
			if err != nil || string(content) != from {
				return err
			}
			changed++
			return os.WriteFile(path, []byte(to), 0o600) // #nosec G703,G122 -- as above
		}))
		require.Equal(t, 1, changed, "the warm copy of %q", from)
	}
	alter("%PDF- signed", "%PDF- forged")
	verdicts = 0
	status, _ = verify(signed.String())
	require.Equal(t, []any{http.StatusServiceUnavailable, 0}, []any{status, verdicts}, "the SDK is not asked about other bytes than the stored ones")
	_, err = documents.VerifyAttestation(as, attestation)
	require.ErrorIs(t, err, domain.ErrUnavailable)
	again, unchanged := recorded()
	require.Equal(t, []any{verdict, at}, []any{again, unchanged}, "no verdict recorded")

	// nor is a changed copy ever rendered, stored as a preview or signed: the stored PDF, the Office source and what collab reads
	office := document("office_text")
	_, err = pool.Exec(ctx, `UPDATE document SET content_file_id=$2 WHERE id=$1`, office,
		plantLegacyRepairFile(t, pool, office, target, "plan.docx", "application/octet-stream", []byte("the plan"), true))
	require.NoError(t, err)
	pdfs.Office = func(_ context.Context, _ string, content io.Reader) (io.ReadCloser, error) {
		source, err := io.ReadAll(content)
		return io.NopCloser(strings.NewReader("%PDF- " + string(source))), err
	}
	status, answer = sign(office.String())
	require.Equal(t, http.StatusOK, status, answer)
	alter(string(content), strings.Replace(string(content), "the contract", "a  forgery!!", 1))
	alter("the plan", "the scam")
	journeys, stored := len(starts), previews()
	for _, id := range []uuid.UUID{contract, office} {
		status, answer = sign(id.String())
		require.Equal(t, []any{http.StatusServiceUnavailable, ""}, []any{status, answer}, id)
	}
	require.Equal(t, []any{journeys, stored}, []any{len(starts), previews()}, "no journey starts and no preview is stored")
	var source uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT content_file_id FROM document WHERE id=$1`, office).Scan(&source))
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/internal/file/"+source.String()+"/content", nil)
	require.NoError(t, err)
	response, err := h2cClient().Do(request) //nolint:gosec // the test's own server
	if err == nil {
		_, err = io.ReadAll(response.Body)
		require.NoError(t, response.Body.Close())
	}
	require.Error(t, err, "collab's read of a changed copy is a broken stream, never the file")

	// a rendered PDF above the removed 20 MiB signing limit starts its journey on all of its bytes
	status, answer = sign(board.String())
	require.Equal(t, http.StatusOK, status, answer)
	require.NoError(t, json.Unmarshal([]byte(answer), &journey))
	require.Equal(t, int64(len(boardPDFHead)+25<<20), journey.Size)
	require.Len(t, starts[len(starts)-1].pdf, len(boardPDFHead)+25<<20, "the journey starts on the whole rendered PDF")

	unsigned := routes(handler, nil)
	for _, path := range []string{"/internal/document/" + contract.String() + "/signature", "/internal/file/" + signed.String() + "/verification"} {
		status, _ = unsigned(path, string(body))
		require.Equal(t, http.StatusServiceUnavailable, status, "no signer: %s", path)
	}
}

// boardPDFHead starts the whiteboard's rendered PDF, so the stage detects a PDF in the 25 MiB that follow.
const boardPDFHead = "%PDF-1.4\n"

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { return len(p), nil }

type failingRead struct{}

func (failingRead) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

type unstageable struct{ app.BlobStorage }

func (unstageable) Stage(context.Context) (app.StagedBlob, error) {
	return nil, errors.New("the stage is full")
}
