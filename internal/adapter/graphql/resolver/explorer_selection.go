package resolver

import (
	"context"
	"fmt"
	"slices"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

// prepareExplorerSelection checks, before any root runs, what schema validation cannot: the roots' argument shapes and
// page sizes the readers serve, and one leaf set per image a statement masks. Fields are admitted by the schema; the
// registry tier masks them per row (the hand admission lists are gone).
func prepareExplorerSelection(ctx context.Context, operation *graphql.OperationContext) error {
	switch operation.Operation.Operation {
	case ast.Query, ast.Mutation, ast.Subscription:
	default:
		return domain.ErrUnavailable
	}
	for _, field := range graphql.CollectFields(operation, operation.Operation.SelectionSet, nil) {
		if operation.Operation.Operation == ast.Query {
			if err := checkRootArguments(ctx, operation, field); err != nil {
				return err
			}
		}
		if err := checkExplorerFields(ctx, operation, field.Selections, listField(field)); err != nil {
			return err
		}
	}
	return nil
}

// checkExplorerFields validates nested page arguments and the single-template document selection.
func checkExplorerFields(ctx context.Context, operation *graphql.OperationContext, selections ast.SelectionSet, inList bool) error {
	for _, field := range graphql.CollectFields(operation, selections, fragmentTypes(operation, selections)) {
		if field.ObjectDefinition.Name == "Viewer" && field.Name == "recentSpaces" {
			if err := checkRecentSpaces(ctx, operation, field); err != nil {
				return err
			}
		}
		if inList && field.ObjectDefinition.Name == "Template" && field.Name == "documents" {
			return &app.ValidationError{Message: "Template.documents requires a single template", Cause: domain.ErrInvalid}
		}
		if err := checkExplorerFields(ctx, operation, field.Selections, inList || listField(field)); err != nil {
			return err
		}
	}
	return nil
}

func listField(field graphql.CollectedField) bool {
	return field.Definition != nil && field.Definition.Type.Elem != nil
}

// fragmentTypes are the type conditions of a selection's fragments, nested ones included, so every fragment's fields are
// walked.
func fragmentTypes(operation *graphql.OperationContext, parts ...ast.SelectionSet) []string {
	var types []string
	for _, part := range parts {
		for _, selection := range part {
			switch s := selection.(type) {
			case *ast.InlineFragment:
				types = append(append(types, s.TypeCondition), fragmentTypes(operation, s.SelectionSet)...)
			case *ast.FragmentSpread:
				if fragment := operation.Doc.Fragments.ForName(s.Name); fragment != nil {
					types = append(append(types, fragment.TypeCondition), fragmentTypes(operation, fragment.SelectionSet)...)
				}
			}
		}
	}
	return types
}

// checkSpacesPage refuses a spaces page whose size or cursor fails before any data is read (CheckPage), for the whole
// operation.
func checkSpacesPage(ctx context.Context, operation *graphql.OperationContext, edges ast.SelectionSet, args map[string]any) error {
	filter, _ := args["filter"].(map[string]any)
	query, err := spacesPageScope(operation, edges, filter, args["order"] == string(model.SpaceOrderNewest))
	if err != nil {
		return err
	}
	first := app.SpacesPageSize
	if value := args["first"]; value != nil {
		parsed, err := graphql.UnmarshalInt(value)
		if err != nil {
			return domain.ErrInvalid
		}
		first = parsed
	}
	var after *string
	if value := args["after"]; value != nil {
		token, ok := value.(string)
		if !ok {
			return domain.ErrInvalid
		}
		after = &token
	}
	return app.CheckPage(ctx, query, first, after)
}

func spacesPageScope(operation *graphql.OperationContext, edges ast.SelectionSet, filter map[string]any, newest bool) (app.SubtreeQuery, error) {
	parent, err := spacesFilterUUID(filter["parent"])
	if err != nil {
		return app.SubtreeQuery{}, err
	}
	account, err := spacesFilterUUID(filter["account"])
	if err != nil {
		return app.SubtreeQuery{}, err
	}
	accountOf, err := spacesFilterUUID(filter["accountOf"])
	if err != nil {
		return app.SubtreeQuery{}, err
	}
	var statuses []string
	if values, ok := filter["status"].([]any); ok {
		for _, value := range values {
			status, _ := value.(string)
			statuses = append(statuses, status)
		}
	}
	var days *int
	if value := filter["mostActiveDays"]; value != nil {
		parsed, err := graphql.UnmarshalInt(value)
		if err != nil || parsed < 1 || parsed > 3650 {
			return app.SubtreeQuery{}, domain.ErrInvalid
		}
		days = &parsed
	}
	membership, _ := filter["membership"].(bool)
	includeChildren, _ := filter["includeChildren"].(bool)
	var public *bool
	if value, ok := filter["public"].(bool); ok {
		public = &value
	}
	parentID := uuid.Nil
	if parent != nil {
		parentID = *parent
	}
	query := spacesQuery(operation, parentID, account, accountOf, statuses, membership, includeChildren, newest, days, public, edges)
	if newest && !query.List.Newest { // the other lists keep their own order
		return query, &app.ValidationError{Message: "order NEWEST lists the top level only", Cause: domain.ErrInvalid}
	}
	return query, nil
}

func spacesFilterUUID(value any) (*uuid.UUID, error) {
	if raw, ok := value.(string); ok {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			return nil, domain.ErrInvalid
		}
		return &parsed, nil
	}
	return nil, nil
}

// checkRecentSpaces refuses a recent list whose size fails before any data is read (CheckPage, as the resolver binds it).
func checkRecentSpaces(ctx context.Context, operation *graphql.OperationContext, field graphql.CollectedField) error {
	first, err := recentFirst(field.ArgumentMap(operation.Variables)["first"])
	if err != nil {
		return err
	}
	return app.CheckPage(ctx, app.SubtreeQuery{}, first, nil)
}

// checkRootArguments refuses a root's arguments beyond the shapes its reader serves before any root reads.
func checkRootArguments(ctx context.Context, operation *graphql.OperationContext, field graphql.CollectedField) error {
	args := field.ArgumentMap(operation.Variables)
	switch field.Name {
	case "library":
		return checkLibraryFilter(args["filter"])
	case "spaces":
		filter, _ := args["filter"].(map[string]any)
		membership, _ := filter["membership"].(bool)
		switch {
		case filter["accountOf"] != nil:
			if len(filter) != 1 {
				return &app.ValidationError{Message: "filter.accountOf cannot be combined with other filters", Cause: domain.ErrInvalid}
			}
		case filter["account"] != nil: // H-space-d1: the account picker reads all depths in one connection
			if err := checkSpacesAccountFilter(filter); err != nil {
				return err
			}
		case filter["parent"] != nil:
			if err := checkSpacesParentFilter(filter); err != nil {
				return err
			}
		case membership: // the viewer's member spaces
			for key := range filter {
				if !slices.Contains([]string{"membership", "includeChildren", "public"}, key) {
					return domain.ErrUnavailable
				}
			}
		case filter["mostActiveDays"] != nil: // the most active, levels 0 and 1
			if err := checkMostActiveFilter(filter); err != nil {
				return err
			}
		default:
			if err := checkExplorerFilter(args["filter"]); err != nil {
				return err
			}
		}
		return checkSpacesPage(ctx, operation, field.Selections, args)
	}
	return nil
}

func checkSpacesAccountFilter(filter map[string]any) error {
	if len(filter) == 1 || len(filter) == 2 && filter["kind"] == "SPACE" {
		return nil
	}
	return &app.ValidationError{Message: "filter.account cannot be combined with other filters", Cause: domain.ErrInvalid}
}

// checkMostActiveFilter admits the home dashboard's ranked list: depths exactly [0, 1] and a listed status subset.
func checkMostActiveFilter(filter map[string]any) error {
	depths, _ := filter["depths"].([]any)
	for key := range filter {
		if !slices.Contains([]string{"mostActiveDays", "depths", "status"}, key) {
			return domain.ErrUnavailable
		}
	}
	if len(depths) != 2 || fmt.Sprint(depths) != "[0 1]" {
		return domain.ErrUnavailable
	}
	return checkExplorerStatuses(filter["status"])
}

// checkLibraryFilter admits the library filter: templates with kinds, a scope and terms, packs and hubs with a scope and
// terms.
func checkLibraryFilter(value any) error {
	filter, _ := value.(map[string]any)
	served := map[any][]string{"TEMPLATE": {"itemType", "kinds", "scope", "terms"}, "INNOVATION_PACK": {"itemType", "scope", "terms"},
		"INNOVATION_HUB": {"itemType", "scope", "terms"}}[filter["itemType"]]
	for key := range filter { // itemType is required, so an unserved item type is refused here
		if !slices.Contains(served, key) {
			return domain.ErrUnavailable
		}
	}
	return nil
}

func checkExplorerFilter(value any) error {
	if value == nil {
		return nil
	}
	filter, ok := value.(map[string]any)
	if !ok || filter["kind"] != nil && filter["kind"] != "SPACE" {
		return domain.ErrUnavailable
	}
	if err := checkExplorerFilterKeys(filter); err != nil {
		return err
	}
	if err := checkExplorerStatuses(filter["status"]); err != nil {
		return err
	}
	if filter["depths"] == nil {
		return nil
	}
	depths, _ := filter["depths"].([]any)
	if len(depths) != 1 {
		return domain.ErrUnavailable
	}
	depth, err := graphql.UnmarshalInt(depths[0])
	if err != nil || depth != 0 {
		return domain.ErrUnavailable
	}
	return nil
}

func checkSpacesParentFilter(filter map[string]any) error {
	if membership, _ := filter["membership"].(bool); membership {
		return &app.ValidationError{Message: "filter.parent cannot be used when filter.membership is true", Cause: domain.ErrInvalid}
	}
	for key, value := range filter {
		switch key {
		case "parent", "public":
		case "kind":
			if value != nil && value != "SPACE" {
				return domain.ErrUnavailable
			}
		default:
			return domain.ErrUnavailable
		}
	}
	return nil
}

// checkExplorerStatuses validates the listed statuses. The top-level space list defaults to active when empty.
func checkExplorerStatuses(value any) error {
	if value == nil {
		return nil
	}
	statuses, ok := value.([]any)
	if !ok {
		return domain.ErrUnavailable
	}
	for _, status := range statuses {
		if !slices.Contains([]any{"ACTIVE", "DEMO", "INACTIVE", "ARCHIVED"}, status) {
			return domain.ErrUnavailable
		}
	}
	return nil
}

func checkExplorerFilterKeys(filter map[string]any) error {
	for key := range filter {
		switch key {
		case "kind", "depths", "status", "public":
		default:
			return domain.ErrUnavailable
		}
	}
	return nil
}
