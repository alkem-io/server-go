package app

import (
	"context"
	"encoding/json"
	"io"
	"time"
)

// TrustedFileStage holds a streamed internal create until its trailing form fields have been validated.
type TrustedFileStage struct {
	Blob     Blob
	MIME     string
	Detected string
	Metadata json.RawMessage
	StagedAt time.Time
	Put      func(context.Context, string, string) error
	Discard  func() error
}

func (s *FileIngestService) StageTrustedFile(ctx context.Context, body io.Reader, declared string, skipImageProcessing bool) (TrustedFileStage, error) {
	staged, err := s.stageWithImages(ctx, body, NormalizeMIME(declared), !skipImageProcessing)
	if err != nil {
		return TrustedFileStage{}, err
	}
	metadata, err := staged.metadata(nil)
	if err != nil {
		_ = staged.blob.Discard()
		return TrustedFileStage{}, err
	}
	return TrustedFileStage{Blob: Blob{Name: staged.blob.Name(), Hash: staged.blob.Hash(), Size: staged.blob.Size()},
		MIME: staged.mime, Detected: staged.detected, Metadata: metadata, StagedAt: staged.blob.CreatedAt(),
		Put: s.putStaged(staged.blob), Discard: staged.blob.Discard}, nil
}
