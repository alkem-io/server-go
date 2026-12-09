package resolver

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *mutationResolver) UpdateSpace(ctx context.Context, id uuid.UUID, about *model.UpdateAboutInput, handle *string, tags []string, guidelines, settings, applicationForm any, listed *bool, searchVisibility *model.SearchVisibility) (*model.Space, error) {
	in := app.UpdateSpaceInput{ID: id, Handle: handle, Tags: tags, Listed: listed}
	if searchVisibility != nil {
		visibility := string(*searchVisibility)
		in.SearchVisibility = &visibility
	}
	var err error
	if in.Profile, err = profilePatch(about); err != nil {
		return nil, err
	}
	if in.Facets, err = aboutFacets(about); err != nil {
		return nil, err
	}
	for _, field := range []struct {
		value  any
		target *json.RawMessage
	}{{guidelines, &in.Guidelines}, {settings, &in.Settings}, {applicationForm, &in.ApplicationForm}} {
		if field.value != nil {
			if *field.target, err = json.Marshal(field.value); err != nil {
				return nil, domain.ErrInvalid
			}
		}
	}
	if err := r.Svc.SpaceWrites.UpdateSpace(ctx, in); err != nil {
		return nil, err
	}
	return r.rereadSpace(ctx, id)
}

func (r *mutationResolver) ReorderSubspaces(ctx context.Context, input model.ReorderInput) (*model.Space, error) {
	if err := r.Svc.SpaceWrites.ReorderSubspaces(ctx, input.Parent, input.Ids); err != nil {
		return nil, err
	}
	return r.rereadSpace(ctx, input.Parent)
}

func (r *mutationResolver) PinSubspace(ctx context.Context, id uuid.UUID, pinned bool) (*model.Space, error) {
	if err := r.Svc.SpaceWrites.PinSubspace(ctx, id, pinned); err != nil {
		return nil, err
	}
	return r.rereadSpace(ctx, id)
}

// SetTemplateDefault answers the scope's defaults through the templateDefaults read.
func (r *mutationResolver) SetTemplateDefault(ctx context.Context, scope uuid.UUID, slot string, stage, template *uuid.UUID) ([]model.TemplateDefault, error) {
	if err := r.Svc.SpaceWrites.SetTemplateDefault(ctx, scope, slot, stage, template); err != nil {
		return nil, err
	}
	return (&queryResolver{r.Resolver}).TemplateDefaults(ctx, scope)
}

func (r *mutationResolver) SetSpaceAudience(ctx context.Context, id uuid.UUID, audience model.Audience) (*model.Space, error) {
	if err := r.Svc.SpaceWrites.SetSpaceAudience(ctx, id, string(audience)); err != nil {
		return nil, err
	}
	return r.rereadSpace(ctx, id)
}

func (r *mutationResolver) SetReferences(ctx context.Context, owner uuid.UUID, role string, targets []uuid.UUID) (model.Node, error) {
	if err := r.Svc.References.SetReferences(ctx, owner, role, targets); err != nil {
		return nil, err
	}
	return r.rereadNode(ctx, owner)
}

func (r *mutationResolver) rereadSpace(ctx context.Context, id uuid.UUID) (*model.Space, error) {
	return reread(ctx, r.Svc, id, func(n *app.NodeHeader, headers map[uuid.UUID]*app.NodeHeader) (*model.Space, error) {
		node, err := bootNode(n, headers)
		if err != nil {
			return nil, err
		}
		space, ok := node.(*model.Space)
		if !ok {
			return nil, fmt.Errorf("node %s is not a space: %w", id, domain.ErrNotFound)
		}
		return space, nil
	})
}

// profilePatch is an About edit's profile part.
func profilePatch(about *model.UpdateAboutInput) (*app.ProfilePatch, error) {
	if about == nil {
		return nil, nil
	}
	patch := &app.ProfilePatch{DisplayName: about.DisplayName, Tagline: about.Tagline, Description: about.Description}
	if about.Location != nil {
		location, err := json.Marshal(about.Location)
		if err != nil {
			return nil, err
		}
		patch.Location = location
	}
	return patch, nil
}

// aboutFacets are an About edit's facets: attribute values of the About's owner, admitted by their rows.
func aboutFacets(about *model.UpdateAboutInput) ([]app.AttributeInput, error) {
	if about == nil {
		return nil, nil
	}
	facets := make([]app.AttributeInput, 0, len(about.Facets))
	for _, facet := range about.Facets {
		value, err := json.Marshal(facet.Value)
		if err != nil {
			return nil, domain.ErrInvalid
		}
		facets = append(facets, app.AttributeInput{Namespace: facet.Namespace, Name: facet.Name, Value: value})
	}
	return facets, nil
}

func (r *mutationResolver) SetSpaceStatus(ctx context.Context, id uuid.UUID, event string) (*model.Space, error) {
	if err := r.Svc.SpaceWrites.SetSpaceStatus(ctx, id, event); err != nil {
		return nil, err
	}
	return r.rereadSpace(ctx, id)
}
