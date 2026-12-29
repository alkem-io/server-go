package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/fileref"
)

type PostCopySnapshot struct {
	Document, Bucket uuid.UUID
	File             DocumentContentFile
	DocType          string
	Readable         bool
	artifact         *CapturedSlot
}

type preparedPostDocumentCopy struct {
	source, file uuid.UUID
	docType      string
	removed      int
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
	if _, err := input.admit(ctx, tx.PostCreation(), data, acknowledged, false); err != nil {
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
			prepared, err = documents.prepareInitialMemo(ctx, pending, markdown, true)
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
	parent, err := input.admit(ctx, tx.PostCreation(), data, acknowledged, false)
	if err != nil || parent.Type != "post" {
		return none, "", err
	}
	if err := AdmitPostResponseDocument(parent.AllowedResponseTypes, parent.responsePolicy(false), docType); err != nil {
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
	if i := slices.IndexFunc(slots, func(slot PostDocumentSlot) bool {
		return slot.DocType == docType && slot.Staged
	}); i >= 0 {
		slot := slots[i]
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
	if err := json.Unmarshal(PostOrdinarySettings(cmp.Or(parent.BoardFraming, parent.Kind), parent.ResponseDefaults), &defaults); err != nil || defaults.Description == "" {
		return none, "", err
	}
	return PostCopySnapshot{Bucket: state.Bucket, DocType: docType,
		File: DocumentContentFile{Name: "snapshot.ybin", MIME: "application/octet-stream"}}, defaults.Description, nil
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

func (s *DocumentService) prepareInitialMemo(ctx context.Context, destination PostCopySnapshot, markdown string, automated bool) (*preparedPostDocumentCopy, error) {
	if s.Files == nil || s.CollabContent == nil {
		return nil, domain.ErrUnavailable
	}
	var removed int
	if automated {
		ctx = fileref.Automated(ctx, &removed)
	}
	ids := fileref.IDs(func(visit func(uuid.UUID) uuid.UUID) { fileref.Text(markdown, s.FileOrigin, visit) })
	assets, err := s.reserveSnapshotFiles(ctx, ids)
	if err != nil {
		return nil, err
	}
	data, err := s.CollabContent.EncodeMemo(ctx, fileref.Text(markdown, s.FileOrigin, fileref.Mapped(assets)))
	if err != nil {
		return nil, err
	}
	for id, target := range assets {
		if target == uuid.Nil {
			delete(assets, id)
		}
	}
	return s.stagePreparedSnapshot(ctx, destination, data, assets, true, removed)
}

func (s *DocumentService) stageSnapshotBytes(ctx context.Context, source PostCopySnapshot, data []byte) (*preparedPostDocumentCopy, error) {
	snapshot, err := fileref.OpenSnapshot(data, source.DocType, s.FileOrigin)
	if err != nil {
		return nil, err
	}
	defer snapshot.Close()
	var removed int
	assets, err := s.reserveSnapshotFiles(fileref.Automated(ctx, &removed), snapshot.Files())
	if err != nil {
		return nil, err
	}
	data, err = snapshot.Rewrite(assets)
	if err != nil {
		return nil, err
	}
	changed := len(assets) != 0
	for id, target := range assets {
		if target == uuid.Nil {
			delete(assets, id)
		}
	}
	return s.stagePreparedSnapshot(ctx, source, data, assets, changed, removed)
}

func (s *DocumentService) stagePreparedSnapshot(ctx context.Context, source PostCopySnapshot, data []byte, assets map[uuid.UUID]uuid.UUID, changed bool, removed int) (*preparedPostDocumentCopy, error) {
	prepared := &preparedPostDocumentCopy{source: source.File.ID, file: source.File.ID, docType: source.DocType,
		assets: assets, removed: removed, hash: sha256.Sum256(data)}
	if prepared.source != uuid.Nil && !changed {
		return prepared, nil
	}
	file, err := s.Files.Ingest(ctx, InternalFileCreate{Bucket: source.Bucket, Creator: ActorFrom(ctx).Effective,
		Name: source.File.Name, MIME: source.File.MIME, Temporary: true}, data)
	prepared.file = file
	return prepared, err
}

func (s *DocumentService) reserveSnapshotFiles(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var readable []uuid.UUID
	if err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) (err error) {
		readable, err = tx.Documents().ReadableFileSources(ctx, ids)
		return err
	}); err != nil {
		return nil, err
	}
	assets := make(map[uuid.UUID]uuid.UUID, len(readable))
	for _, id := range readable {
		assets[id] = uuid.Must(uuid.NewV7())
	}
	for _, id := range ids {
		if _, ok := assets[id]; !ok {
			if err := fileref.Reject(ctx, id); err != nil {
				return nil, err
			}
			assets[id] = uuid.Nil
		}
	}
	return assets, nil
}

func stagedFileOmissions[K comparable](staged map[K]*preparedPostDocumentCopy) int {
	var removed int
	for _, snapshot := range staged {
		removed += snapshot.removed
	}
	return removed
}

func recordFileOmissions(result *CopyResult, removed int) {
	for index := range removed {
		result.Omissions = append(result.Omissions, Omission{Path: fmt.Sprintf("files[%d]", index), Code: "REFERENCE_UNAVAILABLE"})
	}
}
