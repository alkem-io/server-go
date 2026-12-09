package model

import (
	"slices"

	"github.com/alkem-io/server-go/internal/app"
)

type About struct {
	DisplayName *string      `json:"displayName,omitempty"`
	Tagline     *string      `json:"tagline,omitempty"`
	Description *string      `json:"description,omitempty"`
	Location    any          `json:"location,omitempty"`
	FacetValues []AboutFacet `json:"facets"`
}

func (a *About) Facets(namespace *string, names []string) []AboutFacet {
	if namespace == nil && names == nil {
		return a.FacetValues
	}
	filter := app.FacetFilter{Namespace: namespace, Names: names}
	excluded := func(f AboutFacet) bool { return !filter.Matches(f.Namespace, f.Name) }
	if !slices.ContainsFunc(a.FacetValues, excluded) {
		return a.FacetValues
	}
	return slices.DeleteFunc(slices.Clone(a.FacetValues), excluded)
}
