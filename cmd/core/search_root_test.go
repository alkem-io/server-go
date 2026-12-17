package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/geoapify"
	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/kratos"
	"github.com/alkem-io/server-go/internal/testkit"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type opsResult struct {
	Command      string
	Ok           bool
	AuditEntryID uuid.UUID
}

const opsDocument = `mutation($c:String!){ops(command:$c){command ok auditEntryId}}`

func TestOpsReindexCommitsAuditAndOutboxCommand(t *testing.T) {
	t.Parallel()
	var ops *app.OpsService
	f := newFileFixture(t, func(s *app.Services, _ *postgres.Store) { ops = s.Ops })
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'operations-admin')`, f.outsider)
	require.NoError(t, err)
	audits := func() (n int) {
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_entry WHERE category='platform_operations' AND action='reindex'`).Scan(&n))
		return n
	}
	reindex := func(actor uuid.UUID, command string) (fileAnswer, opsResult) {
		answer := f.do(t, actor, opsDocument, map[string]any{"c": command})
		var data struct{ Ops opsResult }
		if len(answer.Errors) == 0 {
			require.NoError(t, json.Unmarshal(answer.Data, &data))
		}
		return answer, data.Ops
	}
	require.False(t, ops.SearchEnabled)
	ops.SearchEnabled = true
	commands := func() (n int) {
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM outbox WHERE kind=$1`, app.SearchReindexKind).Scan(&n))
		return n
	}

	answer, result := reindex(f.outsider, "reindex")
	require.Empty(t, answer.Errors)
	require.True(t, result.Ok)
	require.Equal(t, "reindex", result.Command)
	var category, action, outcome string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT category,action,outcome FROM audit_entry WHERE id=$1`, result.AuditEntryID).Scan(&category, &action, &outcome))
	require.Equal(t, []string{"platform_operations", "reindex", "requested"}, []string{category, action, outcome})
	var commandAudit uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (payload->>'audit_id')::uuid FROM outbox WHERE kind=$1`, app.SearchReindexKind).Scan(&commandAudit))
	require.Equal(t, result.AuditEntryID, commandAudit)

	answer, _ = reindex(f.admin, "reindex")
	require.Equal(t, []string{"FORBIDDEN"}, answer.codes(), "the operations privilege on the platform only")
	statement := "DecideAccess"
	f.faults.fail.Store(&statement)
	answer, _ = reindex(f.outsider, "reindex")
	f.faults.fail.Store(nil)
	require.NotEmpty(t, answer.codes(), "operations refuses to enqueue when the privilege check fails")
	require.Equal(t, 1, audits())
	require.Equal(t, 1, commands())
	statement = "AppendAuditEntry"
	f.faults.fail.Store(&statement)
	answer, _ = reindex(f.outsider, "reindex")
	f.faults.fail.Store(nil)
	require.NotEmpty(t, answer.codes(), "no pass without its audit entry")
	answer, _ = reindex(f.outsider, "outbox-replay")
	require.Equal(t, []string{"VALIDATION"}, answer.codes(), "outbox replay still validates its own input")
	require.Equal(t, 1, audits(), "a refused command has no effect")
	require.Equal(t, 1, commands())
	statement = "InsertOutbox"
	f.faults.fail.Store(&statement)
	answer, _ = reindex(f.outsider, "reindex")
	f.faults.fail.Store(nil)
	require.NotEmpty(t, answer.codes(), "a failed enqueue rolls back the audit too")
	require.Equal(t, 1, audits())
	require.Equal(t, 1, commands())

	ops.SearchEnabled = false
	answer, result = reindex(f.outsider, "reindex")
	require.Empty(t, answer.Errors)
	require.False(t, result.Ok)
	require.NotEqual(t, uuid.Nil, result.AuditEntryID)
	require.Equal(t, 2, audits())
	require.Equal(t, 1, commands())
}

func TestCoreOpsRefreshGeoOverHTTP(t *testing.T) {
	// Serial: asserts a latency budget.
	var ops *app.OpsService
	var store *postgres.Store
	f := newFileFixture(t, func(s *app.Services, p *postgres.Store) { ops, store = s.Ops, p })
	ctx := t.Context()
	operator := f.outsider
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'operations-admin')`, operator)
	require.NoError(t, err)

	var incomplete uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('organization',platform_id(),'geo-about','Geo About',NULL,NULL,$1)`, operator).Scan(&incomplete))
	locations := map[uuid.UUID]string{
		f.space: `{"city":"Delft","country":"NL"}`, f.member: `{"city":"No match","country":"NL"}`,
		f.admin: `{"city":"Already","country":"NL","lat":4,"lng":5}`, operator: `{"city":"No country","country":" \t "}`,
		incomplete: `{"city":"Unavailable","country":"NL","lat":2}`,
	}
	for id, location := range locations {
		_, err := f.pool.Exec(ctx, `UPDATE profile SET location=$2::jsonb WHERE entity_id=$1`, id, location)
		require.NoError(t, err)
	}

	var providerCalls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerCalls.Add(1)
		assert.Equal(t, "NL", r.URL.Query().Get("country"))
		switch r.URL.Query().Get("city") {
		case "Delft":
			_, _ = fmt.Fprint(w, `{"results":[{"lat":52,"lon":4}]}`)
		case "No match":
			_, _ = fmt.Fprint(w, `{"results":[]}`)
		case "Unavailable":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			t.Error("ineligible address reached the geocoder")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(provider.Close)
	endpoint, err := url.Parse(provider.URL)
	require.NoError(t, err)
	core, err := coreServiceActor(ctx, store)
	require.NoError(t, err)
	consumer := app.GeocodingConsumer{Actor: core, Read: store.AboutLocationToGeocode, Store: store.StoreAboutCoordinates,
		Find: (geoapify.Client{Endpoint: *endpoint, HTTP: provider.Client(), APIKey: "fixture"}).Geocode}

	const operation = `mutation($args:JSON){ops(command:"refresh-geo",args:$args){command ok auditEntryId output}}`
	call := func(actor uuid.UUID, variables map[string]any) (fileAnswer, testkit.BudgetSample) {
		start := time.Now()
		answer := f.do(t, actor, operation, variables)
		return answer, testkit.BudgetSample{SQLQueries: answer.Extensions.SQLQueries, SQLControls: answer.Extensions.SQLControls, Elapsed: time.Since(start)}
	}
	expectReceipt := func(answer fileAnswer, expected string) {
		t.Helper()
		require.Empty(t, answer.Errors)
		var data struct {
			Ops struct {
				opsResult
				Output json.RawMessage
			}
		}
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		require.True(t, data.Ops.Ok)
		require.Equal(t, "refresh-geo", data.Ops.Command)
		require.JSONEq(t, expected, string(data.Ops.Output))
		var payload json.RawMessage
		var initiator, subject uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT initiator_id,subject_id,payload FROM audit_entry WHERE id=$1
 AND category='platform_operations' AND action='refresh-geo' AND outcome='completed'`, data.Ops.AuditEntryID).Scan(&initiator, &subject, &payload))
		require.Equal(t, []uuid.UUID{operator, entity.PlatformID}, []uuid.UUID{initiator, subject})
		require.JSONEq(t, expected, string(payload))
	}
	queued := func() []uuid.UUID {
		var ids []uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg(aggregate_id ORDER BY id) FROM outbox WHERE kind=$1`, app.AboutLocationChanged).Scan(&ids))
		return ids
	}
	denied, deniedSample := call(f.member, nil)
	require.Equal(t, []string{"FORBIDDEN"}, denied.codes())
	require.Empty(t, queued())
	disabled, disabledSample := call(operator, nil)
	expectReceipt(disabled, `{"enabled":false,"queued":0}`)
	require.Empty(t, queued())

	ops.GeocodingEnabled = true
	invalid, _ := call(operator, map[string]any{"args": map[string]string{"city": "Delft"}})
	require.Equal(t, []string{"VALIDATION"}, invalid.codes())
	statement := "InsertOutbox"
	f.faults.fail.Store(&statement)
	failed, _ := call(operator, nil)
	f.faults.fail.Store(nil)
	require.NotEmpty(t, failed.Errors)
	require.Empty(t, queued())
	var failures int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE category='platform_operations'
 AND action='refresh-geo' AND outcome='failed' AND subject_id=platform_id() AND initiator_id=$1`, operator).Scan(&failures))
	require.Equal(t, 1, failures)

	answer, enabledSample := call(operator, map[string]any{"args": map[string]any{}})
	expectReceipt(answer, `{"enabled":true,"queued":3}`)
	ids := queued()
	require.ElementsMatch(t, []uuid.UUID{f.space, f.member, incomplete}, ids)
	require.Zero(t, providerCalls.Load(), "the mounted command only enqueues")
	for _, id := range ids {
		err := consumer.Handle(ctx, app.OutboxMessage{AggregateID: id, Kind: app.AboutLocationChanged})
		if id == incomplete {
			require.ErrorContains(t, err, "503")
		} else {
			require.NoError(t, err)
		}
	}
	require.EqualValues(t, 3, providerCalls.Load())
	locations[f.space] = `{"city":"Delft","country":"NL","lat":52,"lng":4}`
	for id, expected := range locations {
		var actual json.RawMessage
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT location FROM profile WHERE entity_id=$1`, id).Scan(&actual))
		require.JSONEq(t, expected, string(actual))
	}

	ops.GeocodingEnabled = false
	samples := []testkit.BudgetSample{deniedSample, disabledSample, enabledSample}
	for len(samples) < testkit.BudgetWarmups+testkit.BudgetMeasurements {
		answer, sample := call(operator, nil)
		require.Empty(t, answer.Errors)
		samples = append(samples, sample)
	}
	testkit.AssertBudget(t, operation, "operator geocode enqueue", samples)
	t.Logf("geocode SQL: denied=%d/%d disabled=%d/%d one-page=%d/%d", deniedSample.SQLQueries, deniedSample.SQLControls,
		disabledSample.SQLQueries, disabledSample.SQLControls, enabledSample.SQLQueries, enabledSample.SQLControls)
}

func TestCoreOpsRefreshAvatarOverHTTP(t *testing.T) {
	// Serial: starts its own service containers.
	var ops *app.OpsService
	var store *postgres.Store
	f := newFileFixture(t, func(s *app.Services, p *postgres.Store) { ops, store = s.Ops, p })
	ctx := t.Context()
	operator, owner, other := f.outsider, f.member, f.admin
	subject := uuid.New()
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'operations-admin')`, operator)
	require.NoError(t, err)
	var bucket uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT entity_bucket($1)`, owner).Scan(&bucket))
	imageData := image.NewRGBA(image.Rect(0, 0, 240, 240))
	imageData.SetRGBA(0, 0, color.RGBA{R: 255, A: 255})
	var picture bytes.Buffer
	require.NoError(t, png.Encode(&picture, imageData))

	var pictureLocator atomic.Pointer[string]
	pictureLocator.Store(new(""))
	var identityReads, imageRequests atomic.Int32
	imageServer := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { imageRequests.Add(1) }))
	t.Cleanup(imageServer.Close)
	identity := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identityReads.Add(1)
		assert.Equal(t, "/admin/identities/"+subject.String(), r.URL.Path)
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"id": subject, "traits": map[string]string{"picture": *pictureLocator.Load()}}))
	}))
	t.Cleanup(identity.Close)
	ops.AvatarPicture = kratos.NewClient(identity.URL, "").AvatarPicture

	filePublic := ""
	if binary := os.Getenv("SEARCH_TEST_FILE_BINARY"); binary != "" {
		filePublic = mountAvatarRepairFile(t, f, store, ops, binary)
	} else {
		// Native CI's non-vips build keeps the Core transaction witness. The package gate
		// supplies the real vips File binary to exercise the same cases across both mains.
		ops.AvatarFiles = avatarIngestFixture{store: func(candidate app.InternalFileCreate, data []byte) uuid.UUID {
			require.Equal(t, bucket, candidate.Bucket)
			require.True(t, candidate.Temporary)
			require.Equal(t, operator, candidate.Creator)
			dims, _, err := image.DecodeConfig(bytes.NewReader(data))
			require.NoError(t, err)
			return f.upload(t, candidate.Bucket, candidate.Creator, candidate.MIME, dims.Width, dims.Height)
		}}
	}

	const operation = `mutation($args:JSON){ops(command:"refresh-avatars",args:$args){command ok auditEntryId output}}`
	type result struct {
		opsResult
		Output struct {
			ProfileID uuid.UUID
			FileID    *uuid.UUID
			Status    string
		}
	}
	call := func(actor, profile uuid.UUID, status string) (result, testkit.BudgetSample) {
		t.Helper()
		start := time.Now()
		answer := f.do(t, actor, operation, map[string]any{"args": map[string]any{"profileId": profile}})
		sample := testkit.BudgetSample{SQLQueries: answer.Extensions.SQLQueries, SQLControls: answer.Extensions.SQLControls, Elapsed: time.Since(start)}
		var data struct{ Ops result }
		switch status {
		case "FORBIDDEN", "NOT_FOUND", "VALIDATION", "UNAVAILABLE":
			require.Equal(t, []string{status}, answer.codes(), "%s", answer.Errors)
		default:
			require.Empty(t, answer.Errors)
			require.NoError(t, json.Unmarshal(answer.Data, &data))
			require.Equal(t, status, data.Ops.Output.Status)
			require.Equal(t, profile, data.Ops.Output.ProfileID)
			require.Equal(t, "refresh-avatars", data.Ops.Command)
			require.True(t, data.Ops.Ok)
			var initiator, target uuid.UUID
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT initiator_id,subject_id FROM audit_entry WHERE id=$1
 AND action='refresh-avatars' AND category='platform_operations' AND outcome='completed'`, data.Ops.AuditEntryID).Scan(&initiator, &target))
			require.Equal(t, actor, initiator)
			require.Equal(t, profile, target)
		}
		return data.Ops, sample
	}

	_, denied := call(other, owner, "FORBIDDEN")
	call(operator, uuid.New(), "NOT_FOUND")
	absent, noSource := call(operator, owner, "source_absent")
	require.Nil(t, absent.Output.FileID)
	require.Zero(t, identityReads.Load())

	_, err = f.pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at,provider_confirmed)
 VALUES($1,'kratos',$2,'bound',now(),true)`, owner, subject.String())
	require.NoError(t, err)
	call(operator, owner, "source_absent")
	require.EqualValues(t, 1, identityReads.Load())
	for _, unsafe := range []struct{ uri, result string }{
		{"http://127.0.0.1:1/avatar", "VALIDATION"},
		{imageServer.URL, "UNAVAILABLE"},
		{"https://name:secret@127.0.0.1/avatar", "VALIDATION"},
	} {
		pictureLocator.Store(&unsafe.uri)
		call(operator, owner, unsafe.result)
	}
	require.Zero(t, imageRequests.Load(), "the resolved loopback peer must never receive a picture request")
	failedReceipts := func() (n int) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE subject_id=$1 AND initiator_id=$2
 AND category='platform_operations' AND outcome='failed' AND action='refresh-avatars'`, owner, operator).Scan(&n))
		return n
	}
	require.Equal(t, 3, failedReceipts())

	var undersized bytes.Buffer
	require.NoError(t, png.Encode(&undersized, image.NewRGBA(image.Rect(0, 0, 32, 32))))
	ops.AvatarPicture = func(context.Context, uuid.UUID, int64) ([]byte, error) { return undersized.Bytes(), nil }
	call(operator, owner, "VALIDATION")
	require.Equal(t, 4, failedReceipts(), "the slot refused an ingested image")
	var slot *uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT avatar_file_id FROM profile WHERE entity_id=$1`, owner).Scan(&slot))
	require.Nil(t, slot)

	if filePublic != "" {
		ops.AvatarPicture = func(context.Context, uuid.UUID, int64) ([]byte, error) { return picture.Bytes(), nil }
		_, err := f.pool.Exec(ctx, `UPDATE storage_bucket SET quota_bytes=0 WHERE entity_id=$1`, bucket)
		require.NoError(t, err)
		answer := f.do(t, operator, operation, map[string]any{"args": map[string]any{"profileId": owner}})
		require.Equal(t, []string{"VALIDATION"}, answer.codes())
		require.Equal(t, "QUOTA_EXCEEDED", answer.Errors[0].Message)
		_, err = f.pool.Exec(ctx, `UPDATE storage_bucket SET quota_bytes=NULL WHERE entity_id=$1`, bucket)
		require.NoError(t, err)
	}
	var fetches int
	ops.AvatarPicture = func(_ context.Context, id uuid.UUID, limit int64) ([]byte, error) {
		require.Equal(t, subject, id)
		require.GreaterOrEqual(t, limit, int64(picture.Len()))
		fetches++
		return picture.Bytes(), nil
	}
	created, repaired := call(operator, owner, "repaired")
	require.NotNil(t, created.Output.FileID)
	id := *created.Output.FileID
	var locators int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM link WHERE owner_entity_id=$1 AND file_id=$2
 AND role=link_protocol_role('mxc_avatar') AND uri='mxc://core/'||id`, owner, id).Scan(&locators))
	require.Equal(t, 1, locators, "a repaired avatar gets its Matrix locator, as any avatar write")
	var attachedFile, attachmentOwner, attachmentBucket uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT p.avatar_file_id,f.owner_entity_id,f.bucket_id
 FROM profile p JOIN file f ON f.id=p.avatar_file_id WHERE p.entity_id=$1`, owner).Scan(&attachedFile, &attachmentOwner, &attachmentBucket))
	require.Equal(t, []uuid.UUID{id, owner, bucket}, []uuid.UUID{attachedFile, attachmentOwner, attachmentBucket})
	retry, alreadyLocal := call(operator, owner, "already_local")
	require.Equal(t, created.Output.FileID, retry.Output.FileID)
	require.Equal(t, 1, fetches)

	if filePublic != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, filePublic+"/api/files/"+id.String(), nil)
		require.NoError(t, err)
		req.Header.Set(middleware.ForwardedActorIDHeader, owner.String())
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		dimensions, _, err := image.DecodeConfig(resp.Body)
		require.NoError(t, err)
		require.Equal(t, image.Point{X: 240, Y: 240}, image.Pt(dimensions.Width, dimensions.Height))
	}

	// A concurrent write to the empty slot wins over bytes already being fetched.
	_, err = f.pool.Exec(ctx, `UPDATE profile SET avatar_file_id=NULL WHERE entity_id=$1`, owner)
	require.NoError(t, err)
	fetch := ops.AvatarPicture
	ops.AvatarPicture = func(ctx context.Context, subject uuid.UUID, limit int64) ([]byte, error) {
		_, err := f.pool.Exec(ctx, `UPDATE profile SET avatar_file_id=$2 WHERE entity_id=$1`, owner, id)
		require.NoError(t, err)
		return fetch(ctx, subject, limit)
	}
	winner, _ := call(operator, owner, "already_local")
	require.Equal(t, &id, winner.Output.FileID)
	require.Equal(t, 2, fetches)

	var count int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM file WHERE owner_entity_id=$1`, owner).Scan(&count))
	require.Equal(t, 1, count)
	samples := []testkit.BudgetSample{denied, noSource, repaired, alreadyLocal}
	for len(samples) < testkit.BudgetWarmups+testkit.BudgetMeasurements {
		_, sample := call(operator, owner, "already_local")
		samples = append(samples, sample)
	}
	testkit.AssertBudget(t, operation, "operator avatar repair", samples)
	t.Logf("avatar SQL: denied=%d/%d absent=%d/%d repaired=%d/%d already-local=%d/%d", denied.SQLQueries, denied.SQLControls,
		noSource.SQLQueries, noSource.SQLControls, repaired.SQLQueries, repaired.SQLControls, alreadyLocal.SQLQueries, alreadyLocal.SQLControls)
}

type avatarIngestFixture struct {
	store func(app.InternalFileCreate, []byte) uuid.UUID
}

func (f avatarIngestFixture) Ingest(_ context.Context, input app.InternalFileCreate, data []byte) (uuid.UUID, error) {
	return f.store(input, data), nil
}

func (f avatarIngestFixture) ReadBlob(context.Context, [32]byte, int64) ([]byte, error) {
	return nil, fmt.Errorf("avatar repair does not read an existing blob")
}

func mountAvatarRepairFile(t *testing.T, f *fileFixture, store *postgres.Store, ops *app.OpsService, binary string) string {
	t.Helper()
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO storage_target(name,kind,endpoint) VALUES('avatar-fs','fs',$1)`, t.TempDir())
	require.NoError(t, err)
	access := httptest.NewUnstartedServer(internalRouter(store, zap.NewNop()))
	access.Config.Protocols = new(http.Protocols)
	access.Config.Protocols.SetUnencryptedHTTP2(true)
	access.Start()
	t.Cleanup(access.Close)

	port, internalPort := runtimeStartupPort(t), runtimeStartupPort(t)
	public := "http://127.0.0.1:" + strconv.Itoa(port)
	private := "127.0.0.1:" + strconv.Itoa(internalPort)
	command := exec.CommandContext(ctx, binary) //nolint:gosec // The gate supplies its prebuilt local cmd/file binary.
	command.Env = append(os.Environ(), "DATABASE_URL="+runtimeStartupDatabase(t, f.pool), "CORE_INTERNAL_URL="+access.URL,
		"FILE_PORT="+strconv.Itoa(port), "FILE_INTERNAL_ADDRESS="+private, "FILE_CACHE_DIR="+t.TempDir(),
		"FILE_CACHE_BYTES=1048576", "FILE_STORAGE_CREDENTIALS=", "FILE_REPLICA_INTERVAL=10s",
		"DB_TRANSACTION_TIMEOUT=30s", "UPLOAD_PUBLIC_KEYS="+coreUploadPublicKeys(t))
	log, err := os.Create(filepath.Join(t.TempDir(), "file.log"))
	require.NoError(t, err)
	command.Stdout, command.Stderr = log, log
	require.NoError(t, command.Start())
	t.Cleanup(func() {
		_ = command.Process.Signal(syscall.SIGTERM)
		_ = command.Wait()
		_ = log.Close()
		if t.Failed() {
			lines, _ := os.ReadFile(log.Name())
			t.Log(string(lines))
		}
	})
	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, public+"/health", nil)
		if err != nil {
			return false
		}
		resp, err := (&http.Client{Timeout: time.Second}).Do(req)
		if err != nil {
			return false
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 15*time.Second, 50*time.Millisecond)
	ops.AvatarFiles = httpadapter.NewFileIngestClient("http://" + private)
	return public
}
