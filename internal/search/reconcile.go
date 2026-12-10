package search

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	searchadapter "github.com/alkem-io/server-go/internal/adapter/search"
	"github.com/alkem-io/server-go/internal/app"
)

const (
	maxText = 32 << 10
	// maxFileText admits File's Office/PDF text: 1,000,000 UTF-16 code units of at most three bytes each.
	maxFileText = 3_000_000
)

// document builds the entry of an indexable entity, or returns nil when the entity is not indexable.
func document(d app.SearchDeclarations, e postgres.SearchEntity) *searchadapter.Document {
	if e.TemplateKind != "" && len(e.Ancestors) > 0 && e.Ancestors[0].Type == "innovation_pack" {
		return &searchadapter.Document{ID: e.ID, EntityType: e.Type, Kind: e.TemplateKind, Ancestors: []uuid.UUID{e.Ancestors[0].ID},
			DisplayName: text(e.DisplayName), Description: text(e.Description), Tags: e.Tags}
	}
	if e.Authoring {
		return nil // template-authoring content
	}
	rule := d.Types[e.Type]
	if rule.Excluded || rule.ServiceProfileExcluded && e.ServiceProfile {
		return nil
	}
	position, kind := position(e), map[string]string{"post": e.ContentKind, "document": e.DocType}[e.Type]
	if kind == "" {
		kind = e.Type
	}
	if !indexes(d, e.Type, kind, position) {
		return nil // a tombstone, or a post or document outside a space graph, matches no tuple
	}
	doc := &searchadapter.Document{ID: e.ID, EntityType: e.Type, Kind: kind, Position: position, StageID: stage(e), Tags: e.Tags,
		DisplayName: text(e.DisplayName), Tagline: text(e.Tagline), Description: text(e.Description)}
	for _, a := range e.Ancestors {
		doc.Ancestors = append(doc.Ancestors, a.ID)
	}
	if e.Type == "space" {
		depth := 0
		for _, a := range e.Ancestors {
			if a.Type == "space" {
				depth++
			}
		}
		doc.Depth = &depth
		doc.Why, doc.Who = text(&e.Why), text(&e.Who)
	}
	var location struct{ City, Country string }
	if json.Unmarshal(e.Location, &location) == nil {
		doc.Location = strings.TrimSpace(location.City + " " + location.Country)
	}
	return doc
}

// indexes reports whether a tuple of a seeded category admits the type, kind and position.
func indexes(d app.SearchDeclarations, entityType, kind, position string) bool {
	return slices.ContainsFunc(d.Categories, func(c app.SearchCategory) bool {
		return slices.ContainsFunc(c.Tuples, func(t app.SearchTuple) bool {
			return t.EntityType == entityType && (len(t.Kinds) == 0 || slices.Contains(t.Kinds, kind)) && (t.Position == "any" || t.Position == position)
		})
	})
}

// position is callout for a post directly under a space, response for a post under a callout, and for a content
// document the position of its owning post.
func position(e postgres.SearchEntity) string {
	up := e.Ancestors
	if e.Type == "document" {
		if e.DocRole != "content" || len(up) == 0 || up[0].Type != "post" {
			return ""
		}
		up = up[1:]
	} else if e.Type != "post" {
		return ""
	}
	switch {
	case len(up) > 0 && up[0].Type == "space":
		return "callout"
	case len(up) > 1 && up[0].Type == "post" && up[1].Type == "space":
		return "response"
	}
	return ""
}

// stage is a callout's own stage, and the stage of the containing callout for everything under it.
func stage(e postgres.SearchEntity) *uuid.UUID {
	if e.Type == "post" && len(e.Ancestors) > 0 && e.Ancestors[0].Type == "space" {
		return e.Stage
	}
	for i := 0; i+1 < len(e.Ancestors); i++ {
		if e.Ancestors[i].Type == "post" && e.Ancestors[i+1].Type == "space" {
			return e.Ancestors[i].Stage
		}
	}
	return nil
}

// text truncates an oversized field at a rune boundary: the entity stays findable by the start of the field.
func text(value *string) string {
	if value == nil {
		return ""
	}
	return clip(*value, maxText)
}

func clip(value string, limit int) string {
	cut := min(len(value), limit)
	for cut < len(value) && cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}

type projection struct {
	actions []searchadapter.Action
	sweep   bool
	err     error
}

// reconcile reads all requested targets together. Expanding targets also share a descendant read.
func (s *Service) reconcile(ctx context.Context, targets []app.ReconcileTarget) (map[uuid.UUID]projection, error) {
	ids := make([]uuid.UUID, len(targets))
	for i, target := range targets {
		ids[i] = target.ID
	}
	rows, err := s.deps.Store.SearchEntities(ctx, ids)
	if err != nil {
		return nil, err
	}
	byID := make(map[uuid.UUID]postgres.SearchEntity, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
	}
	plans := make(map[uuid.UUID]projection, len(ids))
	expand := map[uuid.UUID]bool{}
	var roots, unindexable []uuid.UUID
	for _, target := range targets {
		id := target.ID
		row, present := byID[id]
		plan := projection{actions: []searchadapter.Action{{ID: id}}}
		if !present || row.Type == "tombstone" {
			plan.sweep = true
			plans[id] = plan
			continue
		}
		doc := s.projectDocument(ctx, row)
		plan.actions[0].Document = doc
		if doc == nil {
			unindexable = append(unindexable, id)
		}
		if target.Subtree && !row.Authoring {
			expand[id] = true
			roots = append(roots, id)
		}
		plans[id] = plan
	}
	// An existing entry that became unindexable needs the same sweep as a retirement.
	if len(unindexable) != 0 {
		stored, err := s.deps.Index.Stored(ctx, unindexable)
		for _, id := range unindexable {
			plan := plans[id]
			plan.err = err
			_, plan.sweep = stored[id]
			plans[id] = plan
		}
	}

	descendants, err := s.descendants(ctx, roots, rows, expand, plans)
	for _, id := range roots {
		plan := plans[id]
		if plan.err == nil {
			plan.err = err
		}
		plan.actions = append(descendants[id], plan.actions...)
		plans[id] = plan
	}
	return plans, nil
}

func (s *Service) descendants(ctx context.Context, roots []uuid.UUID, targets []postgres.SearchEntity, expand map[uuid.UUID]bool, plans map[uuid.UUID]projection) (map[uuid.UUID][]searchadapter.Action, error) {
	if len(roots) == 0 {
		return nil, nil
	}
	below, err := s.deps.Store.SearchDescendants(ctx, roots, s.deps.Declarations.Indexed)
	if err != nil {
		return nil, err
	}
	known := make(map[uuid.UUID]bool, len(targets))
	for _, row := range targets {
		known[row.ID] = true
	}
	below = slices.DeleteFunc(below, func(id uuid.UUID) bool { return known[id] })
	byRoot := make(map[uuid.UUID][]searchadapter.Action, len(roots))
	attribute := func(rows []postgres.SearchEntity) {
		for _, row := range rows {
			var doc *searchadapter.Document
			if existing, known := plans[row.ID]; known {
				doc = existing.actions[0].Document
			} else {
				doc = s.projectDocument(ctx, row)
			}
			action := searchadapter.Action{ID: row.ID, Document: doc}
			for _, parent := range row.Ancestors {
				if expand[parent.ID] {
					byRoot[parent.ID] = append(byRoot[parent.ID], action)
				}
			}
		}
	}
	attribute(targets)
	for chunk := range slices.Chunk(below, passBatch) {
		rows, err := s.deps.Store.SearchEntities(ctx, chunk)
		if err != nil {
			return nil, err
		}
		attribute(rows)
	}
	return byRoot, nil
}

// documents is the pass's variant: the entries of the indexable ids only, with no stored-key lookup and no delete.
func (s *Service) documents(ctx context.Context, ids []uuid.UUID) ([]searchadapter.Action, error) {
	rows, err := s.deps.Store.SearchEntities(ctx, ids)
	if err != nil {
		return nil, err
	}
	var actions []searchadapter.Action
	for _, row := range rows {
		if doc := s.projectDocument(ctx, row); doc != nil {
			actions = append(actions, searchadapter.Action{ID: row.ID, Document: doc})
		}
	}
	return actions, nil
}

func (s *Service) projectDocument(ctx context.Context, row postgres.SearchEntity) *searchadapter.Document {
	doc := document(s.deps.Declarations, row)
	if doc != nil && row.Type == "document" && s.deps.DocumentText != nil {
		doc.Content = s.deps.DocumentText(ctx, row)
	}
	return doc
}
