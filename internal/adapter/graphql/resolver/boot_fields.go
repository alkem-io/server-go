package resolver

import (
	"context"
	"fmt"

	"github.com/99designs/gqlgen/graphql"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// PrepareSelections decodes every root's lookahead before gqlgen can execute an intent.
func PrepareSelections(ctx context.Context) error {
	operation := graphql.GetOperationContext(ctx)
	if err := prepareExplorerSelection(ctx, operation); err != nil {
		return err
	}
	prepared := make(map[string]app.BootFields)
	for _, field := range graphql.CollectFields(operation, operation.Operation.SelectionSet, nil) {
		fields, err := collectBootFields(ctx, field.Selections)
		if err != nil {
			return err
		}
		if field.Name == "resolve" {
			fields.HeaderOnly = routeHeaderSelection(operation, field.Selections)
		}
		prepared[field.Alias] = fields
	}
	previous := operation.RootResolverMiddleware
	operation.RootResolverMiddleware = func(ctx context.Context, next graphql.RootResolver) graphql.Marshaler {
		field := graphql.GetRootFieldContext(ctx).Field
		return previous(app.WithBootFields(ctx, prepared[field.Alias]), next)
	}
	return nil
}

func routeHeaderSelection(operation *graphql.OperationContext, selections ast.SelectionSet) bool {
	for _, field := range graphql.CollectFields(operation, selections, nil) {
		switch field.Name {
		case "state", "matchedPrefix", "remainder", "id", "entityType", "url", "handle", "__typename":
		case "node", "ancestors", "closestReadable", "space", "homepage":
			if !routeHeaderSelection(operation, field.Selections) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func collectBootFields(ctx context.Context, selections ast.SelectionSet) (app.BootFields, error) {
	posts, err := postSelections(ctx, graphql.CollectFields(graphql.GetOperationContext(ctx), selections, nil))
	if err != nil {
		return app.BootFields{}, err
	}
	fields := app.BootFields{PostSelections: posts}
	oc := graphql.GetOperationContext(ctx)
	fields.ActorPublicPaths = actorPublicPaths(ctx, selections, nil)
	var collect func(ast.SelectionSet, []app.BootSpaceStep, int) error
	collect = func(selections ast.SelectionSet, path []app.BootSpaceStep, curatedDepth int) error {
		for _, f := range graphql.CollectFields(oc, selections, nil) {
			selectRequestedBootField(&fields, f)
			nextDepth := curatedDepth
			if f.Name == "curated" {
				nextDepth++
				fields.CuratedDepth = max(fields.CuratedDepth, nextDepth)
			}
			next := path
			if f.Name == "parent" {
				next = append(append([]app.BootSpaceStep{}, path...), app.BootSpaceStep{Parent: true})
			}
			if f.Name == "subspaces" {
				first := 60
				if value := f.ArgumentMap(oc.Variables)["first"]; value != nil {
					parsed, err := graphql.UnmarshalInt(value)
					if err != nil {
						return fmt.Errorf("subspaces first: %w: %w", domain.ErrInvalid, err)
					}
					first = parsed
				}
				if first < 0 || first > app.MaxSubspaces {
					return domain.ErrInvalid
				}
				next = append(append([]app.BootSpaceStep{}, path...), app.BootSpaceStep{First: first})
				fields.SubspacePaths = append(fields.SubspacePaths, next)
			}
			if err := collect(f.Selections, next, nextDepth); err != nil {
				return err
			}
		}
		return nil
	}
	if err := collect(selections, nil, 0); err != nil {
		return app.BootFields{}, err
	}
	return fields, nil
}

func selectRequestedBootField(fields *app.BootFields, field graphql.CollectedField) {
	owner := ""
	if field.ObjectDefinition != nil {
		owner = field.ObjectDefinition.Name
	}
	switch field.Name {
	case "entitlements", "planAssignments":
		if owner != "Space" {
			return
		}
	}
	selectBootFields(fields, field.Name)
	switch owner {
	case "User", "Organization", "Agent":
		switch field.Name {
		case "organizations", "memberships", "hosted", "account", "associateCount", "associates", "spacesLed", "spacesMemberOf", "engine", "knowledgeKind", "knowledgeDescription", "knowledge", "modelCard":
			fields.ActorPublic, fields.Actor = true, true
		case "kind":
			fields.ActorPublic = true
		}
	}
}

func selectBootFields(fields *app.BootFields, name string) {
	switch name {
	case "location", "firstName", "lastName", "email", "identityEmail", "phone", "skills", "keywords", "links", "legalName", "domain", "website", "contactEmail", "verification", "capabilities":
		fields.Actor = true
	case "entitlements":
		fields.Entitlements = true
	case "planAssignments":
		fields.PlanAssignments = true
	case "totalCount":
		fields.TotalCount = true
	case "host", "provider":
		fields.Host = true
	case "tags":
		fields.Tags = true
	default:
		selectBootSpaceFields(fields, name)
	}
}

func selectBootSpaceFields(fields *app.BootFields, name string) {
	switch name {
	case "canCreate":
		fields.AccountCreate = true
	case "isContentPublic":
		fields.Public = true
	case "leads":
		fields.Leads = true
	case "videoCallUrl":
		fields.VideoCall = true
	case "settings":
		fields.Settings = true
	case "memberCount":
		fields.MemberCount = true
	case "activityScore":
		fields.ActivityScore = true
	case "membership":
		fields.Membership = true
	}
}

func actorPublicPaths(ctx context.Context, selections ast.SelectionSet, path []app.AuthorizationReadField) []app.AuthorizationReadPath {
	var paths []app.AuthorizationReadPath
	for _, field := range graphql.CollectFields(graphql.GetOperationContext(ctx), selections, nil) {
		next := path
		switch field.Name {
		case "curated", "leads":
			next = nil
		case "organizations", "memberships", "associates", "spacesLed", "spacesMemberOf", "hosted", "account", "agents", "host", "packs", "homepages", "spaces", "knowledge", "modelCard", "associateCount", "entitlements", "planAssignments", "canCreate":
			next = append(append([]app.AuthorizationReadField{}, path...), app.AuthorizationReadField(field.Name))
			paths = append(paths, app.AuthorizationReadPath{Path: next})
		}
		paths = append(paths, actorPublicPaths(ctx, field.Selections, next)...)
	}
	return paths
}
