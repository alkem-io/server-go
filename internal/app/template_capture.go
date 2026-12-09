package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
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

// TemplateCapture is the capture gate's answer (B2) with what the capture copies from: the source's type, parent and
// level, and the scope's bucket that stages its documents.
type TemplateCapture struct {
	SourceType, Kind     string
	SourceParent, Bucket uuid.UUID
	Allowed              bool
	Level                int32
}

// CapturedSlot is one observed document slot of a captured post with its pinned content and bound assets (B5).
type CapturedSlot struct {
	Post, Document uuid.UUID
	DocType        string
	ContentVersion int64 // provenance of the pinned digest: a later version is no error
	Yjs, Readable  bool
	File           *uuid.UUID // nil: the document has no content yet
	Hash           []byte
	Size           int64
	MIME, Name     string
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
// (B4), the document slots of the readable posts and every row the write copies of them (B5).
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
	if !in.Refresh && in.Kind != "space" && in.Kind != "post" {
		return nil, fmt.Errorf("createTemplate from a %s source is not built yet: %w", in.Kind, domain.ErrUnavailable)
	}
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
		prepared, err := s.Documents.stageCaptured(ctx, slot, observed.gate.Bucket)
		if err != nil {
			return nil, err
		}
		staged[slot.Document] = prepared
	}
	var result *CopyResult
	if err := s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		result = &CopyResult{Root: in.Scope}
		if !in.Refresh {
			result.Root = uuid.Must(uuid.NewV7()) // fresh, like the staged clone, per attempt: WithTx may retry
		}
		return s.writeObserved(ctx, tx, in, observed, maps.Clone(staged), result, profile)
	}); err != nil {
		return nil, err
	}
	return result, nil
}

// writeObserved re-admits the observed source (B2, B4, each captured document's and asset's READ), copies the observation,
// and ends by finding the source's structure as observed: otherwise CONFLICT and nothing is written (B5).
func (s *TemplateWriteService) writeObserved(ctx context.Context, tx Transaction, in CaptureInput, observed *captured,
	staged map[uuid.UUID]*preparedPostDocumentCopy, result *CopyResult, profile CreationProfile) error {
	current, err := observeCapture(ctx, tx, in, observed)
	if err == nil {
		err = current.keeps(observed)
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
	return err
}

// observeCapture admits the source (B2), asks READ over it (B4) and lists its documents' slots (B5). The observation
// (observed nil) reads the tree and every row the write copies; the write re-admits that observation and reads neither.
func observeCapture(ctx context.Context, tx Transaction, in CaptureInput, observed *captured) (*captured, error) {
	gate, err := tx.TemplateWrites().CaptureGate(ctx, in.Scope, in.Kind, in.Source, in.Refresh)
	switch {
	case err != nil:
		return nil, err
	case !gate.Allowed:
		return nil, domain.ErrForbidden
	case gate.Kind != "space" && gate.Kind != "post":
		return nil, fmt.Errorf("source capture is unavailable for template kind %s: %w", gate.Kind, domain.ErrUnavailable)
	case gate.SourceType != gate.Kind:
		return nil, &ValidationError{Message: "source: not a " + gate.Kind, Cause: ErrValidation}
	}
	c := &captured{gate: gate, unreadable: map[uuid.UUID]bool{}, entities: []uuid.UUID{in.Source}}
	if observed != nil {
		c.root, c.sources = observed.root, observed.sources
	}
	posts := c.entities
	if gate.Kind == "space" {
		if c.root == nil {
			if c.root, err = captureSpaceTree(ctx, tx.Graph(), gate.SourceParent, &in.Source); err != nil {
				return nil, err
			}
			if !in.Recursive {
				c.root.Children = nil // the root keeps its tags, facts, stages and posts (B1)
			}
		}
		if err := c.readable(ctx, tx, observed); err != nil {
			return nil, err
		}
		copier := spaceCopier{unreadable: c.unreadable}
		posts = copier.posts(c.root)
		copier.visit(c.root, 0, func(node *sourceNode) { c.spaces = append(c.spaces, node.ID) })
		c.entities = append(slices.Clone(c.spaces), posts...)
	}
	if c.slots, err = observeDocumentSlots(ctx, tx.DocumentCreation(), posts); err != nil {
		return nil, err
	}
	if observed == nil {
		c.sources, err = observeSources(ctx, tx, gate.Kind == "post", c.entities, posts)
	}
	return c, err
}

func observeDocumentSlots(ctx context.Context, documents DocumentCreationRepository, posts []uuid.UUID) ([]CapturedSlot, error) {
	slots, err := documents.CaptureDocumentSlots(ctx, posts)
	if err != nil {
		return nil, err
	}
	for _, slot := range slots { // a required artifact (blueprints.md:323-327)
		if !slot.Readable || slices.ContainsFunc(slot.Assets, func(a CapturedAsset) bool { return !a.Readable }) {
			return nil, fmt.Errorf("READ on captured document %s: %w", slot.Document, domain.ErrNotFound)
		}
	}
	return slots, nil
}

// observeSources reads every row the write copies of the captured spaces and posts in one read, and each post's body (B5).
func observeSources(ctx context.Context, tx Transaction, references bool, entities, posts []uuid.UUID) (map[uuid.UUID]PostTemplateSource, error) {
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
		source, err := r.TemplateBody(ctx, nil, &id, false)
		if err != nil {
			return nil, err
		}
		source.Rows = rows[id]
		sources[id] = source
	}
	return sources, nil
}

// keeps fails unless the write finds the observed slots: one gone, or a bound asset no longer its document's (a final close
// can release one), is NOT_FOUND; one the observation did not see, whose content it never pinned, is a CONFLICT (B5).
func (c *captured) keeps(observed *captured) error {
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
		for _, asset := range slot.Assets {
			if owned[asset.ID] != slot.Document {
				return fmt.Errorf("a bound asset of captured document %s was released: %w", slot.Document, domain.ErrNotFound)
			}
		}
	}
	if len(slots) != 0 {
		return fmt.Errorf("source changed during capture; try again: %w", domain.ErrConflict)
	}
	return nil
}

// readable asks READ on every captured subspace and post in one evaluation (B4); in the write, what the observation could
// not READ stays omitted, since nothing of it was read.
func (c *captured) readable(ctx context.Context, tx Transaction, observed *captured) error {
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
	if len(demands) == 0 {
		return nil
	}
	verdicts, err := tx.PostCreation().EvaluateAuthorization(ctx, demands, false)
	if err != nil {
		return err
	}
	for _, demand := range demands { // a target the evaluator does not allow, answered or not, is unreadable (fail closed)
		c.unreadable[demand.Target] = true
	}
	for _, verdict := range verdicts {
		if verdict.Allowed && (observed == nil || !observed.unreadable[verdict.Target]) {
			c.unreadable[verdict.Target] = false
		}
	}
	return nil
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
		tree, err := tx.Posts().RetirementTree(ctx, result.Root)
		if err != nil {
			return err
		}
		body := slices.DeleteFunc(tree, func(node PostRetirementNode) bool { return node.Depth == 0 })
		if err := retireContentInTx(ctx, tx, body, SupersedeTemplateDocument); err != nil {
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
	if c.gate.Kind == "post" {
		source := c.sources[in.Source]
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

// stageCaptured pins one observed slot: every file it copies stays on its observed blob; a Yjs slot's observed bytes
// get its bound assets' new ids by equal-length substitution (no other text changes) and are staged as a
// temporary file in the scope's bucket.
func (s *DocumentService) stageCaptured(ctx context.Context, slot CapturedSlot, bucket uuid.UUID) (*preparedPostDocumentCopy, error) {
	prepared := &preparedPostDocumentCopy{source: *slot.File, file: *slot.File, docType: slot.DocType,
		assets: make(map[uuid.UUID]uuid.UUID, len(slot.Assets)), pins: make(map[uuid.UUID]FilePin, len(slot.Assets)+1)}
	copy(prepared.hash[:], slot.Hash)
	for _, asset := range slot.Assets {
		prepared.assets[asset.ID], prepared.pins[asset.ID] = uuid.Must(uuid.NewV7()), FilePin{Hash: asset.Hash, Size: asset.Size}
	}
	if !slot.Yjs {
		prepared.pins[*slot.File] = FilePin{Hash: slot.Hash, Size: slot.Size}
		return prepared, nil
	}
	if s == nil || s.Files == nil || len(slot.Hash) != sha256.Size {
		return nil, ErrYjsCopyUnavailable
	}
	data, err := s.Files.ReadBlob(ctx, prepared.hash, slot.Size)
	if err != nil {
		return nil, err
	}
	for old, id := range prepared.assets {
		data = bytes.ReplaceAll(data, []byte(old.String()), []byte(id.String()))
	}
	prepared.hash = sha256.Sum256(data)
	if prepared.file, err = s.Files.Ingest(ctx, InternalFileCreate{Bucket: bucket, Creator: ActorFrom(ctx).Effective,
		Name: slot.Name, MIME: slot.MIME, Temporary: true}, data); err != nil {
		return nil, err
	}
	prepared.pins[prepared.file] = FilePin{Hash: prepared.hash[:], Size: int64(len(data))}
	return prepared, nil
}
