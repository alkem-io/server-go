package resolver

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"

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

func (r *mutationResolver) CreateTemplate(ctx context.Context, scope uuid.UUID, kind model.TemplateKind, source *uuid.UUID, recursive *bool, blueprint any, init *model.TemplateInitInput, about *model.UpdateAboutInput, settings any, handle *string) (*model.BlueprintResult, error) {
	if err := mounted(r.Svc.TemplateWrites); err != nil {
		return nil, err
	}
	if !templateBodyInputs(source, blueprint, init, true) {
		return nil, &app.ValidationError{Message: "supply exactly one of source, blueprint or init", Cause: app.ErrValidation}
	}
	in, err := templateMetadata(about, init, blueprint, settings)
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
	result, err := r.Svc.TemplateWrites.CreateTemplate(ctx, scope, templateKind, handle, in)
	if err != nil {
		return nil, err
	}
	return r.blueprintResult(ctx, result)
}

func (r *mutationResolver) UpdateTemplate(ctx context.Context, input model.UpdateTemplateInput) (*model.BlueprintResult, error) {
	if err := mounted(r.Svc.TemplateWrites); err != nil {
		return nil, err
	}
	if !templateBodyInputs(input.Source, input.Blueprint, input.Init, false) {
		return nil, &app.ValidationError{Message: "supply at most one of source, blueprint or init", Cause: app.ErrValidation}
	}
	in, err := templateMetadata(input.About, input.Init, input.Blueprint, input.Settings)
	if err != nil {
		return nil, err
	}
	in.ID, in.Tags = input.ID, input.Tags
	if input.Source != nil {
		result, err := r.Svc.TemplateWrites.CaptureTemplate(ctx, app.CaptureInput{Scope: input.ID, Source: *input.Source,
			Refresh: true, Recursive: input.Recursive == nil || *input.Recursive, Metadata: in})
		if err != nil {
			return nil, err
		}
		return r.blueprintResult(ctx, result)
	}
	result, err := r.Svc.TemplateWrites.UpdateTemplateMetadata(ctx, in)
	if err != nil {
		return nil, err
	}
	return r.blueprintResult(ctx, result)
}

func templateBodyInputs(source *uuid.UUID, blueprint any, init *model.TemplateInitInput, required bool) bool {
	n := 0
	for _, present := range []bool{source != nil, blueprint != nil, init != nil} {
		if present {
			n++
		}
	}
	return n == 1 || n == 0 && !required
}

func templateMetadata(about *model.UpdateAboutInput, init *model.TemplateInitInput, blueprint, settings any) (in app.TemplateMetadataUpdate, err error) {
	if in.Blueprint, err = optionalTemplateJSON(blueprint); err != nil {
		return in, err
	}
	if in.Settings, err = optionalTemplateJSON(settings); err != nil {
		return in, err
	}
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
	if init.Document != nil {
		in.Init.Document, err = templateDocumentInit(init.Document)
		if err != nil {
			return in, err
		}
	}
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
		if in.Init.ChoiceSet.Settings, err = optionalTemplateJSON(choices.Settings); err != nil {
			return in, err
		}
		for _, choice := range choices.Values {
			in.Init.ChoiceSet.Values = append(in.Init.ChoiceSet.Values, app.ChoiceInput{Key: choice.Key, Value: choice.Value, Description: choice.Description})
		}
	}
	return in, nil
}

func optionalTemplateJSON(value any) (json.RawMessage, error) {
	if value == nil {
		return nil, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, domain.ErrInvalid
	}
	return raw, nil
}

func templateDocumentInit(input *model.TemplateDocumentInitInput) (*app.CreateDocumentInput, error) {
	doc := &app.CreateDocumentInput{DisplayName: input.DisplayName, Handle: input.Handle, DocType: strings.ToLower(string(input.DocType)),
		Role: "standalone", Source: input.SourceDocument, File: input.File}
	if *cmp.Or(input.Draft, new(false)) || *cmp.Or(input.Role, new(model.DocRoleStandalone)) != model.DocRoleStandalone {
		return nil, domain.ErrInvalid
	}
	var err error
	doc.Blueprint, err = optionalTemplateJSON(input.Blueprint)
	return doc, err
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
