package app

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// ReferenceService replaces an owner's ordered references of one role: curated lists, trusted organisations, manual
// selections. A role is an entity_reference.role row; a new role is a row, never code.
type ReferenceService struct {
	Tx Transactor
}

// ReferenceRole is an entity_reference.role row as seen from one owner.
type ReferenceRole struct {
	Declared       bool
	Applicable     bool
	WritePrivilege string
	TargetTypes    []string
	MinTargets     *int32
	MaxTargets     *int32
	Curated        bool
}

type ReferenceTarget struct {
	Type     string
	TopLevel bool
}

type ReferenceRepository interface {
	BoundAuthorization
	Role(ctx context.Context, owner uuid.UUID, role string) (ReferenceRole, error)
	ReferenceTargetsByID(ctx context.Context, targets []uuid.UUID) (map[uuid.UUID]ReferenceTarget, error)
	ReferenceTargets(ctx context.Context, owner uuid.UUID, role string) ([]uuid.UUID, error)
	Replace(ctx context.Context, owner uuid.UUID, role string, targets []uuid.UUID) error
}

// internalReferenceWrite marks a role only its own intent writes (host beside space.account_id, a request's addressee).
const internalReferenceWrite = "internal"

// SetReferences admits the targets by the role's row (applies to the owner's type, declared target types, cardinality)
// and replaces the owner's rows of that role in order, preserving unseen curated items.
func (s *ReferenceService) SetReferences(ctx context.Context, owner uuid.UUID, role string, targets []uuid.UUID) error {
	if duplicate, ok := firstDuplicate(targets); ok {
		return fmt.Errorf("references of %s: duplicate target %s: %w", role, duplicate, domain.ErrInvalid)
	}
	return s.Tx.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		repo := tx.References()
		if err := writer(ctx); err != nil {
			return err
		}
		declared, err := repo.Role(ctx, owner, role)
		if err != nil {
			return err
		}
		if !declared.Declared || !declared.Applicable || declared.WritePrivilege == internalReferenceWrite {
			return fmt.Errorf("reference role %q is not writable on %s: %w", role, owner, domain.ErrInvalid)
		}
		if err := requireDemands(ctx, repo, owner, declared.WritePrivilege); err != nil {
			return err
		}
		ordered := targets
		if declared.Curated {
			ordered, err = mergeVisibleReferences(ctx, repo, owner, role, targets)
			if err != nil {
				return err
			}
		}
		if err := declared.admit(ctx, repo, role, targets, len(ordered)); err != nil {
			return err
		}
		return repo.Replace(ctx, owner, role, ordered)
	})
}

// Replace visible slots in the order supplied by the editor and keep unseen items in relative order.
func mergeVisibleReferences(ctx context.Context, repo ReferenceRepository, owner uuid.UUID, role string, targets []uuid.UUID) ([]uuid.UUID, error) {
	current, err := repo.ReferenceTargets(ctx, owner, role)
	if err != nil {
		return nil, err
	}
	ids := append(slices.Clone(current), targets...)
	if len(ids) == 0 {
		return targets, nil
	}
	demands := make([]AuthorizationDemand, 0, 2*len(ids))
	seen := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		if !seen[id] {
			demands = append(demands, AuthorizationDemand{Target: id, Privilege: "READ"}, AuthorizationDemand{Target: id, Privilege: "READ_META"})
			seen[id] = true
		}
	}
	decisions, err := repo.EvaluateAuthorization(ctx, demands, false)
	if err != nil {
		return nil, err
	}
	visible := make(map[uuid.UUID]bool, len(ids))
	for _, decision := range decisions {
		if decision.Allowed {
			visible[decision.Target] = true
		}
	}
	for _, id := range targets {
		if !visible[id] {
			return nil, domain.ErrNotFound
		}
	}
	ordered := make([]uuid.UUID, 0, len(current)+len(targets))
	remaining := targets
	for _, id := range current {
		if !visible[id] {
			ordered = append(ordered, id)
		} else if len(remaining) != 0 {
			ordered, remaining = append(ordered, remaining[0]), remaining[1:]
		}
	}
	return append(ordered, remaining...), nil
}

// admit checks the targets against the row: its cardinality and declared target types; an unknown target is not found.
func (declared ReferenceRole) admit(ctx context.Context, repo ReferenceRepository, role string, targets []uuid.UUID, n int) error {
	if declared.MinTargets != nil && n < int(*declared.MinTargets) || declared.MaxTargets != nil && n > int(*declared.MaxTargets) {
		return fmt.Errorf("reference role %q takes %v..%v targets: %w", role, declared.MinTargets, declared.MaxTargets, domain.ErrInvalid)
	}
	types, err := repo.ReferenceTargetsByID(ctx, targets)
	if err != nil {
		return err
	}
	for _, target := range targets {
		row, ok := types[target]
		if !ok {
			return fmt.Errorf("reference target %s: %w", target, domain.ErrNotFound)
		}
		if len(declared.TargetTypes) > 0 && !slices.Contains(declared.TargetTypes, row.Type) {
			return fmt.Errorf("reference role %q does not take a %s: %w", role, row.Type, domain.ErrInvalid)
		}
		if declared.Curated && !row.TopLevel {
			return fmt.Errorf("curated space must be top level: %w", domain.ErrInvalid)
		}
	}
	return nil
}

// firstDuplicate is the first id listed twice in an ordered list.
func firstDuplicate(ids []uuid.UUID) (uuid.UUID, bool) {
	seen := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			return id, true
		}
		seen[id] = true
	}
	return uuid.Nil, false
}
