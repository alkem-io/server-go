package app

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/kind"
)

// SpaceWriteService serves the space settings intents (pin/reorder, subspace default, updateSpace).
type SpaceWriteService struct {
	Tx Transactor
}

type SpaceWriteRepository interface {
	BoundAuthorization
	DeleteSpacePlan(ctx context.Context, id uuid.UUID) (DeleteBlockerRows, error)
	RelocateDeletedSpace(ctx context.Context, space uuid.UUID, subtree []uuid.UUID, actor uuid.UUID) (*uuid.UUID, error)
	TransferAdmission(ctx context.Context, id, account uuid.UUID) (TransferAdmission, error)
	TransferParent(ctx context.Context, id, source, target uuid.UUID) error
	SpaceMovePlacement(ctx context.Context, space, parent uuid.UUID) (SpaceMovePlacement, error)
	SpaceMovePlans(ctx context.Context, account uuid.UUID) ([]SpacePlan, error)
	AssignMovedSpacePlan(ctx context.Context, space, actor, plan uuid.UUID) error
	SetSpaceAccount(ctx context.Context, space uuid.UUID, previous *uuid.UUID, account uuid.UUID) error
	SetSpaceVisibility(ctx context.Context, space uuid.UUID, visibility string) error
	SpaceStatusEdge(ctx context.Context, space uuid.UUID, event string) (SpaceStatusEdge, error)
	ReparentSpace(ctx context.Context, space, expectedParent, parent uuid.UUID) error
	SpaceMoveRoleHolders(ctx context.Context, space, destinationRoot uuid.UUID, includeDescendants, keepAdmins bool) ([]SpaceMoveRoleHolder, error)
	SpaceMovePendingRequests(ctx context.Context, space uuid.UUID, includeDescendants bool) ([]SpaceMoveRequest, error)
	SpaceMoveMembership() MembershipTx
	AgentKnowledgeConversion(ctx context.Context, agent uuid.UUID) (source, destination uuid.UUID, err error)
	KnowledgeConversionPosts(ctx context.Context, source uuid.UUID) ([]KnowledgeConversionPost, error)
	SelectOwnedAgentKnowledge(ctx context.Context, agent, source, destination uuid.UUID) error
	// Subspace answers the space parent of a subspace; nil for a top-level space, ErrNotFound for anything else.
	Subspace(ctx context.Context, id uuid.UUID) (*uuid.UUID, error)
	// Children returns the parent's direct subspaces with their sort orders.
	Children(ctx context.Context, parent uuid.UUID) (map[uuid.UUID]int32, error)
	SetPinned(ctx context.Context, id uuid.UUID, pinned bool) error
	SetSortOrders(ctx context.Context, ids []uuid.UUID, orders []int32) error
	TemplateSlot(ctx context.Context, owner uuid.UUID, slot string, stage *uuid.UUID) (TemplateSlotRule, error)
	BindTemplateDefault(ctx context.Context, owner uuid.UUID, slot string, stage, template *uuid.UUID) error
	SpaceHandleChange(ctx context.Context, id uuid.UUID, handle string) (required []string, changingSubspace, changing bool, err error)
	// SetAudience writes a space's privacy fact for the audience; a target that is not a space is not found.
	SetAudience(ctx context.Context, id uuid.UUID, audience string) error
	Update(ctx context.Context, id uuid.UUID, update SpaceUpdate) ([]kind.OutboxEvent, error)
}

// TemplateSlotRule is a template_slot row as seen from one owner: Owned is false when the owner is not the slot's.
type TemplateSlotRule struct {
	Kind  AuthorizationEntityKind
	Level *int32
	Owned bool
}

const privilegeUpdate = "UPDATE"

const subspaceSortStep = 10 // legacy space.service.ts:1478: steps of 10 leave room for untouched siblings

// PinSubspace sets a subspace's pinned flag under UPDATE on its parent (legacy space.resolver.mutations.ts:340-358).
func (s *SpaceWriteService) PinSubspace(ctx context.Context, id uuid.UUID, pinned bool) error {
	return s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		repo := tx.SpaceWrites()
		parent, err := repo.Subspace(ctx, id)
		if err != nil {
			return err
		}
		if parent == nil {
			return fmt.Errorf("pin %s: not a subspace: %w", id, domain.ErrNotFound)
		}
		if err := writer(ctx); err != nil {
			return err
		}
		if err := requireDemands(ctx, repo, *parent, privilegeUpdate); err != nil {
			return err
		}
		return repo.SetPinned(ctx, id, pinned)
	})
}

// ReorderSubspaces renumbers the listed direct subspaces of parent in the given order (legacy space.service.ts:1432-1497):
// duplicates are invalid, an id that is not a direct child is not found, the listed rows take min(listed)+(i+1)*10 and
// only changed rows are written.
func (s *SpaceWriteService) ReorderSubspaces(ctx context.Context, parent uuid.UUID, ids []uuid.UUID) error {
	if duplicate, ok := firstDuplicate(ids); ok {
		return fmt.Errorf("reorder %s: duplicate subspace %s: %w", parent, duplicate, domain.ErrInvalid)
	}
	return s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		repo := tx.SpaceWrites()
		if err := writer(ctx); err != nil {
			return err
		}
		if err := requireDemands(ctx, repo, parent, privilegeUpdate); err != nil {
			return err
		}
		children, err := repo.Children(ctx, parent)
		if err != nil {
			return err
		}
		var minimum int32
		for i, id := range ids {
			order, ok := children[id]
			if !ok {
				return fmt.Errorf("reorder %s: %s is not a direct subspace: %w", parent, id, domain.ErrNotFound)
			}
			if i == 0 || order < minimum {
				minimum = order
			}
		}
		var changed []uuid.UUID
		var orders []int32
		for i, id := range ids {
			if order := minimum + int32(i+1)*subspaceSortStep; children[id] != order {
				changed, orders = append(changed, id), append(orders, order)
			}
		}
		if len(changed) == 0 {
			return nil
		}
		return repo.SetSortOrders(ctx, changed, orders)
	})
}

// SetTemplateDefault binds (or, with a nil template, clears) the owner's slot under UPDATE on the owner;
// the template needs the caller's READ and the slot's kind/level, else DEFAULT_UNAVAILABLE names the
// slot. The stage slot additionally requires an owned core.stage choice.
func (s *SpaceWriteService) SetTemplateDefault(ctx context.Context, owner uuid.UUID, slot string, stage, template *uuid.UUID) error {
	if (slot == "stage") != (stage != nil) {
		return fmt.Errorf("stage is required exactly for the stage slot: %w", domain.ErrInvalid)
	}
	return s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		repo := tx.SpaceWrites()
		if err := writer(ctx); err != nil {
			return err
		}
		if err := requireDemands(ctx, repo, owner, privilegeUpdate); err != nil {
			return err
		}
		return bindTemplateDefault(ctx, tx, owner, slot, stage, template)
	})
}

func bindTemplateDefault(ctx context.Context, tx Transaction, owner uuid.UUID, slot string, stage, template *uuid.UUID) error {
	repo := tx.SpaceWrites()
	rule, err := repo.TemplateSlot(ctx, owner, slot, stage)
	if err != nil {
		return err
	}
	if !rule.Owned {
		return fmt.Errorf("slot %q is not declared for %s: %w", slot, owner, domain.ErrInvalid)
	}
	if template != nil {
		state, err := readTemplateState(ctx, tx.TemplateUse(), VerdictActor(ctx), *template, rule.Kind)
		if err == nil && rule.Level != nil && (state.Level == nil || *state.Level != *rule.Level) {
			err = domain.ErrInvalid
		}
		if err != nil {
			return &TemplateDefaultUnavailable{Slot: slot, Err: err}
		}
	}
	return repo.BindTemplateDefault(ctx, owner, slot, stage, template)
}

// SetSpaceAudience writes who may read a space, at every level, under UPDATE; the
// verdicts follow live from the one fact, as legacy's privacy.mode (space.resolver.mutations.ts:153-185) without its
// authorization reset (space.service.ts:1258-1281).
func (s *SpaceWriteService) SetSpaceAudience(ctx context.Context, id uuid.UUID, audience string) error {
	return s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		if err := writer(ctx); err != nil {
			return err
		}
		if err := requireDemands(ctx, tx.SpaceWrites(), id, privilegeUpdate); err != nil {
			return err
		}
		return tx.SpaceWrites().SetAudience(ctx, id, audience)
	})
}

// SpaceStatusEdge is the declared space lifecycle edge an event takes from a space's stored status: its next status and
// privilege, both empty when the event is undeclared there; Root is false for a subspace.
type SpaceStatusEdge struct {
	Root            bool
	Next, Privilege string
}

// SetSpaceStatus (legacy adminUpdateSpaceVisibility, space.resolver.mutations.ts:197-240): a declared event moves
// a root space's status under its edge's one privilege, as legacy gated on ACCOUNT_LICENSE_MANAGE alone (the licence
// manager need not read the space); subspaces read their root's (legacy refused them, space.service.ts:1032), and the
// change is recorded as legacy's platform resource audit.
func (s *SpaceWriteService) SetSpaceStatus(ctx context.Context, id uuid.UUID, event string) error {
	return s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		if err := writer(ctx); err != nil {
			return err
		}
		repo := tx.SpaceWrites()
		edge, err := repo.SpaceStatusEdge(ctx, id, event)
		if err != nil {
			return err
		}
		if !edge.Root || edge.Next == "" {
			return domain.ErrInvalid
		}
		allowed, err := tx.Credentials().HasPrivilege(ctx, VerdictActor(ctx), id, edge.Privilege)
		if err != nil {
			return err
		}
		if !allowed {
			return domain.ErrForbidden
		}
		if err := repo.SetSpaceVisibility(ctx, id, edge.Next); err != nil {
			return err
		}
		payload, _ := json.Marshal(struct {
			Visibility string `json:"visibility"`
		}{edge.Next})
		return tx.Audit().Append(ctx, &audit.Write{Category: "platform_resource", Action: "visibility_changed", SubjectID: &id,
			InitiatorRole: audit.InitiatorPlatformAdmin, Outcome: audit.OutcomeCompleted, Payload: payload})
	})
}

// writer refuses a space write by no actor: an anonymous caller writes nothing.
func writer(ctx context.Context) error {
	if actor := ActorFrom(ctx); actor.Anonymous || actor.Effective == uuid.Nil {
		return domain.ErrForbidden
	}
	return nil
}

// requireDemands asks READ and each privilege on target in one evaluation: no READ is not found, a missing privilege
// is forbidden.
func requireDemands(ctx context.Context, auth BoundAuthorization, target uuid.UUID, privileges ...string) error {
	demands := make([]AuthorizationDemand, 0, 1+len(privileges))
	demands = append(demands, AuthorizationDemand{target, AuthorizationPrivilege(credential.PrivilegeRead().String())})
	for _, p := range privileges {
		demands = append(demands, AuthorizationDemand{target, AuthorizationPrivilege(p)})
	}
	return requireDecisions(ctx, auth, demands)
}

// requireDecisions evaluates demands at once; the first is the visibility demand (denied → not found), the rest must hold.
func requireDecisions(ctx context.Context, auth BoundAuthorization, demands []AuthorizationDemand) error {
	decisions, err := auth.EvaluateAuthorization(ctx, demands, false)
	if err != nil {
		return err
	}
	allowed := make(map[AuthorizationDemand]bool, len(decisions))
	for _, d := range decisions {
		allowed[AuthorizationDemand{d.Target, d.Privilege}] = d.Allowed
	}
	if !allowed[demands[0]] {
		return fmt.Errorf("%s on %s: %w", demands[0].Privilege, demands[0].Target, domain.ErrNotFound)
	}
	for _, d := range demands[1:] {
		if !allowed[d] {
			return fmt.Errorf("%s on %s: %w", d.Privilege, d.Target, domain.ErrForbidden)
		}
	}
	return nil
}
