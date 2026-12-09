package app

import (
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// Omission is a reference that copy_subtree could not include because the actor
// lacked READ on the source entity (path-only, no UUIDs exposed).
type Omission struct {
	Path string
	Code string
}

// CopyResult is the app-level view of a completed copy_subtree.
type CopyResult struct {
	Root      uuid.UUID
	Documents []domain.ReceiptDocument
	Omissions []Omission
}

// receiptDocJSON is the raw JSON shape of one documents[] entry.
type receiptDocJSON struct {
	ID       uuid.UUID               `json:"id"`
	Key      string                  `json:"key"`
	Engine   string                  `json:"engine"`
	Type     string                  `json:"type"`
	Artifact *domain.ReceiptArtifact `json:"artifact"`
	Assets   map[string]uuid.UUID    `json:"assets"`
}

// omissionJSON is the raw JSON shape of one omissions[] entry from copy_subtree.
type omissionJSON struct {
	Path string `json:"path"`
	Code string `json:"code"`
}

// copyPayload matches the jsonb return shape of copy_subtree().
type copyPayload struct {
	Root      uuid.UUID        `json:"root"`
	Documents []receiptDocJSON `json:"documents"`
	Omissions []omissionJSON   `json:"omissions"`
}

// ParseCopyReceipt parses the jsonb receipt from copy_subtree into a CopyResult.
// Exposed for use by postgres adapter tests that call copy_subtree directly.
func ParseCopyReceipt(raw json.RawMessage) (*CopyResult, error) {
	var payload copyPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("copy receipt: %w", err)
	}
	docs := make([]domain.ReceiptDocument, 0, len(payload.Documents))
	for _, d := range payload.Documents {
		docs = append(docs, domain.ReceiptDocument{
			ID:       d.ID,
			Engine:   d.Engine,
			DocType:  d.Type,
			Artifact: d.Artifact,
			Assets:   d.Assets,
		})
	}
	omissions := make([]Omission, len(payload.Omissions))
	for i, o := range payload.Omissions {
		omissions[i] = Omission(o)
	}
	return &CopyResult{Root: payload.Root, Documents: docs, Omissions: omissions}, nil
}
