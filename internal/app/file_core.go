package app

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

type FileCore interface {
	FileAccess(context.Context, uuid.UUID, FileAccessRequest, uuid.UUID) error
	Snapshot(context.Context, uuid.UUID, string, int64, InteractiveDocumentSnapshotRequest) (DocumentSnapshotResult, error)
	Rename(context.Context, uuid.UUID, string, *string, DocumentRenameRequest) (DocumentRenameResult, error)
}

type FileCoreFailure struct {
	Status int
	Detail FileCoreError
}

func (e *FileCoreFailure) Error() string {
	return fmt.Sprintf("core file request: HTTP %d %s", e.Status, e.Detail.Code)
}
