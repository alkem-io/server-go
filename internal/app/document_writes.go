package app

import (
	"cmp"
	"context"

	"github.com/google/uuid"
)

type DocumentService struct {
	Tx            Transactor
	FileOrigin    string
	Sessions      DocumentSessionReader
	WOPI          WOPIEditor
	Collab        CollabSessions
	CollabContent interface {
		EncodeMemo(context.Context, string) ([]byte, error)
		PublishMissingPreview(context.Context, uuid.UUID) error
	}
	// Preview schedules the File process after a successfully committed Office creation.
	Preview func(context.Context, uuid.UUID)
	// Lifetime is the service's own life, which ends its offers (offer); nil is a service that never ends.
	Lifetime context.Context //nolint:containedctx // The offers outlive their requests, and only the service's own life ends them.
	// Files reads and stages native content through the file container's internal listener.
	Files   InternalFileIngest
	Signing SigningRepository
	// Page is the document's page a signing return lands on (BootService.DocumentPage).
	Page       func(context.Context, uuid.UUID) (string, error)
	Trust      TrustGateway
	Guard      *AuthzGuard
	Identities SignerIdentities
}

// offer runs an offer made after a commit on a goroutine of its own, so the response does not wait for it. The offer keeps
// the request's values and outlives the request, which may end right after the commit without losing the offer, and it ends
// with the service's lifetime.
func (s *DocumentService) offer(ctx context.Context, run func(context.Context)) {
	offered, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(cmp.Or(s.Lifetime, context.Background()), cancel)
	go func() {
		defer stop()
		defer cancel()
		run(offered)
	}()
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
