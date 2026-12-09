package http

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

// fileIngestTimeout bounds Core's internal file request.
const fileIngestTimeout = 10 * time.Second

// ingestRefusals maps the ingest's refusal statuses (fileErrorCodes) back to their sentinels.
var ingestRefusals = map[int]error{
	http.StatusBadRequest: domain.ErrInvalid, http.StatusRequestEntityTooLarge: domain.ErrInvalid,
	http.StatusUnsupportedMediaType: domain.ErrInvalid, http.StatusForbidden: domain.ErrForbidden,
	http.StatusNotFound: domain.ErrNotFound, http.StatusServiceUnavailable: domain.ErrUnavailable,
}

// FileIngestClient uses the file container's internal listener over h2c.
type FileIngestClient struct {
	origin string
	client *http.Client
}

func NewFileIngestClient(origin string) *FileIngestClient {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	return &FileIngestClient{origin: origin, client: &http.Client{
		Transport:     &http.Transport{Protocols: protocols},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// ReadBlob reads the immutable bytes of a file the caller has already admitted.
func (c *FileIngestClient) ReadBlob(ctx context.Context, hash [32]byte, size int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, fileIngestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.origin+"/internal/blob/"+hex.EncodeToString(hash[:])+"/content", nil)
	if err != nil {
		return nil, err
	}
	logging.ForwardCorrelation(req)
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("read snapshot blob: %w: %w", domain.ErrUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
		return io.ReadAll(app.NewVerifiedFileReader(resp.Body, hash, size))
	case http.StatusNotFound:
		return nil, domain.ErrNotFound
	default:
		return nil, fmt.Errorf("read snapshot blob: status %d: %w", resp.StatusCode, domain.ErrUnavailable)
	}
}

// Ingest is the trusted file-service create for a named bucket and creator.
func (c *FileIngestClient) Ingest(ctx context.Context, file app.InternalFileCreate, content []byte) (uuid.UUID, error) {
	ctx, cancel := context.WithTimeout(ctx, fileIngestTimeout)
	defer cancel()
	var body bytes.Buffer
	parts := multipart.NewWriter(&body)
	for name, value := range map[string]string{"displayName": file.Name, "storageBucketId": file.Bucket.String(),
		"createdBy": file.Creator.String(), "temporaryLocation": strconv.FormatBool(file.Temporary), "allowedMimeTypes": file.MIME} {
		if err := parts.WriteField(name, value); err != nil {
			return uuid.Nil, err
		}
	}
	header := make(textproto.MIMEHeader)
	header.Set("Content-Type", file.MIME)
	header.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "file", "filename": file.Name}))
	part, err := parts.CreatePart(header)
	if err != nil {
		return uuid.Nil, err
	}
	if _, err := part.Write(content); err != nil {
		return uuid.Nil, err
	}
	if err := parts.Close(); err != nil {
		return uuid.Nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.origin+"/internal/file", &body)
	if err != nil {
		return uuid.Nil, err
	}
	req.Header.Set("Content-Type", parts.FormDataContentType())
	logging.ForwardCorrelation(req)
	resp, err := c.client.Do(req)
	if err != nil {
		return uuid.Nil, fmt.Errorf("file ingest: %w: %w", domain.ErrUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated {
		if resp.StatusCode == http.StatusConflict {
			var reply struct{ Error string }
			if json.NewDecoder(io.LimitReader(resp.Body, wopiResponseLimit)).Decode(&reply) == nil && reply.Error == fileQuotaErrorCode {
				return uuid.Nil, app.ErrFileQuota
			}
		}
		refusal, ok := ingestRefusals[resp.StatusCode]
		if !ok {
			refusal = errors.New("unexpected status")
		}
		return uuid.Nil, fmt.Errorf("file ingest: status %d: %w", resp.StatusCode, refusal)
	}
	var result struct {
		ID uuid.UUID `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, wopiResponseLimit)).Decode(&result); err != nil {
		return uuid.Nil, fmt.Errorf("file ingest response: %w", err)
	}
	if result.ID == uuid.Nil {
		return uuid.Nil, fmt.Errorf("file ingest returned no file ID: %w", domain.ErrUnavailable)
	}
	return result.ID, nil
}
