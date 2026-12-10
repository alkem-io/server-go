package postgres

import (
	"context"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// SearchEntity is what a search document is built from, as stored; search derives position, kind and indexability.
type SearchEntity struct {
	ID                                  uuid.UUID
	Type, ContentKind, DocType, DocRole string
	TemplateKind                        string
	Authoring, ServiceProfile           bool
	DisplayName, Tagline, Description   *string
	Why, Who                            string
	ContentFile                         *uuid.UUID
	ContentHash                         []byte
	ContentSize                         int64
	ContentMIME                         string
	Location                            []byte
	Stage                               *uuid.UUID
	Ancestors                           []SearchAncestor // nearest first, ending at the platform
	Tags                                []string
}

type SearchAncestor struct {
	ID    uuid.UUID
	Type  string
	Stage *uuid.UUID
}

func (s *Store) SearchEntities(ctx context.Context, ids []uuid.UUID) ([]SearchEntity, error) {
	return readValue(ctx, s, func(ctx context.Context, b *BoundStore) ([]SearchEntity, error) {
		rows, err := b.q.SearchSpineRows(ctx, sqlc.SearchSpineRowsParams{Ids: ids, IncludeDocuments: true})
		if err != nil {
			return nil, err
		}
		spine := searchSpine(rows)
		out := make([]SearchEntity, 0, len(ids))
		for _, id := range ids {
			row, ok := spine[id]
			if !ok {
				continue
			}
			e := SearchEntity{ID: id, Type: row.EntityType, ContentKind: row.ContentKind, DocType: row.DocType, DocRole: row.DocRole, TemplateKind: row.TemplateKind,
				Authoring: row.Authoring, ServiceProfile: row.ServiceProfile, DisplayName: &row.DisplayName,
				Tagline: row.Tagline, Description: row.Description, Location: row.Location, Stage: row.StageID, Tags: row.Tags,
				Why: row.Why, Who: row.Who, ContentFile: row.ContentFileID, ContentHash: row.ContentHash,
				ContentSize: row.ContentSize, ContentMIME: row.ContentMime}
			for _, a := range searchChain(id, spine)[1:] {
				e.Ancestors = append(e.Ancestors, SearchAncestor{a.ID, a.EntityType, a.StageID})
			}
			out = append(out, e)
		}
		return out, nil
	})
}

func searchSpine(rows []sqlc.SearchSpineRowsRow) map[uuid.UUID]sqlc.SearchSpineRowsRow {
	spine := make(map[uuid.UUID]sqlc.SearchSpineRowsRow, len(rows))
	for _, row := range rows {
		spine[row.ID] = row
	}
	return spine
}

func searchChain(id uuid.UUID, spine map[uuid.UUID]sqlc.SearchSpineRowsRow) []sqlc.SearchSpineRowsRow {
	var chain []sqlc.SearchSpineRowsRow
	for row, ok := spine[id]; ok; row, ok = spine[row.ParentID] {
		chain = append(chain, row)
		if row.ParentID == row.ID {
			break
		}
	}
	return chain
}

func (s *Store) SearchDescendants(ctx context.Context, ids []uuid.UUID, types []string) ([]uuid.UUID, error) {
	return readValue(ctx, s, func(ctx context.Context, b *BoundStore) ([]uuid.UUID, error) {
		return b.q.SearchDescendantIDs(ctx, sqlc.SearchDescendantIDsParams{Ids: ids, Types: types})
	})
}

func (s *Store) SearchEntityIDsAfter(ctx context.Context, types []string, after uuid.UUID, page int32) ([]uuid.UUID, error) {
	return readValue(ctx, s, func(ctx context.Context, b *BoundStore) ([]uuid.UUID, error) {
		return b.q.SearchEntityIDsAfter(ctx, sqlc.SearchEntityIDsAfterParams{Types: types, After: after, Page: page})
	})
}

// SearchDeclarations reads the seeded categories, the types' listing exclusions and the declared hierarchy.
func (s *Store) SearchDeclarations(ctx context.Context) (app.SearchDeclarations, error) {
	return readValue(ctx, s, func(ctx context.Context, b *BoundStore) (app.SearchDeclarations, error) {
		categories, err := b.q.SearchCategoryRows(ctx)
		if err != nil {
			return app.SearchDeclarations{}, err
		}
		types, err := b.q.SearchTypeRows(ctx)
		if err != nil {
			return app.SearchDeclarations{}, err
		}
		hierarchy, err := b.q.SearchHierarchyRows(ctx)
		if err != nil {
			return app.SearchDeclarations{}, err
		}
		settings, rules, children := make([][2]string, len(categories)), map[string]app.SearchTypeRule{}, map[string][]string{}
		for i, c := range categories {
			settings[i] = [2]string{c.Value, string(c.Settings)}
		}
		for _, t := range types {
			rules[t.EntityType] = app.SearchTypeRule{Excluded: t.Excluded, ServiceProfileExcluded: t.ServiceProfileExcluded}
		}
		for _, h := range hierarchy {
			children[h.ParentType] = append(children[h.ParentType], h.ChildType)
		}
		return app.NewSearchDeclarations(settings, rules, children)
	})
}

// SearchVisibility answers every candidate of one search request in one evaluation as the bound actor: READ_META on a
// face candidate; for a content candidate READ on itself and on every ancestor below the platform node, which needs no
// visibility of its own. A content candidate must exist, belong to the requested scope when set, and be neither a
// tombstone nor template content. Its nearest space and containing callout come from the same rows.
func (s *Store) SearchVisibility(ctx context.Context, face, content []uuid.UUID, scope *uuid.UUID) (map[uuid.UUID]app.SearchVerdict, error) {
	return readValue(ctx, s, func(ctx context.Context, b *BoundStore) (map[uuid.UUID]app.SearchVerdict, error) {
		verdicts := make(map[uuid.UUID]app.SearchVerdict, len(face)+len(content))
		var rows []sqlc.SearchSpineRowsRow
		if len(content) != 0 {
			var err error
			if rows, err = b.q.SearchSpineRows(ctx, sqlc.SearchSpineRowsParams{Ids: content}); err != nil {
				return nil, err
			}
		}
		allowed := map[app.AuthorizationDemand]bool{}
		for _, id := range face {
			allowed[app.AuthorizationDemand{Target: id, Privilege: "READ_META"}] = false
		}
		for _, r := range rows {
			if r.ID != entity.PlatformID {
				allowed[app.AuthorizationDemand{Target: r.ID, Privilege: "READ"}] = false
			}
		}
		if demands := slices.Collect(maps.Keys(allowed)); len(demands) != 0 {
			decisions, err := b.EvaluateAuthorization(ctx, demands, false)
			if err != nil {
				return nil, err
			}
			for _, d := range decisions {
				allowed[app.AuthorizationDemand{Target: d.Target, Privilege: d.Privilege}] = d.Allowed
			}
		}
		for _, id := range face {
			verdicts[id] = app.SearchVerdict{Visible: allowed[app.AuthorizationDemand{Target: id, Privilege: "READ_META"}]}
		}
		spine := searchSpine(rows)
		for _, id := range content {
			if chain := searchChain(id, spine); len(chain) != 0 {
				verdicts[id] = contentVerdict(chain, allowed, scope)
			}
		}
		return verdicts, nil
	})
}

// contentVerdict folds a candidate's chain, itself first: READ on every row below the platform, neither a tombstone nor
// template content; the nearest space, and the callout a response or a callout's document belongs to.
func contentVerdict(chain []sqlc.SearchSpineRowsRow, allowed map[app.AuthorizationDemand]bool, scope *uuid.UUID) app.SearchVerdict {
	verdict := app.SearchVerdict{Type: chain[0].EntityType, Visible: chain[0].EntityType != "tombstone" && !chain[0].Authoring}
	inScope := scope == nil
	for i, r := range chain {
		verdict.Visible = verdict.Visible && (r.ID == entity.PlatformID || allowed[app.AuthorizationDemand{Target: r.ID, Privilege: "READ"}])
		if i > 0 && r.EntityType == "space" {
			inScope = inScope || scope != nil && r.ID == *scope
			if verdict.Space == nil {
				verdict.Space = &r.ID
			}
		}
		if i > 0 && i+1 < len(chain) && r.EntityType == "post" && chain[i+1].EntityType == "space" {
			verdict.ParentPost = &r.ID
		}
	}
	verdict.Visible = verdict.Visible && inScope
	return verdict
}

// SearchStageOwner is the entity whose choice set holds the stage; nil when the id is no stage.
func (s *Store) SearchStageOwner(ctx context.Context, stage uuid.UUID) (*uuid.UUID, error) {
	return readValue(ctx, s, func(ctx context.Context, b *BoundStore) (*uuid.UUID, error) {
		owners, err := b.q.SearchStageOwner(ctx, stage)
		if err != nil || len(owners) == 0 {
			return nil, err
		}
		return owners[0], nil
	})
}

// SearchScopeMembers are the given actors that hold the scope's declared entry role.
func (s *Store) SearchScopeMembers(ctx context.Context, scope uuid.UUID, actors []uuid.UUID) ([]uuid.UUID, error) {
	return readValue(ctx, s, func(ctx context.Context, b *BoundStore) ([]uuid.UUID, error) {
		return b.q.SearchScopeMembers(ctx, sqlc.SearchScopeMembersParams{Scope: scope, Actors: actors})
	})
}

func (s *Store) SearchTemplateCandidates(ctx context.Context, ids []uuid.UUID, pack *uuid.UUID, kinds []string) ([]app.MCPTemplateCandidate, error) {
	return readValue(ctx, s, func(ctx context.Context, b *BoundStore) ([]app.MCPTemplateCandidate, error) {
		rows, err := b.q.SearchTemplateCandidates(ctx, sqlc.SearchTemplateCandidatesParams{Ids: ids, PackID: pack, Kinds: kinds})
		if err != nil {
			return nil, err
		}
		candidates := make([]app.MCPTemplateCandidate, 0, len(rows))
		for _, row := range rows {
			candidates = append(candidates, app.MCPTemplateCandidate(row))
		}
		return candidates, nil
	})
}
