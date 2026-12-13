package app

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type FileReferenceRepairCount struct {
	CarriersChanged          int `json:"carriersChanged"`
	FilesPlaced              int `json:"filesPlaced"`
	ReferencesRemoved        int `json:"referencesRemoved"`
	MessagesWithForeignFiles int `json:"messagesWithForeignFiles,omitempty"`
}

func (c FileReferenceRepairCount) Add(other FileReferenceRepairCount) FileReferenceRepairCount {
	c.CarriersChanged += other.CarriersChanged
	c.FilesPlaced += other.FilesPlaced
	c.ReferencesRemoved += other.ReferencesRemoved
	c.MessagesWithForeignFiles += other.MessagesWithForeignFiles
	return c
}

func (s *OpsService) repairFileReferences(ctx context.Context, args json.RawMessage) (uuid.UUID, json.RawMessage, error) {
	if err := s.platformOperation(ctx, "PLATFORM_OPERATIONS_ADMIN"); err != nil {
		return uuid.Nil, nil, err
	}
	var params map[string]json.RawMessage
	if len(bytes.TrimSpace(args)) > 0 && (json.Unmarshal(args, &params) != nil || len(params) != 0) {
		return uuid.Nil, nil, domain.ErrInvalid
	}
	if s.RepairFileReferences == nil {
		return uuid.Nil, nil, domain.ErrUnavailable
	}
	counts, err := s.RepairFileReferences(ctx)
	if err != nil {
		return uuid.Nil, nil, err
	}
	output, err := json.Marshal(counts)
	if err != nil {
		return uuid.Nil, nil, err
	}
	entry := &audit.Write{Category: "platform_operations", Action: "repair-file-references", Outcome: audit.OutcomeCompleted,
		InitiatorRole: audit.InitiatorPlatformAdmin, SubjectID: &entity.PlatformID, Payload: output}
	id, err := s.recordOperation(ctx, entry)
	return id, output, err
}
