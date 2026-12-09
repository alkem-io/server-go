package fileverdict

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

var (
	ErrDenied            = errors.New("file verdict denied")
	ErrInvalidOccurrence = errors.New("invalid file occurrence")
)

type FileRequest struct {
	FileID uuid.UUID
	Actor  uuid.UUID
	Owner  *uuid.UUID
	Slot   *string
}

// MatrixRequest carries the resolved gateway actor to the Core media verdict.
type MatrixRequest struct {
	ServerName, MediaID string
	ActorContext        string
}

type MatrixRead struct {
	FileID  uuid.UUID `json:"file_id"`
	CanRead bool      `json:"can_read"`
}

type Transport interface {
	CheckFile(context.Context, FileRequest) error
	CheckMatrixMedia(context.Context, MatrixRequest) (MatrixRead, error)
}

type CoreVerdictClient struct{ transport Transport }

func NewCoreVerdictClient(transport Transport) (*CoreVerdictClient, error) {
	if transport == nil {
		return nil, errors.New("core verdict transport is required")
	}
	return &CoreVerdictClient{transport: transport}, nil
}

type FileReadGrant struct {
	fileID      uuid.UUID
	verdictKind string
	owner       uuid.UUID
	slot        string
	selected    bool
}

func (g FileReadGrant) FileID() uuid.UUID                     { return g.fileID }
func (g FileReadGrant) Kind() string                          { return g.verdictKind }
func (g FileReadGrant) Occurrence() (uuid.UUID, string, bool) { return g.owner, g.slot, g.selected }

func (c *CoreVerdictClient) FileAccess(ctx context.Context, request FileRequest) (FileReadGrant, error) {
	if (request.Owner == nil) != (request.Slot == nil) ||
		(request.Owner != nil && (*request.Owner == uuid.Nil || *request.Slot == "")) {
		return FileReadGrant{}, ErrInvalidOccurrence
	}
	if request.FileID == uuid.Nil {
		return FileReadGrant{}, ErrDenied
	}
	grant := FileReadGrant{fileID: request.FileID, verdictKind: "browser"}
	if request.Owner != nil {
		grant.owner, grant.slot, grant.selected = *request.Owner, *request.Slot, true
		owner, slot := grant.owner, grant.slot
		request.Owner, request.Slot = &owner, &slot
	}
	if err := c.transport.CheckFile(ctx, request); err != nil {
		return FileReadGrant{}, err
	}
	return grant, nil
}

func (c *CoreVerdictClient) MatrixMediaRead(ctx context.Context, request MatrixRequest) (FileReadGrant, error) {
	verdict, err := c.transport.CheckMatrixMedia(ctx, request)
	if err != nil {
		return FileReadGrant{}, err
	}
	if !verdict.CanRead || verdict.FileID == uuid.Nil {
		return FileReadGrant{}, ErrDenied
	}
	return FileReadGrant{fileID: verdict.FileID, verdictKind: "matrix"}, nil
}
