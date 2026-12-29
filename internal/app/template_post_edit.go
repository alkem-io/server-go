package app

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

type templateResponseEdit struct {
	Kind   *string
	Policy map[string]any
}

type templatePostEdit struct {
	Kind, BoardFraming string
	Responses          *templateResponseEdit
	Poll               *postBlueprintChoiceSet
	CTA                *LinkInput
	Gallery            []templateGalleryFile
	Links              []LinkInput
}

type templateGalleryFile struct {
	File        uuid.UUID
	DisplayName *string
	Alt         *string
	AspectRatio *float64
}

func takeTemplatePostEdit(content map[string]any) (*templatePostEdit, error) {
	value, supplied := content["templateBody"]
	if !supplied {
		return nil, nil
	}
	delete(content, "templateBody")
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, domain.ErrInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var edit *templatePostEdit
	if err := decoder.Decode(&edit); err != nil || edit == nil {
		return nil, domain.ErrInvalid
	}
	return edit, nil
}

func prepareTemplatePostEdit(ctx context.Context, tx Transaction, state *PostWriteState, input *UpdatePostInput, body *templatePostEdit, slots []postDocumentEdit) ([]uuid.UUID, error) {
	if !state.Authoring {
		if body.BoardFraming != "" {
			return nil, errPostImmutableResponses
		}
		return nil, domain.ErrInvalid
	}
	target := cmp.Or(body.Kind, state.Kind)
	if kind.PostOwnsColumns(target) != kind.PostOwnsColumns(state.Kind) || body.BoardFraming != "" && target != "task_board" {
		return nil, domain.ErrInvalid
	}
	previousFraming := cmp.Or(state.BoardFraming, state.Kind)
	targetFraming := cmp.Or(body.BoardFraming, state.BoardFraming, target)
	framing, matches := kind.PostTemplateFraming(targetFraming, body.Poll != nil, body.Gallery != nil, body.CTA != nil)
	if !matches {
		return nil, domain.ErrInvalid
	}
	if body.Responses != nil {
		if err := body.Responses.apply(state, input); err != nil {
			return nil, err
		}
	}
	changes := PostCarrierChanges{Framing: targetFraming != previousFraming, Poll: body.Poll != nil, Gallery: body.Gallery != nil, Links: body.Links != nil, CTA: body.CTA != nil}
	if changes.Framing {
		if err := validateTemplateFraming(ctx, tx.PostCreation(), state, input, body, slots, previousFraming, targetFraming, framing); err != nil {
			return nil, err
		}
		if kind.PostOwnsColumns(target) {
			input.BoardFraming, state.BoardFraming = targetFraming, targetFraming
		} else {
			input.ContentKind, state.Kind = target, target
		}
		state.Settings = nil
		if input.Settings == nil {
			input.Settings = map[string]any{}
		}
	}
	if changes == (PostCarrierChanges{}) {
		return nil, nil
	}
	return clearPostCarriers(ctx, tx, state.ID, changes)
}

func validateTemplateFraming(ctx context.Context, posts PostCreationRepository, state *PostWriteState, input *UpdatePostInput, body *templatePostEdit, slots []postDocumentEdit, previous, target string, framing kind.TemplateFraming) error {
	declared, err := posts.Kind(ctx, AuthorizationEntityKind(target))
	if err != nil {
		return err
	}
	if declared.Role == "response" || !framing.Replaceable {
		return domain.ErrInvalid
	}
	provided := [...]struct{ required, present bool }{
		{framing.Poll, body.Poll != nil},
		{framing.CTA, body.CTA != nil},
		{framing.Document, slices.ContainsFunc(slots, func(slot postDocumentEdit) bool {
			return slot.role == PostDocumentContent && slot.input != nil
		})},
	}
	for _, carrier := range provided {
		if carrier.required && !carrier.present {
			return domain.ErrInvalid
		}
	}
	switch {
	case previous == "form":
		if err := posts.ReaderAudience(ctx, state.ID, ""); err != nil {
			return err
		}
		state.ResponsePolicy = PostOrdinarySettings(previous, state.ResponsePolicy)
		state.ResponseDefaults = PostOrdinarySettings(previous, state.ResponseDefaults)
		if input.ResponsePolicy == nil {
			input.ResponsePolicy = map[string]any{}
		}
		if input.ResponseDefaults == nil {
			return json.Unmarshal(state.ResponseDefaults, &input.ResponseDefaults)
		}
	case target == "form":
		if input.ResponseDefaults == nil || input.ResponsePolicy == nil {
			return domain.ErrInvalid
		}
		state.ResponsePolicy = wrapPostOrdinarySettings(state.ResponsePolicy)
		state.ResponseDefaults = wrapPostOrdinarySettings(state.ResponseDefaults)
	}
	return nil
}

func wrapPostOrdinarySettings(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	wrapped, _ := json.Marshal(map[string]json.RawMessage{"ordinary": raw})
	return wrapped
}

func (edit templateResponseEdit) apply(state *PostWriteState, input *UpdatePostInput) error {
	if input.ResponsePolicy != nil || edit.Policy == nil {
		return domain.ErrInvalid
	}
	if allowed := state.AllowedResponseTypes; edit.Policy["allowed_response_types"] == nil && len(allowed) != 0 {
		family := PostResponseKind(state.Kind, allowed)
		framing := cmp.Or(state.BoardFraming, state.Kind)
		office, err := responseDocumentTypes(PostOrdinarySettings(framing, state.ResponsePolicy))
		types := postLegacyDocumentTypes(allowed, office)
		for i, doc := range types {
			types[i] = postDocumentResponseType(doc)
		}
		legacy, decodeErr := compatibleResponseTypes(state.Kind, nil, &family, types)
		if err != nil || decodeErr != nil || !slices.Equal(legacy, allowed) {
			return errPostImmutableResponses
		}
	}
	input.legacyResponseKind = edit.Kind
	input.ResponsePolicy, input.replaceResponse = edit.Policy, true
	return nil
}

func writeTemplatePostCarriers(ctx context.Context, tx Transaction, state *PostWriteState, body *templatePostEdit) error {
	if poll := body.Poll; poll != nil {
		if len(poll.Values) < kind.PollMinOptions {
			return domain.ErrInvalid
		}
		if err := validatePollBlueprint(tx.PostCreation().Schemas(), *poll); err != nil {
			return err
		}
		if _, err := tx.Graph().Choices(ctx, state.ID, ActorFrom(ctx).Effective, "poll_option", poll.Settings, poll.Values); err != nil {
			return err
		}
	}
	links := make([]LinkInput, 0, len(body.Links)+1)
	if body.CTA != nil {
		link := *body.CTA
		link.ID, link.Owner, link.Role = nil, state.ID, "cta"
		links = append(links, link)
	}
	for i, link := range body.Links {
		link.ID, link.Owner, link.Role, link.SortOrder = nil, state.ID, "reference", new(i)
		links = append(links, link)
	}
	if err := tx.Graph().ActorWrites().UpsertLinks(ctx, state.ID, links...); err != nil {
		return err
	}
	if body.Gallery != nil {
		sources := make([]uuid.UUID, len(body.Gallery))
		files := make([]PostBlueprintFile, len(sources))
		for i, file := range body.Gallery {
			sources[i] = file.File
			files[i] = PostBlueprintFile{Role: "gallery", DisplayName: file.DisplayName, Alt: file.Alt,
				SortOrder: new(i), AspectRatio: file.AspectRatio}
		}
		return tx.PostCreation().AttachFiles(ctx, state.ID, sources, files, false)
	}
	return nil
}
