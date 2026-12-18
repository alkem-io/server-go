package postgres

import (
	"cmp"
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func (r spaceWrites) SpaceMovePlacement(ctx context.Context, space, parent uuid.UUID) (app.SpaceMovePlacement, error) {
	row, err := r.q.SpaceMovePlacement(ctx, sqlc.SpaceMovePlacementParams{Space: space, Parent: parent})
	if err != nil {
		return app.SpaceMovePlacement{}, mapErr(err)
	}
	var maximum *int
	if row.MaxDepth != nil {
		depth := int(*row.MaxDepth)
		maximum = &depth
	}
	return app.SpaceMovePlacement{
		CurrentParent: row.CurrentParent, SourceRoot: row.SourceRoot, SourceAccount: *row.SourceAccount,
		DestinationRoot: row.DestinationRoot, OldDepth: int(row.OldDepth), NewDepth: int(row.NewDepth),
		SubtreeHeight: int(row.SubtreeHeight), MaxDepth: maximum, SourceVisibility: row.SourceVisibility, Cyclic: row.Cyclic,
	}, nil
}

func (r spaceWrites) SpaceMovePlans(ctx context.Context, account uuid.UUID) ([]app.SpacePlan, error) {
	return (&graphCreationTx{r.transaction}).SpacePlans(ctx, account)
}

func (r spaceWrites) AssignMovedSpacePlan(ctx context.Context, space, actor, plan uuid.UUID) error {
	return (&graphCreationTx{r.transaction}).AssignSpacePlans(ctx, space, actor, &plan)
}

func (r spaceWrites) SetSpaceAccount(ctx context.Context, space uuid.UUID, previous *uuid.UUID, account uuid.UUID) error {
	n, err := r.q.SetSpaceMoveAccount(ctx, sqlc.SetSpaceMoveAccountParams{Space: space, Previous: previous, Account: account})
	if err == nil && n != 1 {
		return domain.ErrConflict
	}
	return mapErr(err)
}

func (r spaceWrites) SetSpaceVisibility(ctx context.Context, space uuid.UUID, visibility string) error {
	written, err := r.q.UpsertSpaceFacts(ctx, sqlc.UpsertSpaceFactsParams{ID: space,
		StringFacts: []string{"visibility"}, Strings: []string{visibility}})
	if err == nil && written != 1 {
		return domain.ErrInvalid
	}
	r.recordAccessChange(accessSubtree, space)
	return mapErr(err)
}

func (r spaceWrites) SpaceStatusEdge(ctx context.Context, space uuid.UUID, event string) (app.SpaceStatusEdge, error) {
	row, err := r.q.SpaceStatusEdge(ctx, sqlc.SpaceStatusEdgeParams{ID: space, Event: event})
	return app.SpaceStatusEdge{Root: row.Root, Next: row.NextState, Privilege: row.Privilege}, mapErr(err)
}

func (r spaceWrites) ReparentSpace(ctx context.Context, space, expectedParent, parent uuid.UUID) error {
	pairs, err := spaceAdminPairs(ctx, r.q, space) // the admins and the former parent
	if err != nil {
		return mapErr(err)
	}
	n, err := r.q.ReparentSpace(ctx, sqlc.ReparentSpaceParams{Space: space, Parent: parent, ExpectedParent: expectedParent})
	if err != nil || n != 1 {
		return cmp.Or(mapErr(err), domain.ErrConflict)
	}
	moved, err := spaceAdminPairs(ctx, r.q, space) // and the new one
	if err != nil {
		return mapErr(err)
	}
	r.recordAccessChange(accessSubtree, space)
	return mapErr(r.followSubspaceAdmins(ctx, append(pairs, moved...)))
}

func (r spaceWrites) SpaceMoveRoleHolders(ctx context.Context, space, destinationRoot uuid.UUID, includeDescendants, keepAdmins bool) ([]app.SpaceMoveRoleHolder, error) {
	rows, err := r.q.SpaceMoveRoleHolders(ctx, sqlc.SpaceMoveRoleHoldersParams{
		Space: space, DestinationRoot: destinationRoot, IncludeDescendants: includeDescendants, KeepAdmins: keepAdmins,
	})
	holders := make([]app.SpaceMoveRoleHolder, len(rows))
	for i, row := range rows {
		holders[i] = app.SpaceMoveRoleHolder{Credential: row.Credential, Actor: row.Actor, DestinationMember: row.DestinationMember}
	}
	return holders, mapErr(err)
}

func (r spaceWrites) SpaceMovePendingRequests(ctx context.Context, space uuid.UUID, includeDescendants bool) ([]app.SpaceMoveRequest, error) {
	rows, err := r.q.SpaceMovePendingRequests(ctx, sqlc.SpaceMovePendingRequestsParams{Space: space, IncludeDescendants: includeDescendants})
	requests := make([]app.SpaceMoveRequest, len(rows))
	for i, row := range rows {
		requests[i] = app.SpaceMoveRequest{ID: row.ID, Kind: row.Kind, State: row.State}
	}
	return requests, mapErr(err)
}

func (r spaceWrites) SpaceMoveMembership() app.MembershipTx {
	return &membershipTx{r.transaction}
}

func (r spaceWrites) AgentKnowledgeConversion(ctx context.Context, agent uuid.UUID) (uuid.UUID, uuid.UUID, error) {
	row, err := r.q.AgentKnowledgeConversion(ctx, agent)
	if errors.Is(err, pgx.ErrNoRows) {
		err = &app.ValidationError{Message: "the virtual contributor must select a space on its own account", Cause: domain.ErrInvalid}
	}
	return row.Source, row.Destination, mapErr(err)
}

func (r spaceWrites) KnowledgeConversionPosts(ctx context.Context, source uuid.UUID) ([]app.KnowledgeConversionPost, error) {
	rows, err := r.q.KnowledgeConversionPosts(ctx, source)
	if err != nil {
		return nil, mapErr(err)
	}
	posts := make([]app.KnowledgeConversionPost, len(rows))
	for i, row := range rows {
		posts[i] = app.KnowledgeConversionPost{ID: row.ID, Kind: row.Kind}
	}
	return posts, nil
}

func (r spaceWrites) SelectOwnedAgentKnowledge(ctx context.Context, agent, source, destination uuid.UUID) error {
	n, err := r.q.SelectOwnedAgentKnowledge(ctx, sqlc.SelectOwnedAgentKnowledgeParams{
		Agent: agent, Source: source, Destination: destination,
	})
	if err == nil && n != 1 {
		return domain.ErrConflict
	}
	r.recordAccessChange(accessSubtree, entity.PlatformID)
	return mapErr(err)
}

func (s *Store) ReadAgentKnowledge(ctx context.Context, id uuid.UUID) (app.AgentKnowledge, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.AgentKnowledge, error) {
		row, err := bound.q.ReadAgentKnowledge(ctx, id)
		knowledge := app.AgentKnowledge{Kind: row.Kind, Space: row.Space, ReferencePrivilege: row.ReferencePrivilege}
		if row.OwnedKnowledge {
			knowledge.ContentsVisible = &row.ContentsVisible
		}
		return knowledge, mapErr(err)
	})
}
