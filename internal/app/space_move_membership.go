package app

import (
	"context"
	"slices"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type SpaceMoveRoleHolder struct {
	Credential, Actor uuid.UUID
	DestinationMember bool
}

type SpaceMoveRequest struct {
	ID          uuid.UUID
	Kind, State string
}

func moveSpaceMembership(ctx context.Context, tx Transaction, id uuid.UUID, placement SpaceMovePlacement, promoting, autoInvite bool, message *string) error {
	if message != nil && utf8.RuneCountInString(*message) > 500 {
		return &ValidationError{Message: "the invitation message may have at most 500 characters", Cause: domain.ErrInvalid}
	}
	crossRoot := !promoting && placement.SourceRoot != placement.DestinationRoot
	demoting := placement.NewDepth > placement.OldDepth
	if !crossRoot && placement.NewDepth == placement.OldDepth {
		return nil
	}
	repo := tx.SpaceWrites()
	membership := repo.SpaceMoveMembership()
	if err := retireMovedSpaceRequests(ctx, repo, membership, id, crossRoot); err != nil {
		return err
	}
	if !crossRoot && !demoting {
		return nil
	}
	holders, err := repo.SpaceMoveRoleHolders(ctx, id, placement.DestinationRoot, crossRoot, !crossRoot)
	if err != nil {
		return err
	}
	return replaceMovedSpaceRoles(ctx, tx, membership, id, holders, autoInvite && crossRoot, message)
}

func retireMovedSpaceRequests(ctx context.Context, repo SpaceWriteRepository, membership MembershipTx, id uuid.UUID, crossRoot bool) error {
	requests, err := repo.SpaceMovePendingRequests(ctx, id, crossRoot)
	if err != nil {
		return err
	}
	actor := VerdictActor(ctx)
	for _, request := range requests {
		state := "cancelled"
		if request.Kind == "membership_application" {
			state = "rejected"
		}
		if err := membership.SetRequestState(ctx, request.ID, request.State, state, &actor, nil); err != nil {
			return err
		}
		if err := membership.RetireRequestGrants(ctx, request.ID); err != nil {
			return err
		}
	}
	return nil
}

func replaceMovedSpaceRoles(ctx context.Context, tx Transaction, membership MembershipTx, id uuid.UUID, holders []SpaceMoveRoleHolder, autoInvite bool, message *string) error {
	credentials := make([]uuid.UUID, 0, len(holders))
	var invitees []uuid.UUID
	for _, holder := range holders {
		credentials = append(credentials, holder.Credential)
		if autoInvite && holder.DestinationMember && !slices.Contains(invitees, holder.Actor) {
			invitees = append(invitees, holder.Actor)
		}
	}
	if _, err := tx.Credentials().Revoke(ctx, credentials, nil); err != nil || len(invitees) == 0 {
		return err
	}
	return inviteMovedSpaceMembers(ctx, membership, id, invitees, message)
}

func inviteMovedSpaceMembers(ctx context.Context, tx MembershipTx, id uuid.UUID, actors []uuid.UUID, message *string) error {
	resource, err := tx.MembershipResource(ctx, id)
	if err != nil {
		return err
	}
	input := InviteInput{Actors: actors, Message: message}
	roles, err := inviteRoles(resource, input)
	if err != nil {
		return err
	}
	addresses := make([]inviteAddress, len(actors))
	for i := range actors {
		addresses[i].actor = &actors[i]
	}
	// The move already matched these users against the destination root community.
	plan, err := planInvites(ctx, tx, resource, roles, true, addresses)
	if err != nil {
		return err
	}
	for i, outcome := range plan.outcomes {
		if outcome.Outcome == inviteSent {
			if _, err := sendInvitation(ctx, tx, resource, roles, input, addresses[i], false, ""); err != nil {
				return err
			}
		}
	}
	return nil
}
