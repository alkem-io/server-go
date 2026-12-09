package postgres

import (
	"context"
	"encoding/json"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/extension"
	"github.com/yuin/goldmark/v2/parser"
	"github.com/yuin/goldmark/v2/text"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

const filePrefix = "/api/files/"

// fileLink is a file's served address (/api/files/<id>) inside text or JSON.
var fileLink = regexp.MustCompile(filePrefix + `[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
var jsonTextString = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// mentionedFiles is each file the texts name by its address, once, in order of first mention.
func mentionedFiles(texts ...string) []uuid.UUID {
	seen := map[uuid.UUID]bool{}
	var files []uuid.UUID
	for _, text := range texts {
		mapFileText(text, func(file uuid.UUID) uuid.UUID {
			if !seen[file] {
				seen[file] = true
				files = append(files, file)
			}
			return file
		})
	}
	return files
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

// mapFileText visits canonical File addresses in prose, Markdown and decoded JSON strings.
func mapFileText(value string, mapFile func(uuid.UUID) uuid.UUID) string {
	if !strings.Contains(value, filePrefix) && !strings.ContainsRune(value, '\\') {
		return value
	}
	if !json.Valid([]byte(value)) {
		return mapPlainFileText(value, mapFile)
	}
	var result strings.Builder
	var written int
	for _, token := range jsonTextString.FindAllStringIndex(value, -1) {
		var decoded string
		_ = json.Unmarshal([]byte(value[token[0]:token[1]]), &decoded) // The valid JSON above supplies a complete string token.
		updated := mapPlainFileText(decoded, mapFile)
		if updated == decoded {
			continue
		}
		encoded, _ := json.Marshal(updated) // A string can always be encoded.
		result.WriteString(value[written:token[0]])
		result.Write(encoded)
		written = token[1]
	}
	if written == 0 {
		return value
	}
	result.WriteString(value[written:])
	return result.String()
}

func mapPlainFileText(value string, mapFile func(uuid.UUID) uuid.UUID) string {
	positions := fileLink.FindAllStringIndex(value, -1)
	if len(positions) == 0 {
		return value
	}
	destinations := markdownDestinations(value)
	var result strings.Builder
	var written int
	for _, position := range positions {
		start, end := position[0], position[1]
		if stop, destination := destinations[start]; destination {
			if end > stop || (end < stop && !strings.ContainsRune("?#", rune(value[end]))) {
				continue
			}
		} else if !startsFileLink(value, start) || (end < len(value) && !strings.ContainsRune(" \t\r\n\"'>)]}?#", rune(value[end]))) {
			continue
		}
		id, _ := uuid.Parse(value[start+len(filePrefix) : end])
		if mapped := mapFile(id); mapped != id {
			result.WriteString(value[written:start])
			result.WriteString(filePrefix + mapped.String())
			written = end
		}
	}
	if written == 0 {
		return value
	}
	result.WriteString(value[written:])
	return result.String()
}

// Goldmark's source indices let copies rewrite only the URL bytes, even when adjacent links have different origins.
func markdownDestinations(value string) map[int]int {
	if !strings.Contains(value, "](") && !strings.Contains(value, "]:") {
		return nil
	}
	destinations := map[int]int{}
	_ = ast.Walk(parser.New(parser.WithExtensions(extension.NewLinkifyParser())).Parse([]byte(value)), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			var destination text.SingleLineValue
			switch link := node.(type) {
			case *ast.Link:
				destination = link.Destination
			case *ast.Image:
				destination = link.Destination
			}
			if !destination.IsOwned() {
				index := destination.Index()
				destinations[index.Start] = index.Stop
			}
		}
		return ast.WalkContinue, nil
	})
	return destinations
}

func startsFileLink(value string, start int) bool {
	if start == 0 || strings.ContainsRune(" \t\r\n", rune(value[start-1])) {
		return true
	}
	if !strings.ContainsRune("\"'<(", rune(value[start-1])) {
		return false
	}
	prefix := value[:start]
	word := prefix[strings.LastIndexAny(prefix, " \t\r\n")+1:]
	if strings.ContainsRune(word, '/') {
		return false
	}
	parsed, err := url.Parse(strings.TrimLeft(word, "![({<\"'"))
	return err != nil || parsed.Scheme == ""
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
	if len(files) == 0 {
		return nil, nil
	}
	var sources []uuid.UUID
	copies := make(map[uuid.UUID]uuid.UUID, len(files))
	for _, file := range files {
		id, checked := s.textFileCopies[textFileCopyKey{owner, file}]
		if !checked {
			sources = append(sources, file)
		} else if id != uuid.Nil {
			copies[file] = id
		}
	}
	if len(sources) == 0 {
		return copies, nil
	}
	admitted, err := s.ReadableFileSources(ctx, sources)
	if err != nil {
		return nil, err
	}
	creator := app.VerdictActor(ctx)
	newCopies, err := s.copyFiles(ctx, owner, admitted, &creator)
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
		s.textFileCopies[textFileCopyKey{owner, copied}] = copied
	}
	maps.Copy(copies, newCopies)
	return copies, nil
}

func (s *BoundStore) ownFileTexts(ctx context.Context, owner uuid.UUID, values []string) ([]string, error) {
	if _, err := s.copyTextFiles(ctx, owner, mentionedFiles(values...)); err != nil {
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
	return mapFileText(value, func(file uuid.UUID) uuid.UUID {
		if id := s.textFileCopies[textFileCopyKey{owner, file}]; id != uuid.Nil {
			return id
		}
		return file
	})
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
		result[i] = T(body)
	}
	return result, nil
}

// referenceCreatedFiles rewrites a new owner's saved fields once its bucket exists, then admits the resulting references.
func (s *BoundStore) referenceCreatedFiles(ctx context.Context, owner uuid.UUID, texts ...string) error {
	if len(mentionedFiles(texts...)) == 0 {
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
	return s.referenceMentionedFiles(ctx, owner, owned...)
}

// referenceMentionedFiles records the admitted uses of text already prepared by this transaction.
func (s *BoundStore) referenceMentionedFiles(ctx context.Context, owner uuid.UUID, texts ...string) error {
	var files []uuid.UUID
	for _, file := range mentionedFiles(texts...) {
		if id := s.textFileCopies[textFileCopyKey{owner, file}]; id != uuid.Nil {
			files = append(files, id)
		}
	}
	if len(files) == 0 {
		return nil
	}
	return ownFiles(ctx, s.q, sqlc.ReferenceAdmittedFilesParams{Owner: owner, Files: files, SameBucketOnly: true})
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
