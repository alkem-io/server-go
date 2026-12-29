package main

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/logging"
)

func h2cClient() *http.Client {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Protocols: protocols}}
}

func TestBrowserUploadTokenRefusalCarriesLoggedReference(t *testing.T) {
	var logs bytes.Buffer
	logger := logging.New(&logs, "file", logging.Settings{})
	handler := router(fakePinger{}, nil, &app.FileDownloadService{}, &uploadHandler{}, nil, logger)
	req := httptest.NewRequest(http.MethodPut, "/api/storage/"+uuid.NewString()+"/files", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	response := recorder.Result()
	t.Cleanup(func() { require.NoError(t, response.Body.Close()) })
	require.Equal(t, http.StatusUnauthorized, response.StatusCode)
	id, err := uuid.Parse(response.Header.Get(logging.ErrorHeader))
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, id)
	var body struct {
		Error   string    `json:"error"`
		ErrorID uuid.UUID `json:"errorId"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&body))
	require.Equal(t, "invalid_upload_token", body.Error)
	require.Equal(t, id, body.ErrorID)
	var event struct {
		Level   string
		Code    string
		ErrorID uuid.UUID
	}
	require.NoError(t, json.NewDecoder(&logs).Decode(&event))
	require.Equal(t, "error", event.Level)
	require.Equal(t, "HTTP_401", event.Code)
	require.Equal(t, id, event.ErrorID)
}

func TestTrustedFileServiceCreateCopyAndReplace(t *testing.T) {
	pool := testkitPool(t)
	owner, other := uploadingUser(t, pool), uploadingUser(t, pool)
	signer := fileEnv(t)
	public := startFileContainer(t, pool, t.TempDir())
	internal := "http://" + os.Getenv("FILE_INTERNAL_ADDRESS")
	payload := "%PDF-1.4\n% original bytes\n%%EOF\n"
	assertQuotaRefusal := func(raw []byte, header http.Header) {
		t.Helper()
		var body map[string]string
		require.NoError(t, json.Unmarshal(raw, &body))
		require.Len(t, body, 2)
		require.Equal(t, "storage_quota_exceeded", body["error"])
		require.NoError(t, uuid.Validate(body["errorId"]))
		if header != nil {
			require.Equal(t, body["errorId"], header.Get("X-Error-ID"))
		}
	}

	call := func(base, method, path, mime string, body io.Reader) (int, http.Header, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, base+path, body) //nolint:gosec // test listeners
		require.NoError(t, err)
		req.Header.Set("Content-Type", mime)
		client := http.DefaultClient
		if base == internal {
			client = h2cClient()
		}
		resp, err := client.Do(req) //nolint:gosec // test listeners
		require.NoError(t, err)
		defer func() { require.NoError(t, resp.Body.Close()) }()
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, resp.Header, data
	}
	create := func(extra map[string]string) (int, []byte) {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		// A file may precede its bucket and creator, as the legacy client sends it.
		head := make(textproto.MIMEHeader)
		head.Set("Content-Disposition", `form-data; name="file"; filename="x.pdf"`)
		head.Set("Content-Type", "application/pdf")
		part, err := form.CreatePart(head)
		require.NoError(t, err)
		_, err = io.WriteString(part, payload)
		require.NoError(t, err)
		for key, value := range map[string]string{"displayName": "x.pdf", "storageBucketId": owner.String(), "createdBy": other.String()} {
			require.NoError(t, form.WriteField(key, value))
		}
		for key, value := range extra {
			require.NoError(t, form.WriteField(key, value))
		}
		require.NoError(t, form.Close())
		status, _, response := call(internal, http.MethodPost, "/internal/file", form.FormDataContentType(), &body)
		return status, response
	}
	type created struct {
		ID   uuid.UUID `json:"id"`
		Hash string    `json:"externalID"`
	}
	decode := func(status int, data []byte) created {
		t.Helper()
		require.Equal(t, http.StatusCreated, status, string(data))
		require.NotContains(t, string(data), `"reused"`)
		var reply created
		require.NoError(t, json.Unmarshal(data, &reply))
		require.NotEqual(t, uuid.Nil, reply.ID)
		return reply
	}
	headroom := func(bucket uuid.UUID, bytes int) {
		t.Helper()
		_, err := pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=(SELECT COALESCE(sum(size),0) FROM file WHERE bucket_id=$1)+$2::bigint WHERE entity_id=$1`, bucket, int64(bytes))
		require.NoError(t, err)
	}
	one := decode(create(nil))
	headroom(owner, len(payload))
	two := decode(create(nil))
	require.NotEqual(t, one.ID, two.ID)
	require.Equal(t, one.Hash, two.Hash)
	status, rejectedCreate := create(map[string]string{"skipDedup": "false"})
	require.Equal(t, http.StatusBadRequest, status, string(rejectedCreate))
	require.Contains(t, string(rejectedCreate), "skipDedup")
	var count int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE bucket_id=$1 AND content_hash=decode($2,'hex') AND created_by=$3`, owner, one.Hash, other).Scan(&count))
	require.Equal(t, 2, count)
	_, err := pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=NULL WHERE entity_id=$1`, owner)
	require.NoError(t, err)
	status, invalidCreator := create(map[string]string{"createdBy": uuid.NewString()})
	require.Equal(t, http.StatusInternalServerError, status, string(invalidCreator))
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE bucket_id=$1`, owner).Scan(&count))
	require.Equal(t, 2, count, "the database refuses a creator it cannot reference")

	copyBody := `{"sourceId":"` + one.ID.String() + `","destinationBucketId":"` + other.String() + `"`
	copied := func() created {
		t.Helper()
		status, _, data := call(internal, http.MethodPost, "/internal/file/copy", "application/json", strings.NewReader(copyBody+`}`))
		return decode(status, data)
	}
	firstCopy := copied()
	headroom(other, len(payload))
	secondCopy := copied()
	require.NotEqual(t, firstCopy.ID, secondCopy.ID)
	require.Equal(t, one.Hash, firstCopy.Hash)
	status, _, rejectedCopy := call(internal, http.MethodPost, "/internal/file/copy", "application/json",
		strings.NewReader(copyBody+`,"skipDedup":false}`))
	require.Equal(t, http.StatusBadRequest, status, string(rejectedCopy))
	require.Contains(t, string(rejectedCopy), "skipDedup")
	status, failureHeader, quotaRefusal := call(internal, http.MethodPost, "/internal/file/copy", "application/json", strings.NewReader(copyBody+`}`))
	require.Equal(t, http.StatusConflict, status, string(quotaRefusal))
	assertQuotaRefusal(quotaRefusal, failureHeader)
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE bucket_id=$1`, other).Scan(&count))
	require.Equal(t, 2, count, "quota refusal leaves no copy")

	_, err = pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=NULL,max_file_size=1,allowed_mime='{image/png}' WHERE entity_id=$1`, other)
	require.NoError(t, err)
	overUploadLimit := copied()
	require.Equal(t, one.Hash, overUploadLimit.Hash, "an internal copy shares the blob regardless of upload limits")
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE bucket_id=$1`, other).Scan(&count))
	require.Equal(t, 3, count)

	_, err = pool.Exec(t.Context(), `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, owner, one.ID)
	require.NoError(t, err)
	status, _, raw := call(internal, http.MethodPatch, "/internal/file/"+one.ID.String(), "application/json",
		strings.NewReader(`{"expectedStorageBucketId":"`+owner.String()+`","storageBucketId":"`+other.String()+`"}`))
	require.Equal(t, http.StatusBadRequest, status, string(raw))
	require.Contains(t, string(raw), "AKF01")
	_, err = pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=0 WHERE entity_id=$1`, owner)
	require.NoError(t, err)
	status, quotaRefusal = create(nil)
	require.Equal(t, http.StatusConflict, status, string(quotaRefusal))
	assertQuotaRefusal(quotaRefusal, nil)
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM file WHERE bucket_id=$1`, owner).Scan(&count))
	require.Equal(t, 2, count, "quota refusal leaves no created file")
	_, err = pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=NULL WHERE entity_id=$1`, owner)
	require.NoError(t, err)

	ticketContent := []byte("%PDF-1.4\n% browser original bytes\n%%EOF\n")
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: owner, Effective: owner})
	ticket, err := (&app.UploadService{Repository: postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()), Signer: signer, MaxFileSize: 1 << 20}).
		Request(ctx, attachmentUploadRequest(owner, "application/pdf", int64(len(ticketContent))))
	require.NoError(t, err)
	uploaded := putFile(t, public+ticket.URL, ticket.Token, "application/pdf", ticketContent)
	require.Equal(t, http.StatusCreated, uploaded.status, uploaded.body)
	ticketFile := uuid.MustParse(uploaded.body["id"].(string))
	documentID := uuid.New()
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role=replica`); err != nil {
			return err
		}
		if _, err := tx.Exec(t.Context(), `INSERT INTO entity(id,entity_type,parent_id,created_by) VALUES($1,'document',platform_id(),$2)`, documentID, owner); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `INSERT INTO document(id,doc_type,content_file_id,content_version,draft_expires_at)
 VALUES($1,'pdf',$2,41,now()+interval '1 hour')`, documentID, ticketFile)
		return err
	}))
	var draftBefore, draftAfter time.Time
	var version int64
	var updateBefore, updateAfter time.Time
	state := `SELECT d.content_version,d.draft_expires_at,d.updated_at
 FROM file f JOIN document d ON d.content_file_id=f.id WHERE f.id=$1`
	require.NoError(t, pool.QueryRow(t.Context(), state, ticketFile).Scan(&version, &draftBefore, &updateBefore))
	require.EqualValues(t, 41, version)
	grown := "%PDF-1.4\n% different and longer document bytes\n%%EOF\n"
	ticketPath := "/internal/file/" + ticketFile.String() + "/content"
	headroom(owner, len(grown)-len(ticketContent)-1)
	status, failureHeader, raw = call(internal, http.MethodPut, ticketPath, "application/octet-stream", strings.NewReader(grown))
	require.Equal(t, http.StatusConflict, status, string(raw))
	assertQuotaRefusal(raw, failureHeader)
	status, _, raw = call(internal, http.MethodGet, ticketPath, "", nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, ticketContent, raw, "quota refusal keeps the original content")
	headroom(owner, len(grown)-len(ticketContent))
	status, _, raw = call(internal, http.MethodPut, ticketPath, "application/octet-stream", strings.NewReader(grown))
	require.Equal(t, http.StatusOK, status, string(raw))
	require.NoError(t, pool.QueryRow(t.Context(), state, ticketFile).Scan(&version, &draftAfter, &updateAfter))
	require.EqualValues(t, 41, version)
	require.Equal(t, draftBefore, draftAfter)
	require.Equal(t, updateBefore, updateAfter)
	replay := putFile(t, public+ticket.URL, ticket.Token, "application/pdf", ticketContent)
	require.Equal(t, http.StatusOK, replay.status, replay.body)
	require.Equal(t, ticketFile.String(), replay.body["id"])
	_, err = pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=NULL WHERE entity_id=$1`, owner)
	require.NoError(t, err)
	status, _, raw = call(internal, http.MethodPut, ticketPath, "application/octet-stream", strings.NewReader(grown+"% unlimited growth\n"))
	require.Equal(t, http.StatusOK, status, string(raw))

	file := "/internal/file/" + one.ID.String()
	status, _, raw = call(internal, http.MethodGet, file+"/meta", "", nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var meta map[string]any
	require.NoError(t, json.Unmarshal(raw, &meta))
	require.Subset(t, meta, map[string]any{"id": one.ID.String(), "createdBy": other.String(), "storageBucketId": owner.String(), "externalID": one.Hash})
	for _, dropped := range []string{"authorizationId", "tagsetId", "externalReference", "updatedDate"} {
		require.NotContains(t, meta, dropped)
		status, raw = create(map[string]string{dropped: "discarded"})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), dropped)
	}

	replacement := "%PDF-1.4\n% new bytes\n%%EOF\n"
	_, err = pool.Exec(t.Context(), `UPDATE storage_bucket SET quota_bytes=0 WHERE entity_id=$1`, owner)
	require.NoError(t, err)
	status, _, raw = call(internal, http.MethodPut, file+"/content", "application/octet-stream", strings.NewReader(replacement))
	require.Equal(t, http.StatusOK, status, "shrinking needs no headroom: %s", raw)
	var changed created
	require.NoError(t, json.Unmarshal(raw, &changed))
	require.NotEqual(t, one.Hash, changed.Hash)
	status, headers, raw := call(internal, http.MethodGet, file+"/content", "", nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "application/pdf", headers.Get("Content-Type"))
	require.Equal(t, replacement, string(raw))
	status, headers, raw = call(internal, http.MethodGet, "/internal/blob/"+one.Hash+"/content", "", nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "nosniff", headers.Get("X-Content-Type-Options"))
	require.Equal(t, payload, string(raw))
	assertContentRejection := func(status int, headers http.Header, raw []byte, code string) {
		t.Helper()
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		var body struct {
			Code    string
			ErrorID uuid.UUID
		}
		require.NoError(t, json.Unmarshal(raw, &body))
		require.Equal(t, code, body.Code)
		require.NotEqual(t, uuid.Nil, body.ErrorID)
		require.Equal(t, body.ErrorID.String(), headers.Get(logging.ErrorHeader))
	}
	status, headers, raw = call(internal, http.MethodPut, file+"/content", "", strings.NewReader(""))
	assertContentRejection(status, headers, raw, "EMPTY_CONTENT")
	for _, path := range []string{"/internal/file/not-a-uuid/meta", "/internal/file/" + uuid.NewString() + "/meta",
		"/internal/file/not-a-uuid/content", "/internal/file/" + uuid.NewString() + "/content", "/internal/blob/" + strings.Repeat("0", 64) + "/content"} {
		status, _, raw = call(internal, http.MethodGet, path, "", nil)
		require.Equal(t, http.StatusNotFound, status, string(raw))
	}
	for _, hash := range []string{"wrong-length", strings.Repeat("z", 64)} {
		status, _, raw = call(internal, http.MethodGet, "/internal/blob/"+hash+"/content", "", nil)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
	}
	for field, value := range map[string]string{"allowedMimeTypes": "image/png", "maxFileSize": "1", "createdBy": "invalid",
		"temporaryLocation": "maybe", "skipImageProcessing": "true", "storageBucketId": uuid.Nil.String()} {
		status, raw = create(map[string]string{field: value})
		want := http.StatusBadRequest
		switch field {
		case "maxFileSize":
			want = http.StatusRequestEntityTooLarge
		case "allowedMimeTypes":
			want = http.StatusUnsupportedMediaType
		}
		require.Equal(t, want, status, "%s: %s", field, raw)
	}
	var picture bytes.Buffer
	require.NoError(t, png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 3, 2))))
	status, headers, raw = call(internal, http.MethodPut, file+"/content", "image/png", &picture)
	assertContentRejection(status, headers, raw, "MIME_MISMATCH")
	status, _, raw = call(internal, http.MethodPut, "/internal/file/not-a-uuid/content", "text/plain", strings.NewReader("bytes"))
	require.Equal(t, http.StatusNotFound, status, string(raw))
	status, _, raw = call(internal, http.MethodPut, "/internal/file/"+uuid.NewString()+"/content", "text/plain", strings.NewReader("bytes"))
	require.Equal(t, http.StatusNotFound, status, string(raw))
	for label, body := range map[string]string{
		"missing source":  `{"sourceId":"` + uuid.NewString() + `","destinationBucketId":"` + other.String() + `"}`,
		"bad source":      `{"sourceId":"bad","destinationBucketId":"` + other.String() + `"}`,
		"bad destination": `{"sourceId":"` + one.ID.String() + `","destinationBucketId":"bad"}`,
		"bad creator":     copyBody + `,"createdBy":"bad"}`,
		"nil creator":     copyBody + `,"createdBy":"` + uuid.Nil.String() + `"}`,
		"missing bucket":  `{"sourceId":"` + one.ID.String() + `","destinationBucketId":"` + uuid.NewString() + `"}`,
		"bad name":        copyBody + `,"displayName":"../sample.pdf"}`,
		"retired":         copyBody + `,"externalReference":"legacy"}`,
	} {
		status, _, raw = call(internal, http.MethodPost, "/internal/file/copy", "application/json", strings.NewReader(body))
		if label == "missing source" {
			require.Equal(t, http.StatusNotFound, status, string(raw))
		} else {
			require.Equal(t, http.StatusBadRequest, status, "%s: %s", label, raw)
		}
	}
	status, _, _ = call(internal, http.MethodPut, "/internal/files", "", nil)
	require.Equal(t, http.StatusNotFound, status)
	status, _, _ = call(public, http.MethodGet, file+"/content", "", nil)
	require.Equal(t, http.StatusNotFound, status)
}

func TestTrustedCreateRejectsMalformedMultipart(t *testing.T) {
	pool := testkitPool(t)
	bucket := uploadingUser(t, pool)
	startFileContainer(t, pool, t.TempDir())
	endpoint := "http://" + os.Getenv("FILE_INTERNAL_ADDRESS") + "/internal/file"
	client := h2cClient()
	witness := func(t *testing.T, contentType string, body io.Reader, want int, message string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, body) //nolint:gosec // mounted test listener
		require.NoError(t, err)
		req.Header.Set("Content-Type", contentType)
		resp, err := client.Do(req) //nolint:gosec // mounted test listener
		require.NoError(t, err)
		defer func() { require.NoError(t, resp.Body.Close()) }()
		content, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, want, resp.StatusCode, string(content))
		require.Contains(t, string(content), message)
	}
	witness(t, "text/plain", strings.NewReader("no multipart"), http.StatusBadRequest, "invalid multipart form")
	witness(t, "multipart/form-data; boundary=b", strings.NewReader("invalid boundary"), http.StatusBadRequest, "missing file part")
	witness(t, "multipart/form-data; boundary=b", strings.NewReader("--b\r\ninvalid header\r\n\r\n"), http.StatusBadRequest, "aborted")
	witness(t, "multipart/form-data; boundary=b", strings.NewReader("--b\r\nContent-Disposition: form-data; name=\"displayName\"\r\n\r\nunfinished"), http.StatusBadRequest, "aborted")

	const content = "%PDF-1.4\nbody\n%%EOF\n"
	for _, tc := range []struct {
		name, data        string
		fields            [][2]string
		files             int
		code              int
		message           string
		contradictRawFlag bool
	}{
		{name: "missing file", code: 400, message: "missing file part"},
		{name: "duplicate file", files: 2, data: content, code: 400, message: "duplicate file part"},
		// above the removed 16 KiB field and 512-byte display-name limits
		{name: "long display name", files: 1, data: content, fields: [][2]string{{"displayName", strings.Repeat("x", 20<<10)}}, code: 201, message: `"id"`},
		{name: "bad maximum", files: 1, data: content, fields: [][2]string{{"maxFileSize", "-1"}}, code: 400, message: "invalid maxFileSize"},
		{name: "invalid UTF-8", files: 1, data: content, fields: [][2]string{{"displayName", "\xff"}}, code: 400, message: "valid UTF-8"},
		{name: "invalid name", files: 1, data: content, fields: [][2]string{{"displayName", "./bad.pdf"}}, code: 400, message: "path separators"},
		{name: "blank name", files: 1, data: content, fields: [][2]string{{"displayName", "    "}}, code: 400, message: "whitespace-only"},
		{name: "invalid field name", files: 1, data: content, fields: [][2]string{{"café", "x"}}, code: 400, message: "caf_"},
		{name: "invalid raw flag", files: 1, data: content, fields: [][2]string{{"skipImageProcessing", "maybe"}}, code: 400, message: "skipImageProcessing"},
		{name: "contradictory raw flag", files: 1, data: content, fields: [][2]string{{"skipImageProcessing", "true"}}, contradictRawFlag: true, code: 400, message: "contradicts"},
		{name: "the caller's maximum", files: 1, data: content, fields: [][2]string{{"maxFileSize", "4"}}, code: 413, message: "file too large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			require.NoError(t, form.WriteField("storageBucketId", bucket.String()))
			require.NoError(t, form.WriteField("displayName", "report.pdf"))
			for _, field := range tc.fields {
				require.NoError(t, form.WriteField(field[0], field[1]))
			}
			for range tc.files {
				part, err := form.CreateFormFile("file", "report.pdf")
				require.NoError(t, err)
				_, err = io.WriteString(part, tc.data)
				require.NoError(t, err)
			}
			if tc.contradictRawFlag {
				require.NoError(t, form.WriteField("skipImageProcessing", "false"))
			}
			require.NoError(t, form.Close())
			witness(t, form.FormDataContentType(), &body, tc.code, tc.message)
		})
	}
}

// TestTrustedCreateAndReplaceHaveNoBodyLimit: an internal create and a content replace above the removed 32 MiB
// MAX_UPLOAD_SIZE default both store all of their bytes.
func TestTrustedCreateAndReplaceHaveNoBodyLimit(t *testing.T) {
	pool := testkitPool(t)
	bucket := uploadingUser(t, pool)
	startFileContainer(t, pool, t.TempDir())
	internal := "http://" + os.Getenv("FILE_INTERNAL_ADDRESS")
	client := h2cClient()
	send := func(method, path, contentType string, body io.Reader) (int, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, internal+path, body) //nolint:gosec // mounted test listener
		require.NoError(t, err)
		req.Header.Set("Content-Type", contentType)
		resp, err := client.Do(req) //nolint:gosec // mounted test listener
		require.NoError(t, err)
		defer func() { require.NoError(t, resp.Body.Close()) }()
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, data
	}
	const size = 33 << 20
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	require.NoError(t, form.WriteField("storageBucketId", bucket.String()))
	require.NoError(t, form.WriteField("displayName", "large.txt"))
	part, err := form.CreateFormFile("file", "large.txt")
	require.NoError(t, err)
	_, err = io.WriteString(part, strings.Repeat("a", size))
	require.NoError(t, err)
	require.NoError(t, form.Close())
	status, data := send(http.MethodPost, "/internal/file", form.FormDataContentType(), &body)
	require.Equal(t, http.StatusCreated, status, string(data))
	var created struct {
		ID uuid.UUID `json:"id"`
	}
	require.NoError(t, json.Unmarshal(data, &created))
	status, data = send(http.MethodPut, "/internal/file/"+created.ID.String()+"/content", "text/plain", strings.NewReader(strings.Repeat("b", size)))
	require.Equal(t, http.StatusOK, status, string(data))
	var stored int64
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT size FROM file WHERE id=$1`, created.ID).Scan(&stored))
	require.EqualValues(t, size, stored, "the replaced content is stored whole")
}
