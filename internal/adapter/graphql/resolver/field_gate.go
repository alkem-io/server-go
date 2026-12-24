package resolver

import (
	"context"
	"strings"

	"github.com/99designs/gqlgen/graphql"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func Directives() generated.DirectiveRoot {
	return generated.DirectiveRoot{CanField: canField, DocumentField: documentField, RoomSummaryField: roomSummaryField, SpaceField: spaceField}
}

func roomSummaryField(ctx context.Context, obj any, next graphql.Resolver) (any, error) {
	room := obj.(*model.Room)
	if room.Header != nil && (room.Header.Details.Room == nil || !room.Header.CanReadField(graphql.GetFieldContext(ctx).Field.Name)) {
		return nil, domain.ErrUnavailable
	}
	return next(ctx)
}

func spaceField(ctx context.Context, obj any, next graphql.Resolver) (any, error) {
	var node *app.NodeHeader
	switch resource := obj.(type) {
	case *model.Space:
		node = resource.Document[resource.ID]
	case *model.Organization:
		node = resource.Header
	}
	field := graphql.GetFieldContext(ctx).Field
	if !spaceFieldReadable(ctx, node, field) {
		if field.Definition.Type.NonNull {
			return nil, domain.ErrUnavailable
		}
		return nil, nil
	}
	switch field.Name {
	case "handle":
		if node.Handle != nil {
			return *node.Handle, nil
		}
	case "kind":
		if node.Kind != nil {
			return model.SpaceKind(strings.ToUpper(*node.Kind)), nil
		}
	case "status":
		if node.Status != nil {
			return model.SpaceStatus(strings.ToUpper(*node.Status)), nil
		}
	default:
		return next(ctx)
	}
	return nil, domain.ErrUnavailable
}

func spaceFieldReadable(ctx context.Context, node *app.NodeHeader, field graphql.CollectedField) bool {
	if node == nil {
		return false
	}
	if node.CanReadField(field.Name) {
		return true
	}
	// A face the page read the viewer's standing for serves the membership fields that standing answers.
	if field.Name != "membership" || node.Details.PageMembership == nil {
		return false
	}
	_, only := standingSelection(graphql.GetOperationContext(ctx), field.Selections)
	return only && node.CanReadField("membership.status")
}

func canField(ctx context.Context, obj any, next graphql.Resolver) (any, error) {
	field := graphql.GetFieldContext(ctx).Field.Name
	var header *app.NodeHeader
	switch can := obj.(type) {
	case *model.ActorCan:
		header = can.Header
		switch field {
		case "join":
			return header != nil && header.Details.CanJoinActor, nil
		case "apply":
			return header != nil && header.Details.CanApplyActor, nil
		}
	case *model.SpaceCan:
		header = can.Header
	case *model.RoomCan:
		if can.Header == nil {
			return next(ctx)
		}
		header = can.Header
	case *model.PostCan:
		if can.Header == nil { // a hydrated post (posts.go bootPost) carries its flags from its whole privilege set
			return next(ctx)
		}
		header = can.Header
	}
	if header == nil {
		return nil, domain.ErrUnavailable
	}
	if field == "privileges" {
		return orEmpty(header.Privileges), nil
	}
	answer, known := header.Details.ReadFieldVerdicts["can."+field]
	if !known {
		return nil, domain.ErrUnavailable
	}
	return answer, nil
}

// mounted answers UNAVAILABLE ("not available yet") for a service core does not mount, never a nil-pointer panic
// (the admission lists are gone, so an unmounted service's resolvers are reachable).
func mounted[T any](service *T) error {
	if service == nil {
		return domain.ErrUnavailable
	}
	return nil
}
