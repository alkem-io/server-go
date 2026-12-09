package app

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app/fileverdict"
	"github.com/alkem-io/server-go/internal/domain"
)

const MatrixUploadPurpose = "matrix_upload"

type MatrixUploadAdmission struct {
	Intent string `json:"intent"`
}

type MatrixUploadCompletion struct {
	ContentURI string `json:"content_uri"`
}

type MatrixMediaConfig struct {
	MaxUploadBytes int64 `json:"max_upload_bytes"`
}

type MatrixFileCore interface {
	MatrixMediaUploadAdmit(context.Context, fileverdict.MatrixRequest, string, int64) (MatrixUploadAdmission, error)
	MatrixMediaUploadComplete(context.Context, fileverdict.MatrixRequest, string, uuid.UUID) (MatrixUploadCompletion, error)
	MatrixMediaConfig(context.Context, fileverdict.MatrixRequest) (MatrixMediaConfig, error)
}

type MatrixMediaRepository interface {
	MessageMediaLimits(context.Context) (FileBucketLimits, error)
	ReadMatrixMedia(context.Context, uuid.UUID) (fileverdict.MatrixRead, error)
	CompleteMatrixUpload(context.Context, UploadClaims, uuid.UUID, string) error
}

type MatrixMediaService struct {
	Repository MatrixMediaRepository
	Uploads    *UploadService
	Verifier   MatrixUploadCompletionVerifier
}

type MatrixUploadCompletionVerifier interface {
	VerifyPublishedUpload(context.Context, string) (UploadClaims, error)
}

func (s *MatrixMediaService) Limits(ctx context.Context) (FileBucketLimits, error) {
	return s.Repository.MessageMediaLimits(ctx)
}

func (s *MatrixMediaService) Request(ctx context.Context, mime string, size int64) (MatrixUploadAdmission, error) {
	limits, err := s.Limits(ctx)
	if err != nil {
		return MatrixUploadAdmission{}, err
	}
	if size > limits.MaxSize {
		return MatrixUploadAdmission{}, ErrFileSize
	}
	token, err := s.Uploads.RequestMatrixMedia(ctx, mime, size, limits)
	if err != nil {
		return MatrixUploadAdmission{}, err
	}
	return MatrixUploadAdmission{Intent: token.Token}, nil
}

func (s *MatrixMediaService) Read(ctx context.Context, locator uuid.UUID) (fileverdict.MatrixRead, error) {
	return s.Repository.ReadMatrixMedia(ctx, locator)
}

func (s *MatrixMediaService) Complete(ctx context.Context, token string, file uuid.UUID, mediaURI func(uuid.UUID) string) (MatrixUploadCompletion, error) {
	claims, err := s.Verifier.VerifyPublishedUpload(ctx, token)
	if err != nil || claims.Action != UploadStageMedia || claims.Purpose != MatrixUploadPurpose {
		return MatrixUploadCompletion{}, ErrInvalidUploadToken
	}
	actor := ActorFrom(ctx)
	if claims.Requester != actor.Requester || claims.Effective != actor.Effective || claims.Owner != actor.Effective {
		return MatrixUploadCompletion{}, domain.ErrForbidden
	}
	uri := mediaURI(claims.FileID)
	if err := s.Repository.CompleteMatrixUpload(ctx, claims, file, uri); err != nil {
		return MatrixUploadCompletion{}, err
	}
	return MatrixUploadCompletion{ContentURI: uri}, nil
}
