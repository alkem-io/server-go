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
	Kind      string
	Responses *templateResponseEdit
	Poll      *postBlueprintChoiceSet
	CTA       *LinkInput
	Gallery   []templateGalleryFile
	Links     []LinkInput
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
		return nil, domain.ErrInvalid
	}
	target := cmp.Or(body.Kind, state.Kind)
	framing, matches := kind.PostTemplateFraming(target, body.Poll != nil, body.Gallery != nil, body.CTA != nil)
	if !matches {
		return nil, domain.ErrInvalid
	}
	changes := PostCarrierChanges{Framing: target != state.Kind, Poll: body.Poll != nil, Gallery: body.Gallery != nil, Links: body.Links != nil, CTA: body.CTA != nil}
	if changes.Framing {
		if err := validateTemplateFraming(ctx, tx, state, body, slots, framing); err != nil {
			return nil, err
		}
		if kind.PostContentProjection(state.Kind) == kind.ContentForm {
			if err := tx.PostCreation().ReaderAudience(ctx, state.ID, ""); err != nil {
				return nil, err
			}
		}
		input.ContentKind, state.Kind, state.Settings = target, target, nil
	}
	if body.Responses != nil {
		if err := body.Responses.apply(state, input); err != nil {
			return nil, err
		}
	}
	if changes == (PostCarrierChanges{}) {
		return nil, nil
	}
	return clearPostCarriers(ctx, tx, state.ID, changes)
}

func validateTemplateFraming(ctx context.Context, tx Transaction, state *PostWriteState, body *templatePostEdit, slots []postDocumentEdit, framing kind.TemplateFraming) error {
	declared, err := tx.PostCreation().Kind(ctx, AuthorizationEntityKind(body.Kind))
	if err != nil {
		return err
	}
	if declared.Role == "response" || !framing.Replaceable {
		return domain.ErrInvalid
	}
	if (framing.Poll && body.Poll == nil) || (framing.CTA && body.CTA == nil) ||
		(framing.Document && !slices.ContainsFunc(slots, func(slot postDocumentEdit) bool {
			return slot.role == PostDocumentContent && slot.input != nil
		})) {
		return domain.ErrInvalid
	}
	if kind.PostFixedResponse(state.Kind) != kind.PostFixedResponse(body.Kind) && body.Responses == nil {
		return domain.ErrInvalid
	}
	return nil
}

func (edit templateResponseEdit) apply(state *PostWriteState, input *UpdatePostInput) error {
	if input.ResponsePolicy != nil || edit.Policy == nil {
		return domain.ErrInvalid
	}
	if !kind.TemplateResponseAllowed(state.Kind, edit.Kind) {
		return domain.ErrInvalid
	}
	if edit.Kind != nil {
		input.ResponseKind = *edit.Kind
	}
	input.ChangeResponseKind = input.ResponseKind != state.ResponseKind
	input.ResponsePolicy, input.ReplaceResponse = edit.Policy, true
	if input.ResponseDefaults == nil && (input.ContentKind != "" || kind.PostContentProjection(state.Kind) != kind.ContentForm) {
		input.ResponseDefaults = map[string]any{}
	}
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
