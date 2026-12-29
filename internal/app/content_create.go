package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/fileref"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/logging"
)

// PostFactoryTx is implemented by both bound transaction views used to construct posts.
type PostFactoryTx interface {
	FileOrigin() string
	Graph() CreationTx
	PostCreation() PostCreationRepository
	Stages() StageWriteRepository
	ProducerEvents(context.Context, string, uuid.UUID) ([]kind.OutboxEvent, error)
	Enqueue(context.Context, []kind.OutboxEvent) error
	SignalAfterCommit(topic string, keys []uuid.UUID, created *LiveCreation)
}

// SpaceBodyPostInput describes a post inside a space graph the enclosing operation
// has admitted. For a captured post, the caller remaps references across that graph.
type SpaceBodyPostInput struct {
	Parent, Stage, Author uuid.UUID
	Body                  SpaceBodyPost
	Template              *uuid.UUID
	Source                *PostTemplateSource
	Documents             *DocumentService
}

type CreatePostInput struct {
	Parent          uuid.UUID
	Stage           *uuid.UUID
	Template        *uuid.UUID
	Handle          *string
	Blueprint       json.RawMessage
	Publish, Notify *bool
	board           *whiteboardPost
	templatePlan    *CopyPlan
	responseDefault map[string]*preparedPostDocumentCopy // blueprint document key → what its blank document starts from
}

type whiteboardPost struct {
	template   *uuid.UUID
	parentType string
	staged     map[uuid.UUID]*preparedPostDocumentCopy
	audit      *audit.Write
}

// Whiteboard calls use the response policy's own document-type selection.
func (b *whiteboardPost) admitParent(parent *PostCreationParent) error {
	if b == nil {
		return nil
	}
	if parent.Type != b.parentType {
		return domain.ErrNotFound
	}
	if parent.Type != "post" {
		return nil
	}
	return AdmitPostResponseDocument(parent.AllowedResponseTypes, parent.responsePolicy(false), "excalidraw")
}

type PostCreationParent struct {
	VerifiedOperation
	Type                 string
	Ancestors            []uuid.UUID // the parent, then each entity above it, up to the platform
	AuthoringScope       *uuid.UUID
	RootSpace, Space     *uuid.UUID
	Readable, Writable   bool
	Kind, BoardFraming   string
	AllowedResponseTypes []string
	FormOptions          json.RawMessage
	Status, Audience     string
	KindOptions          json.RawMessage
	ResponsePolicy       json.RawMessage
	ResponseDefaults     json.RawMessage
	responseLimit        *int64
}

type PostCreationKind struct {
	Role    string
	HasRoom bool
	Options json.RawMessage
}

type PostBlueprintFile struct {
	Asset, Role string
	DisplayName *string `json:"display_name"`
	SortOrder   *int    `json:"sort_order"`
	Alt         *string
	AspectRatio *float64 `json:"aspect_ratio"`
}

type PostBlueprintLink struct {
	Role               uuid.UUID
	URI                string
	Title, Description *string
	Asset              string
	SortOrder          int32 `json:"sort_order"`
}

type PostTemplateSource struct {
	ID              uuid.UUID
	Body            json.RawMessage
	CapturedAt      *time.Time
	DeferReferences bool
	HasDocuments    bool
	Rows            any // the rows CopyTemplateRows copies, as TemplateRows read them; nil: it reads them itself
	documentCopies  map[uuid.UUID]*preparedPostDocumentCopy
	blankOffice     map[uuid.UUID]*string // Standalone Callout template duplication.
}

type PostCreationRepository interface {
	BoundAuthorization
	State(ctx context.Context, parent uuid.UUID, childKind AuthorizationEntityKind) (*PostCreationParent, error)
	PlacementTarget(ctx context.Context, parent uuid.UUID, childKind AuthorizationEntityKind) (*PostCreationParent, error)
	Plan(ctx context.Context, parent uuid.UUID, mode CopyMode, gate VerifiedOperation, blueprint json.RawMessage) (CopyPlan, error)
	CountActorResponses(context.Context, uuid.UUID, uuid.UUID, bool) (int64, error)
	Kind(context.Context, AuthorizationEntityKind) (PostCreationKind, error)
	FirstOrder(ctx context.Context, parent uuid.UUID, stage *uuid.UUID) (int32, error)
	ReaderAudience(ctx context.Context, id uuid.UUID, audience string) error
	Link(ctx context.Context, owner uuid.UUID, link PostBlueprintLink, file *uuid.UUID) error
	LinkRole(context.Context, string) (uuid.UUID, error)
	Labels(ctx context.Context, owner uuid.UUID, ids []uuid.UUID) error
	AttachFiles(ctx context.Context, owner uuid.UUID, sources []uuid.UUID, files []PostBlueprintFile, reportGallery bool) error
	// TemplateBody reads a template's post body; without a template, the live post a capture copies.
	TemplateBody(ctx context.Context, template, post *uuid.UUID, checkRead bool) (PostTemplateSource, error)
	// TemplateRows reads, for every owner, the rows CopyTemplateRows copies: a post's choice sets and labels too, and its
	// references when asked; a capture keeps them from its observation for its write.
	TemplateRows(ctx context.Context, owners []uuid.UUID, post, references bool) (map[uuid.UUID]any, error)
	// CopyTemplateRows copies a source's rows; a nil template (a capture) records no template use.
	CopyTemplateRows(ctx context.Context, source PostTemplateSource, template *uuid.UUID, destination NewEntity) error
	// CopyFiles owns the source placements for a post. Automated copies omit unavailable assets.
	CopyFiles(ctx context.Context, owner uuid.UUID, sources []uuid.UUID) (map[uuid.UUID]uuid.UUID, error)
	Location(ctx context.Context, owner uuid.UUID, location json.RawMessage) error
	Schemas() *kind.Schemas
	// ForumHandles answers every handle the forum's posts use, a title's candidates (one more) and whether the title exists.
	ForumHandles(ctx context.Context, parent uuid.UUID, title string) (ForumHandles, error)
}

type postBlueprintChoiceSet struct {
	Type     string
	Settings json.RawMessage
	Values   []ChoiceInput
}

type postBlueprint struct {
	Nodes []struct {
		Profile struct {
			Name                 *string `json:"display_name"`
			Tagline, Description *string
			Location             json.RawMessage
		}
		Data struct {
			creationPostData
			CommentsEnabled *bool `json:"comments_enabled"`
			EventWrite
			DueAt *time.Time `json:"due_at"`
		}
		Attributes []creationAttribute
	}
	ChoiceSets []postBlueprintChoiceSet
	Links      []PostBlueprintLink
	Files      []PostBlueprintFile
	Bindings   struct{ Assets map[string]string }
	References []struct {
		Role   string
		Target struct{ External uuid.UUID }
	}
}

// CreateWhiteboardPost uses the native post factory for a whiteboard response or framing.
func (s *PostService) CreateWhiteboardPost(ctx context.Context, parent uuid.UUID, parentType, name string, template *uuid.UUID, entry *audit.Write) (*CopyResult, error) {
	profile := map[string]any{"display_name": name}
	empty := []any{}
	objects := map[string]json.RawMessage{}
	nodes := []map[string]any{
		{"key": "post", "type": "post", "parent": nil, "profile": profile, "attributes": empty,
			"data": map[string]any{"content_kind": "document", "settings": objects, "response_policy": objects}},
		{"key": "whiteboard", "type": "document", "parent": "post", "profile": profile, "attributes": empty,
			"data": map[string]any{"doc_type": "excalidraw", "engine": engineYjs, "role": "content", "has_content": false}},
	}
	blueprint, err := postBlueprintEnvelope("post", nodes, objects, objects, objects)
	if err != nil {
		return nil, err
	}
	return s.CreatePost(ctx, CreatePostInput{Parent: parent, Blueprint: blueprint, Publish: new(true), Notify: new(true),
		board: &whiteboardPost{template: template, parentType: parentType, audit: entry}})
}

func (s *PostService) CreatePost(ctx context.Context, input CreatePostInput) (*CopyResult, error) {
	var documents *DocumentService
	if s.Boot != nil {
		documents = s.Boot.Documents
	}
	prepared, err := s.preparePostSnapshots(ctx, input, documents)
	if err != nil {
		return nil, err
	}
	if input.responseDefault, err = s.prepareResponseDefault(ctx, input, documents); err != nil {
		return nil, err
	}
	var result *CopyResult
	err = s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		if err := writer(ctx); err != nil {
			return err
		}
		in := input
		source, err := templatePostInput(ctx, tx, &in)
		if err != nil {
			return err
		}
		if source != nil {
			source.documentCopies = prepared
		}
		if in.board != nil {
			in.board.staged = prepared
		}
		result, err = createPostInTx(ctx, tx, in, source, nil, documents)
		if err != nil || in.board == nil {
			return err
		}
		entry := in.board.audit
		entry.SubjectID, entry.Outcome = &result.Documents[0].ID, audit.OutcomeCommitted
		if err := tx.Audit().Append(ctx, entry); err != nil {
			// A failure of this append aborts the write without a transaction retry.
			return fmt.Errorf("append board audit: %s: %w", err.Error(), domain.ErrUnavailable)
		}
		return nil
	})
	switch {
	case errors.Is(err, ErrInvalidDraftAdoption):
		return nil, &ValidationError{Message: "AKB02: draft cannot be adopted", Cause: err}
	case errors.Is(err, ErrCrossSpaceDraftAdoption):
		return nil, &ValidationError{Message: "AKB03: draft adoption requires the same destination space", Cause: err}
	}
	return result, err
}

// CreateSpaceBodyPostInTx uses the same factory for a space template's initial
// post, a captured post placed in a newly created space and a live post a capture copies (no template).
func CreateSpaceBodyPostInTx(ctx context.Context, tx Transaction, in SpaceBodyPostInput) (uuid.UUID, error) {
	if in.Parent == uuid.Nil || in.Stage == uuid.Nil || in.Author == uuid.Nil || in.Template != nil && in.Source == nil {
		return uuid.Nil, domain.ErrInvalid
	}
	input := CreatePostInput{Parent: in.Parent, Stage: &in.Stage, Template: in.Template}
	if in.Body.Handle != "" {
		input.Handle = &in.Body.Handle
	}
	if in.Source == nil {
		var err error
		input.Blueprint, err = spaceBodyPostBlueprint(in.Body)
		if err != nil {
			return uuid.Nil, err
		}
		publish := !in.Body.Draft
		input.Publish = &publish
	} else {
		source := *in.Source
		source.DeferReferences = true
		in.Source, input.Blueprint = &source, source.Body
	}
	result, err := createPostInTx(ctx, tx, input, in.Source, &in, in.Documents)
	if err != nil {
		return uuid.Nil, err
	}
	return result.Root, nil
}

func createPostInTx(ctx context.Context, tx Transaction, in CreatePostInput, source *PostTemplateSource, embedded *SpaceBodyPostInput, documents *DocumentService) (*CopyResult, error) {
	var removed int
	copying := source != nil && embedded == nil
	if copying {
		removed = stagedFileOmissions(source.documentCopies)
		ctx = fileref.Automated(ctx, &removed)
	}
	r := tx.PostCreation()
	data, acknowledged, err := preparePostInput(ctx, r, &in)
	if err != nil {
		return nil, err
	}
	parent, err := in.admit(ctx, r, data, acknowledged, embedded != nil)
	if err != nil {
		return nil, err
	}
	body, plan, declaration, err := preparePostGraph(ctx, r, in, data, parent, source, embedded != nil)
	if err != nil {
		return nil, err
	}
	stage, author, order, err := placeCreatedPost(ctx, tx, in, parent, data.Kind, embedded)
	if err != nil {
		return nil, err
	}
	post, audience, err := newPost(r.Schemas(), in.Publish, parent, body, data, order, source != nil)
	if err != nil {
		return nil, err
	}
	post.ResponseLimit = parent.responseLimit
	profile, err := postCreationProfile(parent, body, post.Kind)
	if err != nil {
		return nil, err
	}
	if in.Handle, err = forumHandle(ctx, r, parent.Type, in.Parent, in.Handle, profile.Name); err != nil {
		return nil, err
	}
	entity := NewEntity{ID: plan.Nodes[0].ID, Parent: in.Parent, Author: author, Type: "post", Handle: in.Handle, Profile: profile}
	if err := writePostRoot(ctx, tx.Graph(), entity, stage, post, declaration.HasRoom && parent.AuthoringScope == nil); err != nil {
		return nil, err
	}
	docs, err := writePostDocuments(ctx, tx, documents, entity.ID, post, plan, source, in, profile.Name)
	if err != nil {
		return nil, err
	}
	if err := finishPostCreation(ctx, tx, in, entity, post, parent, body, plan, source, audience, embedded); err != nil {
		return nil, err
	}
	result := &CopyResult{Root: entity.ID, Documents: docs}
	if in.board != nil {
		removed += stagedFileOmissions(in.board.staged)
	}
	recordFileOmissions(result, removed+stagedFileOmissions(in.responseDefault))
	return result, nil
}

func preparePostInput(ctx context.Context, r PostCreationRepository, in *CreatePostInput) (creationPostData, string, error) {
	data, acknowledged, err := postCreationInput(in)
	if err != nil {
		return data, acknowledged, err
	}
	in.Blueprint, err = resolveBlueprintLinkRoles(ctx, r, in.Blueprint)
	return data, acknowledged, err
}

func placeCreatedPost(ctx context.Context, tx Transaction, in CreatePostInput, parent *PostCreationParent, postKind string, embedded *SpaceBodyPostInput) (*uuid.UUID, uuid.UUID, int32, error) {
	// Calendar events sit outside innovation flow stages, as they do on the space calendar.
	stage, err := stageForPost(ctx, tx, in.Parent, in.Stage, postNeedsStage(parent.Type, parent.Kind, postKind), embedded == nil)
	if err != nil {
		return nil, uuid.Nil, 0, err
	}
	if embedded != nil {
		return stage, embedded.Author, embedded.Body.SortOrder, nil
	}
	first, err := tx.PostCreation().FirstOrder(ctx, in.Parent, stage)
	return stage, VerdictActor(ctx), first - 1, err
}

func spaceBodyPostBlueprint(post SpaceBodyPost) (json.RawMessage, error) {
	schedule, err := json.Marshal(post.Schedule)
	if err != nil {
		return nil, err
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(schedule, &data); err != nil {
		return nil, err
	}
	fields := map[string]any{
		"content_kind": post.Kind, "settings": post.Settings, "response_policy": post.ResponsePolicy, "allowed_response_types": post.AllowedResponseTypes,
		"response_defaults": post.ResponseDefaults, "comments_enabled": post.CommentsEnabled, "due_at": post.DueAt,
	}
	for name, value := range fields {
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		data[name] = raw
	}
	if post.BoardFraming != "" {
		data["board_framing"], _ = json.Marshal(post.BoardFraming)
	}
	for name, raw := range data {
		if string(raw) == "null" {
			delete(data, name)
		}
	}
	root := map[string]any{
		"key": "post", "type": "post", "parent": nil, "data": data, "attributes": []any{},
		"profile": map[string]any{"display_name": post.Profile.Name, "tagline": post.Profile.Tagline, "description": post.Profile.Description},
	}
	return json.Marshal(map[string]any{"v": 1, "root": "post", "nodes": []any{root}})
}

func postCreationInput(in *CreatePostInput) (creationPostData, string, error) {
	var data creationPostData
	envelope, nodes, index, err := postBlueprintRoot(in.Blueprint)
	if err != nil {
		return data, "", err
	}
	if json.Unmarshal(nodes[index]["data"], &data) != nil || data.Kind == "" {
		return data, "", domain.ErrInvalid
	}
	if data.Kind == "task_board" || data.BoardFraming != "" {
		data.BoardFraming, err = postBlueprintFraming(data, nodes, index)
		if err != nil {
			return data, "", err
		}
	}
	if data.Kind != "form_response" {
		return data, "", nil
	}
	var acknowledged string
	var fields map[string]json.RawMessage
	if _, supplied := nodes[index]["profile"]; supplied || in.Stage != nil {
		return data, "", domain.ErrInvalid
	}
	if json.Unmarshal(nodes[index]["data"], &fields) != nil ||
		json.Unmarshal(fields["acknowledged_visibility"], &acknowledged) != nil {
		return data, "", domain.ErrInvalid
	}
	delete(fields, "acknowledged_visibility")
	nodes[index]["profile"] = json.RawMessage("{}")
	nodes[index]["data"], err = json.Marshal(fields)
	if err != nil {
		return data, "", err
	}
	envelope["nodes"], err = json.Marshal(nodes)
	if err != nil {
		return data, "", err
	}
	in.Blueprint, err = json.Marshal(envelope)
	return data, acknowledged, err
}

func (in CreatePostInput) admit(ctx context.Context, r PostCreationRepository, data creationPostData, acknowledged string, embedded bool) (*PostCreationParent, error) {
	parent, err := authorizePostCreation(ctx, r, in.Parent, data, acknowledged, embedded)
	if err != nil {
		return nil, err
	}
	return parent, in.board.admitParent(parent)
}

func postCreationGate(kind, boardFraming string) AuthorizationEntityKind {
	if boardFraming == "form" {
		return "form"
	}
	return AuthorizationEntityKind(kind)
}

func authorizePostCreation(ctx context.Context, r PostCreationRepository, id uuid.UUID, data creationPostData, acknowledged string, embedded bool) (*PostCreationParent, error) {
	child := data.Kind
	gate := postCreationGate(child, data.BoardFraming)
	if embedded {
		target, err := r.PlacementTarget(ctx, id, gate)
		if err == nil && target.Type != "space" && target.Type != "template" { // a template: a captured post body
			err = domain.ErrInvalid
		}
		return target, err
	}
	parent, err := r.State(ctx, id, gate)
	if err != nil {
		return nil, err
	}
	if !parent.Readable {
		return nil, domain.ErrNotFound
	}
	if !parent.Writable {
		return nil, domain.ErrForbidden
	}
	if gate == "form" && parent.Type == "knowledge_base" {
		return nil, domain.ErrInvalid
	}
	if parent.Type == "post" {
		if err := admitResponse(ctx, r, id, parent, child, acknowledged, VerdictActor(ctx), false); err != nil {
			return nil, err
		}
	}
	return parent, nil
}

func preparePostGraph(ctx context.Context, r PostCreationRepository, in CreatePostInput, data creationPostData, parent *PostCreationParent, source *PostTemplateSource, embedded bool) (postBlueprint, CopyPlan, PostCreationKind, error) {
	var body postBlueprint
	var plan CopyPlan
	decl, err := r.Kind(ctx, AuthorizationEntityKind(cmp.Or(data.BoardFraming, data.Kind)))
	if err != nil {
		return body, plan, decl, err
	}
	if parent.Type == "post" && decl.Role == "content" || parent.Type != "post" && decl.Role == "response" {
		return body, plan, decl, domain.ErrInvalid
	}
	normalized, err := kind.Post(cmp.Or(data.BoardFraming, data.Kind)).Validate(ctx, kind.ValidateInput{
		Operation: kind.OperationCreate, Blueprint: in.Blueprint, Options: decl.Options, Copy: source != nil,
		Parent: &kind.Node{ID: in.Parent, EntityType: parent.Type, Kind: cmp.Or(parent.BoardFraming, parent.Kind), Data: parent.ResponseDefaults},
	})
	if err != nil {
		return body, plan, decl, err
	}
	if err := validateBlueprintCarriers(ctx, r.Schemas(), normalized.Blueprint, false, source != nil); err != nil {
		return body, plan, decl, err
	}
	if source == nil && !embedded {
		plan, err = r.Plan(ctx, in.Parent, CopyModeCreate, parent.VerifiedOperation, normalized.Blueprint)
		if err != nil {
			return body, plan, decl, err
		}
		plan.staged = in.responseDefault
	} else {
		plan = *cmp.Or(in.templatePlan, &CopyPlan{Mode: CopyModeCreate, Nodes: []CopyPlanNode{{ID: uuid.Must(uuid.NewV7())}}})
		plan.Blueprint = normalized.Blueprint
	}
	if len(plan.Nodes) == 0 || slices.ContainsFunc(plan.Nodes[1:], func(node CopyPlanNode) bool {
		return node.EntityType != "document"
	}) {
		return body, plan, decl, domain.ErrInvalid
	}
	if err := json.Unmarshal(normalized.Blueprint, &body); err != nil {
		return body, plan, decl, domain.ErrInvalid
	}
	if source == nil {
		err = validatePostBlueprintBody(ctx, r, decl.Options, body, plan.templateWire, data.BoardFraming)
	} else {
		plan.Mode = CopyModeCopy
	}
	return body, plan, decl, err
}

func newPost(schemas *kind.Schemas, publish *bool, parent *PostCreationParent, body postBlueprint, data creationPostData, order int32, copied bool) (SpaceBodyPost, *string, error) {
	node := body.Nodes[0]
	post := SpaceBodyPost{
		Kind: data.Kind, SortOrder: order, Settings: node.Data.Settings, BoardFraming: data.BoardFraming,
		ResponsePolicy: node.Data.ResponsePolicy, ResponseDefaults: node.Data.ResponseDefaults,
		Schedule: node.Data.EventWrite, OccurredAt: time.Now().UTC(), DueAt: node.Data.DueAt,
		Draft: publish != nil && !*publish && parent.AuthoringScope == nil, CommentsEnabled: node.Data.CommentsEnabled,
	}
	if err := normalizeNewPost(schemas, &post); err != nil {
		return post, nil, err
	}
	framing := cmp.Or(post.BoardFraming, post.Kind)
	allowed, policy, audience, err := normalizePostResponseDefinition(schemas, post.Kind, framing, data.AllowedResponseTypes, data.ResponseKind, post.ResponsePolicy, true, copied)
	if err != nil {
		return post, nil, err
	}
	post.AllowedResponseTypes = allowed
	post.ResponsePolicy = policy
	if post.CommentsEnabled == nil && parent.Type == "post" {
		var settings struct {
			Comments *bool `json:"comments_on_responses"`
		}
		if err := json.Unmarshal(parent.responsePolicy(post.Kind == "form_response"), &settings); err != nil {
			return post, nil, err
		}
		post.CommentsEnabled = settings.Comments
	}
	return post, audience, nil
}

func finishPostCreation(ctx context.Context, tx PostFactoryTx, in CreatePostInput, entity NewEntity, post SpaceBodyPost,
	parent *PostCreationParent, body postBlueprint, plan CopyPlan, source *PostTemplateSource, audience *string, embedded *SpaceBodyPostInput) error {
	r := tx.PostCreation()
	if audience != nil {
		if err := r.ReaderAudience(ctx, entity.ID, *audience); err != nil {
			return err
		}
	}
	if err := persistPostBody(ctx, tx, entity, plan, body); err != nil {
		return err
	}
	if source != nil {
		if err := r.CopyTemplateRows(ctx, *source, in.Template, entity); err != nil {
			return err
		}
	} else if kind.PostOwnsColumns(post.Kind) && !slices.ContainsFunc(body.ChoiceSets, func(set postBlueprintChoiceSet) bool {
		return set.Type == "core.stage"
	}) {
		if err := createTaskColumns(ctx, tx.Graph(), entity); err != nil {
			return err
		}
	}
	if embedded == nil {
		return enqueueCreatedPost(ctx, tx, entity.ID, in, parent, post)
	}
	if source == nil && len(embedded.Body.Tags) != 0 {
		return tx.Graph().Labels(ctx, entity.ID, embedded.Body.Tags)
	}
	return nil
}

func writePostRoot(ctx context.Context, tx CreationTx, entity NewEntity, stage *uuid.UUID, post SpaceBodyPost, room bool) error {
	if err := validCreation(entity.Parent, entity.Author, entity.Profile); err != nil {
		return err
	}
	if entity.Handle == nil && post.Kind == "form_response" { // every response has the same name, so a minted handle would collide
		entity.Handle = new(entity.ID.String())
	}
	if err := tx.BodyPost(ctx, entity, stage, post); err != nil {
		return err
	}
	if post.CommentsEnabled != nil {
		if err := tx.SetPostComments(ctx, entity.ID, *post.CommentsEnabled); err != nil {
			return err
		}
	}
	if room {
		return createContentRoom(ctx, tx, entity.ID, entity.Author, entity.Profile.Name, "comments")
	}
	return nil
}

// postNeedsStage places space posts except calendar events, and ordinary board cards.
func postNeedsStage(parentType, parentKind, postKind string) bool {
	return postKind == "task" || parentType == "space" && postKind != "event" ||
		kind.PostOwnsColumns(parentKind) && postKind != "form_response"
}

func stageForPost(ctx context.Context, tx PostFactoryTx, parent uuid.UUID, selected *uuid.UUID, needsStage, creating bool) (*uuid.UUID, error) {
	if !needsStage && selected == nil {
		return nil, nil
	}
	r := tx.Stages()
	placement, err := r.Placement(ctx, parent)
	if err != nil {
		return nil, err
	}
	stages, err := r.Choices(ctx, placement.Set)
	if err != nil {
		return nil, err
	}
	stage := postStageChoice(stages, selected)
	if stage == nil {
		return nil, logging.Diagnostic("post stage is outside the destination stage set").Wrap(domain.ErrInvalid)
	}
	if creating {
		var settings struct {
			Allow *bool `json:"allow_new_posts"`
		}
		if err := json.Unmarshal(stage.Settings, &settings); err != nil {
			return nil, err
		}
		if settings.Allow != nil && !*settings.Allow {
			return nil, domain.ErrForbidden
		}
	}
	return &stage.ID, nil
}

func postStageChoice(stages []ChoiceWriteValue, selected *uuid.UUID) *ChoiceWriteValue {
	for i := range stages {
		if selected == nil || stages[i].ID == *selected {
			return &stages[i]
		}
	}
	return nil
}

func admitResponse(ctx context.Context, r PostCreationRepository, parentID uuid.UUID, parent *PostCreationParent,
	child, acknowledged string, author uuid.UUID, moving bool) error {
	if parent.AuthoringScope != nil {
		return domain.ErrInvalid
	}
	submission := child == "form_response"
	if submission {
		if cmp.Or(parent.BoardFraming, parent.Kind) != "form" || moving {
			return errPostResponseKind
		}
	} else {
		if len(parent.AllowedResponseTypes) == 0 {
			return errPostNoResponses
		}
		if !slices.ContainsFunc(parent.AllowedResponseTypes, func(t string) bool { return PostResponseFamily(t) == child }) {
			return errPostResponseKind
		}
	}
	var policy struct {
		Who       string
		AcceptNew *bool           `json:"accept_new"`
		Max       json.RawMessage `json:"max_per_contributor"`
	}
	if err := json.Unmarshal(parent.responsePolicy(submission), &policy); err != nil {
		return err
	}
	if policy.AcceptNew != nil && !*policy.AcceptNew {
		return domain.ErrForbidden
	}
	if policy.Who == "admins" && !moving {
		if err := requireDemands(ctx, r, parentID, "UPDATE"); err != nil {
			return err
		}
	}
	if submission {
		if err := admitFormVisibility(parent, acknowledged); err != nil {
			return err
		}
	}
	return responseCapacity(ctx, r, parentID, author, policy.Max, parent, moving, submission)
}

func admitFormVisibility(parent *PostCreationParent, acknowledged string) error {
	if parent.Status != "published" || parent.AuthoringScope != nil {
		return domain.ErrForbidden
	}
	if acknowledged != "members" && acknowledged != "admins" || parent.Audience == "member" && acknowledged != "members" {
		return domain.ErrInvalid
	}
	return nil
}

func responseCapacity(ctx context.Context, r PostCreationRepository, parentID, author uuid.UUID, maximum json.RawMessage,
	parent *PostCreationParent, moving, submission bool) error {
	defaults := parent.KindOptions
	if submission {
		defaults = parent.FormOptions
	} else if parent.Kind == "form" {
		defaults = nil
	}
	if maximum == nil && len(defaults) != 0 {
		var options struct {
			Max json.RawMessage `json:"max_per_contributor_default"`
		}
		if err := json.Unmarshal(defaults, &options); err != nil {
			return err
		}
		maximum = options.Max
	}
	var limit *int64
	if len(maximum) > 0 {
		if err := json.Unmarshal(maximum, &limit); err != nil {
			return err
		}
	}
	if limit == nil {
		return nil
	}
	if !moving {
		parent.responseLimit = limit
		return nil
	}
	count, err := r.CountActorResponses(ctx, parentID, author, submission)
	if err != nil {
		return err
	}
	if count >= *limit {
		return domain.ErrForbidden
	}
	return nil
}

func splitResponseAudience(postKind string, raw json.RawMessage, requireFormAudience, openCopiedForm bool) (*string, json.RawMessage, error) {
	var policy map[string]json.RawMessage
	if err := json.Unmarshal(raw, &policy); err != nil {
		return nil, nil, err
	}
	read, present := policy["read"]
	if !present {
		if requireFormAudience && postKind == "form" {
			return nil, nil, invalidCarrier("form reader audience", domain.ErrInvalid)
		}
		return nil, raw, nil
	}
	if postKind != "form" {
		return nil, nil, domain.ErrInvalid
	}
	var value string
	if err := json.Unmarshal(read, &value); err != nil {
		return nil, nil, err
	}
	audience, ok := map[string]string{"all": "member", "admins": "admin", "own": ""}[value]
	if !ok {
		return nil, nil, domain.ErrInvalid
	}
	delete(policy, "read")
	if openCopiedForm {
		policy["accept_new"] = json.RawMessage("true")
	}
	stored, err := json.Marshal(policy)
	return &audience, stored, err
}

func normalizeNewPost(schemas *kind.Schemas, p *SpaceBodyPost) error {
	var err error
	if len(p.Settings) == 0 {
		p.Settings = json.RawMessage("{}")
	}
	if len(p.ResponsePolicy) == 0 {
		p.ResponsePolicy = json.RawMessage("{}")
	}
	if p.Settings, err = schemas.Normalize("post_kind", cmp.Or(p.BoardFraming, p.Kind), p.Settings); err != nil {
		return invalidCarrier("post settings", err)
	}
	if p.Kind == "event" {
		return p.Schedule.validate()
	}
	return nil
}

func persistPostBody(ctx context.Context, tx PostFactoryTx, entity NewEntity, plan CopyPlan, body postBlueprint) error {
	r, graph := tx.PostCreation(), tx.Graph()
	root := body.Nodes[0]
	if root.Profile.Location != nil {
		if err := r.Location(ctx, entity.ID, root.Profile.Location); err != nil {
			return err
		}
	}
	for _, a := range root.Attributes {
		namespace, name, _ := strings.Cut(a.Type, ".")
		if namespace != "core" {
			return domain.ErrInvalid
		}
		if err := graph.Attribute(ctx, entity.ID, entity.Author, name, a.Value); err != nil {
			return err
		}
	}
	if err := persistPostChoices(ctx, tx, entity, plan, body.ChoiceSets); err != nil {
		return err
	}
	if err := persistPostFiles(ctx, r, entity.ID, body, tx.FileOrigin(), plan.Mode == CopyModeCreate, !plan.templateWire); err != nil {
		return err
	}
	return persistPostReferences(ctx, tx, entity.ID, plan.Mode, body)
}

func persistPostChoices(ctx context.Context, tx PostFactoryTx, entity NewEntity, plan CopyPlan, sets []postBlueprintChoiceSet) error {
	rebound := make(map[uuid.UUID]uuid.UUID)
	for _, set := range sets {
		_, name, _ := strings.Cut(set.Type, ".")
		stored, err := tx.Graph().Choices(ctx, entity.ID, entity.Author, name, set.Settings, set.Values)
		if err != nil {
			return err
		}
		for _, choice := range set.Values {
			for _, mapped := range plan.Choices {
				if mapped.Key == choice.Key {
					rebound[mapped.ID] = stored[choice.Value]
				}
			}
		}
	}
	ids := make([]uuid.UUID, 0, len(plan.Labels))
	for _, label := range plan.Labels {
		target := label.Value
		if id, ok := rebound[target]; ok {
			target = id
		}
		ids = append(ids, target)
	}
	if len(ids) == 0 {
		return nil
	}
	return tx.PostCreation().Labels(ctx, entity.ID, ids)
}

func persistPostFiles(ctx context.Context, r PostCreationRepository, owner uuid.UUID, body postBlueprint, origin string, reportGallery, copyLinks bool) error {
	assets, occurrences, err := postFileSources(body, origin)
	if err != nil {
		return err
	}
	if !copyLinks { // Template wire links bind through the common owning Link writer.
		return r.AttachFiles(ctx, owner, occurrences, body.Files, reportGallery)
	}
	copies, err := r.CopyFiles(ctx, owner, slices.Collect(maps.Values(assets)))
	if err != nil {
		return err
	}
	for _, link := range body.Links {
		var file *uuid.UUID
		if link.Asset != "" {
			id := copies[assets[link.Asset]]
			if id == uuid.Nil {
				continue
			}
			file = &id
			if link.URI == body.Bindings.Assets[link.Asset] || link.URI == "blueprint-asset://"+link.Asset {
				link.URI = "/api/files/" + id.String()
			}
		}
		if err := r.Link(ctx, owner, link, file); err != nil {
			return err
		}
	}
	return r.AttachFiles(ctx, owner, occurrences, body.Files, reportGallery)
}

func persistPostReferences(ctx context.Context, tx PostFactoryTx, owner uuid.UUID, mode CopyMode, body postBlueprint) error {
	r := tx.PostCreation()
	var refs []NewReference
	var omitted []Omission
	for i, rr := range body.References {
		if rr.Target.External == uuid.Nil {
			return domain.ErrInvalid
		}
		if err := requireDemands(ctx, r, rr.Target.External); errors.Is(err, domain.ErrNotFound) {
			omitted = append(omitted, Omission{Path: fmt.Sprintf("references[%d]", i), Code: "REFERENCE_UNAVAILABLE"})
		} else if err != nil {
			return err
		} else {
			refs = append(refs, NewReference{Owner: owner, Target: rr.Target.External, Role: rr.Role, SortOrder: int32(i)})
		}
	}
	if len(omitted) > 0 && mode == CopyModeCreate {
		return domain.ErrNotFound
	}
	return tx.Graph().InsertReferences(ctx, refs)
}

func enqueueCreatedPost(ctx context.Context, tx PostFactoryTx, id uuid.UUID, in CreatePostInput, parent *PostCreationParent, p SpaceBodyPost) error {
	tx.SignalAfterCommit(LiveCreated, parent.Ancestors, &LiveCreation{ID: id, Kind: "post"}) // createPost's every creation, nothing else
	var events []kind.OutboxEvent
	if parent.AuthoringScope == nil && (parent.Type == "post" || parent.Type == "space" && !p.Draft) {
		fact, notify := "post.published.v1", false
		if parent.Type == "post" {
			fact, notify = "post.response.created.v1", true
		}
		if in.Notify != nil {
			notify = *in.Notify
		}
		event, err := PostSubjectFact(fact, VerdictActor(ctx), id, in.Parent, parent.RootSpace, p.Kind, p.BoardFraming,
			kind.PostResponseVisibility(p.Kind, parent.Audience), p.OccurredAt, notify)
		if err != nil {
			return err
		}
		events = append(events, event)
	}
	producer, err := tx.ProducerEvents(ctx, "createPost", id)
	if err != nil {
		return err
	}
	// A draft callout has no fact search binds; a post outside a space or in template content is never indexed.
	if len(events) == 0 && parent.Space != nil && parent.AuthoringScope == nil {
		if err := EntitySubtreesChanged(ctx, tx, id); err != nil {
			return err
		}
	}
	return tx.Enqueue(ctx, slices.Concat(events, producer))
}

func createTaskColumns(ctx context.Context, tx CreationTx, node NewEntity) error {
	// Task boards start with the legacy columns. Capacity and positional protection are declared for the owner.
	_, err := tx.Choices(ctx, node.ID, node.Author, "stage", json.RawMessage(`{}`), []ChoiceInput{
		{Value: "To Do", SortOrder: 0, Settings: json.RawMessage(`{}`)},
		{Value: "In Progress", SortOrder: 1, Settings: json.RawMessage(`{}`)},
		{Value: "Done", SortOrder: 2, Settings: json.RawMessage(`{"is_done":true}`)},
	})
	return err
}

// postFileSources separates explicit occurrences from assets with a use in the rest of the post.
func postFileSources(body postBlueprint, origin string) (map[string]uuid.UUID, []uuid.UUID, error) {
	assets := make(map[string]uuid.UUID, len(body.Bindings.Assets))
	for key, address := range body.Bindings.Assets {
		locator, ok := fileref.Parse(address, origin)
		if !ok {
			return nil, nil, domain.ErrInvalid
		}
		assets[key] = locator.ID
	}
	files := make([]uuid.UUID, len(body.Files))
	onlyOccurrences := make(map[string]bool, len(body.Files))
	for index, file := range body.Files {
		id, ok := assets[file.Asset]
		if !ok {
			return nil, nil, domain.ErrInvalid
		}
		files[index] = id
		onlyOccurrences[file.Asset] = true
	}
	for _, link := range body.Links {
		if link.Asset == "" {
			continue
		}
		if _, ok := assets[link.Asset]; !ok {
			return nil, nil, domain.ErrInvalid
		}
		delete(onlyOccurrences, link.Asset)
	}
	for asset := range onlyOccurrences {
		delete(assets, asset)
	}
	return assets, files, nil
}

func postCreationProfile(parent *PostCreationParent, body postBlueprint, postKind string) (CreationProfile, error) {
	if postKind == "form_response" {
		return CreationProfile{Name: "Response"}, nil
	}
	p := body.Nodes[0].Profile
	if parent.Type == "post" && len(parent.ResponseDefaults) != 0 {
		var defaults struct {
			Name        *string `json:"display_name"`
			Description *string
		}
		if err := json.Unmarshal(PostOrdinarySettings(cmp.Or(parent.BoardFraming, parent.Kind), parent.ResponseDefaults), &defaults); err != nil {
			return CreationProfile{}, err
		}
		if p.Name == nil {
			p.Name = defaults.Name
		}
		if p.Description == nil {
			p.Description = defaults.Description
		}
	}
	if p.Name == nil {
		return CreationProfile{}, domain.ErrInvalid
	}
	return CreationProfile{Name: *p.Name, Tagline: p.Tagline, Description: p.Description}, nil
}

func validatePostBlueprintBody(ctx context.Context, r PostCreationRepository, config json.RawMessage, body postBlueprint, templateWire bool, framing string) error {
	var spec struct {
		Content struct {
			Role      string
			ChoiceSet string `json:"choice_set"`
		}
	}
	if err := json.Unmarshal(config, &spec); err != nil {
		return err
	}
	if framing != "" {
		carriers := [...]struct {
			framing string
			present bool
		}{
			{"gallery", slices.ContainsFunc(body.Files, func(file PostBlueprintFile) bool { return file.Role == "gallery" })},
			{"poll", slices.ContainsFunc(body.ChoiceSets, func(set postBlueprintChoiceSet) bool { return set.Type == "core.poll_option" })},
		}
		for _, carrier := range carriers {
			if carrier.present && carrier.framing != framing {
				return domain.ErrInvalid
			}
		}
	}
	role, count := spec.Content.Role, 1
	if framing != "" && role == "" && len(body.Links) != 0 {
		role, count = "cta", 0
	}
	if err := validateBlueprintLink(ctx, r, role, count, body.Links); err != nil {
		return err
	}
	choiceType := spec.Content.ChoiceSet
	if choiceType != "" {
		match := func(set postBlueprintChoiceSet) bool { return set.Type == choiceType }
		index := slices.IndexFunc(body.ChoiceSets, match)
		if index < 0 || slices.ContainsFunc(body.ChoiceSets[index+1:], match) {
			return domain.ErrInvalid
		}
		if choiceType == "core.poll_option" {
			if err := validatePollBlueprint(r.Schemas(), body.ChoiceSets[index]); err != nil {
				return err
			}
		}
	}
	return body.rebindTemplateText(templateWire)
}

// resolveBlueprintLinkRoles lets a post blueprint name each link role by its declared name (core.link_role, e.g.
// "reference"). The database's blueprint validator and the link writer take this database's attribute id, so a name is
// resolved here; a role that is already an id passes unchanged, and an undeclared name refuses the create as invalid.
func resolveBlueprintLinkRoles(ctx context.Context, r PostCreationRepository, raw json.RawMessage) (json.RawMessage, error) {
	var body map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &body) != nil {
		return raw, nil // the blueprint validation refuses a malformed body
	}
	var links []map[string]json.RawMessage
	if body["links"] == nil || json.Unmarshal(body["links"], &links) != nil {
		return raw, nil
	}
	resolved := false
	for _, link := range links {
		var role string
		if json.Unmarshal(link["role"], &role) != nil || role == "" {
			continue
		}
		if _, err := uuid.Parse(role); err == nil {
			continue
		}
		id, err := r.LinkRole(ctx, role)
		if errors.Is(err, domain.ErrNotFound) {
			return nil, &ValidationError{Message: fmt.Sprintf("links: the link role %q is not declared", role), Cause: domain.ErrInvalid}
		}
		if err != nil {
			return nil, err
		}
		if link["role"], err = json.Marshal(id); err != nil {
			return nil, err
		}
		resolved = true
	}
	if !resolved {
		return raw, nil
	}
	var err error
	if body["links"], err = json.Marshal(links); err != nil {
		return nil, err
	}
	return json.Marshal(body)
}

func validateBlueprintLink(ctx context.Context, r PostCreationRepository, role string, count int, links []PostBlueprintLink) error {
	if role == "" {
		return nil
	}
	expected, err := r.LinkRole(ctx, role)
	if err != nil {
		return err
	}
	matches := 0
	for _, link := range links {
		if link.Role == expected {
			matches++
		}
	}
	if matches != count {
		return domain.ErrInvalid
	}
	return nil
}

var ErrDuplicatePollOption = errors.New("poll options must be unique")

func validatePollBlueprint(schemas *kind.Schemas, set postBlueprintChoiceSet) error {
	normalized, err := schemas.Normalize("attribute_type_settings", "core/poll_option", set.Settings)
	if err != nil {
		return err
	}
	var settings pollWriteSettings
	if err := json.Unmarshal(normalized, &settings); err != nil {
		return err
	}
	if settings.Max != 0 && settings.Max < settings.Min {
		return domain.ErrInvalid
	}
	options := make(map[string]bool, len(set.Values))
	for _, option := range set.Values {
		if options[option.Value] {
			return ErrDuplicatePollOption
		}
		options[option.Value] = true
	}
	return nil
}

func writePostDocuments(ctx context.Context, tx Transaction, service *DocumentService, post uuid.UUID, body SpaceBodyPost, plan CopyPlan,
	source *PostTemplateSource, in CreatePostInput, name string) ([]domain.ReceiptDocument, error) {
	if in.board != nil {
		input := CreateDocumentInput{Parent: post, DisplayName: &name, DocType: "excalidraw", Role: "content"}
		if in.board.template != nil {
			snapshot, err := boardTemplateSnapshot(ctx, tx, *in.board.template, in.Parent)
			if err != nil {
				return nil, err
			}
			input.Source, input.postSnapshot = &snapshot.Document, in.board.staged[snapshot.Document]
			if input.postSnapshot == nil {
				return nil, domain.ErrConflict
			}
		}
		id, err := service.createInTx(ctx, tx, input, true)
		if err != nil {
			return nil, err
		}
		return []domain.ReceiptDocument{{ID: id, Engine: engineYjs, DocType: input.DocType}}, nil
	}
	framing := cmp.Or(body.BoardFraming, body.Kind)
	needsContent := kind.PostContentProjection(framing) == kind.ContentDocument
	if source != nil && source.HasDocuments {
		slots, err := tx.Documents().PostDocumentSlots(ctx, source.ID, PostDocumentContent, PostDocumentResponseDefault)
		if err != nil {
			return nil, err
		}
		if needsContent && !slices.ContainsFunc(slots, func(slot PostDocumentSlot) bool { return slot.Role == PostDocumentContent }) {
			return nil, ErrTemplateNotReady
		}
		return nil, copyPostDocumentSlots(ctx, tx, service, source, post, slots, body.AllowedResponseTypes, PostOrdinarySettings(framing, body.ResponsePolicy))
	}
	if len(plan.Nodes) > 1 {
		return nil, writePostBlueprintDocuments(ctx, tx, service, post, plan, needsContent)
	}
	if needsContent {
		return nil, invalidCarrier("document post requires a content document", domain.ErrInvalid)
	}
	return nil, nil
}

func writePostBlueprintDocuments(ctx context.Context, tx Transaction, service *DocumentService, post uuid.UUID, plan CopyPlan, needsContent bool) error {
	var graph struct {
		Nodes             []map[string]json.RawMessage
		Assets, Artifacts map[string]json.RawMessage
		Bindings          struct{ Assets map[string]json.RawMessage }
	}
	if err := json.Unmarshal(plan.Blueprint, &graph); err != nil {
		return err
	}
	roles := map[PostDocumentRole]bool{}
	for i, planned := range plan.Nodes[1:] {
		node := graph.Nodes[i+1]
		adopt := planned.Mode == CopyNodeAdopt
		role, err := postBlueprintDocumentRole(node, adopt)
		if err != nil {
			if adopt {
				return ErrInvalidDraftAdoption
			}
			return err
		}
		if roles[role] || role == PostDocumentContent && !needsContent {
			return domain.ErrInvalid
		}
		if adopt {
			if err := AdoptDraft(ctx, tx, planned.ID, post, role); err != nil {
				return err
			}
		} else {
			if service == nil {
				return domain.ErrUnavailable
			}
			child, err := postDocumentBlueprint(planned.Key, node, graph.Assets, graph.Artifacts, graph.Bindings.Assets)
			if err != nil {
				return err
			}
			if _, err := service.CreateInTx(ctx, tx, CreateDocumentInput{Parent: post, DocType: string(planned.Kind), Role: string(role), Blueprint: child,
				plannedID: &planned.ID, parentCreatedInTx: true, postSnapshot: plan.staged[planned.Key]}); err != nil {
				return err
			}
		}
		roles[role] = true
	}
	if needsContent && !roles[PostDocumentContent] {
		return invalidCarrier("document post requires a content document", domain.ErrInvalid)
	}
	return nil
}

func postBlueprintDocumentRole(node map[string]json.RawMessage, adopt bool) (PostDocumentRole, error) {
	if adopt {
		var role string
		err := json.Unmarshal(node["role"], &role)
		return PostDocumentRole(strings.ToLower(role)), err
	}
	var slot struct{ Role PostDocumentRole }
	err := json.Unmarshal(node["data"], &slot)
	return slot.Role, err
}

func copyPostDocumentSlots(ctx context.Context, tx Transaction, service *DocumentService, source *PostTemplateSource, post uuid.UUID, slots []PostDocumentSlot, allowed []string, policy json.RawMessage) error {
	for _, slot := range slots {
		prepared := source.documentCopies[slot.ID]
		// Send a type change on an observed slot through the document writer's source recheck.
		unchanged := prepared == nil || prepared.docType == slot.DocType
		if slot.Role == PostDocumentResponseDefault && unchanged && AdmitPostResponseDocument(allowed, policy, slot.DocType) != nil {
			logging.Logger(ctx).Info("Template response default skipped: the copied post does not accept its type",
				zap.String("post", post.String()), zap.String("docType", slot.DocType))
			continue
		}
		if service == nil {
			return domain.ErrUnavailable
		}
		title, observed := source.blankOffice[slot.ID]
		_, office := officeBlank[slot.DocType]
		var err error
		switch {
		case observed && office && slot.Role == PostDocumentContent:
			_, err = service.CreateInTx(ctx, tx, CreateDocumentInput{Parent: post, Role: string(slot.Role),
				DocType: slot.DocType, DisplayName: title, parentCreatedInTx: true})
		case prepared == nil && slot.Staged && source.documentCopies != nil:
			return fmt.Errorf("document %s was not prepared: %w", slot.ID, domain.ErrNotFound)
		default:
			_, err = service.copyPostDocument(ctx, tx, slot.ID, post, slot.Role, prepared)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func postDocumentBlueprint[Binding string | json.RawMessage](key string, node, assets, artifacts map[string]json.RawMessage, bindings map[string]Binding) (json.RawMessage, error) {
	node["parent"] = json.RawMessage("null")
	childAssets, childArtifacts, childBindings := map[string]json.RawMessage{}, map[string]json.RawMessage{}, map[string]json.RawMessage{}
	if artifact, exists := artifacts[key]; exists {
		var item struct {
			Asset  string
			Assets []string
		}
		if err := json.Unmarshal(artifact, &item); err != nil {
			return nil, err
		}
		childArtifacts[key] = artifact
		for _, asset := range append(item.Assets, item.Asset) {
			childAssets[asset] = assets[asset]
			childBindings[asset], _ = json.Marshal(bindings[asset])
		}
	}
	return postBlueprintEnvelope(key, []map[string]json.RawMessage{node}, childAssets, childArtifacts, childBindings)
}

func postBlueprintEnvelope(root string, nodes any, assets, artifacts, bindings map[string]json.RawMessage, links ...map[string]any) (json.RawMessage, error) {
	if links == nil {
		links = []map[string]any{}
	}
	return json.Marshal(map[string]any{
		"v": 1, "root": root, "nodes": nodes,
		"choiceSets": []any{}, "labels": []any{}, "references": []any{}, "links": links,
		"defaults": []any{}, "files": []any{}, "assets": assets, "artifacts": artifacts,
		"bindings": map[string]any{"assets": bindings, "documents": map[string]any{}},
	})
}

// forumHandle keeps a discussion's handle unique across its forum (for now; race accepted): under a
// forum category an explicit handle the forum already uses is refused, otherwise the title's first free candidate.
func forumHandle(ctx context.Context, r PostCreationRepository, parentType string, parent uuid.UUID, explicit *string, title string) (*string, error) {
	if parentType != "forum_category" {
		return explicit, nil
	}
	forum, err := r.ForumHandles(ctx, parent, title)
	if err != nil || forum.TitleTaken { // FORUM-TITLE-CREATE-CHECK; legacy refuses it as invalid (forum.resolver.mutations.ts:76-85)
		return nil, cmp.Or(err, fmt.Errorf("the forum has a discussion titled %q: %w", title, domain.ErrInvalid))
	}
	if explicit != nil && slices.Contains(forum.Taken, *explicit) {
		return nil, fmt.Errorf("forum handle %q is taken: %w", *explicit, domain.ErrConflict)
	}
	if explicit != nil {
		return explicit, nil
	}
	i := 0
	for slices.Contains(forum.Taken, forum.Candidates[i]) {
		i++
	}
	return &forum.Candidates[i], nil
}

// ForumHandles is what a discussion's create compares across its forum: the handles its posts use, the title's candidates
// and whether a post already has the title.
type ForumHandles struct {
	Taken, Candidates []string
	TitleTaken        bool
}
