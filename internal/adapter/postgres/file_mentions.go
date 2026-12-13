package postgres

import (
	"context"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/fileref"
)

// mentionedFiles keeps the relative-address classifier available to repository tests.
func mentionedFiles(texts ...string) []uuid.UUID {
	return textFileIDs("", texts...)
}

func (s *BoundStore) mentionedFiles(texts ...string) []uuid.UUID {
	return textFileIDs(s.fileOrigin, texts...)
}

func textFileIDs(origin string, texts ...string) []uuid.UUID {
	return fileref.IDs(func(visit func(uuid.UUID) uuid.UUID) {
		for _, value := range texts {
			fileref.Text(value, origin, visit)
		}
	})
}

// CopyFiles maps existing sources to the owner's existing use or a new row on the same blob.
// The optional map reserves IDs for new rows, so callers can rewrite asset locators before the transaction.
func (s *BoundStore) CopyFiles(ctx context.Context, owner uuid.UUID, sources []uuid.UUID, destinations ...map[uuid.UUID]uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	return s.copyFiles(ctx, owner, sources, nil, destinations...)
}

func (s *BoundStore) copyFiles(ctx context.Context, owner uuid.UUID, sources []uuid.UUID, creator *uuid.UUID, destinations ...map[uuid.UUID]uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	return s.copyPinnedFiles(ctx, owner, sources, creator, nil, destinations...)
}

// copyPinnedFiles is copyFiles with every source on the blob its caller observed (a capture's pinned artifact).
func (s *BoundStore) copyPinnedFiles(ctx context.Context, owner uuid.UUID, sources []uuid.UUID, creator *uuid.UUID, pins map[uuid.UUID]app.FilePin, destinations ...map[uuid.UUID]uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	params := sqlc.CopyFilesParams{Owner: &owner, Sources: sources, Creator: creator}
	if pins != nil {
		params.PinnedHashes, params.PinnedSizes = make([][]byte, len(sources)), make([]int64, len(sources))
		for i, source := range sources {
			pin, pinned := pins[source]
			if !pinned {
				return nil, domain.ErrInvalid
			}
			params.PinnedHashes[i], params.PinnedSizes[i] = pin.Hash, pin.Size
		}
	}
	var reserved []uuid.UUID
	switch len(destinations) {
	case 0:
	case 1:
		reserved = make([]uuid.UUID, len(sources))
		for i, source := range sources {
			id, supplied := destinations[0][source]
			if supplied && (id == uuid.Nil || id == source) {
				return nil, domain.ErrInvalid
			}
			reserved[i] = id
		}
	default:
		return nil, domain.ErrInvalid
	}
	namedOnly, err := s.filesUsedOnlyInNamedCarriers(ctx, owner, sources)
	if err != nil {
		return nil, err
	}
	params.NamedOnly, params.Reserved = namedOnly, reserved
	rows, err := s.copyFileRows(ctx, params)
	if err != nil {
		return nil, err
	}
	copies := make(map[uuid.UUID]uuid.UUID, len(rows))
	for _, row := range rows {
		copies[row.Source] = row.Copy
	}
	return copies, nil
}

func (s *BoundStore) filesUsedOnlyInNamedCarriers(ctx context.Context, owner uuid.UUID, sources []uuid.UUID) ([]uuid.UUID, error) {
	named, err := s.q.OwnerNamedFileUses(ctx, sqlc.OwnerNamedFileUsesParams{Owner: owner, Files: sources})
	if err != nil || len(named) == 0 {
		return nil, mapErr(err)
	}
	inline, err := s.ownerTextFiles(ctx, owner)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(named, func(id uuid.UUID) bool { return slices.Contains(inline, id) }), nil
}

// copyFileUses answers each new occurrence in request order. A missing source row leaves that position empty.
func (s *BoundStore) copyFileUses(ctx context.Context, owner uuid.UUID, sources []uuid.UUID, creator *uuid.UUID) ([]uuid.UUID, error) {
	rows, err := s.copyFileRows(ctx, sqlc.CopyFilesParams{Owner: &owner, Sources: sources, ForUse: true, Creator: creator})
	if err != nil {
		return nil, err
	}
	files := make([]uuid.UUID, len(sources))
	for _, row := range rows {
		files[row.Position-1] = row.Copy
	}
	return files, nil
}

func (s *BoundStore) copyFileRows(ctx context.Context, input sqlc.CopyFilesParams) ([]sqlc.CopyFilesRow, error) {
	rows, err := s.q.CopyFiles(ctx, input)
	if err != nil {
		return nil, mapErr(err)
	}
	if err := admitFileCopies(rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// The SQL writer returns usage before any of this batch's inserts. A refusal rolls back the caller's transaction.
func admitFileCopies(rows []sqlc.CopyFilesRow) error {
	var added int64
	for _, row := range rows {
		if !row.Copied {
			continue
		}
		quota := app.FileBucketPolicy{Quota: row.QuotaBytes, Used: row.UsedBytes + added}
		if err := quota.AdmitQuota(row.Size); err != nil {
			return err
		}
		if row.QuotaBytes != nil {
			added += row.Size
		}
	}
	return nil
}

// ReadableFileSources returns the admitted inputs in request order. A user-facing
// write can reuse the same decision when a file appears in multiple carriers.
func (s *BoundStore) ReadableFileSources(ctx context.Context, files []uuid.UUID) ([]uuid.UUID, error) {
	var unchecked []uuid.UUID
	for _, file := range files {
		if _, checked := s.sourceRead[file]; !checked {
			unchecked = append(unchecked, file)
		}
	}
	if len(unchecked) != 0 {
		readable, err := s.q.ReadableFileSources(ctx, unchecked)
		if err != nil {
			return nil, mapErr(err)
		}
		if s.sourceRead == nil {
			s.sourceRead = make(map[uuid.UUID]bool, len(unchecked))
		}
		for _, file := range unchecked {
			s.sourceRead[file] = false
		}
		for _, file := range readable {
			s.sourceRead[file] = true
		}
	}
	var admitted []uuid.UUID
	for _, file := range files {
		if s.sourceRead[file] {
			admitted = append(admitted, file)
		}
	}
	return admitted, nil
}

type textFileCopyKey struct {
	owner, source uuid.UUID
}

// copyTextFiles prepares one file use per owner and source. Fields authored in the same transaction share their copy.
func (s *BoundStore) copyTextFiles(ctx context.Context, owner uuid.UUID, files []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	return s.admitContentFiles(ctx, owner, files, nil)
}

func (s *BoundStore) admitContentFiles(ctx context.Context, owner uuid.UUID, files, linked []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	if len(files) == 0 {
		return nil, nil
	}
	var sources []uuid.UUID
	seen := make(map[uuid.UUID]bool, len(files))
	copies := make(map[uuid.UUID]uuid.UUID, len(files))
	for _, file := range files {
		if seen[file] {
			continue
		}
		seen[file] = true
		id, checked := s.textFileCopies[textFileCopyKey{owner, file}]
		if !checked {
			sources = append(sources, file)
			continue
		}
		if id == uuid.Nil && !fileref.IsAutomated(ctx) {
			return nil, fileref.Reject(ctx, file)
		}
		copies[file] = id
	}
	if len(sources) == 0 {
		return copies, nil
	}
	newCopies, err := s.placeContentFiles(ctx, owner, sources, linked)
	if err != nil {
		return nil, err
	}
	if s.textFileCopies == nil {
		s.textFileCopies = make(map[textFileCopyKey]uuid.UUID)
	}
	for _, source := range sources {
		s.textFileCopies[textFileCopyKey{owner, source}] = newCopies[source]
	}
	for _, copied := range newCopies {
		// A later field may already contain the rewritten locator, before the first text is stored.
		if copied != uuid.Nil {
			s.textFileCopies[textFileCopyKey{owner, copied}] = copied
		}
	}
	maps.Copy(copies, newCopies)
	return copies, nil
}

func (s *BoundStore) placeContentFiles(ctx context.Context, owner uuid.UUID, sources, linked []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	held, err := s.q.OwnerFileSources(ctx, sqlc.OwnerFileSourcesParams{Owner: owner, Files: sources})
	if err != nil {
		return nil, mapErr(err)
	}
	inline := slices.DeleteFunc(slices.Clone(held), func(id uuid.UUID) bool { return slices.Contains(linked, id) })
	if len(inline) != 0 {
		named, err := s.filesUsedOnlyInNamedCarriers(ctx, owner, inline)
		if err != nil {
			return nil, err
		}
		held = slices.DeleteFunc(held, func(id uuid.UUID) bool { return slices.Contains(named, id) })
	}
	holds := make(map[uuid.UUID]bool, len(held))
	for _, id := range held {
		holds[id] = true
	}
	foreign := slices.DeleteFunc(slices.Clone(sources), func(id uuid.UUID) bool { return holds[id] })
	admitted, err := s.ReadableFileSources(ctx, foreign)
	if err != nil {
		return nil, err
	}
	creator := app.VerdictActor(ctx)
	newCopies := make(map[uuid.UUID]uuid.UUID, len(sources))
	if len(admitted) != 0 {
		newCopies, err = s.copyFiles(ctx, owner, admitted, &creator)
		if err != nil {
			return nil, err
		}
	}
	for _, id := range held {
		newCopies[id] = id
	}
	var placed []uuid.UUID
	for _, id := range sources {
		destination := newCopies[id]
		switch {
		case destination == uuid.Nil:
			if err := fileref.Reject(ctx, id); err != nil {
				return nil, err
			}
			newCopies[id] = uuid.Nil
		case destination != id:
			placed = append(placed, destination)
		}
	}
	if len(placed) != 0 {
		if err := ownFiles(ctx, s.q, sqlc.ReferenceAdmittedFilesParams{Owner: owner, Files: placed}); err != nil {
			return nil, err
		}
	}
	return newCopies, nil
}

func (s *BoundStore) ownFileTexts(ctx context.Context, owner uuid.UUID, values []string) ([]string, error) {
	if _, err := s.copyTextFiles(ctx, owner, s.mentionedFiles(values...)); err != nil {
		return nil, err
	}
	if len(s.textFileCopies) == 0 {
		return values, nil
	}
	owned := make([]string, len(values))
	for i, value := range values {
		owned[i] = s.rewriteFileText(owner, value)
	}
	return owned, nil
}

func (s *BoundStore) rewriteFileText(owner uuid.UUID, value string) string {
	return fileref.Text(value, s.fileOrigin, func(file uuid.UUID) uuid.UUID {
		if id, ok := s.textFileCopies[textFileCopyKey{owner, file}]; ok {
			return id
		}
		return file
	})
}

func (s *BoundStore) rewriteTextPointer(owner uuid.UUID, value *string) *string {
	if value == nil {
		return nil
	}
	return new(s.rewriteFileText(owner, *value))
}

func (s *BoundStore) ownProfileDescription(ctx context.Context, owner uuid.UUID, description *string) (*string, error) {
	if description == nil {
		return nil, nil
	}
	owned, err := s.ownFileTexts(ctx, owner, []string{*description})
	if err != nil {
		return nil, err
	}
	return &owned[0], nil
}

// ownTexts prepares newly created texts before their owner write.
func ownTexts[T ~string | ~[]byte](ctx context.Context, s *BoundStore, owner uuid.UUID, values ...T) ([]T, error) {
	bodies := make([]string, len(values))
	for i, value := range values {
		bodies[i] = string(value)
	}
	owned, err := s.ownFileTexts(ctx, owner, bodies)
	if err != nil {
		return nil, err
	}
	result := make([]T, len(owned))
	for i, body := range owned {
		result[i] = values[i]
		if body != bodies[i] {
			result[i] = T(body)
		}
	}
	return result, nil
}

// referenceCreatedFiles rewrites a new owner's saved fields once its bucket exists, then admits the resulting references.
func (s *BoundStore) referenceCreatedFiles(ctx context.Context, owner uuid.UUID, texts ...string) error {
	if len(s.mentionedFiles(texts...)) == 0 {
		return nil
	}
	rows, err := s.q.OwnerTexts(ctx, sqlc.OwnerTextsParams{Owner: owner})
	if err != nil {
		return mapErr(err)
	}
	return s.referenceNewFileTexts(ctx, owner, rows)
}

func (s *BoundStore) referenceNewFileTexts(ctx context.Context, owner uuid.UUID, rows []sqlc.OwnerTextsRow) error {
	values := make([]string, len(rows))
	for i, row := range rows {
		values[i] = row.Body
	}
	owned, err := s.ownFileTexts(ctx, owner, values)
	if err != nil {
		return err
	}
	params := sqlc.RewriteOwnerTextsParams{Owner: owner}
	for i, row := range rows {
		if owned[i] != row.Body {
			params.Places = append(params.Places, row.Place)
			params.Attributes = append(params.Attributes, row.Attribute)
			params.Bodies = append(params.Bodies, owned[i])
		}
	}
	if len(params.Bodies) > 0 {
		if err := s.q.RewriteOwnerTexts(ctx, params); err != nil {
			return mapErr(err)
		}
	}
	return nil
}

func texts(values ...*string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value != nil {
			out = append(out, *value)
		}
	}
	return out
}
