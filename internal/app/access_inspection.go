package app

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain/audit"
)

type AccessInspectionSelection struct {
	Privileges, Proofs bool
}

// AccessInspectionDecision follows the native decision composite, including nested proof tuples.
type AccessInspectionDecision struct {
	Target    *uuid.UUID
	Privilege *AuthorizationPrivilege
	Allowed   bool
	Proofs    []AuthorizationProof
}

type AccessInspectionReason string

const (
	AccessInspectionReasonParked   AccessInspectionReason = "PARKED"
	AccessInspectionReasonInactive AccessInspectionReason = "INACTIVE"
)

type AccessInspection struct {
	Actor         uuid.UUID
	Target        uuid.UUID
	Privileges    []AuthorizationPrivilege
	Proofs        []AuthorizationProof
	SubjectReason *AccessInspectionReason
}

func (s *OpsService) InspectAccess(ctx context.Context, actor, target uuid.UUID, selection AccessInspectionSelection) (*AccessInspection, error) {
	payload, err := json.Marshal(struct {
		Actor uuid.UUID `json:"actor"`
	}{Actor: actor})
	if err != nil {
		return nil, fmt.Errorf("encode access inspection actor: %w", err)
	}
	var result *AccessInspection
	err = s.Store.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		doc, err := tx.InspectAccess(ctx, actor, target, selection)
		if err != nil {
			return err
		}
		entry := &audit.Write{Category: "platform_operations", Action: "inspect-access", Outcome: "allowed",
			InitiatorRole: audit.InitiatorPlatformAdmin,
			SubjectID:     &target, Payload: payload}
		if err := tx.Audit().Append(ctx, entry); err != nil {
			return err
		}
		result = doc
		return nil
	})
	return result, err
}
