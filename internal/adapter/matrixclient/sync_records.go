package matrixclient

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

// receipts renders a room's receipt records as one m.receipt event (target → receipt type → user → {ts, thread_id}).
// A private receipt only ever reaches its owner: the read side returns it to nobody else.
func (r eventRender) receipts(recs []app.SyncStateRecord) (map[string]any, error) {
	content := map[string]any{}
	for _, rec := range recs {
		if rec.Channel != "receipt" {
			continue
		}
		target := Event(*rec.RelationID)
		who := rec.SenderID
		if rec.OwnerActorID != nil {
			who = rec.OwnerActorID
		}
		user := r.IDs.User(*who)
		receipt := map[string]any{"ts": rec.CreatedAt.UnixMilli()}
		thread, err := receiptThread(rec.Payload)
		if err != nil {
			return nil, err
		}
		if thread != "" {
			receipt["thread_id"] = thread
		}
		byType, _ := content[target].(map[string]any)
		if byType == nil {
			byType = map[string]any{}
			content[target] = byType
		}
		users, _ := byType[rec.WireType].(map[string]any)
		if users == nil {
			users = map[string]any{}
			byType[rec.WireType] = users
		}
		users[user] = receipt
	}
	if len(content) == 0 {
		return nil, nil
	}
	return map[string]any{"type": "m.receipt", "content": content}, nil
}

// receiptThread maps a receipt category (carrier-primitive §4) to its wire thread_id: none for unthreaded, "main",
// or the root's event ID.
func receiptThread(payload json.RawMessage) (string, error) {
	var p struct {
		Category string `json:"category"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return "", err
	}
	switch rest, isRoot := strings.CutPrefix(p.Category, "root:"); {
	case p.Category == "unthreaded":
		return "", nil
	case p.Category == "main":
		return "main", nil
	case isRoot:
		root, err := canonicalUUID(rest)
		if err != nil {
			return "", fmt.Errorf("receipt category %q: %w", p.Category, err)
		}
		return Event(root), nil
	}
	return "", fmt.Errorf("undeclared receipt category %q", p.Category)
}

// accountData renders one account-data record. Its state key is the declared wire type (device-suffixed types
// included); fully_read points at its target event; a stored tick renders as its kind's declared wire type with
// {kind, scope, version} (undeclared ticks never reach here); every other type carries its stored value.
func accountData(rec app.SyncStateRecord) (map[string]any, error) {
	if rec.State == "tick" {
		var t struct {
			Kind    string    `json:"kind"`
			Scope   uuid.UUID `json:"scope"`
			Version int64     `json:"version"`
		}
		if err := json.Unmarshal(rec.Payload, &t); err != nil {
			return nil, fmt.Errorf("tick %s: %w", rec.ID, err)
		}
		return map[string]any{"type": rec.WireType, "content": map[string]any{"kind": t.Kind, "scope": t.Scope, "version": t.Version}}, nil
	}
	if rec.Kind == "fully_read" {
		target := Event(*rec.RelationID)
		return map[string]any{"type": *rec.StateKey, "content": map[string]any{"event_id": target}}, nil
	}
	var p struct {
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(rec.Payload, &p); err != nil {
		return nil, fmt.Errorf("account data %s without a value", rec.ID)
	}
	return map[string]any{"type": *rec.StateKey, "content": p.Value}, nil
}
