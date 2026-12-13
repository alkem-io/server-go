package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/fileref"
)

// CaptureInput is createTemplate with a source: a live space or subspace into a SPACE template,
// a live post into a POST template.
type CaptureInput struct {
	Scope, Source uuid.UUID
	Kind          AuthorizationEntityKind
	Recursive     bool
	Refresh       bool // Scope names the retained template itself on a source refresh.
	Handle        *string
	Metadata      TemplateMetadataUpdate
}

// TemplateCapture is the capture gate's answer with what the capture copies from: the source's type, parent and
// level, and the scope's bucket that stages its documents.
type TemplateCapture struct {
	SourceType, Kind             string
	Source, SourceParent, Bucket uuid.UUID
	Allowed, Catalogue, Ready    bool
	Level                        int32
}

// CapturedSlot is one observed document slot of a captured post with its pinned content and bound assets.
type CapturedSlot struct {
	Post, Document uuid.UUID
	DocType        string
	ContentVersion int64 // provenance of the pinned digest: a later version is no error
	Yjs, Readable  bool
	File           *uuid.UUID // nil: the document has no content yet
	Hash           []byte
	Size           int64
	MIME, Name     string
	Title          *string
	Assets         []CapturedAsset
}

// CapturedRow is one row of a capture's source as a phase sees it (CaptureStructure): a captured space's child by id, or a
// digest of one row the copy reads of a captured space or post.
type CapturedRow struct {
	Owner         uuid.UUID
	Carrier, Item string
}

type CapturedAsset struct {
	ID       uuid.UUID
	Hash     []byte
	Size     int64
	Readable bool
}

// captured is one observation of a capture's source: the gate, the space tree and what the actor cannot READ in it
// the document slots of the readable posts and every row the write copies of them.
type captured struct {
	gate       TemplateCapture
	root       *sourceNode
	unreadable map[uuid.UUID]bool
	slots      []CapturedSlot
	sources    map[uuid.UUID]PostTemplateSource // each captured space's and post's rows, a post's with its body
	entities   []uuid.UUID                      // the captured spaces and posts
	spaces     []uuid.UUID
	structure  []CapturedRow
}

// CaptureTemplate observes the source in one REPEATABLE READ snapshot, stages its documents' pinned artifacts, then writes
// the template from the observation in a READ COMMITTED transaction that re-admits the source and ends by finding its
// structure as observed.
func (s *TemplateWriteService) CaptureTemplate(ctx context.Context, in CaptureInput) (*CopyResult, error) {
	if err := writer(ctx); err != nil {
		return nil, err
	}
	profile := templateProfile(in.Metadata)
	if !in.Refresh {
		if err := validCreation(in.Scope, ActorFrom(ctx).Effective, profile); err != nil {
			return nil, err
		}
	} else if _, err := in.Metadata.settings(); err != nil {
		return nil, err
	}
	var observed *captured
	if err := s.Snapshot.WithSnapshot(ctx, func(ctx context.Context, tx Transaction) (err error) {
		if observed, err = observeCapture(ctx, tx, in, nil); err == nil {
			observed.structure, err = tx.TemplateWrites().CaptureStructure(ctx, observed.entities, observed.spaces)
		}
		return err
	}); err != nil {
		return nil, err
	}
	staged := make(map[uuid.UUID]*preparedPostDocumentCopy, len(observed.slots))
	for _, slot := range observed.slots {
		if slot.File == nil {
			continue // no content yet: copied as an empty document
		}
		prepared, err := s.Documents.stageCaptured(ctx, slot, observed.gate.Bucket, true)
		if err != nil {
			return nil, err
		}
		staged[slot.Document] = prepared
	}
	var result *CopyResult
	var removed int
	if err := s.Tx.WithTx(fileref.Automated(ctx, &removed), func(ctx context.Context, tx Transaction) error {
		result = &CopyResult{Root: in.Scope}
		if !in.Refresh {
			result.Root = uuid.Must(uuid.NewV7()) // fresh, like the staged clone, per attempt: WithTx may retry
		}
		removed = 0
		return s.writeObserved(ctx, tx, in, observed, maps.Clone(staged), result, profile)
	}); err != nil {
		return nil, err
	}
	recordFileOmissions(result, removed+stagedFileOmissions(staged))
	return result, nil
}

// writeObserved re-admits the observed source (the gate, the tree's READ, each captured document's and asset's READ), copies the observation,
// and ends by finding the source's structure as observed: otherwise CONFLICT and nothing is written.
func (s *TemplateWriteService) writeObserved(ctx context.Context, tx Transaction, in CaptureInput, observed *captured,
	staged map[uuid.UUID]*preparedPostDocumentCopy, result *CopyResult, profile CreationProfile) error {
	current, err := observeCapture(ctx, tx, in, observed)
	if err == nil {
		err = current.keeps(observed, staged)
	}
	if err == nil {
		err = s.writeCapture(ctx, tx, in, current, staged, result, profile)
	}
	if err == nil && !in.Refresh {
		in.Metadata.ID = result.Root // the about's location and facets go on the new template, as createTemplate's do
		err = writeCreatedTemplateMetadata(ctx, tx, in.Metadata)
	}
	if err != nil {
		return err
	}
	structure, err := tx.TemplateWrites().CaptureStructure(ctx, observed.entities, observed.spaces)
	if err == nil && !slices.Equal(structure, observed.structure) {
		err = fmt.Errorf("source changed during capture; try again: %w", domain.ErrConflict)
	}
	if err != nil {
		return err
	}
	return EntityChanged(ctx, tx, result.Root)
}

// observeCapture admits and reads the source. The write phase re-admits the saved observation.
func observeCapture(ctx context.Context, tx Transaction, in CaptureInput, observed *captured) (*captured, error) {
	gate, err := tx.TemplateWrites().CaptureGate(ctx, in.Scope, in.Kind, in.Source, in.Refresh)
	switch {
	case err != nil:
		return nil, err
	case !gate.Allowed:
		return nil, domain.ErrForbidden
	case !gate.Ready:
		return nil, ErrTemplateNotReady
	case !slices.Contains([]string{"space", "post", "document"}, gate.Kind):
		return nil, fmt.Errorf("source capture is unavailable for template kind %s: %w", gate.Kind, domain.ErrUnavailable)
	case gate.SourceType != gate.Kind:
		return nil, &ValidationError{Message: "source: not a " + gate.Kind, Cause: ErrValidation}
	}
	c := &captured{gate: gate, unreadable: map[uuid.UUID]bool{}, entities: []uuid.UUID{gate.Source}}
	if observed != nil {
		c.root, c.sources = observed.root, observed.sources
	}
	posts := c.entities
	if gate.Kind == "space" {
		posts, err = c.readSpace(ctx, tx, observed, in.Recursive)
		if err != nil {
			return nil, err
		}
	}
	if c.slots, err = observeDocumentSlots(ctx, tx.DocumentCreation(), posts); err != nil {
		return nil, err
	}
	if gate.Kind == "document" {
		if len(c.slots) != 1 || c.slots[0].DocType != "excalidraw" {
			return nil, domain.ErrInvalid
		}
		return c, nil
	}
	if observed == nil {
		var catalogue *uuid.UUID
		if gate.Catalogue {
			catalogue = &in.Source
		}
		c.sources, err = observeSources(ctx, tx, catalogue, gate.Kind == "post", c.entities, posts)
	}
	return c, err
}

func observeDocumentSlots(ctx context.Context, documents DocumentCreationRepository, posts []uuid.UUID) ([]CapturedSlot, error) {
	slots, err := documents.CaptureDocumentSlots(ctx, posts)
	if err != nil {
		return nil, err
	}
	for _, slot := range slots { // a required artifact
		if !slot.Readable {
			return nil, fmt.Errorf("READ on captured document %s: %w", slot.Document, domain.ErrNotFound)
		}
	}
	return slots, nil
}

// observeSources reads every row the write copies of the captured spaces and posts in one read, and each post's body.
func observeSources(ctx context.Context, tx Transaction, catalogue *uuid.UUID, references bool, entities, posts []uuid.UUID) (map[uuid.UUID]PostTemplateSource, error) {
	r := tx.PostCreation()
	rows, err := r.TemplateRows(ctx, entities, true, references) // a captured space's references are its tree's
	if err != nil {
		return nil, err
	}
	sources := make(map[uuid.UUID]PostTemplateSource, len(entities))
	for _, id := range entities {
		sources[id] = PostTemplateSource{ID: id, Rows: rows[id]}
	}
	for _, id := range posts {
		source, err := r.TemplateBody(ctx, catalogue, &id, false)
		if err != nil {
			return nil, err
		}
		source.Rows = rows[id]
		sources[id] = source
	}
	return sources, nil
}

// keeps rechecks the observed documents and the bound assets that the staged copies still reference.
func (c *captured) keeps(observed *captured, staged map[uuid.UUID]*preparedPostDocumentCopy) error {
	if c.gate.Source != observed.gate.Source {
		return domain.ErrConflict
	}
	owned, slots := map[uuid.UUID]uuid.UUID{}, map[uuid.UUID]bool{}
	for _, slot := range c.slots {
		slots[slot.Document] = true
		for _, asset := range slot.Assets {
			owned[asset.ID] = slot.Document
		}
	}
	for _, slot := range observed.slots {
		if !slots[slot.Document] {
			return fmt.Errorf("captured document %s is gone: %w", slot.Document, domain.ErrNotFound)
		}
		delete(slots, slot.Document)
		prepared := staged[slot.Document]
		for _, asset := range slot.Assets {
			if prepared != nil && prepared.assets[asset.ID] != uuid.Nil && owned[asset.ID] != slot.Document {
				return fmt.Errorf("a bound asset of captured document %s was released: %w", slot.Document, domain.ErrNotFound)
			}
		}
	}
	if len(slots) != 0 {
		return fmt.Errorf("source changed during capture; try again: %w", domain.ErrConflict)
	}
	return nil
}

// readSpace binds the captured Space tree to the current batched READ verdicts.
func (c *captured) readSpace(ctx context.Context, tx Transaction, observed *captured, recursive bool) ([]uuid.UUID, error) {
	if c.root == nil {
		root, err := captureSpaceTree(ctx, tx.Graph(), c.gate.SourceParent, &c.gate.Source)
		if err != nil {
			return nil, err
		}
		c.root = root
		if !recursive {
			root.Children = nil
		}
	}
	var demands []AuthorizationDemand
	var walk func(*sourceNode)
	walk = func(node *sourceNode) {
		for _, post := range node.Body.Posts {
			demands = append(demands, AuthorizationDemand{Target: post.Source, Privilege: "READ"})
		}
		for _, child := range node.Children {
			demands = append(demands, AuthorizationDemand{Target: child.ID, Privilege: "READ"})
			walk(child)
		}
	}
	walk(c.root)
	if len(demands) > 0 {
		verdicts, err := tx.PostCreation().EvaluateAuthorization(ctx, demands, false)
		if err != nil {
			return nil, err
		}
		for _, demand := range demands {
			c.unreadable[demand.Target] = true
		}
		for _, verdict := range verdicts {
			if verdict.Allowed && (observed == nil || !observed.unreadable[verdict.Target]) {
				c.unreadable[verdict.Target] = false
			}
		}
	}
	copier := spaceCopier{unreadable: c.unreadable}
	posts := copier.posts(c.root)
	copier.visit(c.root, 0, func(node *sourceNode) { c.spaces = append(c.spaces, node.ID) })
	c.entities = append(slices.Clone(c.spaces), posts...)
	return posts, nil
}

func (s *TemplateWriteService) writeCapture(ctx context.Context, tx Transaction, in CaptureInput, c *captured,
	staged map[uuid.UUID]*preparedPostDocumentCopy, result *CopyResult, profile CreationProfile) error {
	graph, author := tx.Graph(), ActorFrom(ctx).Effective
	settings := json.RawMessage("{}")
	if c.gate.Kind == "space" {
		settings = fmt.Appendf(nil, `{"level":%d}`, c.gate.Level)
	}
	if in.Refresh {
		in.Metadata.ID = result.Root
		if c.gate.Kind == "space" {
			patch, err := in.Metadata.settings()
			if err != nil {
				return err
			}
			patch["level"] = fmt.Appendf(nil, "%d", c.gate.Level)
			in.Metadata.Settings, _ = json.Marshal(patch)
		}
		if err := writeTemplateMetadata(ctx, tx, in.Metadata, len(in.Metadata.Facets) > 0); err != nil {
			return err
		}
		if err := retireTemplateBody(ctx, tx, result.Root); err != nil {
			return err
		}
	} else {
		entity := NewEntity{ID: result.Root, Parent: in.Scope, Author: author, Type: "template", Handle: in.Handle, Profile: profile}
		if err := graph.Template(ctx, entity, c.gate.Kind, settings); err != nil {
			return err
		}
	}
	if err := tx.TemplateWrites().SetTemplateSource(ctx, result.Root, in.Source); err != nil {
		return err
	}
	if c.gate.Kind == "document" {
		source := c.gate.Source
		_, err := s.Documents.CreateInTx(ctx, tx, CreateDocumentInput{Parent: result.Root, Role: "standalone",
			DocType: c.slots[0].DocType, Source: &source, postSnapshot: staged[source]})
		return err
	}
	if c.gate.Kind == "post" {
		source := c.sources[c.gate.Source]
		if c.gate.Catalogue {
			source.blankOffice = make(map[uuid.UUID]*string, len(c.slots))
			for _, slot := range c.slots {
				source.blankOffice[slot.Document] = slot.Title
			}
		}
		source.documentCopies = staged
		_, err := createPostInTx(ctx, tx, CreatePostInput{Parent: result.Root, Blueprint: source.Body}, &source,
			&SpaceBodyPostInput{Parent: result.Root, Author: author}, s.Documents)
		return err
	}
	copier := spaceCopier{tx: graph, documents: s.Documents, author: author, result: result, keys: c.root.keys,
		copies: map[uuid.UUID]uuid.UUID{}, staged: staged, unreadable: c.unreadable, sources: c.sources}
	kept, err := copier.planReferences(c.root)
	if err != nil {
		return err
	}
	if err := copier.write(ctx, c.root, result.Root, nil, nil, 0); err != nil {
		return err
	}
	return copier.insertReferences(ctx, kept)
}

func retireTemplateBody(ctx context.Context, tx Transaction, template uuid.UUID) error {
	tree, err := tx.Posts().RetirementTree(ctx, template)
	if err != nil {
		return err
	}
	return retireContentInTx(ctx, tx, slices.DeleteFunc(tree, func(node PostRetirementNode) bool { return node.Depth == 0 }), SupersedeTemplateDocument)
}

// stageCaptured keeps the observed content and asset digests pinned while replacing live locators.
func (s *DocumentService) stageCaptured(ctx context.Context, slot CapturedSlot, bucket uuid.UUID, automated bool) (*preparedPostDocumentCopy, error) {
	prepared := &preparedPostDocumentCopy{source: *slot.File, file: *slot.File, docType: slot.DocType,
		assets: map[uuid.UUID]uuid.UUID{}, pins: map[uuid.UUID]FilePin{*slot.File: {Hash: slot.Hash, Size: slot.Size}}}
	copy(prepared.hash[:], slot.Hash)
	if !slot.Yjs {
		return prepared, nil
	}
	if s == nil || s.Files == nil || len(slot.Hash) != sha256.Size {
		return nil, ErrYjsCopyUnavailable
	}
	data, err := s.Files.ReadBlob(ctx, prepared.hash, slot.Size)
	if err != nil {
		return nil, err
	}
	snapshot, err := fileref.OpenSnapshot(data, slot.DocType, s.FileOrigin)
	if err != nil {
		return nil, err
	}
	defer snapshot.Close()
	copies, err := s.pinCapturedFiles(ctx, slot, bucket, automated, prepared, snapshot.Files())
	if err != nil || len(copies) == 0 {
		return prepared, err
	}
	data, err = snapshot.Rewrite(copies)
	if err != nil {
		return nil, err
	}
	prepared.hash = sha256.Sum256(data)
	prepared.file, err = s.Files.Ingest(ctx, InternalFileCreate{Bucket: bucket, Creator: ActorFrom(ctx).Effective,
		Name: slot.Name, MIME: slot.MIME, Temporary: true}, data)
	delete(prepared.pins, prepared.source)
	prepared.pins[prepared.file] = FilePin{Hash: prepared.hash[:], Size: int64(len(data))}
	return prepared, err
}

func (s *DocumentService) pinCapturedFiles(ctx context.Context, slot CapturedSlot, bucket uuid.UUID, automated bool,
	prepared *preparedPostDocumentCopy, ids []uuid.UUID,
) (map[uuid.UUID]uuid.UUID, error) {
	pinned := make(map[uuid.UUID]CapturedAsset, len(slot.Assets))
	for _, asset := range slot.Assets {
		pinned[asset.ID] = asset
		if !automated && !slices.Contains(ids, asset.ID) {
			ids = append(ids, asset.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	var files map[uuid.UUID]DocumentContentFile
	if err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) (err error) {
		files, _, err = tx.TemplateWrites().WireArtifactSources(ctx, bucket, ids)
		return err
	}); err != nil {
		return nil, err
	}
	copies := make(map[uuid.UUID]uuid.UUID, len(ids))
	for _, id := range ids {
		file, ok := files[id]
		if !ok {
			if !automated {
				return nil, &fileref.UnavailableReference{ID: id}
			}
			copies[id] = uuid.Nil
			prepared.removed++
			continue
		}
		pin, known := pinned[id]
		if !known {
			pin = CapturedAsset{Hash: file.Hash, Size: file.Size}
		}
		target := uuid.Must(uuid.NewV7())
		copies[id], prepared.assets[id] = target, target
		prepared.pins[id] = FilePin{Hash: pin.Hash, Size: pin.Size}
	}
	return copies, nil
}
