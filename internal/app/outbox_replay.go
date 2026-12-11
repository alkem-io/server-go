package app

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func (s *OpsService) replayOutbox(ctx context.Context, args json.RawMessage) (uuid.UUID, json.RawMessage, error) {
	if err := writer(ctx); err != nil {
		return uuid.Nil, nil, err
	}
	var request struct {
		IDs        []string `json:"ids"`
		Capability string   `json:"capability"`
	}
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || len(request.IDs) == 0 || request.Capability == "" {
		return uuid.Nil, nil, domain.ErrInvalid
	}
	ids, seen := make([]int64, 0, len(request.IDs)), make(map[int64]bool, len(request.IDs))
	for _, text := range request.IDs {
		id, err := strconv.ParseInt(text, 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != text || seen[id] {
			return uuid.Nil, nil, domain.ErrInvalid
		}
		ids, seen[id] = append(ids, id), true
	}

	payload, err := json.Marshal(request)
	if err != nil {
		return uuid.Nil, nil, err
	}
	entry := &audit.Write{Category: "platform_operations", Action: "outbox-replay", Outcome: audit.OutcomeCompleted,
		InitiatorRole: audit.InitiatorPlatformAdmin, Payload: payload}
	err = s.Store.WithTx(ctx, func(ctx context.Context, tx Transaction) error {
		allowed, err := tx.Credentials().HasPrivilege(ctx, VerdictActor(ctx), entity.PlatformID, credential.PrivilegePlatformOperationsAdmin())
		if err != nil {
			return err
		}
		if !allowed {
			return domain.ErrForbidden
		}
		if err := tx.ReplayOutbox(ctx, ids, request.Capability); err != nil {
			return err
		}
		return tx.Audit().Append(ctx, entry)
	})
	return entry.ID, payload, err
}
