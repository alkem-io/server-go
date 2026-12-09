package app

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

type memoryStage struct {
	bytes.Buffer
	discarded bool
}

func (m *memoryStage) CreatedAt() time.Time { return time.Unix(1700000000, 0) }
func (m *memoryStage) Open(context.Context) (BlobReader, error) {
	return nopReadCloser{bytes.NewReader(m.Bytes())}, nil
}
func (m *memoryStage) Hash() [32]byte { return sha256.Sum256(m.Bytes()) }
func (m *memoryStage) Name() string   { return "staged-name" }
func (m *memoryStage) Size() int64    { return int64(m.Len()) }
func (m *memoryStage) Discard() error { m.discarded = true; return nil }

type nopReadCloser struct{ *bytes.Reader }

func (nopReadCloser) Close() error { return nil }

type memoryStaging struct{ stages []*memoryStage }

func (m *memoryStaging) Stage(context.Context) (StagedBlob, error) {
	stage := &memoryStage{}
	m.stages = append(m.stages, stage)
	return stage, nil
}
func (memoryStaging) Put(context.Context, string, StagedBlob) error    { return nil }
func (memoryStaging) Open(context.Context, string) (BlobReader, error) { return nil, io.EOF }
func (memoryStaging) Delete(context.Context, string) error             { return nil }

type capturingPublisher struct {
	publication FilePublication
	stored      []byte
}

func (p *capturingPublisher) ReplayUpload(context.Context, FileUpload) (UploadedFile, error) {
	return UploadedFile{}, nil
}

func (p *capturingPublisher) PublishFile(ctx context.Context, publication FilePublication, put func(context.Context, string, string) error) (UploadedFile, error) {
	p.publication = publication
	if err := put(ctx, "target", publication.Blob.Name); err != nil {
		return UploadedFile{}, err
	}
	return UploadedFile{ID: uuid.New(), Hash: publication.Blob.Hash, Size: publication.Blob.Size, MIME: publication.MIME}, nil
}

type recordingTarget struct {
	memoryStaging
	stored *[]byte
}

func (r recordingTarget) Put(ctx context.Context, _ string, stage StagedBlob) error {
	reader, err := stage.Open(ctx)
	if err != nil {
		return err
	}
	*r.stored, err = io.ReadAll(reader)
	return err
}

type fakeImages struct {
	process func(io.Reader, io.Writer) (ImageResult, error)
	measure func(io.Reader) (int, int, error)
}

func (f fakeImages) Process(_ context.Context, r io.Reader, w io.Writer, _ string) (ImageResult, error) {
	return f.process(r, w)
}
func (f fakeImages) MeasureDims(_ context.Context, r io.Reader, _ string) (int, int, error) {
	return f.measure(r)
}

var pngHeader = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00")

func ingestFixture(images ImageProcessor) (*FileIngestService, *capturingPublisher, *memoryStaging) {
	publisher, staging := &capturingPublisher{}, &memoryStaging{}
	service := &FileIngestService{Publisher: publisher, Staging: staging, Images: images,
		Targets: map[string]BlobStorage{"target": &recordingTarget{stored: &publisher.stored}},
		Processing: FileProcessing{NormalizeImageMIMEs: []string{"image/png", "image/jpeg"},
			OOXMLDirectories: map[string]string{"application/vnd.openxmlformats-officedocument.wordprocessingml.document": "word/"}}}
	return service, publisher, staging
}

func intent(maxSize int64, allowed ...string) FileUpload {
	actor := uuid.New()
	return FileUpload{UploadClaims: UploadClaims{FileID: uuid.New(), Bucket: uuid.New(), Owner: uuid.New(), Requester: actor, Effective: actor, Attributed: actor,
		Action: UploadStageMedia, MaxSize: maxSize, AllowedMIME: allowed}, Name: "upload"}
}

func metadataOf(t *testing.T, publication FilePublication) map[string]any {
	t.Helper()
	var value map[string]any
	require.NoError(t, json.Unmarshal(publication.Metadata, &value))
	return value
}

func TestIngestNormalizesDeclaredImagesAndPublishesTheProcessedBytes(t *testing.T) {
	service, publisher, staging := ingestFixture(fakeImages{process: func(r io.Reader, w io.Writer) (ImageResult, error) {
		if _, err := io.Copy(io.Discard, r); err != nil {
			return ImageResult{}, err
		}
		_, err := w.Write([]byte("normalized jpeg"))
		return ImageResult{MIME: "image/jpeg", Width: 10, Height: 20}, err
	}})
	file, err := service.Ingest(t.Context(), intent(1<<10, "image/png", "image/jpeg"), "image/png", bytes.NewReader(pngHeader))
	require.NoError(t, err)
	require.Equal(t, "image/jpeg", file.MIME)
	require.Equal(t, []byte("normalized jpeg"), publisher.stored, "the target receives the processed bytes")
	require.Equal(t, sha256.Sum256([]byte("normalized jpeg")), publisher.publication.Blob.Hash)
	require.Equal(t, "staged-name", publisher.publication.Blob.Name, "the blob name comes from the stage's own naming function")
	require.Equal(t, map[string]any{"format": "image/jpeg", "format_version": float64(1), "imageWidth": float64(10), "imageHeight": float64(20)},
		metadataOf(t, publisher.publication))
	require.True(t, staging.stages[0].discarded, "the stage is released after publication")
}

func TestIngestMeasuresPassThroughImagesAndRecordsDecodeFailures(t *testing.T) {
	gif := []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	for _, test := range []struct {
		name     string
		measure  func(io.Reader) (int, int, error)
		expected map[string]any
	}{
		{"measured", func(io.Reader) (int, int, error) { return 3, 4, nil },
			map[string]any{"format": "image/gif", "format_version": float64(1), "imageWidth": float64(3), "imageHeight": float64(4)}},
		{"decoder verdict", func(io.Reader) (int, int, error) { return 0, 0, errors.New("corrupt") },
			map[string]any{"format": "image/gif", "format_version": float64(1), "_decodeFailed": true}},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, publisher, _ := ingestFixture(fakeImages{measure: test.measure})
			_, err := service.Ingest(t.Context(), intent(1<<10, "image/gif"), "image/gif", bytes.NewReader(gif))
			require.NoError(t, err)
			require.Equal(t, gif, publisher.stored, "a pass-through image is stored byte-identical")
			require.Equal(t, test.expected, metadataOf(t, publisher.publication))
		})
	}
	service, publisher, _ := ingestFixture(nil)
	_, err := service.Ingest(t.Context(), intent(1<<10, "image/png"), "image/png", bytes.NewReader(pngHeader))
	require.NoError(t, err)
	require.Equal(t, pngHeader, publisher.stored, "without imaging an image is stored as received")
	require.Equal(t, map[string]any{"format": "image/png", "format_version": float64(1)}, metadataOf(t, publisher.publication))
}

func TestIngestRecoversAnOfficeTypeFromTheCentralDirectory(t *testing.T) {
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for _, entry := range []struct {
		name string
		body []byte
	}{{"padding.bin", bytes.Repeat([]byte{0x5a}, 8<<10)}, {"[Content_Types].xml", []byte("<Types/>")}, {"word/document.xml", []byte("<w/>")}} {
		file, err := writer.CreateHeader(&zip.FileHeader{Name: entry.name, Method: zip.Store})
		require.NoError(t, err)
		_, err = file.Write(entry.body)
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	docx := "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	service, publisher, _ := ingestFixture(nil)
	file, err := service.Ingest(t.Context(), intent(1<<20, docx), docx, bytes.NewReader(archive.Bytes()))
	require.NoError(t, err)
	require.Equal(t, docx, file.MIME, "a marker past the sniff window is recovered, not refused as application/zip")
	require.Equal(t, docx, metadataOf(t, publisher.publication)["format"])
}

func TestIngestRefusesTypeSizeAndMissingIdentityBeforePublication(t *testing.T) {
	service, publisher, staging := ingestFixture(nil)
	pdf := []byte("%PDF-1.4\n%%EOF\n")
	_, err := service.Ingest(t.Context(), intent(1<<10, "application/pdf"), "text/plain", bytes.NewReader(pdf))
	require.ErrorIs(t, err, ErrFileMIME)
	require.Empty(t, staging.stages, "the declared type is gated before staging")

	_, err = service.Ingest(t.Context(), intent(1<<10, "application/pdf"), "application/pdf", bytes.NewReader(pngHeader))
	require.ErrorIs(t, err, ErrFileMIME, "detected content outside the allow-list is refused after staging")

	_, err = service.Ingest(t.Context(), intent(int64(len(pdf))-1, "application/pdf"), "application/pdf", bytes.NewReader(pdf))
	require.ErrorIs(t, err, ErrFileSize)
	_, err = service.Ingest(t.Context(), intent(int64(len(pdf)), "application/pdf"), "application/pdf", bytes.NewReader(pdf))
	require.NoError(t, err, "a body of exactly the limit is admitted")

	missingRequester := intent(1<<10, "application/pdf")
	missingRequester.Requester = uuid.Nil
	_, err = service.Ingest(t.Context(), missingRequester, "application/pdf", bytes.NewReader(pdf))
	require.ErrorIs(t, err, domain.ErrInvalid)
	missing := intent(1<<10, "application/pdf")
	missing.FileID = uuid.Nil
	_, err = service.Ingest(t.Context(), missing, "application/pdf", bytes.NewReader(pdf))
	require.ErrorIs(t, err, domain.ErrInvalid)
	require.Equal(t, pdf, publisher.stored)
}

func TestIngestKeepsStreamFaultsApartFromImageFailures(t *testing.T) {
	collapse := fakeImages{process: func(r io.Reader, _ io.Writer) (ImageResult, error) {
		_, _ = io.Copy(io.Discard, r)
		return ImageResult{}, errors.New("vips: unable to load")
	}}
	service, _, _ := ingestFixture(collapse)
	oversized := append(append([]byte(nil), pngHeader...), make([]byte, 5000)...)
	_, err := service.Ingest(t.Context(), intent(4000, "image/png"), "image/png", bytes.NewReader(oversized))
	require.ErrorIs(t, err, ErrFileSize, "a size refusal the decoder swallowed mid-stream is still a size refusal")
	require.NotErrorIs(t, err, ErrImageProcessing)

	inflating, _, _ := ingestFixture(fakeImages{process: func(r io.Reader, w io.Writer) (ImageResult, error) {
		_, _ = io.Copy(io.Discard, r)
		_, err := w.Write(make([]byte, 2048))
		return ImageResult{MIME: "image/jpeg", Width: 1, Height: 1}, err
	}})
	_, err = inflating.Ingest(t.Context(), intent(1024, "image/png"), "image/png", bytes.NewReader(pngHeader))
	require.ErrorIs(t, err, ErrFileSize, "normalized output above the maximum is refused")

	limited := &fileLimitReader{reader: bytes.NewReader(make([]byte, 8)), remaining: 4}
	_, err = io.ReadAll(limited)
	require.ErrorIs(t, err, ErrFileSize)
	_, err = limited.Read(make([]byte, 1))
	require.ErrorIs(t, err, ErrFileSize, "a refused stream stays refused")

	_, err = service.Ingest(t.Context(), intent(1<<10, "image/png"), "image/png", bytes.NewReader(pngHeader))
	require.ErrorIs(t, err, ErrImageProcessing)

	budget, _, _ := ingestFixture(fakeImages{process: func(io.Reader, io.Writer) (ImageResult, error) {
		return ImageResult{}, ErrImagePixelBudget
	}})
	_, err = budget.Ingest(t.Context(), intent(1<<10, "image/png"), "image/png", bytes.NewReader(pngHeader))
	require.ErrorIs(t, err, ErrImagePixelBudget)
}

func TestFileBucketPolicyAdmitsWithinLimitsAndQuota(t *testing.T) {
	quota := int64(10)
	policy := FileBucketPolicy{MaxSize: 8, AllowedMIME: []string{"application/pdf"}, Quota: &quota, Used: 4, Allowed: true, OwnerBucket: true}
	require.NoError(t, policy.Admit(6, "application/pdf"))
	require.ErrorIs(t, policy.Admit(7, "application/pdf"), ErrFileQuota)
	require.ErrorIs(t, policy.Admit(9, "application/pdf"), ErrFileSize)
	require.ErrorIs(t, policy.Admit(1, "image/png"), ErrFileMIME)
	refused := policy
	refused.Allowed = false
	require.ErrorIs(t, refused.Admit(1, "application/pdf"), domain.ErrForbidden)
	foreign := policy
	foreign.OwnerBucket = false
	require.ErrorIs(t, foreign.Admit(1, "application/pdf"), domain.ErrForbidden, "a fresh file goes only to its owner's bucket")
	nothing := int64(0)
	closed := FileBucketPolicy{MaxSize: 8, Quota: &nothing, Allowed: true, OwnerBucket: true}
	require.ErrorIs(t, closed.Admit(0, "application/pdf"), ErrFileQuota, "a zero quota admits nothing, not even an empty file")
	unlimited := FileBucketPolicy{MaxSize: 8, Allowed: true, OwnerBucket: true}
	require.NoError(t, unlimited.Admit(8, "anything/at-all"), "nil quota and an empty allow-list are no limit")
}

type failingStaging struct{ memoryStaging }

func (failingStaging) Stage(context.Context) (StagedBlob, error) {
	return nil, errors.New("stage volume full")
}

type unreadableStage struct{ memoryStage }

func (*unreadableStage) Open(context.Context) (BlobReader, error) {
	return nil, errors.New("stage unreadable")
}

type unreadableStaging struct{ memoryStaging }

func (unreadableStaging) Stage(context.Context) (StagedBlob, error) { return &unreadableStage{}, nil }

type erroringReader struct {
	head []byte
	err  error
}

func (r *erroringReader) Read(p []byte) (int, error) {
	if len(r.head) == 0 {
		return 0, r.err
	}
	n := copy(p, r.head)
	r.head = r.head[n:]
	return n, nil
}

func TestIngestFailuresStopBeforePublication(t *testing.T) {
	pdf := []byte("%PDF-1.4\n%%EOF\n")
	aborted := errors.New("client went away")
	for _, test := range []struct {
		name    string
		service func() *FileIngestService
		body    io.Reader
		want    error
	}{
		{"no stage", func() *FileIngestService {
			s, _, _ := ingestFixture(nil)
			s.Staging = failingStaging{}
			return s
		}, bytes.NewReader(pdf), nil},
		{"aborted before the first byte", func() *FileIngestService { s, _, _ := ingestFixture(nil); return s },
			&erroringReader{err: aborted}, aborted},
		{"aborted mid-stream", func() *FileIngestService { s, _, _ := ingestFixture(nil); return s },
			&erroringReader{head: append(append([]byte(nil), pdf...), make([]byte, 4096)...), err: aborted}, aborted},
		{"no reachable target", func() *FileIngestService {
			s, _, _ := ingestFixture(nil)
			s.Targets = map[string]BlobStorage{}
			return s
		}, bytes.NewReader(pdf), ErrNoStorageTarget},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := test.service().Ingest(t.Context(), intent(1<<20, "application/pdf"), "application/pdf", test.body)
			require.Error(t, err)
			if test.want != nil {
				require.ErrorIs(t, err, test.want)
			}
		})
	}
}

func TestIngestLeavesAnUnreadableStageUnmeasuredAndUnrecovered(t *testing.T) {
	gif := []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	service, publisher, _ := ingestFixture(fakeImages{measure: func(io.Reader) (int, int, error) {
		t.Fatal("an unreadable stage is never measured")
		return 0, 0, nil
	}})
	service.Staging = unreadableStaging{}
	service.Targets = map[string]BlobStorage{"target": &memoryStaging{}}
	_, err := service.Ingest(t.Context(), intent(1<<10, "image/gif"), "image/gif", bytes.NewReader(gif))
	require.NoError(t, err)
	require.Equal(t, map[string]any{"format": "image/gif", "format_version": float64(1)}, metadataOf(t, publisher.publication))

	faulty, publisher, _ := ingestFixture(fakeImages{measure: func(r io.Reader) (int, int, error) {
		_, err := io.Copy(io.Discard, r)
		return 0, 0, err
	}})
	faulty.Staging = faultyStaging{}
	faulty.Targets = map[string]BlobStorage{"target": &memoryStaging{}}
	_, err = faulty.Ingest(t.Context(), intent(1<<10, "image/gif"), "image/gif", bytes.NewReader(gif))
	require.NoError(t, err)
	require.Equal(t, map[string]any{"format": "image/gif", "format_version": float64(1)}, metadataOf(t, publisher.publication),
		"a stage read fault leaves the image unmeasured for the sweep, not marked as a decode failure")

	zipped := []byte("PK\x03\x04 not a complete archive")
	for _, archive := range [][]byte{zipped, plainZip(t)} {
		plain, _, _ := ingestFixture(nil)
		file, err := plain.Ingest(t.Context(), intent(1<<10, "application/zip"), "application/zip", bytes.NewReader(archive))
		require.NoError(t, err)
		require.Equal(t, "application/zip", file.MIME, "only an OOXML package is recovered")
	}
	unrecovered, _, _ := ingestFixture(nil)
	unrecovered.Staging = unreadableStaging{}
	unrecovered.Targets = map[string]BlobStorage{"target": &memoryStaging{}}
	file, err := unrecovered.Ingest(t.Context(), intent(1<<10, "application/zip"), "application/zip", bytes.NewReader(plainZip(t)))
	require.NoError(t, err)
	require.Equal(t, "application/zip", file.MIME)
}

type faultyStage struct{ memoryStage }

func (f *faultyStage) Open(context.Context) (BlobReader, error) {
	return faultyReader{nopReadCloser{bytes.NewReader(f.Bytes())}}, nil
}

type faultyReader struct{ nopReadCloser }

func (r faultyReader) Read(p []byte) (int, error) {
	n, _ := r.nopReadCloser.Read(p[:min(len(p), 4)])
	return n, errors.New("stage read fault")
}

type faultyStaging struct{ memoryStaging }

func (faultyStaging) Stage(context.Context) (StagedBlob, error) { return &faultyStage{}, nil }

func plainZip(t *testing.T) []byte {
	t.Helper()
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	file, err := writer.Create("notes.txt")
	require.NoError(t, err)
	_, err = file.Write([]byte("plain"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return archive.Bytes()
}
