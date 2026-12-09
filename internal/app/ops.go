package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
)

var ErrPartitionMaintenanceDeferred = errors.New("partition maintenance deferred")

const SearchReindexKind = "search.reindex.v1"

type OpsService struct {
	Store                 Transactor
	Access                credential.AccessReader
	Guard                 Guard
	SearchEnabled         bool
	LookupIdentityBinding func(context.Context, uuid.UUID) (IdentityCaptureBinding, error)
	DeleteIdentity        func(context.Context, uuid.UUID) error
}

func (s *OpsService) deleteProviderIdentity(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	allowed, err := s.Access.HasPrivilege(ctx, VerdictActor(ctx), entity.PlatformID, "PLATFORM_USERS_ADMIN")
	if err != nil {
		return uuid.Nil, err
	}
	if !allowed {
		return uuid.Nil, domain.ErrForbidden
	}
	// An existing binding needs actor SCRUB so the local graph is erased with the provider identity.
	if _, err := s.LookupIdentityBinding(ctx, id); err == nil {
		return uuid.Nil, domain.ErrConflict
	} else if !errors.Is(err, domain.ErrNotFound) {
		return uuid.Nil, err
	}
	if err := s.DeleteIdentity(ctx, id); err != nil {
		return uuid.Nil, fmt.Errorf("delete provider identity: %w (%s)", domain.ErrUnavailable, err.Error())
	}
	entry := audit.Write{Category: "platform_operations", Action: "delete-identity", Outcome: "identity_deleted",
		InitiatorRole: audit.InitiatorPlatformAdmin, SubjectID: &id}
	err = s.Store.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		return tx.Audit().Append(ctx, &entry)
	})
	return entry.ID, err
}

func (s *OpsService) Run(ctx context.Context, command string, args json.RawMessage) (uuid.UUID, json.RawMessage, error) {
	switch command {
	case "delete-identity":
		var params map[string]uuid.UUID
		if err := json.Unmarshal(args, &params); err != nil || len(params) != 1 || params["kratosId"] == uuid.Nil {
			return uuid.Nil, nil, domain.ErrInvalid
		}
		receipt, err := s.deleteProviderIdentity(ctx, params["kratosId"])
		return receipt, nil, err
	case "outbox-replay":
		return s.replayOutbox(ctx, args)
	case "prune-notifications":
		return s.pruneNotifications(ctx, args)
	default:
		return uuid.Nil, nil, domain.ErrInvalid
	}
}

func SearchReindexCommand(auditID *uuid.UUID) kind.OutboxEvent {
	payload, _ := json.Marshal(struct {
		AuditID *uuid.UUID `json:"audit_id,omitempty"`
	}{auditID})
	return kind.OutboxEvent{Kind: SearchReindexKind, AggregateID: entity.PlatformID, Payload: payload}
}

// RequestReindex commits the operator's audit and the search command together.
func (s *OpsService) RequestReindex(ctx context.Context) (bool, uuid.UUID, error) {
	allowed, err := s.Guard.CheckPrivilege(ctx, VerdictActor(ctx), entity.PlatformID, "PLATFORM_OPERATIONS_ADMIN")
	if err != nil {
		return false, uuid.Nil, err
	}
	if !allowed {
		return false, uuid.Nil, domain.ErrForbidden
	}
	entry := &audit.Write{Category: "platform_operations", Action: "reindex", Outcome: audit.OutcomeRequested,
		InitiatorRole: audit.InitiatorPlatformAdmin, SubjectID: &entity.PlatformID}
	err = s.Store.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		if err := tx.Audit().Append(ctx, entry); err != nil || !s.SearchEnabled {
			return err
		}
		return tx.Enqueue(ctx, []kind.OutboxEvent{SearchReindexCommand(&entry.ID)})
	})
	if err != nil {
		return false, uuid.Nil, err
	}
	return s.SearchEnabled, entry.ID, nil
}

type InboxPruneResult struct {
	RemovedCountOutsideRetentionPeriod int64 `json:"removedCountOutsideRetentionPeriod"`
	RemovedCountExceedingUserLimit     int64 `json:"removedCountExceedingUserLimit"`
}

func (s *OpsService) pruneNotifications(ctx context.Context, args json.RawMessage) (uuid.UUID, json.RawMessage, error) {
	if err := writer(ctx); err != nil {
		return uuid.Nil, nil, err
	}
	var params map[string]json.RawMessage
	if len(bytes.TrimSpace(args)) > 0 && (json.Unmarshal(args, &params) != nil || len(params) != 0) {
		return uuid.Nil, nil, domain.ErrInvalid
	}
	entry := &audit.Write{Category: "platform_operations", Action: "prune-notifications",
		InitiatorRole: audit.InitiatorPlatformAdmin, Outcome: audit.OutcomeCompleted}
	err := s.Store.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		allowed, err := tx.Credentials().HasPrivilege(ctx, VerdictActor(ctx), entity.PlatformID, "PLATFORM_OPERATIONS_ADMIN")
		if err != nil {
			return err
		}
		if !allowed {
			return domain.ErrForbidden
		}
		result, err := tx.PruneNotificationInbox(ctx)
		if err != nil {
			return err
		}
		entry.Payload, err = json.Marshal(result)
		if err != nil {
			return err
		}
		return tx.Audit().Append(ctx, entry)
	})
	return entry.ID, entry.Payload, err
}
