package spine

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// PrepareHandles reads the caller's target transaction before target DML. No graph is created here.
// T1.10 owns application and rollback; unknown required source facts fail closed.
func PrepareHandles(ctx context.Context, tx pgx.Tx, intents []PreparedHandleIntent) (*HandleProposal, error) {
	ordered, err := orderHandleIntents(intents)
	if err != nil {
		return nil, err
	}
	holdings, err := readHandleHoldings(ctx, tx, ordered)
	if err != nil {
		return nil, err
	}
	candidates := make(CandidateSet)
	for {
		proposal, missing, err := proposeHandles(ordered, candidates, holdings)
		if err != nil {
			return nil, err
		}
		if len(missing) != 0 {
			if err := readHandleCandidates(ctx, tx, ordered, missing, candidates); err != nil {
				return nil, err
			}
			continue
		}
		return proposal, nil
	}
}

func readHandleHoldings(ctx context.Context, tx pgx.Tx, intents []PreparedHandleIntent) (HandleHoldings, error) {
	parents := make([]uuid.UUID, 0, len(intents))
	seen := make(map[uuid.UUID]bool)
	vcs := false
	for _, intent := range intents {
		if !seen[*intent.Scope] {
			parents = append(parents, *intent.Scope)
			seen[*intent.Scope] = true
		}
		vcs = vcs || intent.EntityType == "virtual_contributor"
	}
	rows, err := tx.Query(ctx, `SELECT entity_type::text,parent_id,handle,id FROM entity
  WHERE handle IS NOT NULL AND (parent_id=ANY($1::uuid[]) OR ($2 AND entity_type='virtual_contributor'))`, parents, vcs)
	if err != nil {
		return HandleHoldings{}, fmt.Errorf("handle pre-pass: read target handles: %w", err)
	}
	defer rows.Close()
	handles := make(map[HandleKey]uuid.UUID)
	for rows.Next() {
		var key HandleKey
		var id uuid.UUID
		if err := rows.Scan(&key.EntityType, &key.Scope, &key.Handle, &id); err != nil {
			return HandleHoldings{}, fmt.Errorf("handle pre-pass: decode target handle: %w", err)
		}
		handles[key] = id
	}
	if err := rows.Err(); err != nil {
		return HandleHoldings{}, fmt.Errorf("handle pre-pass: read target handles: %w", err)
	}
	rows.Close()
	return HandleHoldings{Handles: handles}, nil
}

func readHandleCandidates(ctx context.Context, tx pgx.Tx, intents []PreparedHandleIntent, requests []CandidateRequest, candidates CandidateSet) error {
	parentTypes := make(map[uuid.UUID]string, len(intents))
	for _, intent := range intents {
		parentTypes[intent.EntityID] = intent.EntityType
	}
	types := make([]string, len(requests))
	parents := make([]uuid.UUID, len(requests))
	names := make([]string, len(requests))
	attempts := make([]int32, len(requests))
	preparedParentTypes := make([]*string, len(requests))
	for i, request := range requests {
		types[i], parents[i], names[i], attempts[i] = request.EntityType, request.Scope, request.MintInput, request.Attempt
		if parentType, ok := parentTypes[request.Scope]; ok {
			preparedParentTypes[i] = &parentType
		}
	}
	rows, err := tx.Query(ctx, `SELECT r.type,r.parent,r.name,r.attempt,c.handle,
  handle_allowed(r.type::authz_entity_type,r.parent,c.handle,r.prepared_parent_type::authz_entity_type)
  FROM unnest($1::text[],$2::uuid[],$3::text[],$4::integer[],$5::text[]) AS r(type,parent,name,attempt,prepared_parent_type)
  CROSS JOIN LATERAL (SELECT handle_candidate(r.name,r.attempt) AS handle) c`, types, parents, names, attempts, preparedParentTypes)
	if err != nil {
		return fmt.Errorf("handle pre-pass: native candidates: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var request CandidateRequest
		var candidate HandleCandidate
		var allowed *bool
		if err := rows.Scan(&request.EntityType, &request.Scope, &request.MintInput, &request.Attempt, &candidate.Handle, &allowed); err != nil {
			return fmt.Errorf("handle pre-pass: decode native candidate: %w", err)
		}
		if allowed == nil {
			return ErrHandleFactsUnknown
		}
		candidate.Allowed = *allowed
		candidates[request] = candidate
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("handle pre-pass: native candidates: %w", err)
	}
	return nil
}
