package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/fileref"
)

// ErrSpaceHandleTaken refuses a space whose handle another space under the same parent holds.
var ErrSpaceHandleTaken = fmt.Errorf("handle is taken: %w", domain.ErrConflict)

// CreateSpaceInput is createSpace's input: a top-level space on an account or a child of a parent space.
type CreateSpaceInput struct {
	Parent, Account, Plan, Template *uuid.UUID
	Handle                          *string
	Blueprint                       json.RawMessage
	Tutorials                       bool
	Status                          string // a top-level space's starting status: "" (active), active or inactive
}

// SpaceAdmission is what a space creation reads.
type SpaceAdmission struct {
	TargetType                      string // the gate target's entity type, empty when it does not exist
	Allowed, Readable, Live, Member bool
	Full                            bool // the parent holds its type's max_children
	Chain                           int
	MaxDepth                        *int
	Host                            *uuid.UUID
}

type SpacePlan struct {
	ID        uuid.UUID
	Available bool
}

// CreateSpaceIntent is the public createSpace: the shared factory with the creation rule's gate, the plan, the creator
// and host roles and the top-level space-created fact on top.
func (s Creation) CreateSpaceIntent(ctx context.Context, in CreateSpaceInput) (*CopyResult, error) {
	actor := ActorFrom(ctx)
	if actor.Anonymous || actor.Effective == uuid.Nil {
		return nil, domain.ErrForbidden
	}
	if (in.Parent == nil) == (in.Account == nil) || in.Plan != nil && in.Account == nil {
		return nil, &ValidationError{Message: "input.parent, input.account: exactly one, plan only with account", Cause: ErrValidation}
	}
	root, tags, err := suppliedSpaceRoot(in.Blueprint)
	if err != nil {
		return nil, err
	}
	parent := entity.PlatformID
	if in.Parent != nil {
		parent = *in.Parent
	}
	input := NewSpace{Handle: in.Handle, Account: in.Account, Template: in.Template, Plan: in.Plan, Tags: tags, Public: true, Blueprint: in.Blueprint, Status: in.Status}
	if err := json.Unmarshal(root["profile"], &input.Profile); err != nil {
		return nil, &ValidationError{Message: "blueprint.nodes/profile", Cause: ErrValidation}
	}
	if err := checkSubspaceHandle(input.Handle, parent != entity.PlatformID); err != nil {
		return nil, err
	}
	if input.staged, err = s.prepareTemplateDocuments(ctx, parent, actor.Effective, input, in.Tutorials); err != nil {
		return nil, err
	}
	var result *CopyResult
	var removed int
	err = s.Repo.WithCreation(fileref.Automated(ctx, &removed), func(ctx context.Context, tx CreationTx) error {
		var err error
		removed = 0
		if result, err = createSpace(ctx, tx, parent, actor.Effective, input, s.Documents); err != nil {
			return err
		}
		if in.Tutorials {
			if err := appendSpaceTutorials(ctx, tx, actor.Effective, result, s.Documents, input.staged); err != nil {
				return err
			}
		}
		return recordSpaceCreation(ctx, tx, result.Root, in.Account)
	})
	if err == nil {
		recordFileOmissions(result, removed+stagedFileOmissions(input.staged))
	}
	return result, err
}

func recordSpaceCreation(ctx context.Context, tx CreationTx, space uuid.UUID, account *uuid.UUID) error {
	if account == nil {
		return nil
	}
	events, err := tx.ProducerEvents(ctx, "createSpace", space)
	if err != nil {
		return err
	}
	return enqueueCreation(ctx, tx, space, events)
}

// prepareTemplateDocuments stages a ready template's Yjs slots before the creation transaction, through the template-to-post
// path. It reads bytes only of a source the transaction
// admits, which tells any refusal, and only of documents the actor may READ.
func (s Creation) prepareTemplateDocuments(ctx context.Context, parent, author uuid.UUID, input NewSpace, tutorials bool) (map[uuid.UUID]*preparedPostDocumentCopy, error) {
	var snapshots []PostCopySnapshot
	err := s.Repo.WithCreation(ctx, func(ctx context.Context, tx CreationTx) error {
		var posts []uuid.UUID
		if admitted, err := admitCreation(ctx, tx, parent, author, input); err == nil {
			posts = (&spaceCopier{admission: admitted.admission}).posts(admitted.root)
		}
		if tutorials {
			if _, body, err := installedTutorialBody(ctx, tx); err == nil {
				for _, post := range body.Body.Posts {
					posts = append(posts, post.Source)
				}
			}
		}
		var err error
		snapshots, err = tx.DocumentCreation().PostCopySnapshots(ctx, posts, parent, nil)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.Documents.stageSpaceTemplateSnapshots(ctx, snapshots)
}

func (s *DocumentService) stageSpaceTemplateSnapshots(ctx context.Context, snapshots []PostCopySnapshot) (map[uuid.UUID]*preparedPostDocumentCopy, error) {
	prepared := make(map[uuid.UUID]*preparedPostDocumentCopy, len(snapshots))
	for _, snapshot := range snapshots {
		switch {
		case !snapshot.Readable:
			return nil, fmt.Errorf("READ on template document %s: %w", snapshot.Document, domain.ErrNotFound)
		case s == nil:
			return nil, ErrYjsCopyUnavailable
		}
		staged, err := s.preparePostSnapshot(ctx, snapshot)
		if err != nil {
			return nil, err
		}
		prepared[snapshot.Document] = staged
	}
	return prepared, nil
}

// appendSpaceTutorials adds only the platform tutorial body's posts, in the space creation transaction.
func appendSpaceTutorials(ctx context.Context, tx CreationTx, author uuid.UUID, result *CopyResult, documents *DocumentService, staged map[uuid.UUID]*preparedPostDocumentCopy) error {
	template, body, err := installedTutorialBody(ctx, tx)
	if err != nil {
		return err
	}
	stageRepo := tx.Stages()
	set, err := stageRepo.StageSet(ctx, &result.Root, nil)
	if err != nil {
		return err
	}
	stages, err := stageRepo.Choices(ctx, set.ID)
	if err != nil {
		return err
	}
	if len(stages) == 0 {
		return &ValidationError{Message: "input.tutorials: the new space has no stages", Cause: ErrValidation}
	}
	destinations := make(map[string]uuid.UUID, len(stages))
	for _, stage := range stages {
		destinations[stage.Value] = stage.ID
	}
	_, err = appendSpaceTemplatePosts(ctx, tx, author, template, body, destinations, stages[0].ID, result, documents, staged)
	return err
}

func appendSpaceTemplatePosts(ctx context.Context, tx CreationTx, author, template uuid.UUID, body SourceSpace,
	destinations map[string]uuid.UUID, first uuid.UUID, result *CopyResult, documents *DocumentService, staged map[uuid.UUID]*preparedPostDocumentCopy) ([]uuid.UUID, error) {
	if len(body.Body.Posts) == 0 {
		return nil, nil
	}
	order, err := tx.LastSpacePostOrder(ctx, result.Root)
	if err != nil {
		return nil, err
	}
	keys, err := tx.SourceKeys(ctx, body.ID)
	if err != nil {
		return nil, err
	}
	root := &sourceNode{SourceSpace: body, keys: map[uuid.UUID]string{body.ID: keys[body.ID]}}
	owners := make([]uuid.UUID, 0, len(body.Body.Posts))
	for _, post := range body.Body.Posts {
		root.keys[post.Source] = keys[post.Source]
		owners = append(owners, post.Source)
	}
	root.References, err = tx.SourceReferences(ctx, owners)
	if err != nil {
		return nil, err
	}
	copier := spaceCopier{tx: tx, documents: documents, author: author, origin: &template, result: result, keys: root.keys,
		copies: map[uuid.UUID]uuid.UUID{body.ID: result.Root}, staged: staged}
	kept, err := copier.planReferences(root)
	if err != nil {
		return nil, err
	}
	copied := make([]uuid.UUID, 0, len(body.Body.Posts))
	for _, post := range body.Body.Posts {
		stage, ok := destinations[post.Stage]
		if !ok {
			stage = first
		}
		order++
		post.SortOrder, post.Handle = order, ""
		if err := copier.copyPost(ctx, result.Root, stage, post); err != nil {
			return nil, err
		}
		copied = append(copied, copier.copies[post.Source])
	}
	if err := copier.insertReferences(ctx, kept); err != nil {
		return nil, err
	}
	return copied, nil
}

func installedTutorialBody(ctx context.Context, tx CreationTx) (uuid.UUID, SourceSpace, error) {
	const unavailable = "input.tutorials: no tutorial content is installed"
	selected, err := tx.SpaceTemplate(ctx, entity.PlatformID, "tutorials", nil)
	if errors.Is(err, domain.ErrNotFound) {
		return uuid.Nil, SourceSpace{}, &ValidationError{Message: unavailable, Cause: ErrValidation}
	}
	if err != nil {
		return uuid.Nil, SourceSpace{}, err
	}
	if selected.Kind != "space" {
		return uuid.Nil, SourceSpace{}, &ValidationError{Message: unavailable, Cause: ErrValidation}
	}
	if !selected.Ready { // the tutorials slot takes the readiness gate of every default
		return uuid.Nil, SourceSpace{}, &TemplateDefaultUnavailable{Slot: "tutorials", Err: ErrTemplateNotReady}
	}
	bodies, err := tx.SpaceBodies(ctx, selected.ID, nil, true, true)
	if err != nil {
		return uuid.Nil, SourceSpace{}, err
	}
	bodies = slices.DeleteFunc(bodies, func(body SourceSpace) bool { return body.Parent != selected.ID })
	if len(bodies) != 1 || len(bodies[0].Body.Posts) == 0 {
		return uuid.Nil, SourceSpace{}, &ValidationError{Message: unavailable, Cause: ErrValidation}
	}
	return selected.ID, bodies[0], nil
}

// suppliedSpaceRoot decodes the overlay: the one root space node and its core.tags labels; uploads
// wait for their admission.
func suppliedSpaceRoot(raw json.RawMessage) (map[string]json.RawMessage, []string, error) {
	var envelope struct {
		Nodes  []map[string]json.RawMessage
		Labels []struct {
			Type      string `json:"type"`
			ValueText string `json:"value_text"`
		}
		Files, Assets, Artifacts json.RawMessage
	}
	if json.Unmarshal(raw, &envelope) != nil || len(envelope.Nodes) != 1 || string(envelope.Nodes[0]["type"]) != `"space"` {
		return nil, nil, &ValidationError{Message: "blueprint.nodes: one root space", Cause: ErrValidation}
	}
	for _, carrier := range []json.RawMessage{envelope.Files, envelope.Assets, envelope.Artifacts} {
		if _, omitted, _ := templateOverlayFieldValue(carrier); !omitted {
			return nil, nil, fmt.Errorf("blueprint uploads wait for admission: %w", domain.ErrUnavailable)
		}
	}
	var profile struct {
		DisplayName string  `json:"display_name"`
		Tagline     *string `json:"tagline"`
		Description *string `json:"description"`
	}
	if json.Unmarshal(envelope.Nodes[0]["profile"], &profile) != nil || envelope.Nodes[0]["handle"] != nil {
		return nil, nil, &ValidationError{Message: "blueprint.nodes/profile", Cause: ErrValidation}
	}
	envelope.Nodes[0]["profile"], _ = json.Marshal(CreationProfile{Name: profile.DisplayName, Tagline: profile.Tagline, Description: profile.Description})
	for field, value := range map[string]*string{"tagline": profile.Tagline, "description": profile.Description} {
		if limit := map[string]int{"tagline": 128, "description": 65568}[field]; value != nil && utf8.RuneCountInString(*value) > limit {
			return nil, nil, &ValidationError{Message: fmt.Sprintf("blueprint.nodes/profile/%s: at most %d characters", field, limit), Cause: ErrValidation}
		}
	}
	var tags []string
	for _, label := range envelope.Labels {
		if label.Type == "core.tags" {
			tags = append(tags, label.ValueText)
		}
	}
	return envelope.Nodes[0], tags, nil
}

// checkSpaceOverlay compares every supplied carrier but the root profile and tags with the captured source,
// with the shared overlay comparison.
func checkSpaceOverlay(supplied json.RawMessage, source SourceSpace) error {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(supplied, &envelope) != nil {
		return &ValidationError{Message: "blueprint", Cause: ErrValidation}
	}
	var labels []map[string]json.RawMessage
	_ = json.Unmarshal(envelope["labels"], &labels)
	labels = slices.DeleteFunc(labels, func(label map[string]json.RawMessage) bool { return string(label["type"]) == `"core.tags"` })
	if envelope["labels"], _ = json.Marshal(labels); len(labels) == 0 {
		delete(envelope, "labels")
	}
	delete(envelope, "v")
	origin, err := json.Marshal(map[string]any{"root": "n1", "labels": []any{}, "nodes": []map[string]any{{"key": "n1", "type": "space",
		"profile": source.Body.Profile, "data": map[string]any{"settings": source.Body.Settings, "current_stage": source.Body.CurrentStage}}}})
	if err != nil {
		return err
	}
	edited, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	_, err = overlaySpaceTemplate(origin, edited)
	return err
}

func overlaySpaceTemplate(body, input json.RawMessage) (json.RawMessage, error) {
	var source, supplied map[string]json.RawMessage
	if json.Unmarshal(body, &source) != nil || json.Unmarshal(input, &supplied) != nil {
		return nil, domain.ErrInvalid
	}
	parsed, err := validateTemplateOverlayNodes(source, supplied)
	if err != nil {
		return nil, err
	}
	if err := validateSpaceTemplateEnvelope(source, supplied); err != nil {
		return nil, err
	}
	if string(parsed.source["type"]) != `"space"` || string(parsed.supplied["type"]) != `"space"` {
		return nil, domain.ErrInvalid
	}
	profile, err := overlayTemplateRootProfile(parsed.source["profile"], parsed.supplied["profile"])
	if err != nil {
		return nil, err
	}
	parsed.nodes[parsed.index]["profile"] = profile
	output := creationFields(source)
	output["nodes"] = parsed.nodes
	return json.Marshal(output)
}

func validateSpaceTemplateEnvelope(source, supplied map[string]json.RawMessage) error {
	for key, value := range supplied {
		if key == "root" || key == "nodes" {
			continue
		}
		if key == "bindings" {
			if err := validateTemplateOverlayObject("blueprint."+key, source[key], value); err != nil {
				return err
			}
		} else if err := validateTemplateOverlayField("blueprint."+key, source[key], value); err != nil {
			return err
		}
	}
	return nil
}
