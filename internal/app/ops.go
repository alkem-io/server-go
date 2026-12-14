package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/gabriel-vasile/mimetype"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
)

var ErrPartitionMaintenanceDeferred = errors.New("partition maintenance deferred")

const SearchReindexKind = "search.reindex.v1"

type AvatarRepairTarget struct {
	File             *uuid.UUID
	Bucket, Identity uuid.UUID
	Limit            int64
}

type OpsService struct {
	RepairFileReferences  func(context.Context) (map[string]FileReferenceRepairCount, error)
	AvatarRepairTarget    func(context.Context, uuid.UUID) (AvatarRepairTarget, error)
	AvatarPicture         func(context.Context, uuid.UUID, int64) ([]byte, error)
	AvatarAttachments     *FileAttachService
	AvatarFiles           InternalFileIngest
	Store                 Transactor
	Access                credential.AccessReader
	Guard                 Guard
	SearchEnabled         bool
	GeocodingEnabled      bool
	LookupIdentityBinding func(context.Context, uuid.UUID) (IdentityCaptureBinding, error)
	DeleteIdentity        func(context.Context, uuid.UUID) error
}

func (s *OpsService) platformOperation(ctx context.Context, privilege string) error {
	allowed, err := s.Access.HasPrivilege(ctx, VerdictActor(ctx), entity.PlatformID, privilege)
	if err != nil {
		return err
	}
	if !allowed {
		return domain.ErrForbidden
	}
	return nil
}

func (s *OpsService) deleteProviderIdentity(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	if err := s.platformOperation(ctx, "PLATFORM_USERS_ADMIN"); err != nil {
		return uuid.Nil, err
	}
	// A bound actor's provider identity is deleted by parking the actor (parkActor), so an existing binding refuses this command.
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
	return s.recordOperation(ctx, &entry)
}

func (s *OpsService) recordOperation(ctx context.Context, entry *audit.Write) (uuid.UUID, error) {
	err := s.Store.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		return tx.Audit().Append(ctx, entry)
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
	case "refresh-avatars":
		var params map[string]uuid.UUID
		if err := json.Unmarshal(args, &params); err != nil || len(params) != 1 || params["profileId"] == uuid.Nil {
			return uuid.Nil, nil, domain.ErrInvalid
		}
		return s.refreshAvatar(ctx, params["profileId"])
	case "refresh-geo":
		return s.refreshGeo(ctx, args)
	case "repair-file-references":
		return s.repairFileReferences(ctx, args)
	case "outbox-replay":
		return s.replayOutbox(ctx, args)
	case "prune-notifications":
		return s.pruneNotifications(ctx, args)
	default:
		return uuid.Nil, nil, domain.ErrInvalid
	}
}

func (s *OpsService) refreshAvatar(ctx context.Context, profile uuid.UUID) (uuid.UUID, json.RawMessage, error) {
	if err := s.platformOperation(ctx, "PLATFORM_OPERATIONS_ADMIN"); err != nil {
		return uuid.Nil, nil, err
	}
	target, err := s.AvatarRepairTarget(ctx, profile)
	if err != nil {
		return uuid.Nil, nil, err
	}
	var candidate uuid.UUID
	if target.File == nil && target.Identity != uuid.Nil {
		var picture []byte
		picture, err = s.AvatarPicture(ctx, target.Identity, target.Limit)
		switch {
		case err != nil || len(picture) == 0:
		case s.AvatarFiles == nil:
			err = domain.ErrUnavailable
		default:
			candidate, err = s.AvatarFiles.Ingest(ctx, InternalFileCreate{Bucket: target.Bucket, Creator: AttributedActor(ctx), Name: "avatar", MIME: mimetype.Detect(picture).String(), Temporary: true}, picture)
		}
	}
	entry := &audit.Write{Category: "platform_operations", Action: "refresh-avatars", Outcome: audit.OutcomeCompleted,
		InitiatorRole: audit.InitiatorPlatformAdmin, SubjectID: &profile}
	if candidate != uuid.Nil && err == nil {
		var id uuid.UUID
		id, err = s.AvatarAttachments.Attach(ctx, FileAttachment{Owner: profile, File: candidate, Destination: "avatar", AvatarRepair: entry})
		target.File = &id
	}
	if err != nil {
		entry.Outcome = audit.OutcomeFailed
		candidate = uuid.Nil
	}
	if candidate == uuid.Nil {
		_, auditErr := s.recordOperation(ctx, entry)
		if err = errors.Join(err, auditErr); err != nil {
			return uuid.Nil, nil, err
		}
	}
	status := "already_local"
	switch {
	case target.File == nil:
		status = "source_absent"
	case *target.File == candidate:
		status = "repaired"
	}
	output, err := json.Marshal(map[string]any{"profileId": profile, "fileId": target.File, "status": status})
	return entry.ID, output, err
}

func (s *OpsService) refreshGeo(ctx context.Context, args json.RawMessage) (uuid.UUID, json.RawMessage, error) {
	if err := s.platformOperation(ctx, "PLATFORM_OPERATIONS_ADMIN"); err != nil {
		return uuid.Nil, nil, err
	}
	var params map[string]json.RawMessage
	if len(bytes.TrimSpace(args)) > 0 && (json.Unmarshal(args, &params) != nil || len(params) != 0) {
		return uuid.Nil, nil, domain.ErrInvalid
	}
	entry := &audit.Write{Category: "platform_operations", Action: "refresh-geo", Outcome: audit.OutcomeCompleted,
		InitiatorRole: audit.InitiatorPlatformAdmin, SubjectID: &entity.PlatformID}
	err := s.Store.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		const pageSize = 100
		queued := 0
		for after := uuid.Nil; s.GeocodingEnabled; {
			ids, err := tx.GeocodeCandidates(ctx, after, pageSize)
			if err != nil {
				return err
			}
			batch := make([]kind.OutboxEvent, len(ids))
			for i, id := range ids {
				batch[i] = AboutLocationFact(id)
			}
			if err := tx.Enqueue(ctx, batch); err != nil {
				return err
			}
			queued += len(batch)
			if len(ids) < pageSize {
				break
			}
			after = ids[len(ids)-1]
		}
		entry.Payload, _ = json.Marshal(map[string]any{"enabled": s.GeocodingEnabled, "queued": queued})
		return tx.Audit().Append(ctx, entry)
	})
	if err != nil {
		entry.Outcome, entry.Payload = audit.OutcomeFailed, nil
		_, receiptErr := s.recordOperation(ctx, entry)
		return uuid.Nil, nil, errors.Join(err, receiptErr)
	}
	return entry.ID, entry.Payload, nil
}

func SearchReindexCommand(auditID *uuid.UUID) kind.OutboxEvent {
	payload, _ := json.Marshal(struct {
		AuditID *uuid.UUID `json:"audit_id,omitempty"`
	}{auditID})
	return kind.OutboxEvent{Kind: SearchReindexKind, AggregateID: entity.PlatformID, Payload: payload}
}

// RequestReindex commits the operator's audit and the search command together.
func (s *OpsService) RequestReindex(ctx context.Context) (bool, uuid.UUID, error) {
	allowed, err := s.Guard.CheckPrivilege(ctx, VerdictActor(ctx), entity.PlatformID, credential.PrivilegePlatformOperationsAdmin())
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
