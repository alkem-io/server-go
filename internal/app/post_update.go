package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/kind"
)

type PostWriteState struct {
	ID             uuid.UUID
	Author         uuid.UUID
	ParentType     string
	Space, Stage   *uuid.UUID
	Parent         uuid.UUID
	RootSpace      *uuid.UUID
	Kind           string
	Status         string
	Authoring      bool
	Settings       map[string]any
	ResponseKind   string
	ResponsePolicy json.RawMessage
	Privileges     []string
	OccurredAt     time.Time
}

type PostTransition struct {
	To        string `json:"to"`
	Control   string `json:"control"`
	Privilege string `json:"privilege"`
}

type PostCarrierChanges struct {
	Framing, Poll, Gallery, Links, CTA bool
}

type PostWriteRepository interface {
	SetPublisher(ctx context.Context, id uuid.UUID, publisher *uuid.UUID, at *time.Time) error
	State(ctx context.Context, actor, post uuid.UUID, privileges ...string) (*PostWriteState, error)
	StatusTransition(ctx context.Context, status, event string) (PostTransition, error)
	Event(ctx context.Context, id uuid.UUID, event EventWrite) error
	EditContent(ctx context.Context, id uuid.UUID, role string, content map[string]any) error
	PostFramingDocuments(context.Context, uuid.UUID) ([]uuid.UUID, error)
	ClearPostCarriers(context.Context, uuid.UUID, PostCarrierChanges) ([]uuid.UUID, error)
	ReleasePostFiles(context.Context, uuid.UUID, []uuid.UUID) error
	PostChildren(ctx context.Context, parent uuid.UUID) ([]PostPlacementRow, error)
	SetPostOrder(ctx context.Context, ids []uuid.UUID) error
	Move(ctx context.Context, id, parent uuid.UUID, stage, transferRoot *uuid.UUID, reparent bool) error
	TransferChecks(ctx context.Context, post, destination uuid.UUID) (eligible, entitled bool, err error)
	RetirementTree(ctx context.Context, ids ...uuid.UUID) ([]PostRetirementNode, error)
	Tombstone(ctx context.Context, nodes []PostRetirementNode) error
	Update(context.Context, uuid.UUID, UpdatePostInput) error
	ApplyStatus(context.Context, uuid.UUID, uuid.UUID, string) (bool, error)
}

func (s *PostService) SetPublisher(ctx context.Context, id uuid.UUID, publisher *uuid.UUID, at *time.Time) error {
	return s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		allowed, err := tx.Credentials().HasPrivilege(ctx, VerdictActor(ctx), id, credential.PrivilegeUpdateCalloutPublisher())
		if err != nil {
			return err
		}
		if !allowed {
			return domain.ErrForbidden
		}
		// With neither given the post is not written, as legacy's unchanged save; the admitted call is still audited.
		if publisher != nil || at != nil {
			if err := tx.Posts().SetPublisher(ctx, id, publisher, at); err != nil {
				return err
			}
		}
		return tx.Audit().Append(ctx, &audit.Write{Category: "platform_resource", Action: "visibility_changed",
			SubjectID: &id, InitiatorRole: audit.InitiatorPlatformAdmin, Outcome: audit.OutcomeCompleted,
			Payload: json.RawMessage(`{"resourceKind":"callout-publisher"}`)})
	})
}

type UpdatePostInput struct {
	Profile            *ProfilePatch
	Tags               []string
	Settings           map[string]any
	Content            map[string]any
	ResponsePolicy     map[string]any
	ResponseDefaults   map[string]any
	StoredDefaults     json.RawMessage
	CommentsEnabled    *bool
	Facets             []AttributeInput
	ContentKind        string
	ReplaceResponse    bool
	ResponseKind       string
	ChangeResponseKind bool

	responseDocumentPolicy *PostDocumentPolicy
}

//nolint:gocyclo // one linear write transaction checks permission, validates the edit, and applies the post and template carriers atomically.
func (s *PostService) Update(ctx context.Context, id uuid.UUID, input UpdatePostInput) error {
	body, bodyErr := takeTemplatePostEdit(input.Content)
	slots, documentErr := takePostDocumentEdits(&input)
	if bodyErr == nil && documentErr == nil && slices.ContainsFunc(slots, func(slot postDocumentEdit) bool {
		return slot.input != nil && slot.input.Source != nil
	}) {
		if err := s.preparePostDocumentEdits(ctx, id, slots); err != nil {
			return err
		}
	}
	return s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		state, err := postWriteState(ctx, tx, id, "UPDATE")
		if err != nil {
			return err
		}
		if bodyErr != nil {
			return bodyErr
		}
		if documentErr != nil {
			return documentErr
		}
		var released []uuid.UUID
		if body != nil {
			released, err = prepareTemplatePostEdit(ctx, tx, state, &input, body, slots)
			if err != nil {
				return err
			}
		}
		for _, slot := range slots {
			if slot.input == nil && slot.role == PostDocumentContent && kind.PostContentProjection(state.Kind) == kind.ContentDocument {
				return invalidCarrier("document post requires a content document", domain.ErrInvalid)
			}
		}
		if err := s.writeUpdate(ctx, tx, state, input, slots); err != nil || body == nil {
			return err
		}
		if err := writeTemplatePostCarriers(ctx, tx, state, body); err != nil {
			return err
		}
		return tx.Posts().ReleasePostFiles(ctx, state.ID, released)
	})
}

func (s *PostService) writeUpdate(ctx context.Context, tx Transaction, state *PostWriteState, input UpdatePostInput, slots []postDocumentEdit) error {
	if err := s.normalizeEdit(ctx, tx, state, &input); err != nil {
		return err
	}
	if input.responseDocumentPolicy != nil && !slices.ContainsFunc(slots, func(slot postDocumentEdit) bool {
		return slot.role == PostDocumentResponseDefault
	}) {
		slots = append(slots, postDocumentEdit{role: PostDocumentResponseDefault, keep: input.responseDocumentPolicy})
	}
	id := state.ID
	admitted, declared, err := admitAttributes(ctx, tx.Attributes(), id, input.Facets)
	if err != nil {
		return err
	}
	for _, privilege := range declared {
		if !slices.Contains(state.Privileges, privilege) {
			return fmt.Errorf("%s on %s: %w", privilege, id, domain.ErrForbidden)
		}
	}
	if err := tx.Posts().Update(ctx, id, input); err != nil {
		return err
	}
	if err := tx.Attributes().WriteAttributes(ctx, id, ActorFrom(ctx).Effective, admitted); err != nil {
		return err
	}
	return s.editDocuments(ctx, tx, state, input, slots)
}

// editDocuments edits the content and the document slots, then tells search about a profile, tag or document change.
func (s *PostService) editDocuments(ctx context.Context, tx Transaction, state *PostWriteState, input UpdatePostInput, slots []postDocumentEdit) error {
	changed, err := s.editContent(ctx, tx, state, input.Content)
	if err != nil {
		return err
	}
	for _, slot := range slots {
		if s.Boot == nil || s.Boot.Documents == nil {
			return domain.ErrUnavailable
		}
		created, err := s.Boot.Documents.ReplacePostDocument(ctx, tx, state.ID, slot.role, slot.input, slot.keep)
		if err != nil {
			return err
		}
		if slot.keep == nil {
			changed = append(changed, created) // uuid.Nil for a cleared slot, which EntityChanged skips
		}
	}
	if err := tx.Stages().Touch(ctx, state.ID); err != nil || input.Profile == nil && input.Tags == nil && len(changed) == 0 {
		return err
	}
	return EntityChanged(ctx, tx, state.ID, changed...)
}

type postDocumentEdit struct {
	role  PostDocumentRole
	input *CreateDocumentInput
	keep  *PostDocumentPolicy
}

func takePostDocumentEdits(input *UpdatePostInput) ([]postDocumentEdit, error) {
	var edits []postDocumentEdit
	for _, slot := range []struct {
		role   PostDocumentRole
		fields *map[string]any
	}{{PostDocumentContent, &input.Content}, {PostDocumentResponseDefault, &input.ResponseDefaults}} {
		value, selected := (*slot.fields)["document"]
		if !selected {
			continue
		}
		edit := postDocumentEdit{role: slot.role}
		if value != nil {
			raw, err := json.Marshal(value)
			if err != nil {
				return nil, invalidCarrier("document", err)
			}
			var replacement struct {
				DisplayName, Handle *string
				DocType             string
				Blueprint           json.RawMessage
				Source              *uuid.UUID `json:"sourceDocument"`
				File                *uuid.UUID
			}
			if _, err := DecodeStrictJSON(raw, &replacement, "displayName", "handle", "docType", "blueprint", "sourceDocument", "file"); err != nil {
				return nil, invalidCarrier("document", err)
			}
			edit.input = &CreateDocumentInput{DisplayName: replacement.DisplayName, Handle: replacement.Handle,
				DocType: strings.ToLower(replacement.DocType), Blueprint: replacement.Blueprint, Source: replacement.Source, File: replacement.File}
		}
		remaining := maps.Clone(*slot.fields)
		delete(remaining, "document")
		if len(remaining) == 0 {
			remaining = nil
		}
		*slot.fields = remaining
		edits = append(edits, edit)
	}
	return edits, nil
}

func (s *PostService) normalizeEdit(ctx context.Context, tx Transaction, state *PostWriteState, input *UpdatePostInput) error {
	if state.Kind == "form_response" && input.Profile != nil && input.Profile.DisplayName != nil {
		return invalidCarrier("form response display name is generated", domain.ErrInvalid)
	}
	if input.Settings != nil {
		merged := make(map[string]any, len(state.Settings)+len(input.Settings))
		maps.Copy(merged, state.Settings)
		maps.Copy(merged, input.Settings)
		normalized, err := normalizePostJSON(s.Schemas, "post_kind", state.Kind, merged)
		if err != nil {
			return err
		}
		input.Settings = nil
		if err := json.Unmarshal(normalized, &input.Settings); err != nil {
			return err
		}
	}
	if input.ResponsePolicy != nil {
		if err := s.updatePostPolicy(ctx, tx.PostCreation(), state, input); err != nil {
			return err
		}
	}
	if input.ResponseDefaults != nil {
		raw, err := json.Marshal(input.ResponseDefaults)
		if err != nil {
			return domain.ErrInvalid
		}
		input.StoredDefaults, err = kind.NormalizePostResponseDefaults(s.Schemas, state.Kind, raw)
		if err != nil {
			return invalidCarrier("response defaults", err)
		}
	}
	return nil
}

func normalizePostJSON(schemas *kind.Schemas, namespace, name string, value map[string]any) (json.RawMessage, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, domain.ErrInvalid
	}
	raw, err = schemas.Normalize(namespace, name, raw)
	if err != nil {
		return nil, fmt.Errorf("%s/%s: %w: %w", namespace, name, domain.ErrInvalid, err)
	}
	return raw, nil
}

func postWriteState(ctx context.Context, tx Transaction, id uuid.UUID, privilege string) (*PostWriteState, error) {
	actor := ActorFrom(ctx)
	if actor.Anonymous || actor.Effective == uuid.Nil {
		return nil, domain.ErrForbidden
	}
	state, err := tx.Posts().State(ctx, actor.Effective, id)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(state.Privileges, "READ") {
		return nil, domain.ErrNotFound
	}
	if !slices.Contains(state.Privileges, privilege) {
		return nil, domain.ErrForbidden
	}
	return state, nil
}

type EventWrite struct {
	StartsAt *time.Time `json:"starts_at"`
	EndsAt   *time.Time `json:"ends_at"`
	StartsOn *string    `json:"starts_on"`
	EndsOn   *string    `json:"ends_on"`
	Timezone *string    `json:"timezone"`
	RollUp   *bool      `json:"roll_up"`
	AllDay   *bool      `json:"all_day"`
	Type     *string    `json:"type"`
	Location *string    `json:"location"`
}

func (e EventWrite) validate() error {
	isAllDay := e.StartsOn != nil
	if isAllDay == (e.StartsAt != nil) || e.AllDay != nil && *e.AllDay != isAllDay {
		return domain.ErrInvalid
	}
	if isAllDay {
		return e.validateDays()
	}
	if e.EndsOn != nil || e.Timezone == nil || *e.Timezone == "" || *e.Timezone == "Local" ||
		e.EndsAt != nil && e.EndsAt.Before(*e.StartsAt) {
		return domain.ErrInvalid
	}
	if _, err := time.LoadLocation(*e.Timezone); err != nil {
		return domain.ErrInvalid
	}
	return nil
}

func (e EventWrite) validateDays() error {
	if e.EndsAt != nil || e.Timezone != nil {
		return domain.ErrInvalid
	}
	first, err := time.Parse(time.DateOnly, *e.StartsOn)
	if err != nil {
		return domain.ErrInvalid
	}
	if e.EndsOn != nil {
		last, err := time.Parse(time.DateOnly, *e.EndsOn)
		if err != nil || last.Before(first) {
			return domain.ErrInvalid
		}
	}
	return nil
}

func (s *PostService) SetEvent(ctx context.Context, id uuid.UUID, in EventWrite) error {
	if err := in.validate(); err != nil {
		return err
	}
	return s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		state, err := postWriteState(ctx, tx, id, "UPDATE")
		if err != nil {
			return err
		}
		if state.Kind != "event" {
			return domain.ErrInvalid
		}
		if err := tx.Posts().Event(ctx, id, in); err != nil {
			return err
		}
		if err := tx.Stages().Touch(ctx, id); err != nil || in.Type == nil && in.Location == nil {
			return err
		}
		return EntityChanged(ctx, tx, id)
	})
}

func (s *PostService) updatePostPolicy(ctx context.Context, r PostCreationRepository, state *PostWriteState, input *UpdatePostInput) error {
	policy := input.ResponsePolicy
	if !input.ReplaceResponse {
		policy = nil
		if err := json.Unmarshal(state.ResponsePolicy, &policy); err != nil {
			return err
		}
		if allowed, supplied := input.ResponsePolicy["allowed_document_types"]; supplied && !samePolicyTypes(allowed, policy["allowed_document_types"]) {
			return domain.ErrInvalid
		}
		maps.Copy(policy, input.ResponsePolicy)
	}
	raw, err := normalizePostJSON(s.Schemas, "entity_type", "post.response_policy", policy)
	if err != nil {
		return err
	}
	audience, stored, err := splitResponseAudience(state.Kind, raw)
	if err != nil {
		return err
	}
	if input.ReplaceResponse && kind.PostContentProjection(state.Kind) == kind.ContentForm && audience == nil {
		return invalidCarrier("form reader audience", domain.ErrInvalid)
	}
	input.ResponsePolicy = nil
	if err := json.Unmarshal(stored, &input.ResponsePolicy); err != nil {
		return err
	}
	if input.ReplaceResponse && kind.PostContentProjection(state.ResponseKind) == kind.ContentDocument {
		input.responseDocumentPolicy = &PostDocumentPolicy{ResponseKind: input.ResponseKind}
		if err := json.Unmarshal(stored, input.responseDocumentPolicy); err != nil {
			return err
		}
	}
	if audience == nil {
		return nil
	}
	return r.ReaderAudience(ctx, state.ID, *audience)
}

func samePolicyTypes(before, after any) bool {
	left, leftErr := json.Marshal(before)
	right, rightErr := json.Marshal(after)
	return leftErr == nil && rightErr == nil && bytes.Equal(left, right)
}

func (s *PostService) editContent(ctx context.Context, tx Transaction, state *PostWriteState, input map[string]any) ([]uuid.UUID, error) {
	if len(input) == 0 {
		return nil, nil
	}
	if clearing, _ := input["clearFraming"].(bool); clearing && len(input) == 1 {
		if state.ParentType != "space" || !kind.PostFramingCanClear(state.Kind) {
			return nil, domain.ErrInvalid
		}
		files, err := clearPostCarriers(ctx, tx, state.ID, PostCarrierChanges{Framing: true})
		if err != nil {
			return nil, err
		}
		return []uuid.UUID{state.ID}, tx.Posts().ReleasePostFiles(ctx, state.ID, files)
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return nil, domain.ErrInvalid
	}
	if err := s.EditSchemas.Validate("post_edit", state.Kind, raw); err != nil {
		return nil, invalidCarrier("content", err)
	}
	decl, err := tx.PostCreation().Kind(ctx, AuthorizationEntityKind(state.Kind))
	if err != nil {
		return nil, err
	}
	var options struct {
		Content struct {
			Role      string
			ChoiceSet string `json:"choice_set"`
		}
	}
	if err := json.Unmarshal(decl.Options, &options); err != nil {
		return nil, err
	}
	edited, err := kind.Post(state.Kind).Validate(ctx, kind.ValidateInput{Operation: kind.OperationUpdate,
		Current: &kind.Node{ID: state.ID, ParentID: state.Parent, Kind: state.Kind}, Edit: &kind.PostEdit{Content: raw}})
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(edited.Edit.Content, &input); err != nil {
		return nil, err
	}
	if options.Content.Role != "" {
		return nil, tx.Posts().EditContent(ctx, state.ID, options.Content.Role, input)
	}
	if options.Content.ChoiceSet == "core.poll_option" {
		return nil, editPollQuestion(ctx, tx, state, input)
	}
	return nil, domain.ErrInvalid
}

func clearPostCarriers(ctx context.Context, tx Transaction, id uuid.UUID, changes PostCarrierChanges) ([]uuid.UUID, error) {
	posts := tx.Posts()
	if changes.Framing {
		// Imported framing documents are discovered by their slot, even if the post kind disagrees.
		docs, err := posts.PostFramingDocuments(ctx, id)
		if err != nil {
			return nil, err
		}
		if err := retireDocuments(ctx, tx, docs, RemoveDocument); err != nil {
			return nil, err
		}
	}
	return posts.ClearPostCarriers(ctx, id, changes)
}

func editPollQuestion(ctx context.Context, tx Transaction, state *PostWriteState, input map[string]any) error {
	id := state.ID
	r := tx.Stages()
	set, stored, err := r.PollSet(ctx, id)
	if err != nil {
		return err
	}
	var settings map[string]any
	if err := json.Unmarshal(stored, &settings); err != nil {
		return err
	}
	before, _ := settings["question"].(string)
	question, _ := input["question"].(string)
	if before == question {
		return nil
	}
	maps.Copy(settings, input)
	output, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	if err := r.SaveChoiceSettings(ctx, set, output); err != nil {
		return err
	}
	if state.Authoring {
		return postChanged(ctx, tx, id)
	}
	return postPollNotice(ctx, tx, id, pollEditedFact, nil, false)
}
