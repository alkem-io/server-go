package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type repairFixture struct {
	candidate    FileRepairCandidate
	current      FileDownload
	data         []byte
	ioFailure    error
	scanError    error
	sourcesError error
	openError    error
	onScan       func()
	applied      bool
	updates      int
	readBytes    int
}

func (f *repairFixture) FileRepairCandidates(_ context.Context, cursor uuid.UUID, _ bool, _ []string) ([]FileRepairCandidate, error) {
	if f.onScan != nil {
		f.onScan()
	}
	if f.scanError != nil || cursor != uuid.Nil {
		return nil, f.scanError
	}
	return []FileRepairCandidate{f.candidate}, nil
}
func (f *repairFixture) FileRepairSources(context.Context, [32]byte) ([]string, error) {
	return f.current.Targets, f.sourcesError
}
func (f *repairFixture) BackfillFileDimensions(context.Context, uuid.UUID, [32]byte, json.RawMessage) (bool, error) {
	f.updates++
	return f.applied, nil
}
func (f *repairFixture) RepairFileMIME(context.Context, FileRepairCandidate, string, json.RawMessage) (bool, error) {
	f.updates++
	return f.applied, nil
}
func (f *repairFixture) DownloadFile(context.Context, uuid.UUID, FileAccessRequest, *[32]byte) (FileDownload, error) {
	return f.current, nil
}
func (*repairFixture) MediaReference(context.Context, string) ([]MediaReference, error) {
	return nil, nil
}
func (f *repairFixture) Open(context.Context, Blob, []BlobStorage) (BlobReader, error) {
	if f.openError != nil {
		return nil, f.openError
	}
	return &repairTestReader{Reader: bytes.NewReader(f.data), failure: f.ioFailure, readBytes: &f.readBytes}, nil
}

type repairTestReplica struct {
	BlobStorage
	fixture *repairFixture
}

func (r repairTestReplica) Open(ctx context.Context, _ string) (BlobReader, error) {
	return r.fixture.Open(ctx, Blob{}, nil)
}

type repairTestReader struct {
	*bytes.Reader
	failure   error
	readBytes *int
}

func (r *repairTestReader) Read(b []byte) (int, error) {
	if r.failure != nil {
		return 0, r.failure
	}
	n, err := r.Reader.Read(b)
	*r.readBytes += n
	return n, err
}
func (*repairTestReader) Close() error { return nil }

func TestFileRepairAbortsAnInterruptedScan(t *testing.T) {
	fixture := &repairFixture{candidate: FileRepairCandidate{ID: uuid.New()}}
	service := &FileRepairs{Repository: fixture, Logger: zap.NewNop()}
	failure := errors.New("scan interrupted")
	fixture.scanError = failure
	require.ErrorIs(t, service.Run(t.Context(), false), failure)
	fixture.scanError = nil

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fixture.onScan = cancel
	require.ErrorIs(t, service.Run(ctx, true), context.Canceled)
	require.ErrorIs(t, service.Run(ctx, false), context.Canceled)
	require.Zero(t, fixture.updates)
}

func TestFileRepairLeavesStorageFaultsAndConcurrentChangesRetryable(t *testing.T) {
	failure := errors.New("storage read fault")
	measure := func(r io.Reader) (int, int, error) {
		_, _ = io.ReadAll(r)
		return 0, 0, errors.New("decoder could not load header")
	}
	for _, tc := range []struct {
		name                     string
		image, stale, cancelRead bool
		openErr, readErr         error
		measure                  func(io.Reader) (int, int, error)
		reportSize               int64
		data                     string
		updates                  int
	}{
		{name: "office open error", openErr: failure},
		{name: "office target lookup error", openErr: failure, stale: true},
		{name: "office prefix read error", readErr: failure, reportSize: 512},
		{name: "office compare-and-set lost", data: "PK test payload", updates: 1},
		{name: "image open error", image: true, openErr: failure},
		{name: "image changed during scan", image: true, stale: true},
		{name: "image header read error", image: true, readErr: failure, measure: measure},
		{name: "short image", image: true, reportSize: 128, data: "truncated", measure: measure},
		{name: "no decoder", image: true},
		{name: "decoder reported no dimensions", image: true, measure: func(io.Reader) (int, int, error) { return 0, 0, nil }},
		{name: "decoder panicked", image: true, measure: func(io.Reader) (int, int, error) { panic("image decode") }},
		{name: "image compare-and-set lost", image: true, measure: func(io.Reader) (int, int, error) { return 35, 40, nil }, updates: 1},
		{name: "image request canceled", image: true, cancelRead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			mime, name := "application/octet-stream", "sample.xlsx"
			if tc.image {
				mime, name = "image/png", "sample.png"
			}
			fixture := &repairFixture{candidate: FileRepairCandidate{ID: uuid.New(), MIME: mime, Name: name},
				current: FileDownload{MIME: mime, OriginalName: name, Size: tc.reportSize, Targets: []string{"source"}},
				data:    []byte(tc.data), ioFailure: tc.readErr, openError: tc.openErr}
			if fixture.current.Size == 0 {
				fixture.current.Size = int64(len(tc.data))
			}
			fixture.candidate.Blob.Size = fixture.current.Size
			if tc.stale {
				if tc.image {
					fixture.current.Hash[0] = 1
				} else {
					fixture.sourcesError = failure
				}
			}
			service := &FileRepairs{Repository: fixture, Files: &FileDownloadService{Repository: fixture, Cache: fixture,
				Targets: map[string]BlobStorage{"source": repairTestReplica{fixture: fixture}}}, Logger: zap.NewNop()}
			if tc.measure != nil {
				service.Images = fakeImages{measure: tc.measure}
			}
			if tc.cancelRead {
				service.Images = fakeImages{measure: func(io.Reader) (int, int, error) {
					cancel()
					return 0, 0, ctx.Err()
				}}
			}
			err := service.Run(ctx, tc.image)
			if tc.cancelRead {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.updates, fixture.updates)
		})
	}
}

func TestOfficeMIMERepairReadsOnlyTheSourcePrefix(t *testing.T) {
	file := FileRepairCandidate{ID: uuid.New(), MIME: "application/octet-stream", Name: "large.docx"}
	data := []byte("PK" + strings.Repeat("body", 10_000))
	file.Blob.Size = int64(len(data))
	fixture := &repairFixture{candidate: file, applied: true, data: data,
		current: FileDownload{MIME: file.MIME, OriginalName: file.Name, Size: int64(len(data)), Targets: []string{"source"}}}
	service := &FileRepairs{Repository: fixture, Logger: zap.NewNop(), Files: &FileDownloadService{Repository: fixture,
		Targets: map[string]BlobStorage{"source": repairTestReplica{fixture: fixture}}}}
	require.NoError(t, service.Run(t.Context(), false))
	require.Equal(t, 1, fixture.updates)
	require.Equal(t, 512, fixture.readBytes, "the startup repair reads the bounded prefix without opening the download cache")
}

func TestOfficeMIMERepairFallsBackFromShortReplicas(t *testing.T) {
	id := uuid.New()
	file := FileRepairCandidate{ID: id, MIME: "application/octet-stream", Name: "large.docx"}
	blob := []byte("PK" + strings.Repeat("sample", 10_000))
	file.Blob.Size = int64(len(blob))
	for _, first := range []string{"", "PK"} {
		t.Run("prefix "+first, func(t *testing.T) {
			lost := &repairFixture{data: []byte(first)}
			healthy := &repairFixture{data: blob}
			fixture := &repairFixture{candidate: file, applied: true, current: FileDownload{
				MIME: file.MIME, OriginalName: file.Name, Size: int64(len(blob)), Targets: []string{"lost", "healthy"},
			}}
			service := &FileRepairs{Repository: fixture, Logger: zap.NewNop(), Files: &FileDownloadService{Repository: fixture,
				Targets: map[string]BlobStorage{"lost": repairTestReplica{fixture: lost}, "healthy": repairTestReplica{fixture: healthy}}}}
			require.NoError(t, service.Run(t.Context(), false))
			require.Equal(t, 1, fixture.updates)
			require.Equal(t, len(first), lost.readBytes)
			require.Equal(t, 512, healthy.readBytes, "an empty or short first replica does not suppress a healthy fallback")
			delete(service.Files.Targets, "healthy")
			fixture.updates = 0
			require.NoError(t, service.Run(t.Context(), false))
			require.Zero(t, fixture.updates, "a short replica alone cannot relabel the file")
		})
	}
}
