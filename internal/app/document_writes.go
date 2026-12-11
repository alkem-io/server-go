package app

import (
	"context"

	"github.com/google/uuid"
)

type DocumentService struct {
	Tx            Transactor
	Sessions      DocumentSessionReader
	WOPI          WOPIEditor
	Collab        CollabSessions
	CollabContent interface {
		EncodeMemo(context.Context, string) ([]byte, error)
		PublishMissingPreview(context.Context, uuid.UUID) error
		RefreshPreview(context.Context, uuid.UUID) error
	}
	// Preview schedules the File process after a successfully committed Office creation.
	Preview func(context.Context, uuid.UUID)
	// Files reads and stages native content through the file container's internal listener.
	Files   InternalFileIngest
	Signing SigningRepository
	// Page is the document's page a signing return lands on (BootService.DocumentPage).
	Page       func(context.Context, uuid.UUID) (string, error)
	Trust      TrustGateway
	Guard      *AuthzGuard
	Identities SignerIdentities
}

// InternalFileIngest calls the shared File internal blob read and multipart create routes.
type InternalFileIngest interface {
	Ingest(ctx context.Context, file InternalFileCreate, content []byte) (uuid.UUID, error)
	ReadBlob(ctx context.Context, hash [32]byte, size int64) ([]byte, error)
}

type InternalFileCreate struct {
	Bucket, Creator uuid.UUID
	Name, MIME      string
	Temporary       bool
}
