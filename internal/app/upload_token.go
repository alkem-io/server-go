package app

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

const UploadTokenTTL = 5 * time.Minute

var ErrInvalidUploadToken = errors.New("invalid upload token")

type UploadAction string

const (
	UploadCreateAndAttach UploadAction = "CREATE_AND_ATTACH"
	UploadReplaceContent  UploadAction = "REPLACE_CONTENT"
	UploadStageMedia      UploadAction = "STAGE_MEDIA"
)

type UploadDestination struct {
	Slot        string             `json:"slot"`
	DisplayName string             `json:"display_name"`
	SortOrder   *int               `json:"sort_order,omitempty"`
	Alt         *string            `json:"alt,omitempty"`
	AspectRatio *float64           `json:"aspect_ratio,omitempty"`
	Constraints []VisualConstraint `json:"constraints,omitempty"`
}

func (d UploadDestination) Attachment(owner, file uuid.UUID) FileAttachment {
	return FileAttachment{Owner: owner, File: file, Destination: d.Slot, DisplayName: d.DisplayName,
		SortOrder: d.SortOrder, Alt: d.Alt, AspectRatio: d.AspectRatio}
}

type UploadClaims struct {
	FileID      uuid.UUID          `json:"file_id"`
	Bucket      uuid.UUID          `json:"bucket"`
	Owner       uuid.UUID          `json:"owner"`
	Requester   uuid.UUID          `json:"requester"`
	Effective   uuid.UUID          `json:"effective"`
	Attributed  uuid.UUID          `json:"attributed"`
	Action      UploadAction       `json:"action"`
	Destination *UploadDestination `json:"destination,omitempty"`
	DisplayName *string            `json:"display_name,omitempty"`
	MaxSize     int64              `json:"max_size"`
	AllowedMIME []string           `json:"allowed_mime"`
	Purpose     string             `json:"purpose,omitempty"`
	ExpiresAt   int64              `json:"exp"`
}

type UploadTokenSigner interface {
	SignUpload(context.Context, UploadClaims, time.Time) (string, error)
}

type UploadTokenVerifier interface {
	VerifyUpload(context.Context, string, time.Time) (UploadClaims, error)
}
