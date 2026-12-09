package resolver

import (
	"cmp"
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *mutationResolver) AddClassification(ctx context.Context, space, template uuid.UUID, label *string) (*model.BlueprintResult, error) {
	if err := mounted(r.Svc.TemplateWrites); err != nil {
		return nil, err
	}
	id, err := r.Svc.TemplateWrites.AddClassification(ctx, space, template, label)
	if err != nil {
		return nil, err
	}
	return r.blueprintResult(ctx, &app.CopyResult{Root: id})
}

func (r *mutationResolver) UpdateClassification(ctx context.Context, id uuid.UUID, label *string, settings any, selected []uuid.UUID) (*model.Space, error) {
	if err := mounted(r.Svc.TemplateWrites); err != nil {
		return nil, err
	}
	var patch json.RawMessage
	if settings != nil {
		raw, err := json.Marshal(settings)
		if err != nil {
			return nil, domain.ErrInvalid
		}
		patch = raw
	}
	space, err := r.Svc.TemplateWrites.UpdateClassification(ctx, id, label, patch, selected)
	if err != nil {
		return nil, err
	}
	return r.rereadSpace(ctx, space)
}

func (r *mutationResolver) RemoveClassification(ctx context.Context, id uuid.UUID) (*model.Space, error) {
	if err := mounted(r.Svc.TemplateWrites); err != nil {
		return nil, err
	}
	space, err := r.Svc.TemplateWrites.RemoveClassification(ctx, id)
	if err != nil {
		return nil, err
	}
	return r.rereadSpace(ctx, space)
}

func bootClassifications(header *app.NodeHeader) []model.Classification {
	result := []model.Classification{}
	if !header.CanReadField("classifications") {
		return result
	}
	for _, facet := range header.Details.Meta.ChoiceSets("core", "classification") {
		view := classificationView(facet.ChoiceSet, len(facet.Selected))
		if len(facet.Selected) != 0 {
			byID := make(map[uuid.UUID]model.Choice, len(view.Values))
			for _, value := range view.Values {
				byID[value.ID] = value
			}
			for _, id := range facet.Selected {
				if value, ok := byID[*id]; ok {
					view.Selected = append(view.Selected, value)
				}
			}
		}
		result = append(result, view)
	}
	return result
}

// classificationView maps a folded classification choice set: its label, settings (selection and max give the
// cardinality) and ordered values; the caller fills selected.
func classificationView(set *app.MetaChoiceSetRef, selected int) model.Classification {
	view := model.Classification{ID: *set.ID, EntityType: "choice_set", Label: cmp.Or(set.DisplayLabel, set.InstanceName),
		Settings: set.Settings, Values: make([]model.Choice, 0, len(set.Values)), Selected: make([]model.Choice, 0, selected)}
	for _, choice := range set.Values {
		view.Values = append(view.Values, bootClassificationChoice(choice))
	}
	return view
}

func bootClassificationChoice(choice app.MetaChoice) model.Choice {
	return model.Choice{ID: *choice.ID, Value: *choice.Value, Description: choice.Description,
		SortOrder: *choice.SortOrder, Settings: choice.Settings}
}

func (r *mutationResolver) CreateTemplate(ctx context.Context, scope uuid.UUID, kind model.TemplateKind, source *uuid.UUID, recursive *bool, init *model.TemplateInitInput, about *model.UpdateAboutInput, handle *string) (*model.BlueprintResult, error) {
	if err := mounted(r.Svc.TemplateWrites); err != nil {
		return nil, err
	}
	if source != nil && init != nil {
		return nil, &app.ValidationError{Message: "source, init: a template is captured or initialised, not both", Cause: app.ErrValidation}
	}
	in, err := templateMetadata(about, init)
	if err != nil {
		return nil, err
	}
	templateKind := app.AuthorizationEntityKind(templateKinds(kind)[0])
	if source != nil {
		result, err := r.Svc.TemplateWrites.CaptureTemplate(ctx, app.CaptureInput{Scope: scope, Kind: templateKind, Source: *source,
			Recursive: recursive == nil || *recursive, Handle: handle, Metadata: in})
		if err != nil {
			return nil, err
		}
		return r.blueprintResult(ctx, result)
	}
	id, err := r.Svc.TemplateWrites.CreateTemplate(ctx, scope, templateKind, handle, in)
	if err != nil {
		return nil, err
	}
	return r.blueprintResult(ctx, &app.CopyResult{Root: id})
}

func (r *mutationResolver) UpdateTemplate(ctx context.Context, input model.UpdateTemplateInput) (*model.BlueprintResult, error) {
	if err := mounted(r.Svc.TemplateWrites); err != nil {
		return nil, err
	}
	if input.Source != nil && input.Init != nil {
		return nil, &app.ValidationError{Message: "source, init: a template is captured or initialised, not both", Cause: app.ErrValidation}
	}
	in, err := templateMetadata(input.About, input.Init)
	if err != nil {
		return nil, err
	}
	in.ID, in.Tags = input.ID, input.Tags
	if input.Settings != nil {
		if in.Settings, err = json.Marshal(input.Settings); err != nil {
			return nil, domain.ErrInvalid
		}
	}
	if input.Source != nil {
		result, err := r.Svc.TemplateWrites.CaptureTemplate(ctx, app.CaptureInput{Scope: input.ID, Source: *input.Source,
			Refresh: true, Recursive: input.Recursive == nil || *input.Recursive, Metadata: in})
		if err != nil {
			return nil, err
		}
		return r.blueprintResult(ctx, result)
	}
	if err := r.Svc.TemplateWrites.UpdateTemplateMetadata(ctx, in); err != nil {
		return nil, err
	}
	return r.blueprintResult(ctx, &app.CopyResult{Root: input.ID})
}

func templateMetadata(about *model.UpdateAboutInput, init *model.TemplateInitInput) (in app.TemplateMetadataUpdate, err error) {
	if in.Profile, err = profilePatch(about); err != nil {
		return in, err
	}
	if in.Facets, err = aboutFacets(about); err != nil {
		return in, err
	}
	if init == nil {
		return in, nil
	}
	in.Init = &app.TemplateInit{}
	if section := init.Section; section != nil {
		in.Init.Section = &app.TemplateSectionInit{}
		if in.Init.Section.Value, err = json.Marshal(section.Value); err != nil {
			return in, domain.ErrInvalid
		}
		for _, l := range section.Links {
			in.Init.Section.Links = append(in.Init.Section.Links, app.LinkInput{URI: l.URI, Title: l.Title, Description: l.Description, File: l.File})
		}
	}
	if choices := init.ChoiceSet; choices != nil {
		in.Init.ChoiceSet = &app.TemplateChoiceSetInit{}
		if choices.Settings != nil {
			if in.Init.ChoiceSet.Settings, err = json.Marshal(choices.Settings); err != nil {
				return in, domain.ErrInvalid
			}
		}
		for _, choice := range choices.Values {
			in.Init.ChoiceSet.Values = append(in.Init.ChoiceSet.Values, app.ChoiceInput{Key: choice.Key, Value: choice.Value, Description: choice.Description})
		}
	}
	return in, nil
}

func (r *mutationResolver) ApplyTemplate(ctx context.Context, target, template uuid.UUID, mode string) (*model.BlueprintResult, error) {
	if err := mounted(r.Svc.TemplateWrites); err != nil {
		return nil, err
	}
	result, err := r.Svc.TemplateWrites.ApplyTemplate(ctx, target, template, mode)
	if err != nil {
		return nil, err
	}
	return r.blueprintResult(ctx, result)
}

func (r *mutationResolver) DeleteTemplate(ctx context.Context, id uuid.UUID) (*model.DeleteResult, error) {
	parent, err := r.Svc.SpaceCreate.RetireCatalogue(ctx, id, true)
	if err != nil {
		return nil, err
	}
	return r.deleteResult(ctx, id, parent)
}
