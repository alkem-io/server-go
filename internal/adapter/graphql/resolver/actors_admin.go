package resolver

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/99designs/gqlgen/graphql"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *queryResolver) Actors(ctx context.Context, filter *model.ActorFilter, first *int, after *string) (*model.ActorConnection, error) {
	if ordinaryDirectory(filter) {
		return r.actorDirectory(ctx, filter, first, after)
	}
	if filter != nil && filter.Ids != nil {
		return nil, domain.ErrInvalid // ids belong to the ordinary actor read
	}
	f := app.ActorAdminFilter{Total: selectsField(graphql.GetOperationContext(ctx), "totalCount", graphql.GetFieldContext(ctx).Field.Selections)}
	if filter != nil {
		f.Types = make([]app.AuthorizationEntityType, len(filter.Types))
		for i, entityType := range filter.Types {
			f.Types[i] = app.AuthorizationEntityType(entityType)
		}
		f.Terms, f.Email, f.Status, f.PlatformRole = filter.Terms, filter.Email, filter.Status, filter.PlatformRole
		f.OldestFirst, f.NameOrEmail = filter.Admin != nil && *filter.Admin, filter.NameOrEmail
		f.HasAccount, f.Listed, f.CanAcceptTransfer = filter.HasAccount, filter.Listed, filter.CanAcceptTransfer
		if filter.Verification != nil {
			v := cmp.Or(organizationVerificationSpellings[*filter.Verification], strings.ToLower(string(*filter.Verification)))
			f.Verification = &v
		}
		if filter.SearchVisibility != nil { // the import rule's mapping
			scope := map[model.SearchVisibility]string{model.SearchVisibilityPublic: "public", model.SearchVisibilityAccount: "own_organization",
				model.SearchVisibilityHidden: "direct_link"}[*filter.SearchVisibility]
			f.DiscoveryScope = &scope
		}
	}
	page, err := r.Svc.ActorAdmin.ListActors(ctx, f, firstOr(first), after, actorPageSelection(ctx, "edges", "node"))
	if err != nil {
		return nil, err
	}
	result := &model.ActorConnection{
		Edges:    []model.ActorEdge{},
		PageInfo: &model.PageInfo{HasNextPage: page.HasNext, HasPreviousPage: page.HasPrevious},
	}
	result.TotalCount = &page.TotalCount // exact under the filters, whatever the cursor, when selected
	for _, row := range page.Rows {
		node, err := actorAdminNode(row, page.Headers)
		if err != nil {
			return nil, err
		}
		cur := app.ActorAdminCursor{Handle: row.Handle, ID: row.ID}
		if f.OldestFirst {
			cur.CreatedAt = &row.CreatedAt
		}
		cursor, err := cur.Encode()
		if err != nil {
			return nil, err
		}
		result.Edges = append(result.Edges, model.ActorEdge{Node: node, Cursor: cursor})
	}
	if len(result.Edges) > 0 {
		result.PageInfo.StartCursor = &result.Edges[0].Cursor
		result.PageInfo.EndCursor = &result.Edges[len(result.Edges)-1].Cursor
	}
	return result, nil
}

// actorAdminNode builds the GraphQL actor of one listing row by its entity type; a type the surface has no actor for is
// an error, never a default.
func actorAdminNode(row app.ActorAdminRow, headers app.BootDocument) (model.Actor, error) {
	if face := membershipVisibleActor(headers[row.ID], headers); face != nil {
		if user, ok := face.(*model.User); ok {
			user.Email = row.Email
		}
		return face, nil
	}
	about := &model.About{DisplayName: &row.DisplayName, Tagline: row.Tagline, Description: row.Description}
	url := "/" + row.Handle
	switch row.EntityType {
	case "user":
		return &model.User{ID: row.ID, EntityType: row.EntityType, ActorType: row.EntityType, Handle: row.Handle, About: about, URL: &url, Email: row.Email}, nil
	case "organization":
		return &model.Organization{ID: row.ID, EntityType: row.EntityType, ActorType: row.EntityType, Handle: row.Handle, About: about, URL: &url,
			Verification: publicOrganizationVerification(row.VerificationState)}, nil
	case "virtual_contributor":
		kind := model.AgentKind(strings.ToUpper(*row.AgentKind))
		return &model.Agent{ID: row.ID, EntityType: row.EntityType, ActorType: row.EntityType, Handle: row.Handle, About: about, URL: &url, Kind: kind}, nil
	default:
		return nil, fmt.Errorf("actor %s: no GraphQL actor for entity type %q", row.ID, row.EntityType)
	}
}

// actorDirectory is Query.actors' ordinary directory: its rows in creation order, each actor's face as the page read it.
func (r *queryResolver) actorDirectory(ctx context.Context, filter *model.ActorFilter, first *int, after *string) (*model.ActorConnection, error) {
	size := firstOr(first)
	if filter.Ids != nil {
		// A known ID batch defaults to its full size. The SDL's directory default also appears in the coerced first.
		var supplied any
		if arg := graphql.GetFieldContext(ctx).Field.Arguments.ForName("first"); arg != nil {
			supplied, _ = arg.Value.Value(graphql.GetOperationContext(ctx).Variables)
		}
		if supplied == nil {
			size = max(1, len(filter.Ids))
		}
	}
	selection := actorPageSelection(ctx, "edges", "node")
	if filter.Ids != nil &&
		selection.PlatformFields == nil && !selection.Account && !selection.AccountID && !selection.MembershipStatus &&
		len(selection.OwnerAccounts) == 0 && !slices.ContainsFunc(selection.ActorFields, func(field string) bool {
		switch field {
		case "id", "__typename", "entityType", "actorType", "handle", "url", "about", "displayName", "tagline", "facets", "message":
			return false
		default:
			return true
		}
	}) {
		// The selected ID faces and their fields are carried by the one face statement.
		ctx = context.WithValue(ctx, app.SingleStatementReadKey{}, true)
	}
	page, err := r.Svc.ActorDirectory.Actors(ctx, filter.Ids, filter.Types, filter.Terms, size, after, selection)
	if err != nil {
		return nil, err
	}
	return actorDirectoryConnection(page), nil
}

func actorDirectoryConnection(page *app.DirectoryPage) *model.ActorConnection {
	result := &model.ActorConnection{Edges: []model.ActorEdge{}, PageInfo: &model.PageInfo{HasNextPage: page.HasNext, HasPreviousPage: page.HasPrevious}}
	for _, row := range page.Rows {
		actor := membershipVisibleActor(page.Headers.Actor(row.ID), page.Headers)
		if actor == nil && page.GuestNames[row.ID] != "" {
			// The room's admitted guest alias is available for a mention even without a global actor face.
			name := page.GuestNames[row.ID]
			actor = &model.GenericActor{ID: row.ID, EntityType: "guest", ActorType: "guest", About: &model.About{DisplayName: &name}, Can: &model.ActorCan{}}
		}
		if actor != nil {
			result.Edges = append(result.Edges, model.ActorEdge{Node: actor, Cursor: row.String()})
		}
	}
	if len(result.Edges) > 0 {
		result.PageInfo.StartCursor = &result.Edges[0].Cursor
	}
	if n := len(page.Rows); n > 0 { // the continuation follows the page's last row, answered or not
		end := page.Rows[n-1].String()
		result.PageInfo.EndCursor = &end
	}
	return result
}

// ordinaryDirectory is ids, or types with optional terms, for every actor kind; any admin key is the listing.
func ordinaryDirectory(filter *model.ActorFilter) bool {
	if filter == nil || filter.Admin != nil && *filter.Admin || filter.NameOrEmail != nil || filter.Email != nil || filter.Status != nil || filter.Verification != nil || filter.HasAccount != nil ||
		filter.PlatformRole != nil || filter.Listed != nil || filter.SearchVisibility != nil || filter.CanAcceptTransfer != nil {
		return false
	}
	if filter.Ids != nil {
		return filter.Terms == nil
	}
	return len(filter.Types) > 0
}
