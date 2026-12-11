package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/storage"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
)

func TestMountedFileMetricsFollowUploadDownloadSaveAndReplication(t *testing.T) {
	pool := testkitPool(t)
	owner := uploadingUser(t, pool)
	signer := fileEnv(t)
	listen := reserveAddress(t)
	t.Setenv("FILE_INTERNAL_ADDRESS", listen)
	t.Setenv("FILE_REPLICA_INTERVAL", "30ms")
	first, second := t.TempDir(), t.TempDir()
	port := fileContainerEnv(t, pool, first, t.TempDir())
	_, err := pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint,priority) VALUES('mirror','fs',$1,1000)`, second)
	require.NoError(t, err)
	originals, err := storage.OpenLocal(t.Context(), first)
	require.NoError(t, err)
	plantLegacyRepairFile(t, pool, owner, originals, "legacy.docx", "application/octet-stream", []byte("PK old Office document"), true)
	base := serveFileTestContainer(t, port)
	internal := "http://" + listen
	for _, route := range []string{"/metrics", "/internal/debug/vars"} {
		status, _, _ := fetch(t, base+route)
		require.Equal(t, http.StatusNotFound, status)
	}

	body := []byte("%PDF-1.4\n% upload " + uuid.NewString() + "\n%%EOF\n")
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	uploads := &app.UploadService{Repository: store, Signer: signer, MaxFileSize: int64(len(body))}
	mint := func() app.UploadAuthorizationToken {
		t.Helper()
		ticket, err := uploads.Request(ctx, attachmentUploadRequest(owner, "application/pdf", int64(len(body))))
		require.NoError(t, err)
		return ticket
	}
	ticket := mint()
	created := putFile(t, base+ticket.URL, ticket.Token, "application/pdf", body)
	require.Equal(t, http.StatusCreated, created.status, created.body)
	rawID, ok := created.body["id"].(string)
	require.True(t, ok)
	id, err := uuid.Parse(rawID)
	require.NoError(t, err)
	address := base + "/api/files/" + id.String()
	status, headers, downloaded := fetch(t, address)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, body, downloaded)
	for _, validator := range []string{headers.Get("ETag"), `"different", W/` + headers.Get("ETag")} {
		revalidate, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address, nil)
		require.NoError(t, err)
		revalidate.Header.Set(middleware.ForwardedActorIDHeader, uuid.Nil.String())
		revalidate.Header.Set("If-None-Match", validator)
		revalidated, _ := wopiTestResponse(t, revalidate)
		require.Equal(t, http.StatusNotModified, revalidated)
	}
	status, _, _ = fetch(t, base+"/api/files/"+uuid.NewString())
	require.Equal(t, http.StatusNotFound, status)
	bounded := mint()
	tooLarge := putFile(t, base+bounded.URL, bounded.Token, "application/pdf", append(body, 'x'))
	require.Equal(t, http.StatusRequestEntityTooLarge, tooLarge.status, tooLarge.body)

	replace := func(body string, want int) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPut, internal+"/internal/file/"+id.String()+"/content", strings.NewReader(body))
		require.NoError(t, err)
		status, reply := wopiTestResponse(t, request)
		require.Equal(t, want, status, reply)
	}
	replace("%PDF-1.4\n% replacement\n%%EOF\n", http.StatusOK)
	replace("generic text keeps the current MIME", http.StatusOK)
	replace("", http.StatusUnprocessableEntity)
	replace("GIF89a\x01\x00\x01\x00\x80\x00\x00", http.StatusUnprocessableEntity)

	status, _, payload := fetch(t, internal+"/internal/debug/vars")
	require.Equal(t, http.StatusOK, status)
	var vars struct {
		Storage, Documents, Ingests, Replaces, Repairs map[string]int
		Breakers                                       map[string]string
	}
	var samples map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(payload, &samples))
	for name, values := range map[string]*map[string]int{
		"storage_operations_total": &vars.Storage, "document_operations_total": &vars.Documents,
		"ingest_outcomes_total": &vars.Ingests, "content_replace_outcomes_total": &vars.Replaces,
		"mime_repair_total": &vars.Repairs,
	} {
		require.NoError(t, json.Unmarshal(samples[name], values), name)
	}
	require.NoError(t, json.Unmarshal(samples["resilience_breaker_state"], &vars.Breakers))
	require.Positive(t, vars.Storage["get"])
	require.Positive(t, vars.Storage["put"])
	require.Equal(t, 1, vars.Documents["download"])
	require.Equal(t, 1, vars.Documents["download_failed"])
	require.Equal(t, 2, vars.Documents["download_not_modified"])
	require.Equal(t, 1, vars.Documents["create"])
	require.Equal(t, 2, vars.Documents["replace"])
	require.Equal(t, 1, vars.Ingests["accepted"])
	require.Equal(t, 1, vars.Ingests["rejected_over_limit"])
	require.Equal(t, 1, vars.Replaces["accepted"])
	require.Equal(t, 1, vars.Replaces["rejected_empty"])
	require.Equal(t, 1, vars.Replaces["fallback_generic_sniff"])
	require.Equal(t, 1, vars.Replaces["rejected_mismatch"])
	require.Equal(t, 1, vars.Repairs["relabeled"])
	require.Equal(t, map[string]string{"upload": "closed", "mirror": "closed"}, vars.Breakers)
	// The worker's counter is in memory and the gauges are read from the ledger at each scrape, so one scrape must show them all.
	var scrape string
	require.Eventually(t, func() bool {
		status, _, payload := fetch(t, internal+"/metrics")
		scrape = string(payload)
		return status == http.StatusOK && strings.Contains(scrape, `filebackup_objects_total{result="stored",target="mirror"} 4`) &&
			strings.Contains(scrape, "filebackup_outbox_pending 0\n") && strings.Contains(scrape, "filebackup_under_replicated_objects 0\n") &&
			strings.Contains(scrape, "filebackup_targets_never_verified 0\n")
	}, 5*time.Second, 20*time.Millisecond)
	require.Contains(t, scrape, `filebackup_bytes_stored_total{target="mirror"}`)
	require.Contains(t, scrape, "go_goroutines ")
}

func TestMountedReplicaMetricsReadPendingTerminalAndCoolingState(t *testing.T) {
	pool := testkitPool(t)
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	actor, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	roles := app.ActorContext{Requester: actor, Effective: actor}
	_, err = pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint) VALUES('source','fs','/source'),('mirror','fs','/mirror');
 INSERT INTO blob(content_hash,name,size,committed,created_at) VALUES
  (decode(repeat('11',32),'hex'),repeat('11',32),4,true,now()-interval '2 hours'),
  (decode(repeat('22',32),'hex'),repeat('22',32),4,true,now()-interval '3 hours'),
  (decode(repeat('33',32),'hex'),repeat('33',32),4,false,now()-interval '4 hours');
 INSERT INTO blob_replica(content_hash,target,state,attempts) VALUES
  (decode(repeat('11',32),'hex'),'source','present',1),
  (decode(repeat('11',32),'hex'),'mirror','pending',0),
  (decode(repeat('22',32),'hex'),'mirror','failed',8),
  (decode(repeat('33',32),'hex'),'mirror','pending',0)`)
	require.NoError(t, err)
	circuit := app.NewCircuitBreaker(1, time.Minute)
	metrics := newFileReplicaMetrics()
	router := chi.NewRouter()
	observeFileRoutes(router, roles, map[string]app.BlobStorage{"source": nil, "mirror": nil}, circuit, store, &app.FileMetrics{}, metrics, zap.NewNop())
	read := func(path string) string {
		t.Helper()
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, response.Code)
		return response.Body.String()
	}
	payload := read("/metrics")
	for _, row := range []string{"filebackup_outbox_pending 1\n", "filebackup_under_replicated_objects 2\n",
		"filebackup_terminal_replicas 1\n", "filebackup_targets_never_verified 1\n", "filebackup_targets_circuit_open 0\n"} {
		require.Contains(t, payload, row)
	}
	require.Contains(t, payload, "# TYPE filebackup_terminal_replicas gauge")
	require.NotContains(t, payload, "filebackup_deadletter_total")
	_, ageRow, found := strings.Cut(payload, "\nfilebackup_oldest_pending_age_seconds ")
	require.True(t, found)
	ageText, _, _ := strings.Cut(ageRow, "\n")
	age, err := strconv.ParseFloat(ageText, 64)
	require.NoError(t, err)
	require.Positive(t, age)
	require.Less(t, age, float64(60), "new replica work for an hours-old blob starts with a recent timestamp")
	circuit.Record("mirror", false)
	payload = read("/metrics")
	require.Contains(t, payload, "filebackup_targets_circuit_open 1\n")
	require.Contains(t, payload, "filebackup_oldest_pending_age_seconds 0\n")
	require.Contains(t, payload, "filebackup_outbox_pending 1\n")
	require.Contains(t, read("/internal/debug/vars"), `"mirror":"open"`)

	work := app.BlobReplication{Target: "mirror"}
	metrics.observe(work, app.ErrReplicaTargetStalled)
	metrics.observe(work, app.ErrReplicaSource)
	payload = read("/metrics")
	require.Contains(t, payload, "filebackup_object_timeout_total 1\n")
	require.Contains(t, payload, "filebackup_source_gone_total 1\n")
	require.Contains(t, payload, `filebackup_objects_total{result="failed",target="mirror"} 1`)
}

type refusalMetricSampler struct{}

func (refusalMetricSampler) SampleFileReplicaMetrics(context.Context, []string) (app.ReplicaMetrics, error) {
	return app.ReplicaMetrics{}, errors.New("sample unavailable")
}

func TestMountedReplicaMetricsReportSampleFailureWithoutStaleGauges(t *testing.T) {
	router := chi.NewRouter()
	observeFileRoutes(router, app.ActorContext{}, nil, app.NewCircuitBreaker(1, time.Minute), refusalMetricSampler{},
		&app.FileMetrics{}, newFileReplicaMetrics(), zap.NewNop())
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, response.Code)
	payload := response.Body.String()
	require.Contains(t, payload, "filebackup_metrics_sample_errors_total 1\n")
	require.NotContains(t, payload, "filebackup_outbox_pending")
}

func TestFileIngestMetricOutcomeLabels(t *testing.T) {
	metrics := &app.FileMetrics{}
	for _, err := range []error{nil, app.ErrFileSize, &http.MaxBytesError{}, app.ErrImagePixelBudget,
		app.ErrFileMIME, app.ErrFileQuota, app.ErrUploadStalled, io.ErrUnexpectedEOF, context.Canceled, io.ErrClosedPipe} {
		metrics.ObserveIngest(err)
	}
	expected := map[string]int{"accepted": 1, "rejected_over_limit": 2, "rejected_pixel_budget": 1,
		"rejected_bucket_policy": 2, "stalled": 1, "client_abort": 2, "failed_mid_stream": 1}
	observed := map[string]int{}
	require.NoError(t, json.Unmarshal([]byte(metrics.Vars()["ingest_outcomes_total"].String()), &observed))
	require.Equal(t, expected, observed)
}
