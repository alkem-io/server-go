package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"regexp"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type PostCopySnapshot struct {
	Document, Bucket uuid.UUID
	File             DocumentContentFile
	DocType          string
	Readable         bool
}

type preparedPostDocumentCopy struct {
	source, file uuid.UUID
	document     uuid.UUID // the document source was read from; nil for a memo's default text
	text         string    // the default description a memo was encoded from; empty for a document default
	docType      string
	hash         [sha256.Size]byte
	assets       map[uuid.UUID]uuid.UUID
	pins         map[uuid.UUID]FilePin // a capture's observed blobs, every file it copies; nil otherwise
}

// FilePin is the blob a capture observed for a file; blobs are never erased.
type FilePin struct {
	Hash []byte
	Size int64
}

// preparePostSnapshots admits the source and prospective destination before calling File.
// The write transaction rechecks the source and copies only the prepared file rows.
func (s *PostService) preparePostSnapshots(ctx context.Context, input CreatePostInput, documents *DocumentService) (map[uuid.UUID]*preparedPostDocumentCopy, error) {
	if input.Template == nil && (input.board == nil || input.board.template == nil) || documents == nil {
		return nil, nil
	}
	var snapshots []PostCopySnapshot
	err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		var err error
		snapshots, err = postCopySnapshots(ctx, tx, input)
		return err
	})
	if err != nil || len(snapshots) == 0 {
		return nil, err
	}
	prepared := make(map[uuid.UUID]*preparedPostDocumentCopy, len(snapshots))
	for _, snapshot := range snapshots {
		staged, err := documents.preparePostSnapshot(ctx, snapshot)
		if err != nil {
			return nil, err
		}
		prepared[snapshot.Document] = staged
	}
	return prepared, nil
}

func postCopySnapshots(ctx context.Context, tx Transaction, input CreatePostInput) ([]PostCopySnapshot, error) {
	if err := writer(ctx); err != nil {
		return nil, err
	}
	var snapshots []PostCopySnapshot
	var err error
	creation := tx.DocumentCreation()
	if input.board != nil {
		var snapshot PostCopySnapshot
		snapshot, err = boardTemplateSnapshot(ctx, tx, *input.board.template, input.Parent)
		snapshots = []PostCopySnapshot{snapshot}
	} else {
		var source *PostTemplateSource
		source, err = templatePostInput(ctx, tx, &input)
		if err != nil || !source.HasDocuments {
			return nil, err
		}
		snapshots, err = creation.PostCopySnapshots(ctx, []uuid.UUID{source.ID}, input.Parent, nil)
	}
	if err != nil || len(snapshots) == 0 {
		return nil, err
	}
	data, acknowledged, err := postCreationInput(&input)
	if err != nil {
		return nil, err
	}
	if _, err := input.admit(ctx, tx.PostCreation(), data.Kind, acknowledged, false); err != nil {
		return nil, err
	}
	files := make([]uuid.UUID, 0, len(snapshots))
	for i := range snapshots {
		snapshot := &snapshots[i]
		state, err := readableDocumentSource(ctx, creation, snapshot.Document)
		if err != nil {
			return nil, err
		}
		if state.Content == nil || *state.Content != snapshot.File.ID {
			return nil, domain.ErrConflict
		}
		snapshot.DocType = state.DocType
		files = append(files, snapshot.File.ID)
	}
	readable, err := tx.Documents().ReadableFileSources(ctx, files)
	if err == nil && len(readable) != len(files) {
		err = domain.ErrNotFound
	}
	return snapshots, err
}

// prepareResponseDefault stages what a response's new, blank whiteboard or memo starts from: the parent post's
// response-default document of its type (legacy callout.service.ts:1145-1161 createContributionOnCallout), else for a memo
// the default description, which the legacy client sent as the memo's markdown (CreateContributionButtonMemo.tsx:45).
// Nothing is staged without a default, and the document starts blank.
func (s *PostService) prepareResponseDefault(ctx context.Context, input CreatePostInput, documents *DocumentService) (map[string]*preparedPostDocumentCopy, error) {
	var blueprint struct {
		Nodes []struct {
			Key, Type string
			Adopt     json.RawMessage
			Data      struct {
				DocType    string `json:"doc_type"`
				Role       PostDocumentRole
				HasContent bool `json:"has_content"`
			}
		}
	}
	if input.Template != nil || input.board != nil || documents == nil || json.Unmarshal(input.Blueprint, &blueprint) != nil {
		return nil, nil // the write refuses a malformed blueprint
	}
	for _, node := range blueprint.Nodes {
		blank := node.Type == "document" && node.Adopt == nil && node.Data.Role == PostDocumentContent && !node.Data.HasContent
		if !blank || node.Data.DocType != "excalidraw" && node.Data.DocType != "richtext" {
			continue
		}
		var pending PostCopySnapshot
		var markdown string
		err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) (err error) {
			pending, markdown, err = responseDefaultContent(ctx, tx, input, node.Data.DocType)
			return err
		})
		if err != nil || pending.DocType == "" {
			return nil, err
		}
		var prepared *preparedPostDocumentCopy
		if pending.Document == uuid.Nil {
			prepared, err = documents.prepareInitialMemo(ctx, pending, markdown)
		} else {
			prepared, err = documents.preparePostSnapshot(ctx, pending)
		}
		return map[string]*preparedPostDocumentCopy{node.Key: prepared}, err
	}
	return nil, nil
}

// responseDefaultContent admits the response as its write does, then reads the parent post's default for a document of
// docType: the saved response-default document the actor can read, or a memo's default description as markdown.
func responseDefaultContent(ctx context.Context, tx Transaction, input CreatePostInput, docType string) (PostCopySnapshot, string, error) {
	var none PostCopySnapshot
	if err := writer(ctx); err != nil {
		return none, "", err
	}
	data, acknowledged, err := postCreationInput(&input)
	if err != nil {
		return none, "", err
	}
	parent, err := input.admit(ctx, tx.PostCreation(), data.Kind, acknowledged, false)
	if err != nil || parent.Type != "post" {
		return none, "", err
	}
	creation := tx.DocumentCreation()
	state, err := creation.State(ctx, VerdictActor(ctx), input.Parent, docType, string(PostDocumentContent)) // for the parent's bucket
	if err != nil {
		return none, "", err
	}
	slots, err := tx.Documents().PostDocumentSlots(ctx, input.Parent, PostDocumentResponseDefault)
	if err != nil {
		return none, "", err
	}
	for _, slot := range slots {
		if slot.DocType != docType || !slot.Staged {
			continue
		}
		source, err := readableDocumentSource(ctx, creation, slot.ID)
		if err == nil {
			err = documentCreationContent{file: source.Content, checkRead: true}.admitSourceRead(ctx, tx.Documents())
		}
		return PostCopySnapshot{Document: slot.ID, Bucket: state.Bucket, File: source.Snapshot, DocType: docType}, "", err
	}
	var defaults struct{ Description string }
	if docType != "richtext" || len(parent.ResponseDefaults) == 0 {
		return none, "", nil
	}
	if err := json.Unmarshal(parent.ResponseDefaults, &defaults); err != nil || defaults.Description == "" {
		return none, "", err
	}
	return PostCopySnapshot{Bucket: state.Bucket, DocType: docType,
		File: DocumentContentFile{Name: "snapshot.ybin", MIME: "application/octet-stream"}}, defaults.Description, nil
}

// recheckResponseDefault is the write's own check, inside its transaction: the default document that was staged must still be
// readable by the actor, still hold the staged content file and still occupy the parent's response-default slot.
func recheckResponseDefault(ctx context.Context, tx Transaction, parent uuid.UUID, staged map[string]*preparedPostDocumentCopy) error {
	for _, prepared := range staged {
		if prepared.document == uuid.Nil {
			continue
		}
		source, err := readableDocumentSource(ctx, tx.DocumentCreation(), prepared.document)
		if err != nil {
			return err
		}
		if source.Content == nil || *source.Content != prepared.source || source.DocType != prepared.docType {
			return domain.ErrConflict
		}
		slots, err := tx.Documents().PostDocumentSlots(ctx, parent, PostDocumentResponseDefault)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(slots, func(slot PostDocumentSlot) bool { return slot.ID == prepared.document && slot.Staged }) {
			return domain.ErrConflict
		}
	}
	return nil
}

// checkMemoDefault is part of the write's admission: it refuses a memo that was encoded from a default description the
// parent no longer holds, so the memo and the response post's description start from the same text.
func checkMemoDefault(staged map[string]*preparedPostDocumentCopy, parent *PostCreationParent) error {
	for _, prepared := range staged {
		var defaults struct{ Description string }
		if prepared.text != "" && (json.Unmarshal(parent.ResponseDefaults, &defaults) != nil || defaults.Description != prepared.text) {
			return domain.ErrConflict
		}
	}
	return nil
}

func boardTemplateSnapshot(ctx context.Context, tx Transaction, template, destination uuid.UUID) (PostCopySnapshot, error) {
	if _, err := readTemplateUseState(ctx, tx.TemplateUse(), VerdictActor(ctx), template, "document"); err != nil {
		return PostCopySnapshot{}, err
	}
	rows, err := tx.DocumentCreation().PostCopySnapshots(ctx, []uuid.UUID{template}, destination, new("excalidraw"))
	if err != nil {
		return PostCopySnapshot{}, err
	}
	if len(rows) != 1 {
		return PostCopySnapshot{}, ErrTemplateNotReady
	}
	return rows[0], nil
}

func (s *PostService) preparePostDocumentEdits(ctx context.Context, post uuid.UUID, edits []postDocumentEdit) error {
	if s.Boot == nil || s.Boot.Documents == nil {
		return domain.ErrUnavailable
	}
	snapshots := make([]PostCopySnapshot, len(edits))
	if err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		if _, err := postWriteState(ctx, tx, post, "UPDATE"); err != nil {
			return err
		}
		for i, edit := range edits {
			if edit.input == nil || edit.input.Source == nil {
				continue
			}
			snapshot, err := readPostDocumentEditCopy(ctx, tx, post, edit)
			if err != nil {
				return err
			}
			snapshots[i] = snapshot
		}
		return nil
	}); err != nil {
		return err
	}
	for i, snapshot := range snapshots {
		if snapshot.Document == uuid.Nil {
			continue
		}
		prepared, err := s.Boot.Documents.preparePostSnapshot(ctx, snapshot)
		if err != nil {
			return err
		}
		edits[i].input.postSnapshot = prepared
	}
	return nil
}

func readPostDocumentEditCopy(ctx context.Context, tx Transaction, post uuid.UUID, edit postDocumentEdit) (PostCopySnapshot, error) {
	id := *edit.input.Source
	documents := tx.DocumentCreation()
	source, err := readableDocumentSource(ctx, documents, id)
	if err != nil || source.Engine != engineYjs || source.Content == nil {
		return PostCopySnapshot{}, err
	}
	state, err := documents.State(ctx, VerdictActor(ctx), post, source.DocType, string(edit.role))
	switch {
	case err != nil:
		return PostCopySnapshot{}, err
	case !state.Readable:
		return PostCopySnapshot{}, domain.ErrNotFound
	case !state.Writable:
		return PostCopySnapshot{}, domain.ErrForbidden
	case !state.Entitled:
		return PostCopySnapshot{}, domain.ErrEntitlement
	}
	content := documentCreationContent{file: source.Content, checkRead: true}
	if err := content.admitSourceRead(ctx, tx.Documents()); err != nil {
		return PostCopySnapshot{}, err
	}
	return PostCopySnapshot{Document: id, Bucket: state.Bucket, File: source.Snapshot, DocType: source.DocType}, nil
}

func (s *DocumentService) preparePostSnapshot(ctx context.Context, source PostCopySnapshot) (*preparedPostDocumentCopy, error) {
	if s.Files == nil || len(source.File.Hash) != sha256.Size {
		return nil, ErrYjsCopyUnavailable
	}
	data, err := s.Files.ReadBlob(ctx, [sha256.Size]byte(source.File.Hash), source.File.Size)
	if err != nil {
		return nil, err
	}
	return s.stageSnapshotBytes(ctx, source, data)
}

func (s *DocumentService) prepareInitialMemo(ctx context.Context, destination PostCopySnapshot, markdown string) (*preparedPostDocumentCopy, error) {
	if s.Files == nil || s.CollabContent == nil {
		return nil, domain.ErrUnavailable
	}
	data, err := s.CollabContent.EncodeMemo(ctx, markdown)
	if err != nil {
		return nil, err
	}
	prepared, err := s.stageSnapshotBytes(ctx, destination, data)
	if prepared != nil {
		prepared.text = markdown
	}
	return prepared, err
}

func (s *DocumentService) stageSnapshotBytes(ctx context.Context, source PostCopySnapshot, data []byte) (*preparedPostDocumentCopy, error) {
	prepared := &preparedPostDocumentCopy{source: source.File.ID, file: source.File.ID, document: source.Document, docType: source.DocType}
	prefix := ""
	if source.File.ID == uuid.Nil {
		prefix = "/api/files/"
	}
	ids := snapshotFileCandidates(data, prefix)
	var readable []uuid.UUID
	if len(ids) != 0 {
		if err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) (err error) {
			readable, err = tx.Documents().ReadableFileSources(ctx, ids)
			return err
		}); err != nil {
			return nil, err
		}
	}
	if len(readable) != 0 {
		// Equal-length ASCII UUID substitutions preserve native Yjs string lengths.
		prepared.assets = make(map[uuid.UUID]uuid.UUID, len(readable))
		for _, old := range readable {
			id := uuid.Must(uuid.NewV7())
			prepared.assets[old] = id
			data = bytes.ReplaceAll(data, []byte(prefix+old.String()), []byte(prefix+id.String()))
		}
	}
	prepared.hash = sha256.Sum256(data)
	if prepared.source != uuid.Nil && len(readable) == 0 {
		return prepared, nil
	}
	file, err := s.Files.Ingest(ctx, InternalFileCreate{Bucket: source.Bucket, Creator: ActorFrom(ctx).Effective,
		Name: source.File.Name, MIME: source.File.MIME, Temporary: true}, data)
	prepared.file = file
	return prepared, err
}

var snapshotFileUUID = regexp.MustCompile(`[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}`)

func snapshotFileCandidates(data []byte, prefix string) []uuid.UUID {
	seen := map[uuid.UUID]bool{}
	var ids []uuid.UUID
	for _, match := range snapshotFileUUID.FindAllIndex(data, -1) {
		if !bytes.HasSuffix(data[:match[0]], []byte(prefix)) {
			continue
		}
		id := uuid.MustParse(string(data[match[0]:match[1]]))
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids
}
