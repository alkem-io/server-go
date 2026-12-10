package app

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
)

// DeleteSpace moves the admitted leaf under the tombstones node and cuts every way into it, content kept.
func (s Creation) DeleteSpace(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	var parent uuid.UUID
	if err := writer(ctx); err != nil {
		return parent, err
	}
	err := s.Repo.WithCreation(ctx, func(ctx context.Context, tx CreationTx) error {
		plan, err := tx.SpaceWrites().DeleteSpacePlan(ctx, id)
		decision, err := checkedDeleteBlockers(plan, err)
		if err != nil {
			return err
		}
		if !decision.Allowed {
			return domain.ErrConflict
		}
		parent = *plan.Parent
		tree, err := tx.Posts().RetirementTree(ctx, id)
		if err != nil {
			return err
		}
		// A subspace committed after the plan statement (READ COMMITTED) would otherwise leave with its parent.
		if slices.ContainsFunc(tree, func(node PostRetirementNode) bool { return node.Depth == 1 && node.Type == "space" }) {
			return domain.ErrConflict
		}
		if err := tx.ParkVirtualContributors(ctx, plan.KnowledgeUsers, &id); err != nil {
			return err
		}
		if err := retireTemplateDefaults(ctx, tx, tree); err != nil {
			return err
		}
		subtree := make([]uuid.UUID, len(tree))
		for i, node := range tree {
			subtree[i] = node.ID
		}
		account, err := tx.SpaceWrites().RelocateDeletedSpace(ctx, id, subtree, VerdictActor(ctx))
		if err != nil {
			return err
		}
		if err := EntitySubtreesChanged(ctx, tx, id); err != nil {
			return err
		}
		// The former parent and account are what moving the space back needs.
		former, err := json.Marshal(map[string]any{"parent": parent, "account": account})
		if err != nil {
			return err
		}
		return tx.Audit().Append(ctx, &audit.Write{Category: "entity_tombstoned", Action: "deleteSpace", SubjectID: &id,
			InitiatorRole: audit.InitiatorSelf, Outcome: audit.OutcomeCommitted, Payload: former})
	})
	return parent, err
}
