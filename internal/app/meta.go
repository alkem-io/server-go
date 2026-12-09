package app

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// Meta is an entity's ReadMeta: its obligatory profile (displayName,
// tagline, description, location by its declared leaves) and every extension its type configures, each where the reader's
// tiers hold it, typed by the type's declarations; nil when not requested.
type Meta struct {
	DisplayName *string
	Tagline     *string
	Description *string
	Location    any
	Facets      []MetaFacet
	Links       []ActorLink
}

// MetaFacet is one extension: namespace = its path's first level, name = the rest, value = its typed value (nil = null).
type MetaFacet struct {
	Namespace, Name string
	Value           any
}

// MetaChoiceSet is the folded value of a choice-set facet. The instance name
// and display label are also available to typed field projections.
type MetaChoiceSet struct {
	ChoiceSet *MetaChoiceSetRef `json:"choiceSet"`
	Selected  []*uuid.UUID      `json:"selected"`
	Order     int               `json:"-"`
}

type MetaChoiceSetRef struct {
	ID           *uuid.UUID      `json:"id"`
	Namespace    *string         `json:"namespace"`
	Name         *string         `json:"name"`
	Mode         *string         `json:"mode"`
	Settings     json.RawMessage `json:"settings"`
	Values       []MetaChoice    `json:"values"`
	InstanceName string          `json:"-"`
	DisplayLabel string          `json:"-"`
}

type MetaChoice struct {
	ID          *uuid.UUID      `json:"id"`
	Value       *string         `json:"value"`
	Description *string         `json:"description"`
	SortOrder   *int            `json:"sortOrder"`
	Settings    json.RawMessage `json:"settings"`
}

// Facet returns an already-folded extension by its declared path.
func (m *Meta) Facet(namespace, name string) any {
	if m != nil {
		for _, facet := range m.Facets {
			if facet.Namespace == namespace && facet.Name == name {
				return facet.Value
			}
		}
	}
	return nil
}

// ChoiceSets returns the typed values of a folded choice-set facet.
func (m *Meta) ChoiceSets(namespace, name string) []MetaChoiceSet {
	if value, ok := m.Facet(namespace, name).(*[]MetaChoiceSet); ok && value != nil {
		return *value
	}
	return nil
}

// FacetFilter selects public facet paths. A nil Names is unrestricted; an empty list selects none.
type FacetFilter struct {
	Namespace *string
	Names     []string
}

func (f FacetFilter) Matches(namespace, name string) bool {
	return (f.Namespace == nil || *f.Namespace == namespace) && (f.Names == nil || slices.Contains(f.Names, name))
}

// FacetFilters is the union of the selections for one projection. No filters means every configured facet.
type FacetFilters []FacetFilter

func (filters FacetFilters) Matches(namespace, name string) bool {
	return len(filters) == 0 || slices.ContainsFunc(filters, func(f FacetFilter) bool { return f.Matches(namespace, name) })
}

// ReadMeta reads the meta of the given entities by id, through the one header statement and its one scan: an actor among
// them (a user, an organization) is read as its actor face, as the tree reads it.
func (s *SubtreeService) ReadMeta(ctx context.Context, ids []uuid.UUID, fields []string, filters ...FacetFilter) (map[uuid.UUID]*Meta, error) {
	if len(ids) == 0 {
		return map[uuid.UUID]*Meta{}, nil
	}
	if len(ids) > SpacesPageSize {
		return nil, domain.ErrInvalid
	}
	about := append([]string{"about"}, fields...)
	page, err := s.Page(ctx, SubtreeQuery{MetaOnly: true, IDs: ids, Actors: ids, Selection: SpaceSelection{Fields: about, ActorFields: about, Facets: filters, ActorFacets: filters, Can: []string{}}}, len(ids), nil)
	if err != nil || page == nil {
		return nil, err
	}
	meta := make(map[uuid.UUID]*Meta, len(ids))
	for _, id := range ids {
		if h := page.Headers[id]; h != nil && h.FaceVisible() && h.Details.Meta != nil {
			meta[id] = h.Details.Meta
		}
	}
	return meta, nil
}
