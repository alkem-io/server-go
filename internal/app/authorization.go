package app

import (
	"context"

	"github.com/google/uuid"
)

// AuthorizationPrivilege is validated against the canonical DB enum at the
// adapter boundary. It is not a client-defined role or an alias expansion.
type AuthorizationPrivilege string

type AuthorizationRelation string

type AuthorizationDemand struct {
	Target    uuid.UUID
	Privilege AuthorizationPrivilege
}

// AuthorizationProof is the declared algebra's proof, not a credential witness
// or a sufficient mutation lock set.
type AuthorizationProof struct {
	GrantID       int64
	Criterion     int64
	Origin        uuid.UUID
	Privilege     AuthorizationPrivilege
	Path          []uuid.UUID
	BasePrivilege AuthorizationPrivilege
	ImplicationID *int64
}

type AuthorizationDecision struct {
	Target    uuid.UUID
	Privilege AuthorizationPrivilege
	Allowed   bool
	// Nil means proofs were not requested; a proved denial has an empty slice.
	Proofs []AuthorizationProof
}

// BoundAuthorization is provided by an existing bound transaction. It never
// accepts a subject override or opens an independent transaction. Empty demands
// still validate identity/input; unsupported or missing rows return an error.
// Each call observes its statement snapshot and does not use the request cache.
type BoundAuthorization interface {
	EvaluateAuthorization(ctx context.Context, demands []AuthorizationDemand, proofs bool) ([]AuthorizationDecision, error)
}
