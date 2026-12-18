package app

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// RecipientScope is the pseudonymous usage identity of an e-mail recipient on a resource (the
// trimmed lower-case address plus the resource, domain-separated SHA-256 truncated to a UUID); no address or
// invitation id enters the usage row, so revoking and recreating an invitation cannot reset it.
func RecipientScope(resource uuid.UUID, recipient *string) uuid.UUID {
	if recipient == nil || strings.TrimSpace(*recipient) == "" {
		return uuid.Nil
	}
	sum := sha256.Sum256([]byte("message_budget_recipient\x00" + resource.String() + "\x00" + strings.ToLower(strings.TrimSpace(*recipient))))
	return uuid.UUID(sum[:16])
}

// ResendInvitation sends a pending e-mail invitation again (legacy resendPlatformInvitation,
// role.set.resolver.mutations.membership.ts:777-803): INVITE on its resource, the same invitation identity, the
// recipient's 300-second interval then both hourly pools in the one transaction, and membership.requested.v1
// for its delivery.
func (s *MembershipService) ResendInvitation(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	if err := writer(ctx); err != nil {
		return uuid.Nil, err
	}
	inviter := VerdictActor(ctx)
	err := s.Repo.WithMembership(ctx, func(ctx context.Context, tx MembershipTx) error {
		request, err := tx.Request(ctx, id)
		if err != nil {
			return err
		}
		if err := requireDemands(ctx, tx, request.Resource, "INVITE"); err != nil {
			return err
		}
		if !pendingEmailInvitation(request) {
			return fmt.Errorf("request %s is no pending e-mail invitation: %w", id, domain.ErrInvalid)
		}
		if err := tx.AdmitMessageBudgets(ctx, "invitation.email.resend", inviter, request.Resource, request.Email, 1); err != nil {
			return err
		}
		fact, err := membershipFact(ctx, tx, "membership.requested.v1", request.Resource, request.Roles,
			map[string]uuid.UUID{"effective": inviter}, map[string]any{"request_id": id, "direction": "outbound", "language": request.Language})
		if err != nil {
			return err
		}
		if err := tx.Enqueue(ctx, fact); err != nil || request.ResourceType != "organization" {
			return err
		}
		role, err := tx.Audit().AuthorisingRole(ctx, nil, organizationRequestOwners...)
		if err != nil || role == "" {
			return err
		}
		return recordMembership(ctx, tx, request, "resend", role, nil, nil)
	})
	if err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

func pendingEmailInvitation(request *MembershipRequestRecord) bool {
	return request.Kind == "platform_invitation" && !request.Expired && request.ProfileCreated != nil && !*request.ProfileCreated && request.Email != nil &&
		(request.State == "" || slices.Contains(pendingRequestStates, request.State))
}
