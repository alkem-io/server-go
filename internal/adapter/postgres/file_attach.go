package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

// AttachFile is attachFile's one transaction: the subject read, decide, then the destination's own reference with the file's owner,
// which the file read permission reads (set writes both). A slot's previous file loses its owner with the owner's last use of it.
func (s *Store) AttachFile(ctx context.Context, attachment app.FileAttachment, privilege string, decide func(app.AttachableFile) (*float64, error)) (uuid.UUID, error) {
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (uuid.UUID, error) {
		subject, err := bound.attachableFile(ctx, attachment.Owner, attachment.File, attachment.Destination, privilege)
		if err != nil {
			return uuid.Nil, err
		}
		aspect, err := decide(subject)
		if err != nil {
			return uuid.Nil, err
		}
		author := app.VerdictActor(ctx)
		attachment.File, err = bound.fileForAttachment(ctx, attachment, subject, author)
		if err != nil {
			return uuid.Nil, err
		}
		if err := bound.writeFileAttachment(ctx, attachment, aspect, author, subject.Mime); err != nil {
			return uuid.Nil, err
		}
		return attachment.File, ownFiles(ctx, bound.q, sqlc.ReferenceAdmittedFilesParams{Owner: attachment.Owner, Files: []uuid.UUID{attachment.File}})
	})
}

// ownFiles makes owner the one owner of admitted files. A file outside the owner's bucket (AKF01)
// or held by another owner fails the write.
func ownFiles(ctx context.Context, q *sqlc.Queries, params sqlc.ReferenceAdmittedFilesParams) error {
	refused, err := q.ReferenceAdmittedFiles(ctx, params)
	if err == nil && refused != 0 {
		err = fmt.Errorf("%d files are outside the bucket of %s or have another owner", refused, params.Owner)
	}
	return mapErr(err)
}

func (s *BoundStore) writeFileAttachment(ctx context.Context, attachment app.FileAttachment, aspect *float64, author uuid.UUID, mime string) error {
	switch attachment.Destination {
	case "attachment", "inline":
		return nil
	case "gallery":
		events, err := s.setGalleryItems(ctx, attachment.Owner, author, []galleryItem{{
			File: attachment.File, Order: int32Pointer(attachment.SortOrder), Alt: attachment.Alt,
			Name: attachment.DisplayName, AspectRatio: aspect,
			reportImage: strings.HasPrefix(mime, "image/"),
		}})
		if err != nil {
			return err
		}
		tx := transaction{BoundStore: s}
		return tx.Enqueue(ctx, events)
	default:
		if err := s.setProfileSlot(ctx, attachment.Owner, attachment.Destination, attachment.File, attachment.Alt); err != nil {
			return err
		}
		if aspect != nil {
			return s.q.SetImageAspectRatio(ctx, sqlc.SetImageAspectRatioParams{File: attachment.File, AspectRatio: *aspect})
		}
		return nil
	}
}

type galleryItem struct {
	File        uuid.UUID `json:"file_id"`
	Order       *int32    `json:"sort_order"`
	Alt         *string   `json:"alt"`
	Name        string    `json:"display_name"`
	AspectRatio *float64  `json:"aspect_ratio"`
	reportImage bool
}

func (s *BoundStore) setGalleryItems(ctx context.Context, owner, author uuid.UUID, items []galleryItem) ([]kind.OutboxEvent, error) {
	if len(items) == 0 {
		return nil, nil
	}
	data, err := json.Marshal(items)
	if err != nil {
		return nil, err
	}
	added, err := s.q.SetGalleryItem(ctx, sqlc.SetGalleryItemParams{Owner: owner, Author: author, Items: data})
	if err != nil {
		return nil, mapErr(err)
	}
	images := make(map[uuid.UUID]bool)
	for _, item := range items {
		if item.reportImage {
			images[item.File] = true
		}
	}
	var events []kind.OutboxEvent
	for _, file := range added {
		if images[file] {
			events = append(events, app.ContributionFact(ctx, kind.GalleryImageAdded, owner, ""))
		}
	}
	return events, nil
}

func (s *BoundStore) attachGrantedUpload(ctx context.Context, upload app.FileUpload, aspect *float64, mime string) error {
	attachment := upload.Destination.Attachment(upload.Owner, upload.FileID)
	if err := s.writeFileAttachment(ctx, attachment, aspect, upload.Attributed, mime); err != nil {
		return err
	}
	return ownFiles(ctx, s.q, sqlc.ReferenceAdmittedFilesParams{
		Owner: upload.Owner, Files: []uuid.UUID{upload.FileID},
	})
}

func (s *BoundStore) fileForAttachment(ctx context.Context, attachment app.FileAttachment, subject app.AttachableFile, author uuid.UUID) (uuid.UUID, error) {
	if subject.InOwnerBucket {
		switch attachment.Destination {
		case "inline":
			if subject.OwnerRow {
				return attachment.File, nil
			}
		case "gallery":
			if subject.InGallery {
				return attachment.File, nil
			}
		case "attachment":
			if subject.OwnerRow {
				plain, err := s.alreadyPlainAttachment(ctx, attachment.Owner, attachment.File)
				if err != nil || plain {
					return attachment.File, err
				}
			}
		default:
			if subject.SlotFile == attachment.File {
				return attachment.File, nil
			}
		}
	}
	files, err := s.copyFileUses(ctx, attachment.Owner, []uuid.UUID{attachment.File}, &author)
	if err != nil {
		return uuid.Nil, err
	}
	if files[0] == uuid.Nil {
		return uuid.Nil, domain.ErrNotFound
	}
	return files[0], nil
}

func (s *BoundStore) alreadyPlainAttachment(ctx context.Context, owner, file uuid.UUID) (bool, error) {
	named, err := s.q.OwnerNamedFileUses(ctx, sqlc.OwnerNamedFileUsesParams{Owner: owner, Files: []uuid.UUID{file}})
	if len(named) > 0 || err != nil {
		return false, mapErr(err)
	}
	inline, err := s.ownerTextFiles(ctx, owner)
	return !slices.Contains(inline, file), err
}

func (s *BoundStore) ownerTextFiles(ctx context.Context, owner uuid.UUID) ([]uuid.UUID, error) {
	texts, err := s.q.OwnerTexts(ctx, sqlc.OwnerTextsParams{Owner: owner, IncludeReferenceTexts: true})
	if err != nil {
		return nil, mapErr(err)
	}
	bodies := make([]string, len(texts))
	for i, text := range texts {
		bodies[i] = text.Body
	}
	return mentionedFiles(bodies...), nil
}

// DetachFile is detachFile's one transaction: the subject read, decide, then the destination's own reference cleared and the file's
// owner with the owner's last use of the file (remove clears both).
func (s *Store) DetachFile(ctx context.Context, owner, file uuid.UUID, destination, privilege string, decide func(app.AttachableFile) error) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		subject, err := bound.attachableFile(ctx, owner, file, destination, privilege)
		if err != nil {
			return err
		}
		if err := decide(subject); err != nil {
			return err
		}
		switch destination {
		case "attachment":
		case "gallery":
			err = bound.q.RemoveGalleryItem(ctx, sqlc.RemoveGalleryItemParams{Owner: owner, File: file})
		default:
			_, err = bound.q.SetProfileSlotFile(ctx, sqlc.SetProfileSlotFileParams{Owner: owner, Slot: destination, ExpectedFile: &file})
		}
		if err != nil {
			return err
		}
		return bound.releaseOwnerFiles(ctx, owner, file)
	})
}

func (s *BoundStore) attachableFile(ctx context.Context, owner, file uuid.UUID, destination, privilege string) (app.AttachableFile, error) {
	row, err := s.q.AttachableFile(ctx, sqlc.AttachableFileParams{Owner: owner, File: file, Slot: destination, Privilege: sqlc.AuthzPrivilege(privilege)})
	if err != nil {
		return app.AttachableFile{}, err
	}
	subject := app.AttachableFile{OwnerReadable: row.OwnerReadable, OwnerAllowed: row.OwnerAllowed, Live: row.Live, CanRead: row.CanRead,
		InOwnerBucket: row.InOwnerBucket, Mime: row.Mime, ImageWidth: int(row.ImageWidth), ImageHeight: int(row.ImageHeight),
		HasProfile: row.HasProfile, SlotFile: row.SlotFile, InGallery: row.InGallery, OwnerRow: row.OwnerRow}
	if err := json.Unmarshal(row.Constraints, &subject.Constraints); err != nil {
		return app.AttachableFile{}, fmt.Errorf("platform visual constraints: %w", err)
	}
	return subject, nil
}

// setProfileSlot names the file in the owner's profile slot; the file the slot named before keeps its owner only while the
// owner still uses it.
func (s *BoundStore) setProfileSlot(ctx context.Context, owner uuid.UUID, slot string, file uuid.UUID, alt *string) error {
	previous, err := s.q.SetProfileSlotFile(ctx, sqlc.SetProfileSlotFileParams{Owner: owner, Slot: slot, File: &file, Alt: alt})
	if err != nil {
		return mapErr(err)
	}
	if previous == uuid.Nil || previous == file {
		return nil
	}
	return s.releaseOwnerFiles(ctx, owner, previous)
}

func (s *BoundStore) releaseOwnerFiles(ctx context.Context, owner uuid.UUID, files ...uuid.UUID) error {
	if len(files) == 0 {
		return nil
	}
	inline, err := s.ownerTextFiles(ctx, owner)
	if err != nil {
		return err
	}
	unused := make([]uuid.UUID, 0, len(files))
	for _, file := range files {
		if !slices.Contains(inline, file) {
			unused = append(unused, file)
		}
	}
	if len(unused) == 0 {
		return nil
	}
	return mapErr(s.q.ReleaseOwnerFile(ctx, sqlc.ReleaseOwnerFileParams{Owner: owner, Files: unused}))
}

func int32Pointer(value *int) *int32 {
	if value == nil {
		return nil
	}
	converted := int32(*value) // #nosec G115 -- GraphQL Int is 32-bit
	return &converted
}
