package matrixclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

// Envelopes renders the immutable part of every served event: type, room_id, sender, origin_server_ts, event_id,
// content, state_key when present and a redaction's redacts, never unsigned. Sync and the timeline routes serve it and it is measured at
// admission through ClientEventBytes, so later aggregations and bundles never count.
type Envelopes struct {
	IDs MatrixIDs
}

// NewEnvelopes is the deployment's one Envelopes, which cmd/core builds once for the sync routes and M3's renderer:
// the address codec over the validated configured server name and the core service actor resolved at startup
// (app.Services.CoreServiceActor), the sender of computed state. An invalid config or an unresolved service actor
// refuses startup.
func NewEnvelopes(cfg config.Matrix, coreServiceActor uuid.UUID) (Envelopes, error) {
	if err := cfg.Validate(); err != nil {
		return Envelopes{}, fmt.Errorf("matrix envelopes: %w", err)
	}
	if coreServiceActor == uuid.Nil {
		return Envelopes{}, errors.New("matrix envelopes: core service actor unresolved")
	}
	return Envelopes{IDs: MatrixIDs{Server: cfg.ServerName, System: coreServiceActor}}, nil
}

// ClientEventBytes is the admitted size of a record's event in its own room (app.NativeEventRenderer):
// the length of its canonicalEvent.
func (e Envelopes) ClientEventBytes(rec app.MessageRecord) (int, error) {
	b, err := e.canonicalEvent(rec.ScopeID, rec)
	return len(b), err
}

// canonicalEvent is a record's envelope in Matrix canonical JSON. Every ID is a fixed-length canonical UUID and
// origin_server_ts has 13 digits, so a candidate's size is exact before its message ID and send time are final.
func (e Envelopes) canonicalEvent(room uuid.UUID, rec app.MessageRecord) ([]byte, error) {
	ev, err := e.envelope(room, rec)
	if err != nil {
		return nil, err
	}
	return canonicalJSON(ev)
}

func (e Envelopes) envelope(room uuid.UUID, rec app.MessageRecord) (map[string]any, error) {
	if rec.SenderID == nil {
		return nil, fmt.Errorf("render %s: event has no sender", rec.ID)
	}
	typ, content, err := e.content(rec)
	if err != nil {
		return nil, fmt.Errorf("render %s: %w", rec.ID, err)
	}
	sender := e.IDs.User(*rec.SenderID)
	ev := map[string]any{"type": typ, "content": content, "sender": sender, "event_id": Event(rec.ID),
		"room_id": e.IDs.Room(room), "origin_server_ts": rec.OriginServerTS.UnixMilli()}
	if redacts, ok := content["redacts"]; ok {
		ev["redacts"] = redacts
	}
	if rec.Kind == "member" {
		if rec.StateKey == nil {
			return nil, fmt.Errorf("render %s: member event has no target", rec.ID)
		}
		member, err := uuid.Parse(*rec.StateKey)
		if err != nil {
			return nil, fmt.Errorf("render %s: invalid member target: %w", rec.ID, err)
		}
		ev["state_key"] = e.IDs.User(member)
	} else if rec.StateKey != nil {
		ev["state_key"] = *rec.StateKey
	}
	return ev, nil
}

// canonicalJSON encodes v as Matrix canonical JSON: keys sorted by codepoint, no insignificant whitespace, UTF-8
// unescaped. encoding/json sorts map keys and uses the shortest escapes except for HTML characters (switched off)
// and U+2028/U+2029, which it always escapes and canonical JSON writes raw.
func canonicalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] != '\\' {
			out = append(out, b[i])
			continue
		}
		if esc := string(b[i:min(i+6, len(b))]); esc == "\\u2028" || esc == "\\u2029" {
			out = utf8.AppendRune(out, 0x2028+rune(esc[5]-'8'))
			i += 5
			continue
		}
		out = append(out, b[i], b[i+1]) // an escape's first two bytes, so an escaped backslash never starts one
		i++
	}
	return out, nil
}
