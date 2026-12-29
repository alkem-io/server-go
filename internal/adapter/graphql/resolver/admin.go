package resolver

import (
	"context"
	"encoding/json"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func (r *mutationResolver) Ops(ctx context.Context, command string, args model.JSON) (*model.OpsResult, error) {
	if err := mounted(r.Svc.Ops); err != nil {
		return nil, err
	}
	if command == "reindex" {
		ok, receipt, err := r.Svc.Ops.RequestReindex(ctx)
		if err != nil {
			return nil, err
		}
		return &model.OpsResult{Command: command, Ok: ok, AuditEntryID: receipt}, nil
	}
	params, err := json.Marshal(args)
	if err != nil {
		return nil, domain.ErrInvalid
	}
	receipt, output, err := r.Svc.Ops.Run(ctx, command, params)
	if err != nil {
		return nil, err
	}
	return &model.OpsResult{Command: command, Ok: true, Output: output, AuditEntryID: receipt}, nil
}

func (r *mutationResolver) SetAttribute(ctx context.Context, input model.SetAttributeInput) (model.Node, error) {
	if input.Entity != entity.PlatformID || input.Namespace != "core" || input.Name != "platform_settings" || input.Key != nil {
		return nil, domain.ErrUnavailable
	}
	if err := mounted(r.Svc.Settings); err != nil {
		return nil, err
	}
	value, err := json.Marshal(input.Value)
	if err != nil {
		return nil, domain.ErrInvalid
	}
	if err := r.Svc.Settings.SetPlatformLists(ctx, value); err != nil {
		return nil, err
	}
	return &model.GenericNode{ID: input.Entity, EntityType: "platform", Privileges: []string{}}, nil
}

func (r *mutationResolver) SetPlatformWellKnownVirtualContributor(ctx context.Context, input model.SetPlatformWellKnownVirtualContributorInput) (*model.PlatformWellKnownVirtualContributors, error) {
	if err := mounted(r.Svc.Settings); err != nil {
		return nil, err
	}
	mappings, err := r.Svc.Settings.SetWellKnownVirtualContributor(ctx, string(input.WellKnown), input.VirtualContributorID)
	if err != nil {
		return nil, err
	}
	result := &model.PlatformWellKnownVirtualContributors{Mappings: make([]model.PlatformWellKnownVirtualContributorMapping, len(mappings))}
	for i, m := range mappings {
		result.Mappings[i] = model.PlatformWellKnownVirtualContributorMapping{WellKnown: model.VirtualContributorWellKnown(m.Marker), VirtualContributorID: m.Actor}
	}
	return result, nil
}

func (r *queryResolver) DeletePreflight(ctx context.Context, id uuid.UUID) (*model.DeletePreflight, error) {
	operation, selections := graphql.GetOperationContext(ctx), graphql.GetFieldContext(ctx).Field.Selections
	nodes := childSelections(ctx, childSelections(ctx, childSelections(ctx, []ast.SelectionSet{selections}, "blockers"), "samples"), "node")
	p, err := r.Svc.DeletePreflight.Preflight(ctx, id, nodeSelection(operation, nodes...))
	if err != nil {
		return nil, err
	}
	result := &model.DeletePreflight{Allowed: p.Allowed, ExternalSubscriptionLinked: p.SubscriptionLinked, SessionFresh: p.SessionFresh, Blockers: []model.DeleteBlocker{}}
	for _, g := range p.Blockers {
		blocker := model.DeleteBlocker{Kind: model.DeleteBlockerKind(g.Kind), ResourceKind: g.ResourceKind, Count: g.Total, Samples: []model.DeleteBlockerSample{}}
		for _, sample := range g.Samples { // named by its face and URL; a member without them is counted, never named
			header := p.Headers[sample.ID]
			if sample.Actor {
				header = p.Headers.Actor(sample.ID)
			}
			url := header.URL(p.Headers) // nil for a missing header
			if url == nil {
				continue
			}
			node, err := boundedNode(operation, header, p.Headers, nodes...)
			if err != nil {
				return nil, err
			}
			blocker.Samples = append(blocker.Samples, model.DeleteBlockerSample{Node: node, URL: *url, SelfResolvable: sample.Deletable})
		}
		result.Truncated = result.Truncated || blocker.Count > len(blocker.Samples)
		result.Blockers = append(result.Blockers, blocker)
	}
	return result, nil
}

func (r *queryResolver) AuditEntries(ctx context.Context, subject, initiator *uuid.UUID, category *string, from, to *time.Time, first *int, after *string) (*model.AuditEntryConnection, error) {
	operation := graphql.GetOperationContext(ctx)
	nodes := childSelections(ctx, childSelections(ctx, []ast.SelectionSet{graphql.GetFieldContext(ctx).Field.Selections}, "edges"), "node")
	faces := childSelections(ctx, nodes, "initiator", "effectiveActor", "subject")
	page, err := r.Svc.AuditRead.Entries(ctx, app.AuditQuery{Subject: subject, Initiator: initiator, Category: category, From: from, To: to},
		firstOr(first), after, app.AuditFaces{Selection: nodeSelection(operation, faces...), Subjects: len(childSelections(ctx, nodes, "subject")) > 0,
			Initiators: len(childSelections(ctx, nodes, "initiator")) > 0, EffectiveActors: len(childSelections(ctx, nodes, "effectiveActor")) > 0})
	if err != nil {
		return nil, err
	}
	result := &model.AuditEntryConnection{Edges: []model.AuditEntryEdge{}, TotalCount: &page.Total,
		PageInfo: &model.PageInfo{HasNextPage: page.HasNext, HasPreviousPage: after != nil}}
	for _, e := range page.Entries {
		entry := &model.AuditEntry{ID: e.ID, Category: e.Category, Action: e.Action, Initiator: requestActor(e.Initiator, page.Headers), InitiatorRole: e.InitiatorRole,
			EffectiveActor: requestActor(e.EffectiveActor, page.Headers), SubjectID: e.Subject, Outcome: e.Outcome, Payload: e.Payload, CorrelationID: e.Correlation, CreatedAt: e.CreatedAt}
		if e.Subject != nil {
			header := page.Headers[*e.Subject]
			if header == nil {
				header = page.Headers.Actor(*e.Subject)
			}
			if entry.Subject, err = boundedNode(operation, header, page.Headers, faces...); err != nil {
				return nil, err
			}
		}
		result.Edges = append(result.Edges, model.AuditEntryEdge{Node: entry, Cursor: app.KeysetCursor(e.CreatedAt, e.ID)})
	}
	if n := len(result.Edges); n > 0 {
		result.PageInfo.StartCursor, result.PageInfo.EndCursor = &result.Edges[0].Cursor, &result.Edges[n-1].Cursor
	}
	return result, nil
}

func (r *queryResolver) Identities(ctx context.Context, verification *model.IdentityVerificationFilter, first *int, after *string) (*model.ProviderIdentityConnection, error) {
	filter := model.IdentityVerificationFilterAll // an explicit null is the default
	if verification != nil {
		filter = *verification
	}
	page, err := r.Svc.IdentityRead.Identities(ctx, string(filter), firstOr(first), after)
	if err != nil {
		return nil, err
	}
	result := &model.ProviderIdentityConnection{Edges: []model.ProviderIdentityEdge{},
		PageInfo: &model.PageInfo{HasNextPage: page.HasNext, HasPreviousPage: after != nil, EndCursor: page.EndCursor}}
	for _, e := range page.Edges {
		result.Edges = append(result.Edges, model.ProviderIdentityEdge{Cursor: e.Cursor, Node: &e.Identity})
	}
	if len(result.Edges) > 0 {
		result.PageInfo.StartCursor = &result.Edges[0].Cursor
	}
	return result, nil
}
