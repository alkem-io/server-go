package spine

import (
	"bytes"
	"fmt"
	"math"
	"slices"

	"github.com/google/uuid"
)

type HandleKey struct {
	EntityType string
	Scope      uuid.UUID // Actual entity parent.
	Handle     string
}

type HandleHoldings struct {
	Handles map[HandleKey]uuid.UUID
}

// PreparedHandleIntent is supplied by a family before its one graph mint. Source is opaque receipt metadata.
// Scope is the actual nonzero parent UUID; nil input pointers mean unknown facts.
type PreparedHandleIntent struct {
	EntityID   uuid.UUID
	EntityType string
	Scope      *uuid.UUID
	MintInput  *string
	Source     struct {
		Table string
		Key   *uuid.UUID
	}
	Kind LegacyFamily
}

type CandidateRequest struct {
	EntityType string
	Scope      uuid.UUID
	MintInput  string
	Attempt    int32
}

// HandleCandidate contains native handle_candidate / handle_allowed answers.
type HandleCandidate struct {
	Handle  string
	Allowed bool
}

type CandidateSet map[CandidateRequest]HandleCandidate

type HandleAssignment struct {
	Intent PreparedHandleIntent
	Handle string
}

// HandleProposal is an in-memory proposal, never an application or receipt-wire format.
// Every supplied intent survives, including source provenance.
type HandleProposal struct {
	Handles []HandleAssignment
}

// ProposeHandles is pure. Missing requests require native SQL before a complete proposal exists.
// The lowest UUID bytes are selected for each conflicting spelling.
func ProposeHandles(intents []PreparedHandleIntent, candidates CandidateSet, holdings HandleHoldings,
) (*HandleProposal, []CandidateRequest, error) {
	ordered, err := orderHandleIntents(intents)
	if err != nil {
		return nil, nil, err
	}
	return proposeHandles(ordered, candidates, holdings)
}

func orderHandleIntents(intents []PreparedHandleIntent) ([]PreparedHandleIntent, error) {
	seen := make(map[uuid.UUID]bool, len(intents))
	for _, intent := range intents {
		if intent.EntityID == uuid.Nil || seen[intent.EntityID] {
			return nil, ErrHandleFactsUnknown
		}
		seen[intent.EntityID] = true
		if err := handleFacts(intent); err != nil {
			return nil, err
		}
	}
	ordered := slices.Clone(intents)
	slices.SortFunc(ordered, func(a, b PreparedHandleIntent) int { return bytes.Compare(a.EntityID[:], b.EntityID[:]) })
	return ordered, nil
}

// VC's additional global pool is a planner key only; holdings and intents retain actual parents.
type handleCollisionKey struct {
	EntityType string
	Parent     uuid.UUID
	Handle     string
}

func collisionKey(key HandleKey) handleCollisionKey {
	if key.EntityType == "virtual_contributor" {
		return handleCollisionKey{EntityType: key.EntityType, Handle: key.Handle}
	}
	return handleCollisionKey{EntityType: key.EntityType, Parent: key.Scope, Handle: key.Handle}
}

func candidateRequest(intent PreparedHandleIntent, attempt int32) CandidateRequest {
	return CandidateRequest{EntityType: intent.EntityType, Scope: *intent.Scope, MintInput: *intent.MintInput, Attempt: attempt}
}

func proposeHandles(ordered []PreparedHandleIntent, candidates CandidateSet, holdings HandleHoldings,
) (*HandleProposal, []CandidateRequest, error) {
	allocated, missing := protectedBareHandles(ordered, candidates)
	if len(missing) != 0 {
		return nil, missing, nil
	}
	occupied := make(map[handleCollisionKey]uuid.UUID, len(holdings.Handles))
	for key, owner := range holdings.Handles {
		occupied[collisionKey(key)] = owner
	}
	proposal := &HandleProposal{Handles: make([]HandleAssignment, 0, len(ordered))}
	for _, intent := range ordered {
		for attempt := int32(0); ; attempt++ {
			request := candidateRequest(intent, attempt)
			candidate, ok := candidates[request]
			if !ok {
				missing = append(missing, request)
				break
			}
			key := collisionKey(HandleKey{EntityType: intent.EntityType, Scope: *intent.Scope, Handle: candidate.Handle})
			if candidate.Allowed && available(occupied, key, intent.EntityID) && available(allocated, key, intent.EntityID) {
				allocated[key] = intent.EntityID
				proposal.Handles = append(proposal.Handles, HandleAssignment{Intent: intent, Handle: candidate.Handle})
				break
			}
			if attempt == math.MaxInt32 {
				return nil, nil, fmt.Errorf("handle pre-pass: native integer attempt bound exhausted")
			}
		}
	}
	if len(missing) != 0 {
		return nil, distinctCandidateRequests(missing), nil
	}
	return proposal, nil, nil
}

func protectedBareHandles(ordered []PreparedHandleIntent, candidates CandidateSet) (map[handleCollisionKey]uuid.UUID, []CandidateRequest) {
	allocated := make(map[handleCollisionKey]uuid.UUID, len(ordered))
	missing := make([]CandidateRequest, 0)
	for _, intent := range ordered {
		request := candidateRequest(intent, 0)
		candidate, ok := candidates[request]
		if !ok {
			missing = append(missing, request)
			continue
		}
		key := collisionKey(HandleKey{EntityType: intent.EntityType, Scope: *intent.Scope, Handle: candidate.Handle})
		if candidate.Allowed {
			if _, claimed := allocated[key]; !claimed {
				allocated[key] = intent.EntityID
			}
		}
	}
	return allocated, distinctCandidateRequests(missing)
}

func distinctCandidateRequests(requests []CandidateRequest) []CandidateRequest {
	seen := make(map[CandidateRequest]bool, len(requests))
	unique := requests[:0]
	for _, request := range requests {
		if !seen[request] {
			unique = append(unique, request)
			seen[request] = true
		}
	}
	return unique
}

func available(occupied map[handleCollisionKey]uuid.UUID, key handleCollisionKey, entity uuid.UUID) bool {
	owner, exists := occupied[key]
	return !exists || owner == entity
}
