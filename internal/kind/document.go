package kind

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/alkem-io/server-go/internal/domain"
)

// documentHandler is the kind handler for post_kind='document' (handler='document').
// Document posts carry live collaborative content (live_collab=true). SideEffects
// emits one initialisation command per factory-created document via the receipt.
type documentHandler struct{ Default }

func init() {
	RegisterPost("document", documentHandler{})
}

func (documentHandler) Validate(_ context.Context, input ValidateInput) (ValidateResult, error) {
	return validatePostOperation(input, requireJSONObject)
}

// SideEffects emits one init command per destination document in the factory receipt.
// A nil Receipt is legitimate for non-factory intents; a non-nil Receipt must produce
// exactly one event (never silently suppressed).
func (documentHandler) SideEffects(_ context.Context, c Created) ([]OutboxEvent, error) {
	if c.Receipt == nil {
		return nil, nil
	}
	rec := c.Receipt
	k := initKindFromReceipt(rec)
	payload, err := domain.InitializationFromReceipt(k, *rec)
	if err != nil {
		return nil, fmt.Errorf("init payload %s: %w", rec.ID, err)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode init payload %s: %w", rec.ID, err)
	}
	return []OutboxEvent{{Kind: k, AggregateID: rec.ID, Payload: raw}}, nil
}

// requireJSONObject is the minimum structural gate: a blueprint must be a JSON object,
// never null, an array, or a scalar. Handlers that need richer schema validation add it
// on top.
func requireJSONObject(input ValidateInput) (Blueprint, error) {
	bp := input.Blueprint
	if len(bp) == 0 {
		return nil, fmt.Errorf("blueprint: empty")
	}
	var top json.RawMessage
	if err := json.Unmarshal(bp, &top); err != nil {
		return nil, fmt.Errorf("blueprint: invalid JSON: %w", err)
	}
	if len(top) == 0 || top[0] != '{' {
		return nil, fmt.Errorf("blueprint: must be a JSON object")
	}
	return bp, nil
}

func initKindFromReceipt(rec *domain.ReceiptDocument) string {
	if rec.Engine == "yjs" {
		return "collab.seed.v1"
	}
	return "file.copy.v1"
}
