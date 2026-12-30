package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// StorageQuery is one Storage tab page: the resource's scope, the rows after the cursor, the page size and
// whether the listed total is selected.
type StorageQuery struct {
	Resource                uuid.UUID
	IncludeSubspaces, Total bool
	After                   *StorageCursor
	Limit                   int32
}

// StorageCursor is a listed file's place in upload order, and its opaque cursor.
type StorageCursor struct {
	At time.Time `json:"t"`
	ID uuid.UUID `json:"i"`
}

func (c StorageCursor) String() string { return encodeJSONCursor(c) }

// StorageRow is a listed file as the one file verdict answers it for the bound actor: whether the caller may see its upload
// name (the uploader or FILE_DELETE on the bucket's owner), whether it administers the bucket (FILE_DELETE there) and whether a
// chat message holds it as its media.
type StorageRow struct {
	ID, Bucket        uuid.UUID
	Mime, Name        string
	Size              int64
	CreatedBy         *uuid.UUID
	CreatedAt         time.Time
	CanName, CanAdmin bool
	OwnerManaged      bool
}

// StorageListing is one Storage tab page: not Readable when the resource is absent or the bound actor may not READ it; else
// the page's listed files, whether a listed file follows them and, when asked, the listed total.
type StorageListing struct {
	Readable, HasNext bool
	Rows              []StorageRow
	Total             int
}

type StorageRepository interface {
	StorageFiles(ctx context.Context, query StorageQuery) (StorageListing, error)
}

// StorageFile is one Storage tab file as the caller may see it: the name to the uploader or a FILE_DELETE holder on the bucket's
// owner, the uploader and date to every lister, the folder (the bucket's owner, its READ_META applied by the face read) to a
// bucket administrator, and deleteFile's own answer.
type StorageFile struct {
	ID         uuid.UUID
	Mime       string
	Size       int64
	Name       *string
	UploadedBy *uuid.UUID
	CreatedAt  time.Time
	Folder     *uuid.UUID
	CanDelete  bool
	Cursor     string
}

type StoragePage struct {
	Files                []StorageFile
	Total                int
	HasNext, HasPrevious bool
}

// FileStorageService is the Storage tab listing: the files uploaded for the items of a
// readable resource, each listed under the item it was uploaded for while it exists; a file whose last use ended has no row.
type FileStorageService struct {
	Repository StorageRepository
}

func (s *FileStorageService) Files(ctx context.Context, resource uuid.UUID, includeSubspaces, counted bool, first int, after *string) (*StoragePage, error) {
	if _, err := clampPage(&first, filesPageLimit); err != nil {
		return nil, err
	}
	query := StorageQuery{Resource: resource, IncludeSubspaces: includeSubspaces, Total: counted, Limit: int32(first)} // #nosec G115 -- first is at most filesPageLimit.
	if after != nil {
		var cursor StorageCursor
		raw, err := base64.RawURLEncoding.DecodeString(*after)
		if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.ID == uuid.Nil {
			return nil, domain.ErrInvalid
		}
		query.After = &cursor
	}
	listing, err := s.Repository.StorageFiles(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("storage files of %s: %w", resource, err)
	}
	if !listing.Readable {
		return nil, domain.ErrNotFound
	}
	page := &StoragePage{Total: listing.Total, HasNext: listing.HasNext, HasPrevious: after != nil}
	for _, row := range listing.Rows {
		file := StorageFile{ID: row.ID, Mime: row.Mime, Size: row.Size, UploadedBy: row.CreatedBy, CreatedAt: row.CreatedAt,
			CanDelete: deletable(DeletableFile{CanDelete: row.CanName, OwnerManaged: row.OwnerManaged}),
			Cursor:    StorageCursor{At: row.CreatedAt, ID: row.ID}.String()}
		if row.CanName {
			file.Name = &row.Name
		}
		if row.CanAdmin {
			file.Folder = &row.Bucket
		}
		page.Files = append(page.Files, file)
	}
	return page, nil
}
