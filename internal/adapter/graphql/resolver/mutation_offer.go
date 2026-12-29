package resolver

import (
	"context"
	"math"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

func (r *mutationResolver) CreateOffer(ctx context.Context, target uuid.UUID, role string, expiresAt *time.Time, useLimit *int) (*model.MembershipRequest, error) {
	var limit *int32
	if useLimit != nil {
		if *useLimit < 1 || *useLimit > math.MaxInt32 {
			return nil, domain.ErrInvalid
		}
		value := int32(*useLimit)
		limit = &value
	}
	offer, token, err := r.Svc.Offers.Create(ctx, target, credential.Role(role), expiresAt, limit)
	if err != nil {
		return nil, err
	}
	rows, err := r.offerViews(ctx, []app.Offer{offer})
	if err != nil {
		return nil, err
	}
	rows[0].OfferToken = &token
	return &rows[0], nil
}

func (r *mutationResolver) RevokeOffer(ctx context.Context, id uuid.UUID) (*model.MembershipResult, error) {
	settled, err := r.Svc.Membership.RevokeOffer(ctx, id)
	if err != nil {
		return nil, err
	}
	return r.membershipResult(ctx, settled.Resource, settled.Request)
}

func (r *documentResolver) Offers(ctx context.Context, document *model.Document) ([]model.MembershipRequest, error) {
	offers, err := r.Svc.Offers.List(ctx, document.ID)
	if err != nil || len(offers) == 0 {
		return []model.MembershipRequest{}, err
	}
	return r.offerViews(ctx, offers)
}

// Bearer rows use the action's or document field's verdict. The optional faces
// still use their usual read visibility.
func (r *Resolver) offerViews(ctx context.Context, offers []app.Offer) ([]model.MembershipRequest, error) {
	operation, field := graphql.GetOperationContext(ctx), graphql.GetFieldContext(ctx).Field
	primary := offers[0]
	var node model.Node = &model.GenericNode{ID: primary.Target, EntityType: primary.TargetType}
	if selected := selectedChildren(operation, []ast.SelectionSet{field.Selections}, "resource", "space"); len(selected) != 0 {
		fields := nodeSelection(operation, selected...)
		if primary.TargetType == "document" {
			fields.Fields = appendSelectionField(fields.Fields, "docType")
		}
		header, headers, err := r.Svc.Boot.Node(ctx, primary.Target, fields)
		if err != nil {
			return nil, err
		}
		if header != nil {
			node, err = bootNode(header, headers)
			if err != nil {
				return nil, err
			}
		}
	}

	var actors app.BootDocument
	if selected := selectedChildren(operation, []ast.SelectionSet{field.Selections}, "createdBy"); len(selected) != 0 {
		issuers := make([]uuid.UUID, 0, len(offers))
		for _, offer := range offers {
			issuers = append(issuers, offer.Issuer)
		}
		var err error
		actors, err = r.Svc.Boot.Faces(ctx, issuers, nil, requestFaceSelection(ctx, field.Selections))
		if err != nil {
			return nil, err
		}
	}

	rows := make([]model.MembershipRequest, 0, len(offers))
	for _, offer := range offers {
		state := model.RequestStateOpen
		row := model.MembershipRequest{ID: offer.ID, Direction: model.RequestDirectionOutbound, Resource: node,
			State: &state, Roles: []string{string(offer.Role)}, WithheldRoles: []model.WithheldRole{}, AvailableEvents: []string{},
			CreatedBy: requestActor(&offer.Issuer, actors), CreatedAt: offer.CreatedAt, UpdatedAt: offer.CreatedAt, ExpiresAt: offer.ExpiresAt}
		row.Space, _ = node.(*model.Space)
		rows = append(rows, row)
	}
	return rows, nil
}
