package resolver

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *mutationResolver) Invite(ctx context.Context, resource uuid.UUID, input model.InviteInput) ([]model.InviteOutcome, error) {
	outcomes, err := r.Svc.Membership.Invite(ctx, resource, app.InviteInput{Actors: input.Actors, Emails: input.Emails,
		Roles: input.Roles, Message: input.Message, Language: input.Language})
	if err != nil {
		return nil, err
	}
	ids := []uuid.UUID{}
	for _, outcome := range outcomes {
		if outcome.Request != nil && !slices.Contains(ids, *outcome.Request) {
			ids = append(ids, *outcome.Request)
		}
	}
	selections := childSelections(ctx, []ast.SelectionSet{graphql.GetFieldContext(ctx).Field.Selections}, "request")
	requests, err := r.membershipRequests(ctx, ids, selections...)
	if err != nil {
		return nil, err
	}
	result := make([]model.InviteOutcome, len(outcomes))
	for i, outcome := range outcomes {
		result[i] = model.InviteOutcome{Actor: outcome.Actor, Email: outcome.Email, Outcome: model.InviteOutcomeKind(outcome.Outcome),
			NoOrganizationAdmin: outcome.NoOrganizationAdmin}
		if outcome.Request != nil {
			result[i].Request = requests[*outcome.Request]
		}
	}
	return result, nil
}

func (r *mutationResolver) RespondToRequest(ctx context.Context, id uuid.UUID, event string) (*model.MembershipResult, error) {
	settled, err := r.Svc.Membership.Respond(ctx, id, event)
	if err != nil {
		return nil, err
	}
	return r.membershipResult(ctx, settled.Resource, settled.Request)
}

// membershipResult shares one batched header read across the committed mutation's selected fields.
func (r *mutationResolver) membershipResult(ctx context.Context, resource, requestID uuid.UUID) (*model.MembershipResult, error) {
	operation, fields := graphql.GetOperationContext(ctx), graphql.GetFieldContext(ctx).Field.Selections
	node := selectedChildren(operation, []ast.SelectionSet{fields}, "node")
	request := selectedChildren(operation, []ast.SelectionSet{fields}, "request")
	viewer := selectedChildren(operation, []ast.SelectionSet{fields}, "viewer")
	if len(node)+len(viewer)+len(request) == 0 {
		return &model.MembershipResult{}, nil
	}
	selection, actor, settings, recent := viewerSelection(operation, viewer...)
	var view *app.RequestView
	document, err := r.Svc.Viewer.ViewerWithPage(ctx, selection, recent, func(ctx context.Context, page *app.SubtreeQuery) error {
		if len(request) > 0 && requestID != uuid.Nil {
			views, err := r.Svc.Membership.RequestViews(ctx, []uuid.UUID{requestID}, selectsField(operation, "wouldJoin", request...) || selectsField(operation, "availableEvents", request...))
			if err != nil {
				return err
			}
			view = views.Requests[requestID]
		}
		if len(node) > 0 || view != nil {
			page.IDs = append(page.IDs, resource)
			page.Selection = app.MergeSelections(nodeSelection(operation, node...), page.Selection)
		}
		if view != nil {
			page.Selection = app.MergeSelections(page.Selection, requestFaceSelection(ctx, request...))
			for name, id := range map[string]*uuid.UUID{"actor": view.Record.Actor, "createdBy": &view.Record.CreatedBy, "decidedBy": view.Record.DecidedBy} {
				if id != nil && selectsField(operation, name, request...) {
					page.Actors = append(page.Actors, *id)
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	result, err := r.projectMembershipResult(ctx, operation, node, request, resource, view, document.Identity.Headers)
	if err == nil && len(viewer) > 0 {
		result.Viewer, err = viewerModel(operation, document, actor, settings)
	}
	return result, err
}

func (r *mutationResolver) projectMembershipResult(ctx context.Context, operation *graphql.OperationContext, node, request []ast.SelectionSet, resource uuid.UUID, view *app.RequestView, headers app.BootDocument) (*model.MembershipResult, error) {
	result := &model.MembershipResult{}
	header := headers[resource]
	if !header.FaceVisible() {
		return result, nil
	}
	if header.Type == "document" {
		face := app.MergeSelections(nodeSelection(operation, node...), requestFaceSelection(ctx, request...))
		face.Fields = appendSelectionField(face.Fields, "docType")
		if err := r.Svc.Subtree.LoadFaces(ctx, headers, face); err != nil {
			return nil, err
		}
	}
	var err error
	if view != nil {
		if result.Request, err = membershipRequestModel(view, headers); err != nil {
			return nil, err
		}
	}
	if len(node) != 0 {
		result.Node, err = boundedNode(operation, header, headers, node...)
	}
	return result, err
}

// childSelections lists the selections of the named child fields, one part for each place one is selected.
func childSelections(ctx context.Context, parts []ast.SelectionSet, names ...string) []ast.SelectionSet {
	return selectedChildren(graphql.GetOperationContext(ctx), parts, names...)
}

func selectedChildren(operation *graphql.OperationContext, parts []ast.SelectionSet, names ...string) []ast.SelectionSet {
	var children []ast.SelectionSet
	for _, field := range collectParts(operation, parts, nil) {
		if slices.Contains(names, field.Name) {
			children = append(children, field.Selections)
		}
	}
	return children
}

// membershipRequests projects every request the viewer may READ from one view batch and one face batch; others
// are absent.
func (r *Resolver) membershipRequests(ctx context.Context, ids []uuid.UUID, parts ...ast.SelectionSet) (map[uuid.UUID]*model.MembershipRequest, error) {
	views, err := r.Svc.Membership.RequestViews(ctx, ids, true)
	if err != nil {
		return nil, err
	}
	return r.projectRequests(ctx, views, parts...)
}

func (r *Resolver) projectRequests(ctx context.Context, views *app.RequestViews, parts ...ast.SelectionSet) (map[uuid.UUID]*model.MembershipRequest, error) {
	actors, resources := views.Named()
	faces, err := r.Svc.Boot.Faces(ctx, actors, resources, requestFaceSelection(ctx, parts...))
	if err != nil {
		return nil, err
	}
	return requestModels(views, faces)
}

// requestFaceSelection is the one page selection of a request's faces: its resource and space, and its actors.
func requestFaceSelection(ctx context.Context, parts ...ast.SelectionSet) app.SpaceSelection {
	operation := graphql.GetOperationContext(ctx)
	actors := nodeSelection(operation, childSelections(ctx, parts, "actor", "createdBy", "decidedBy")...)
	merged := app.MergeSelections(nodeSelection(operation, childSelections(ctx, parts, "resource", "space")...), actors)
	merged.PlatformFields = actors.PlatformFields // the actors' relation fields ride the root's one relation statement
	return merged
}

func requestModels(views *app.RequestViews, faces app.BootDocument) (map[uuid.UUID]*model.MembershipRequest, error) {
	result := make(map[uuid.UUID]*model.MembershipRequest, len(views.Requests))
	for id, view := range views.Requests {
		request, err := membershipRequestModel(view, faces)
		if err != nil {
			return nil, err
		}
		if request != nil {
			result[id] = request
		}
	}
	return result, nil
}

// membershipRequestModel is null when the viewer cannot read the request's resource.
func membershipRequestModel(view *app.RequestView, faces app.BootDocument) (*model.MembershipRequest, error) {
	record := view.Record
	resource, err := bootNode(faces[record.Resource], faces)
	if err != nil || resource == nil {
		return nil, err
	}
	request := &model.MembershipRequest{ID: record.ID, Resource: resource, Direction: model.RequestDirectionOutbound,
		Email: record.Email, ProfileCreated: record.ProfileCreated, Roles: record.Roles, WithheldRoles: []model.WithheldRole{},
		Message: record.Message, Language: record.Language, CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt,
		DecidedAt: record.DecidedAt, AvailableEvents: view.Events}
	if view.WouldJoin != nil {
		request.WouldJoin = joiningSpaces(view.WouldJoin)
	}
	if space, ok := resource.(*model.Space); ok {
		request.Space = space
	}
	if record.Kind == "membership_application" {
		request.Direction = model.RequestDirectionInbound
	}
	if record.State != "" {
		state := model.RequestState(strings.ToUpper(record.State))
		request.State = &state
	}
	if len(record.Answers) > 0 {
		request.Answers = model.JSON(record.Answers)
	}
	for _, withheld := range record.WithheldRoles {
		request.WithheldRoles = append(request.WithheldRoles, model.WithheldRole{Role: withheld.Role,
			Reason: model.WithheldRoleReason(strings.ToUpper(withheld.Reason))})
	}
	request.Actor = requestActor(record.Actor, faces)
	request.CreatedBy = requestActor(&record.CreatedBy, faces)
	request.DecidedBy = requestActor(record.DecidedBy, faces)
	return request, nil
}

func requestActor(id *uuid.UUID, faces app.BootDocument) model.Actor {
	if id == nil {
		return nil
	}
	if face := faces.Actor(*id); face.FaceVisible() {
		return bootActor(face, faces)
	}
	return nil
}

func (r *queryResolver) Requests(ctx context.Context, resource, actor *uuid.UUID, state *model.RequestState, first *int, after *string) (*model.MembershipRequestConnection, error) {
	in := app.RequestPageInput{Resource: resource, Actor: actor}
	if state != nil {
		value := strings.ToLower(string(*state))
		in.State = &value
	}
	nodes := childSelections(ctx, childSelections(ctx, []ast.SelectionSet{graphql.GetFieldContext(ctx).Field.Selections}, "edges"), "node")
	page, err := r.Svc.Membership.RequestsPage(ctx, in, firstOr(first), after, requestFaceSelection(ctx, nodes...))
	if err != nil {
		return nil, err
	}
	result := &model.MembershipRequestConnection{Edges: make([]model.MembershipRequestEdge, 0, len(page.IDs)), TotalCount: &page.Total,
		PageInfo: &model.PageInfo{HasNextPage: page.HasNext, HasPreviousPage: after != nil}}
	for _, id := range page.IDs { // the page admitted each request and its resource's face: a missing one is a fault
		view := page.Views.Requests[id]
		if view == nil {
			return nil, fmt.Errorf("request %s left its snapshot: %w", id, domain.ErrUnavailable)
		}
		request, err := membershipRequestModel(view, page.Faces)
		if err == nil && request == nil {
			err = fmt.Errorf("request %s resource unfaced: %w", id, domain.ErrUnavailable)
		}
		if err != nil {
			return nil, err
		}
		result.Edges = append(result.Edges, model.MembershipRequestEdge{Node: request, Cursor: app.KeysetCursor(view.Record.CreatedAt, id)})
	}
	if n := len(result.Edges); n > 0 {
		result.PageInfo.StartCursor, result.PageInfo.EndCursor = &result.Edges[0].Cursor, &result.Edges[n-1].Cursor
	}
	return result, nil
}

func (r *Resolver) Viewer() generated.ViewerResolver { return &viewerResolver{r} }

type viewerResolver struct{ *Resolver }

func (r *viewerResolver) PendingInvitations(ctx context.Context, _ *model.Viewer) ([]model.MembershipRequest, error) {
	return r.pendingRequests(ctx, func(p *app.PendingMemberships) []uuid.UUID { return p.Invitations })
}

func (r *viewerResolver) PendingApplications(ctx context.Context, _ *model.Viewer) ([]model.MembershipRequest, error) {
	return r.pendingRequests(ctx, func(p *app.PendingMemberships) []uuid.UUID { return p.Applications })
}

// pendingRequests answers either list from the operation's one pending read, selected for both lists the viewer asks.
func (r *Resolver) pendingRequests(ctx context.Context, list func(*app.PendingMemberships) []uuid.UUID) ([]model.MembershipRequest, error) {
	both := childSelections(ctx, []ast.SelectionSet{graphql.GetFieldContext(ctx).Parent.Field.Selections}, "pendingInvitations", "pendingApplications")
	pending, err := r.Svc.Membership.PendingMemberships(ctx, requestFaceSelection(ctx, both...))
	if err != nil {
		return nil, err
	}
	ids := list(pending)
	result := make([]model.MembershipRequest, 0, len(ids))
	for _, id := range ids {
		view := pending.Views.Requests[id]
		if view == nil {
			continue
		}
		request, err := membershipRequestModel(view, pending.Faces)
		if err != nil {
			return nil, err
		}
		if request != nil {
			result = append(result, *request)
		}
	}
	return result, nil
}

func (r *Resolver) Membership() generated.MembershipResolver { return &membershipResolver{r} }

type membershipResolver struct{ *Resolver }

func (r *membershipResolver) Status(ctx context.Context, obj *model.Membership) (model.MembershipStatus, error) {
	status, err := r.status(ctx, obj)
	return model.MembershipStatus(status), err
}

// status is the standing the page read for the face, else the operation's.
func (r *membershipResolver) status(ctx context.Context, obj *model.Membership) (string, error) {
	if obj.Header != nil && obj.Header.Details.PageMembership != nil {
		return obj.Header.Details.PageMembership.Status, nil
	}
	return r.Svc.Membership.MembershipStatus(ctx, obj.SpaceID, obj.Roles)
}

func (r *membershipResolver) carried(obj *model.Membership) *app.PageMembership {
	if obj.Header == nil {
		return nil
	}
	return obj.Header.Details.PageMembership
}

// carriedRequests are the ids of the open requests the faces of a page carry: their views are one batch, however many faces
// ask a request or a joining preview.
func carriedRequests(document app.BootDocument) []uuid.UUID {
	var ids []uuid.UUID
	for _, face := range document {
		if page := face.Details.PageMembership; page != nil && page.RequestID != uuid.Nil {
			ids = append(ids, page.RequestID)
		}
	}
	return ids
}

func (r *membershipResolver) Request(ctx context.Context, obj *model.Membership) (*model.MembershipRequest, error) {
	selections := graphql.GetFieldContext(ctx).Field.Selections
	if fields, _ := requestSummarySelection(graphql.GetOperationContext(ctx), []ast.SelectionSet{selections}); obj.Header != nil && fields != nil {
		if page := obj.Header.Details.PageMembership; page != nil && page.RequestSelected {
			if page.Request == nil {
				return nil, nil
			}
			return membershipRequestModel(&app.RequestView{Record: page.Request}, obj.Document)
		}
	}
	views, id, err := r.Svc.Membership.OpenRequest(ctx, obj.SpaceID, r.carried(obj), carriedRequests(obj.Document))
	if err != nil || id == uuid.Nil {
		return nil, err
	}
	only := &app.RequestViews{Requests: map[uuid.UUID]*app.RequestView{}}
	if view := views.Requests[id]; view != nil {
		only.Requests[id] = view
	}
	requests, err := r.projectRequests(ctx, only, selections)
	return requests[id], err
}

// WouldJoin previews an open request's joining spaces; a member joins nothing. Without a request the preview is
// the admitted joinSpace placements for the current actor.
func (r *membershipResolver) WouldJoin(ctx context.Context, obj *model.Membership) ([]model.JoiningSpace, error) {
	if obj.Header != nil && obj.Header.Details.IsActor {
		return []model.JoiningSpace{}, nil // an organization associate does not join any spaces
	}
	status, err := r.status(ctx, obj)
	if err != nil || status == "MEMBER" {
		return []model.JoiningSpace{}, err
	}
	views, id, err := r.Svc.Membership.OpenRequest(ctx, obj.SpaceID, r.carried(obj), carriedRequests(obj.Document))
	if err != nil {
		return nil, err
	}
	if view := views.Requests[id]; view != nil && view.WouldJoin != nil {
		return joiningSpaces(view.WouldJoin), nil
	}
	spaces, err := r.Svc.Membership.JoinPreview(ctx, obj.Header)
	return joiningSpaces(spaces), err
}

func joiningSpaces(spaces []app.JoiningSpace) []model.JoiningSpace {
	result := make([]model.JoiningSpace, 0, len(spaces))
	for _, space := range spaces {
		segments := make([]string, len(space.Path))
		for i, part := range space.Path {
			segments[i] = url.PathEscape(part)
		}
		result = append(result, model.JoiningSpace{DisplayName: space.DisplayName, URL: "/" + strings.Join(segments, "/")})
	}
	return result
}

func (r *mutationResolver) ResendInvitation(ctx context.Context, id uuid.UUID) (*model.MembershipRequest, error) {
	resent, err := r.Svc.Membership.ResendInvitation(ctx, id)
	if err != nil {
		return nil, err
	}
	requests, err := r.membershipRequests(ctx, []uuid.UUID{resent}, graphql.GetFieldContext(ctx).Field.Selections)
	if err != nil {
		return nil, err
	}
	if requests[resent] == nil {
		return nil, fmt.Errorf("resent request %s: %w", resent, domain.ErrNotFound)
	}
	return requests[resent], nil
}
