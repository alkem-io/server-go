package app

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/fileref"
	"github.com/alkem-io/server-go/internal/kind"
)

type DocumentCreationState struct {
	VerifiedOperation
	ParentType                   string
	Engine                       string
	Readable, Writable, Entitled bool
	Post                         PostDocumentPolicy
	// Bucket is the parent's bucket (entity_bucket), where a blank office document's zero bytes are ingested.
	Bucket uuid.UUID
}

// DocumentSource is a source document a copy reads (legacy resolveCopySource): READ by the bound actor, its type, name and
// content file.
type DocumentSource struct {
	Readable bool
	DocType  string
	Engine   string
	Name     *string
	Content  *uuid.UUID
	Snapshot DocumentContentFile
}

// DocumentContentFile carries the stored facts of the upload or of the readable, committed file attached by creation.
type DocumentContentFile struct {
	ID         uuid.UUID
	MIME, Name string
	Hash       []byte
	Size       int64
	Metadata   json.RawMessage
	OwnUpload  bool
}

type DocumentCreationRepository interface {
	State(context.Context, uuid.UUID, uuid.UUID, string, string) (DocumentCreationState, error)
	// Source reads a source document; ErrNotFound when id is not a document.
	Source(ctx context.Context, id uuid.UUID) (DocumentSource, error)
	PostCopySnapshots(ctx context.Context, sources []uuid.UUID, destination uuid.UUID, documentKind *string) ([]PostCopySnapshot, error)
	CaptureDocumentSlots(ctx context.Context, posts []uuid.UUID) ([]CapturedSlot, error)
	// ContentFile reads a live file for a document created under parent; ErrNotFound when there is none.
	ContentFile(ctx context.Context, parent, file uuid.UUID) (DocumentContentFile, error)
	ValidateBlueprint(context.Context, json.RawMessage) error
	AfterCommit(func(context.Context))
}

func creationFields(raw map[string]json.RawMessage) map[string]any {
	fields := make(map[string]any, len(raw))
	for key, value := range raw {
		fields[key] = value
	}
	return fields
}

// CreateDocumentInput is createDocument's input.
type CreateDocumentInput struct {
	Parent            uuid.UUID
	DisplayName       *string
	Handle            *string
	DocType, Role     string
	Draft             bool
	DraftPurpose      string
	Blueprint         json.RawMessage
	Source, File      *uuid.UUID
	InitialMarkdown   *string
	plannedID         *uuid.UUID // a wire blueprint's local node identity
	postSnapshot      *preparedPostDocumentCopy
	stageSnapshot     *PostCopySnapshot
	parentCreatedInTx bool
	replacesSlot      bool // ReplacePostDocument retires the previous document in the same transaction.
}

// NewDocument is a document row createDocument writes.
type NewDocument struct {
	Parent, Author uuid.UUID
	ID             *uuid.UUID
	Name           string
	Handle         *string
	DocType, Role  string
	Draft          bool
	Settings       json.RawMessage
}

// officeBlank is legacy's one canonical format per office document type a blank document is created in, with its extension
// (collabora.document.service.ts:736-755 getDefaultMimeForCreate, collabora.supported.mime.types.ts MIME_TO_EXTENSION); a
// PDF is import-only.
var officeBlank = map[string]struct{ mime, extension string }{
	"office_sheet":   {"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", ".xlsx"},
	"office_slides":  {"application/vnd.openxmlformats-officedocument.presentationml.presentation", ".pptx"},
	"office_text":    {"application/vnd.openxmlformats-officedocument.wordprocessingml.document", ".docx"},
	"office_drawing": {"application/vnd.oasis.opendocument.graphics", ".odg"},
}

// officeTypeByMIME is legacy's MIME_TO_DOCUMENT_TYPE (collabora.supported.mime.types.ts): the types an office document is
// imported from, and the document type each makes.
var officeTypeByMIME = map[string]string{
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document": "office_text",
	"application/msword":                      "office_text",
	"application/vnd.oasis.opendocument.text": "office_text",
	"application/rtf":                         "office_text",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet": "office_sheet",
	"application/vnd.ms-excel":                       "office_sheet",
	"application/vnd.oasis.opendocument.spreadsheet": "office_sheet",
	"text/csv": "office_sheet",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": "office_slides",
	"application/vnd.ms-powerpoint":                                             "office_slides",
	"application/vnd.oasis.opendocument.presentation":                           "office_slides",
	"application/vnd.oasis.opendocument.graphics":                               "office_drawing",
	"application/pdf": "pdf",
}

// Create is createDocument in any container: the creation rule of its role, or of its draft purpose
// (a draft under a template is a template draft, else a callout draft; entity_type_config document creation_rules), under
// the parent's READ, the engine's introduction entitlement and the parent's hierarchy, in one transaction; a draft expires
// after documents/draft_ttl. A blank office document is legacy's synchronous zero-byte placeholder in its type's canonical
// format (collabora.document.service.ts:56-160): the file container ingests it into the parent's bucket and the document's
// content is its copy, attached with its file reference; a failed transaction leaves the never-attached ingest to the 24-hour
// removal. An uploaded file, a source document or a blueprint's document gives its content the same way (documentContent);
// a whiteboard or memo copies the saved checkpoint and gives its managed images new file ids.
func (s *DocumentService) Create(ctx context.Context, in CreateDocumentInput) (uuid.UUID, error) {
	var id uuid.UUID
	var pending PostCopySnapshot
	in.stageSnapshot = &pending
	write := func(ctx context.Context, tx Transaction) (err error) {
		pending = PostCopySnapshot{}
		if id, err = s.CreateInTx(ctx, tx, in); err != nil || id == uuid.Nil { // a staged first write creates nothing yet
			return err
		}
		return EntityChanged(ctx, tx, id)
	}
	if err := s.Tx.WithTx(ctx, write); err != nil || pending.DocType == "" {
		return id, err
	}
	var snapshot *preparedPostDocumentCopy
	var err error
	switch {
	case pending.artifact != nil:
		snapshot, err = s.stageCaptured(ctx, *pending.artifact, pending.Bucket, false)
	case pending.File.ID == uuid.Nil:
		snapshot, err = s.prepareInitialMemo(ctx, pending, *in.InitialMarkdown, false)
	default:
		snapshot, err = s.preparePostSnapshot(ctx, pending)
	}
	if err != nil {
		return uuid.Nil, err
	}
	in.stageSnapshot, in.postSnapshot = nil, snapshot
	err = s.Tx.WithTx(ctx, write)
	if err == nil && snapshot.removed > 0 {
		RequestLogger(ctx).Info("copied document with unavailable file references removed", zap.Int("references_removed", snapshot.removed))
	}
	return id, err
}

// CreateInTx creates a document in the caller's transaction and returns its new identity.
func (s *DocumentService) CreateInTx(ctx context.Context, tx Transaction, in CreateDocumentInput) (uuid.UUID, error) {
	return s.createInTx(ctx, tx, in, false)
}

func (s *DocumentService) createInTx(ctx context.Context, tx Transaction, in CreateDocumentInput, requirePost bool) (uuid.UUID, error) {
	if in.Draft != (in.DraftPurpose != "") || in.Draft && in.DraftPurpose != "callout_draft" && in.DraftPurpose != "template_draft" {
		return uuid.Nil, &ValidationError{Message: "draft and draftPurpose must be supplied together", Cause: domain.ErrInvalid}
	}
	given := 0
	for _, content := range []bool{in.Blueprint != nil, in.Source != nil, in.File != nil} {
		if content {
			given++
		}
	}
	if in.InitialMarkdown != nil {
		given++
		if in.DocType != "richtext" {
			return uuid.Nil, &ValidationError{Message: "initialMarkdown requires RICHTEXT", Cause: domain.ErrInvalid}
		}
	}
	if given > 1 {
		return uuid.Nil, &ValidationError{Message: "input: at most one of blueprint, sourceDocument, file and initialMarkdown", Cause: domain.ErrInvalid}
	}
	return s.create(ctx, tx, in, requirePost)
}

func (s *DocumentService) create(ctx context.Context, tx Transaction, in CreateDocumentInput, requirePost bool) (uuid.UUID, error) {
	creation := tx.DocumentCreation()
	content, err := documentContent(ctx, creation, &in, s.FileOrigin)
	if err != nil {
		return uuid.Nil, err
	}
	if in.DisplayName == nil {
		return uuid.Nil, &ValidationError{Message: "input.displayName: required", Cause: domain.ErrInvalid}
	}
	state, err := creationState(ctx, creation, in, requirePost)
	if err != nil {
		return uuid.Nil, err
	}
	if staged, err := stageDocumentContent(ctx, tx, in, state, content, s.FileOrigin); staged || err != nil {
		return uuid.Nil, err
	}
	if err := content.validateFormat(in.Blueprint != nil, state.Engine); err != nil {
		return uuid.Nil, err
	}
	documents := tx.Documents()
	if !content.copy && state.Engine != engineYjs {
		blank, err := s.ingestBlank(ctx, state, in)
		if err != nil {
			return uuid.Nil, err
		}
		content.file = &blank
	}
	id, err := documents.CreateDocument(ctx, NewDocument{Parent: in.Parent, Author: ActorFrom(ctx).Effective, ID: in.plannedID, Name: *in.DisplayName,
		Handle: in.Handle, DocType: in.DocType, Role: in.Role, Draft: in.Draft, Settings: content.settings})
	if err != nil {
		return id, err
	}
	if err := content.apply(ctx, documents, id, AttributedActor(ctx), in.DocType); err != nil {
		return id, err
	}
	s.scheduleDocumentPreview(creation, id, state.Engine, content.file != nil)
	if state.Engine == engineWOPI && in.Source == nil {
		return id, recordOfficeCreation(ctx, tx, in, state.Post.Space, id)
	}
	return id, nil
}

func recordOfficeCreation(ctx context.Context, tx Transaction, in CreateDocumentInput, space *uuid.UUID, id uuid.UUID) error {
	origin := kind.OfficeOriginCreated
	if in.File != nil {
		origin = kind.OfficeOriginUploaded
	}
	if in.Draft {
		value, _ := json.Marshal(origin)
		return tx.Attributes().WriteAttributes(ctx, id, ActorFrom(ctx).Effective,
			[]AttributeInput{{Namespace: "core", Name: "office_draft_origin", Value: value}})
	}
	if in.Role == string(PostDocumentContent) && space != nil {
		return tx.Enqueue(ctx, []kind.OutboxEvent{ContributionFact(ctx, kind.OfficeCreated, id, origin)})
	}
	return nil
}

func stageDocumentContent(ctx context.Context, tx Transaction, in CreateDocumentInput, state DocumentCreationState, content documentCreationContent, origin string) (bool, error) {
	if in.stageSnapshot == nil || state.Engine != engineYjs {
		return false, nil
	}
	if in.InitialMarkdown != nil && *in.InitialMarkdown != "" {
		*in.stageSnapshot = PostCopySnapshot{Bucket: state.Bucket, DocType: in.DocType,
			File: DocumentContentFile{Name: "snapshot.ybin", MIME: "application/octet-stream"}}
		return true, nil
	}
	if in.Blueprint != nil && content.file != nil {
		return stageDocumentBlueprint(ctx, tx, in, state.Bucket, origin)
	}
	if in.Source == nil || content.file == nil {
		return false, nil
	}
	content.checkRead = true
	if err := content.admitSourceRead(ctx, tx.Documents()); err != nil {
		return false, err
	}
	*in.stageSnapshot = PostCopySnapshot{Document: *in.Source, Bucket: state.Bucket, File: content.sourceFile, DocType: in.DocType}
	return true, nil
}

func stageDocumentBlueprint(ctx context.Context, tx Transaction, in CreateDocumentInput, bucket uuid.UUID, origin string) (bool, error) {
	var body documentBlueprint
	if err := json.Unmarshal(in.Blueprint, &body); err != nil {
		return false, err
	}
	var bindings struct{ Assets map[string]string }
	if err := json.Unmarshal(body.Bindings, &bindings); err != nil {
		return false, err
	}
	ids := make(map[string]uuid.UUID, len(bindings.Assets))
	for key, address := range bindings.Assets {
		locator, managed := fileref.Parse(address, origin)
		if !managed {
			return false, domain.ErrInvalid
		}
		ids[key] = locator.ID
	}
	files, _, err := tx.TemplateWrites().WireArtifactSources(ctx, in.Parent, slices.Collect(maps.Values(ids)))
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		if _, ok := files[id]; !ok {
			return false, &fileref.UnavailableReference{ID: id}
		}
	}
	slots, err := wireArtifactSlots(body, ids, files)
	if err != nil {
		return false, err
	}
	slot, found := slots[body.Root]
	if !found {
		return false, domain.ErrInvalid
	}
	slot.DocType = in.DocType
	*in.stageSnapshot = PostCopySnapshot{Bucket: bucket, DocType: in.DocType, artifact: &slot}
	return true, nil
}

// scheduleDocumentPreview offers the initial preview once the creation commits. The offer outlives the request and does not
// hold its response (as the offer after a preview-settings change does, document_update.go): a request cancelled right after
// the commit must not lose the preview, which only the next save of the content draws again.
func (s *DocumentService) scheduleDocumentPreview(creation DocumentCreationRepository, id uuid.UUID, engine string, hasContent bool) {
	if engine == engineWOPI && s.Preview != nil {
		creation.AfterCommit(func(ctx context.Context) { s.offer(ctx, func(offer context.Context) { s.Preview(offer, id) }) })
	}
	if engine == engineYjs && hasContent && s.CollabContent != nil {
		creation.AfterCommit(func(ctx context.Context) {
			s.offer(ctx, func(offer context.Context) {
				if err := s.CollabContent.PublishMissingPreview(offer, id); err != nil {
					RequestLogger(offer).Error("publish initial collaboration preview", zap.Stringer("document_id", id), zap.Error(err))
				}
			})
		})
	}
}

// creationState is the creation rule's verdicts on the parent: READ (else NOT_FOUND), the role's or the draft purpose's
// privilege, and the engine's introduction entitlement.
func creationState(ctx context.Context, documents DocumentCreationRepository, in CreateDocumentInput, requirePost bool) (DocumentCreationState, error) {
	actor := ActorFrom(ctx).Effective
	state, err := documents.State(ctx, actor, in.Parent, in.DocType, cmp.Or(in.DraftPurpose, in.Role))
	switch {
	case err != nil:
		return state, fmt.Errorf("create document under %s: %w", in.Parent, err)
	case !state.Readable:
		return state, fmt.Errorf("READ on %s: %w", in.Parent, domain.ErrNotFound)
	case !state.Writable:
		return state, fmt.Errorf("%s on %s: %w", state.Operation, in.Parent, domain.ErrForbidden)
	case !state.Entitled:
		return state, domain.ErrEntitlement
	case requirePost && state.ParentType != "post":
		return state, invalidPostDocument()
	case state.ParentType == "post" && PostDocumentRole(in.Role).valid():
		return state, state.Post.admit(PostDocumentRole(in.Role), in.DocType, !in.replacesSlot)
	}
	return state, nil
}

// ingestBlank stores a blank office document's zero bytes through the file container's internal ingest, as the creating
// actor, under the type's canonical format and the name displayName plus its extension (legacy's blank staging).
func (s *DocumentService) ingestBlank(ctx context.Context, state DocumentCreationState, in CreateDocumentInput) (uuid.UUID, error) {
	format, ok := officeBlank[in.DocType]
	switch {
	case !ok:
		return uuid.Nil, &ValidationError{Message: "Blank-create is not supported for this document type; this type is import-only.", Cause: domain.ErrInvalid}
	case s.Files == nil:
		return uuid.Nil, fmt.Errorf("the file container's internal ingest is not configured: %w", domain.ErrUnavailable)
	}
	bucket := state.Bucket
	if in.parentCreatedInTx && state.Post.Space != nil {
		// File can see the space bucket before the new post commits.
		bucket = *state.Post.Space
	}
	actor := ActorFrom(ctx)
	file, err := s.Files.Ingest(ctx, InternalFileCreate{Bucket: bucket, Creator: actor.Effective,
		Name: *in.DisplayName + format.extension, MIME: format.mime, Temporary: true}, nil)
	if err != nil {
		return uuid.Nil, fmt.Errorf("ingest the blank %s document: %w", in.DocType, err)
	}
	return file, nil
}

// documentContent is the content file a new document copies, whether it copies one, and the type and name it takes from it
// (legacy createCollaboraDocument): an upload is the actor's own never-attached file in the parent's bucket of a supported office type,
// which gives the type, and its file name without the extension the default name; a source document needs READ and gives its
// type and name; a blueprint's document of the requested type follows the source rules.
func documentContent(ctx context.Context, documents DocumentCreationRepository, in *CreateDocumentInput, origin string) (documentCreationContent, error) {
	switch {
	case in.InitialMarkdown != nil && *in.InitialMarkdown != "" && in.stageSnapshot == nil:
		if in.postSnapshot == nil {
			return documentCreationContent{}, domain.ErrUnavailable
		}
		return documentCreationContent{file: &in.postSnapshot.file, snapshot: in.postSnapshot}, nil
	case in.Source != nil:
		return contentFromDocument(ctx, documents, in)
	case in.File != nil:
		file, err := documents.ContentFile(ctx, in.Parent, *in.File)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return documentCreationContent{}, err
		}
		docType, supported := officeTypeByMIME[file.MIME]
		switch {
		case !file.OwnUpload:
			return documentCreationContent{}, &ValidationError{Message: "file: your own upload into the parent", Cause: domain.ErrInvalid}
		case !supported:
			return documentCreationContent{}, &ValidationError{Message: "file: not a supported office document", Cause: domain.ErrInvalid}
		}
		in.DocType = docType
		if in.DisplayName == nil || *in.DisplayName == "" {
			base := file.Name
			if dot := strings.LastIndex(base, "."); dot > 0 {
				base = base[:dot]
			}
			name := cmp.Or(strings.TrimSpace(base), "Imported document")
			in.DisplayName = &name
		}
		return documentCreationContent{file: in.File, copy: true, checkRead: true}, nil
	case in.Blueprint != nil:
		return blueprintContent(ctx, documents, in, origin)
	}
	return documentCreationContent{}, nil
}

func contentFromDocument(ctx context.Context, documents DocumentCreationRepository, in *CreateDocumentInput) (documentCreationContent, error) {
	source, err := readableDocumentSource(ctx, documents, *in.Source)
	if err != nil {
		return documentCreationContent{}, err
	}
	in.DocType = source.DocType
	snapshot := in.postSnapshot
	if snapshot == nil {
		if source.Engine == engineYjs {
			in.DisplayName = cmp.Or(in.DisplayName, source.Name)
		} else {
			in.DisplayName = cmp.Or(source.Name, in.DisplayName)
		}
		return documentCreationContent{file: source.Content, copy: true, sourceFile: source.Snapshot}, nil
	}
	switch {
	case snapshot.pins != nil && source.DocType != snapshot.docType: // a capture's document changed type
		return documentCreationContent{}, fmt.Errorf("captured document %s changed type: %w", *in.Source, domain.ErrNotFound)
	case snapshot.pins == nil && (source.Content == nil || *source.Content != snapshot.source || source.DocType != snapshot.docType):
		return documentCreationContent{}, domain.ErrConflict
	}
	in.DisplayName = cmp.Or(in.DisplayName, source.Name)
	return documentCreationContent{file: &snapshot.file, copy: true, snapshot: snapshot}, nil
}

func readableDocumentSource(ctx context.Context, documents DocumentCreationRepository, id uuid.UUID) (DocumentSource, error) {
	source, err := documents.Source(ctx, id)
	if err != nil {
		return DocumentSource{}, fmt.Errorf("read source document %s: %w", id, err)
	}
	if !source.Readable {
		return DocumentSource{}, fmt.Errorf("READ on source %s: %w", id, domain.ErrNotFound)
	}
	return source, nil
}

type documentCreationContent struct {
	file       *uuid.UUID
	copy       bool
	checkRead  bool
	engine     string
	artifact   *blueprintOfficeArtifact
	profile    *ProfilePatch
	policy     *string
	settings   json.RawMessage
	snapshot   *preparedPostDocumentCopy
	sourceFile DocumentContentFile
}

func (c documentCreationContent) validateFormat(blueprint bool, engine string) error {
	switch {
	case blueprint && c.engine != engine:
		return &ValidationError{Message: "blueprint: engine does not match the document type", Cause: domain.ErrInvalid}
	case engine == engineYjs && c.copy && c.snapshot == nil && c.file != nil:
		return ErrYjsCopyUnavailable
	case c.copy && c.file == nil && engine != engineYjs:
		return &ValidationError{Message: "sourceDocument: the source document has no content", Cause: domain.ErrInvalid}
	}
	return nil
}

// admitSourceRead checks caller-supplied files and rechecks the assets selected before snapshot staging.
func (c documentCreationContent) admitSourceRead(ctx context.Context, documents DocumentWriteRepository) error {
	var sources []uuid.UUID
	if c.checkRead {
		sources = append(sources, *c.file)
	}
	if c.snapshot != nil {
		sources = slices.AppendSeq(sources, maps.Keys(c.snapshot.assets))
		if c.snapshot.pins == nil && c.snapshot.source != uuid.Nil {
			sources = append(sources, c.snapshot.source)
		}
	}
	if len(sources) == 0 {
		return nil
	}
	readable, err := documents.ReadableFileSources(ctx, sources)
	if err == nil && len(readable) != len(sources) {
		return fmt.Errorf("READ on document files: %w", domain.ErrNotFound)
	}
	return err
}

// apply verifies the native artifact after the authorized copy and applies portable fields in the same transaction.
func (c documentCreationContent) apply(ctx context.Context, documents DocumentWriteRepository, id, author uuid.UUID, docType string) error {
	if c.file != nil {
		attached, err := c.attachContent(ctx, documents, id, author)
		if err != nil {
			return err
		}
		if err := c.rebindProfile(attached, docType); err != nil {
			return err
		}
	}
	if c.profile == nil && c.policy == nil && c.settings == nil {
		return nil
	}
	if err := requireDemands(ctx, documents, id, privilegeUpdate); err != nil {
		return err
	}
	if c.profile == nil && c.policy == nil {
		return nil
	}
	return documents.UpdateDocument(ctx, id, c.profile, c.policy)
}

func (c documentCreationContent) rebindProfile(attached DocumentContentFile, docType string) error {
	if c.artifact != nil && c.snapshot == nil {
		if err := c.artifact.verify(attached, docType); err != nil {
			return err
		}
	}
	if c.profile == nil || c.profile.Description == nil {
		return nil
	}
	description := *c.profile.Description
	if c.artifact != nil {
		description = strings.ReplaceAll(description, "blueprint-asset://"+c.artifact.Digest, "/api/files/"+attached.ID.String())
	}
	if c.snapshot != nil {
		for source, target := range c.snapshot.assets {
			description = strings.ReplaceAll(description, "blueprint-asset://"+hex.EncodeToString(c.snapshot.pins[source].Hash), "/api/files/"+target.String())
		}
	}
	c.profile.Description = &description
	return nil
}

func (c documentCreationContent) attachContent(ctx context.Context, documents DocumentWriteRepository, id, author uuid.UUID) (DocumentContentFile, error) {
	if err := c.admitSourceRead(ctx, documents); err != nil {
		return DocumentContentFile{}, err
	}
	var assets map[uuid.UUID]uuid.UUID
	var pins map[uuid.UUID]FilePin
	if c.snapshot != nil {
		assets, pins = c.snapshot.assets, c.snapshot.pins
	}
	attached, err := documents.AttachContent(ctx, id, *c.file, author, assets, pins)
	if err == nil && c.snapshot != nil && !bytes.Equal(c.snapshot.hash[:], attached.Hash) {
		return DocumentContentFile{}, fmt.Errorf("prepared snapshot content changed: %w", domain.ErrConflict)
	}
	return attached, err
}

type blueprintOfficeArtifact struct {
	Digest  string
	Size    float64
	Format  string
	Version float64
}

func (a blueprintOfficeArtifact) verify(file DocumentContentFile, docType string) error {
	if !a.matchesFormat(file) || officeTypeByMIME[file.MIME] != docType {
		return &ValidationError{Message: "blueprint: the bound file does not match the document's artifact format", Cause: domain.ErrInvalid}
	}
	if float64(file.Size) != a.Size || file.Size == 0 || hex.EncodeToString(file.Hash) != a.Digest {
		return &ValidationError{Message: "blueprint: the bound file does not match the artifact's digest and size", Cause: domain.ErrInvalid}
	}
	return nil
}

func (a blueprintOfficeArtifact) matchesFormat(file DocumentContentFile) bool {
	var format struct {
		MIME    string  `json:"format"`
		Version float64 `json:"format_version"`
	}
	return json.Unmarshal(file.Metadata, &format) == nil && a.Version == 1 && format.Version == a.Version &&
		format.MIME == a.Format && file.MIME == a.Format
}

type documentBlueprint struct {
	Root       string            `json:"root"`
	Nodes      []json.RawMessage `json:"nodes"`
	ChoiceSets []json.RawMessage `json:"choiceSets"`
	Labels     []json.RawMessage `json:"labels"`
	References []json.RawMessage `json:"references"`
	Links      []json.RawMessage `json:"links"`
	Defaults   []json.RawMessage `json:"defaults"`
	Files      []json.RawMessage `json:"files"`
	Assets     map[string]struct {
		Digest string  `json:"digest"`
		Size   float64 `json:"size"`
	} `json:"assets"`
	Artifacts map[string]struct {
		Asset   string   `json:"asset"`
		Engine  string   `json:"engine"`
		Format  string   `json:"format"`
		Version float64  `json:"format_version"`
		Assets  []string `json:"assets"`
	} `json:"artifacts"`
	Bindings json.RawMessage `json:"bindings"`
}

func (b documentBlueprint) singleDocument() bool {
	for _, collection := range [][]json.RawMessage{b.ChoiceSets, b.Labels, b.References, b.Links, b.Defaults, b.Files} {
		if collection == nil || len(collection) != 0 {
			return false
		}
	}
	return b.Root != "" && len(b.Nodes) == 1 && b.Assets != nil && b.Artifacts != nil
}

func (b documentBlueprint) assetBindings(hasContent bool, embedded int) (map[string]string, error) {
	var bindings struct {
		Assets    map[string]string          `json:"assets"`
		Documents map[string]json.RawMessage `json:"documents"`
	}
	if _, err := DecodeStrictJSON(b.Bindings, &bindings, "assets", "documents"); err != nil || bindings.Assets == nil || bindings.Documents == nil {
		return nil, &ValidationError{Message: "blueprint: assets and documents binding collections are required", Cause: domain.ErrInvalid}
	}
	wantAssets := 0
	if hasContent {
		wantAssets = 1 + embedded
	}
	if len(b.Assets) != wantAssets || len(bindings.Assets) != wantAssets {
		return nil, &ValidationError{Message: "blueprint: expected no assets for a blank document or one native asset for a nonblank document", Cause: domain.ErrInvalid}
	}
	return bindings.Assets, nil
}

func blueprintDocumentNode(raw json.RawMessage, root string, in *CreateDocumentInput) (documentCreationContent, error) {
	var node struct {
		Key        string            `json:"key"`
		Type       string            `json:"type"`
		Parent     json.RawMessage   `json:"parent"`
		Profile    json.RawMessage   `json:"profile"`
		Data       json.RawMessage   `json:"data"`
		Attributes []json.RawMessage `json:"attributes"`
	}
	if _, err := DecodeStrictJSON(raw, &node, "key", "type", "parent", "profile", "data", "attributes"); err != nil ||
		node.Key != root || node.Type != "document" || string(node.Parent) != "null" || node.Attributes == nil || len(node.Attributes) != 0 {
		return documentCreationContent{}, &ValidationError{Message: "blueprint: expected a root document without attributes", Cause: domain.ErrInvalid}
	}
	content, err := blueprintDocumentData(node.Data, in)
	if err != nil {
		return documentCreationContent{}, err
	}
	content.profile, err = blueprintDocumentProfile(node.Profile, in)
	return content, err
}

func blueprintDocumentProfile(raw json.RawMessage, in *CreateDocumentInput) (*ProfilePatch, error) {
	var profile struct {
		DisplayName *string          `json:"display_name"`
		Tagline     *string          `json:"tagline"`
		Description *string          `json:"description"`
		Location    *json.RawMessage `json:"location"`
	}
	if _, err := DecodeStrictJSON(raw, &profile, "display_name", "tagline", "description", "location"); err != nil {
		return nil, &ValidationError{Message: "blueprint: invalid document profile", Cause: domain.ErrInvalid}
	}
	in.DisplayName = cmp.Or(profile.DisplayName, in.DisplayName)
	if profile.Tagline == nil && profile.Description == nil && profile.Location == nil {
		return nil, nil
	}
	patch := &ProfilePatch{Tagline: profile.Tagline, Description: profile.Description}
	if profile.Location != nil {
		patch.Location = *profile.Location
	}
	return patch, nil
}

func blueprintDocumentData(raw json.RawMessage, in *CreateDocumentInput) (documentCreationContent, error) {
	var data struct {
		DocType      string                     `json:"doc_type"`
		Engine       string                     `json:"engine"`
		HasContent   *bool                      `json:"has_content"`
		Role         *string                    `json:"role"`
		Settings     map[string]json.RawMessage `json:"settings"`
		UpdatePolicy *string                    `json:"update_policy"`
		SortOrder    int                        `json:"sort_order"`
	}
	fields, err := DecodeStrictJSON(raw, &data, "doc_type", "engine", "has_content", "role", "settings", "update_policy", "sort_order")
	if err != nil ||
		data.HasContent == nil || data.Engine == "" || data.DocType != in.DocType ||
		(data.Role != nil && *data.Role != in.Role) {
		return documentCreationContent{}, &ValidationError{Message: "blueprint: document content, type and placement must match the create operation", Cause: domain.ErrInvalid}
	}
	if data.UpdatePolicy != nil && !slices.Contains([]string{"owner", "admins", "contributors"}, *data.UpdatePolicy) {
		return documentCreationContent{}, &ValidationError{Message: "blueprint: invalid document update policy", Cause: domain.ErrInvalid}
	}
	var settings json.RawMessage
	if len(data.Settings) != 0 {
		settings = fields["settings"]
	}
	content := documentCreationContent{engine: data.Engine, copy: *data.HasContent, settings: settings, policy: data.UpdatePolicy}
	if !content.copy && in.postSnapshot != nil { // a response's blank document starts from its post's response default
		content.file, content.snapshot = &in.postSnapshot.file, in.postSnapshot
	}
	return content, nil
}

// blueprintContent parses a single document and its native artifact. Creation admits
// file READ before copying and comparing the stored artifact's digest, size and format.
func blueprintContent(ctx context.Context, documents DocumentCreationRepository, in *CreateDocumentInput, origin string) (documentCreationContent, error) {
	var blueprint documentBlueprint
	if _, err := DecodeStrictJSON(in.Blueprint, &blueprint, "v", "root", "nodes", "choiceSets", "labels", "references", "links", "defaults", "files", "assets", "artifacts", "bindings"); err != nil || !blueprint.singleDocument() {
		return documentCreationContent{}, &ValidationError{Message: "blueprint: expected the complete envelope for a single document", Cause: domain.ErrInvalid}
	}
	content, err := blueprintDocumentNode(blueprint.Nodes[0], blueprint.Root, in)
	if err != nil {
		return documentCreationContent{}, err
	}
	artifact := blueprint.Artifacts[blueprint.Root]
	embedded := 0
	if in.postSnapshot != nil || in.stageSnapshot != nil && content.engine == engineYjs {
		embedded = len(artifact.Assets)
	}
	bindings, err := blueprint.assetBindings(content.copy, embedded)
	if err != nil {
		return documentCreationContent{}, err
	}
	if err := documents.ValidateBlueprint(ctx, fileref.BlueprintForStorage(in.Blueprint, origin)); err != nil {
		return documentCreationContent{}, err
	}
	if !content.copy {
		return content, nil
	}
	return bindBlueprintArtifact(blueprint, bindings, content, in.postSnapshot, origin)
}

func bindBlueprintArtifact(blueprint documentBlueprint, bindings map[string]string, content documentCreationContent,
	snapshot *preparedPostDocumentCopy, origin string,
) (documentCreationContent, error) {
	artifact := blueprint.Artifacts[blueprint.Root]
	manifest := blueprint.Assets[artifact.Asset]
	binding, local := fileref.Parse(bindings[artifact.Asset], origin)
	file := binding.ID
	if !local {
		return documentCreationContent{}, &ValidationError{Message: "blueprint: the document's asset needs a file binding", Cause: domain.ErrInvalid}
	}
	if content.engine == engineWOPI && len(artifact.Assets) != 0 {
		return documentCreationContent{}, &ValidationError{Message: "blueprint: Office content is one native file", Cause: domain.ErrInvalid}
	}
	content.artifact = &blueprintOfficeArtifact{Digest: manifest.Digest, Size: manifest.Size, Format: artifact.Format, Version: artifact.Version}
	if snapshot != nil && content.engine == engineYjs && snapshot.source == file {
		content.snapshot, content.file = snapshot, &snapshot.file
		return content, nil
	}
	content.file, content.checkRead = &file, true
	return content, nil
}
