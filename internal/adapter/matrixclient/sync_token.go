package matrixclient

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

var ErrSyncToken = errors.New("invalid sync token")

// SyncTokens seals and opens authenticated sync, history and filter envelopes.
type SyncTokens struct{ key []byte }

func NewSyncTokens(key []byte) (*SyncTokens, error) {
	if len(key) < 32 {
		return nil, errors.New("sync token key must be at least 32 bytes")
	}
	return &SyncTokens{key: key}, nil
}

var b64 = base64.RawURLEncoding

// Token kinds: one key seals every server-private envelope, and the kind keeps one from being presented as another.
const (
	tokenFilter   = "f"
	tokenBackfill = "b"
)

type tokenEnvelope struct {
	K string          `json:"k"`
	V json.RawMessage `json:"v"`
}

func (t *SyncTokens) seal(kind string, v any) (string, error) {
	raw, err := json.Marshal(struct {
		K string `json:"k"`
		V any    `json:"v"`
	}{kind, v})
	if err != nil {
		return "", fmt.Errorf("seal %s token: %w", kind, err)
	}
	return b64.EncodeToString(raw) + "." + b64.EncodeToString(t.mac(raw)), nil
}

func (t *SyncTokens) open(token, kind string, v any) error {
	body, sig, ok := strings.Cut(token, ".")
	if !ok {
		return ErrSyncToken
	}
	raw, err := b64.DecodeString(body)
	if err != nil {
		return ErrSyncToken
	}
	want, err := b64.DecodeString(sig)
	if err != nil || !hmac.Equal(t.mac(raw), want) {
		return ErrSyncToken
	}
	var env tokenEnvelope
	if err := json.Unmarshal(raw, &env); err != nil || env.K != kind {
		return ErrSyncToken
	}
	if err := json.Unmarshal(env.V, v); err != nil {
		return fmt.Errorf("%w: %w", ErrSyncToken, err)
	}
	return nil
}

func (t *SyncTokens) mac(raw []byte) []byte {
	m := hmac.New(sha256.New, t.key)
	m.Write(raw)
	return m.Sum(nil)[:16]
}

type backfillBody struct {
	A     uuid.UUID                 `json:"a"`
	R     uuid.UUID                 `json:"r"`
	C     string                    `json:"c"`
	Since *app.ConversationSnapshot `json:"since,omitempty"`
}

// SealBackfill binds a room's backfill boundary (M2's history cursor) to the actor and room: prev_batch cannot be
// rebound to another room or user (cs-subset-design §3).
func (t *SyncTokens) SealBackfill(actor, room uuid.UUID, cursor string) (string, error) {
	return t.seal(tokenBackfill, backfillBody{A: actor, R: room, C: cursor})
}

// OpenBackfill returns the history cursor of a backfill token issued to this actor for this room.
func (t *SyncTokens) OpenBackfill(actor, room uuid.UUID, token string) (string, error) {
	b, err := t.openBackfill(actor, room, token)
	return b.C, err
}

func (t *SyncTokens) openBackfill(actor, room uuid.UUID, token string) (backfillBody, error) {
	var b backfillBody
	if err := t.open(token, tokenBackfill, &b); err != nil {
		return backfillBody{}, err
	}
	if b.A != actor || b.R != room {
		return backfillBody{}, ErrSyncToken
	}
	return b, nil
}

func (t *SyncTokens) openRoomPosition(actor, room uuid.UUID, token string) (*int64, *app.ConversationSnapshot, error) {
	cursor, err := t.openBackfill(actor, room, token)
	position, invalid := strconv.ParseInt(cursor.C, 10, 64)
	if err != nil || invalid != nil || position <= 0 {
		return nil, nil, ErrSyncToken
	}
	return &position, cursor.Since, nil
}

type filterBody struct {
	A uuid.UUID     `json:"a"`
	F classicFilter `json:"f"`
}

// SealFilter stores a normalized Classic filter in its ID, bound to the actor: no filter table.
func (t *SyncTokens) SealFilter(actor uuid.UUID, f classicFilter) (string, error) {
	return t.seal(tokenFilter, filterBody{A: actor, F: f})
}

func (t *SyncTokens) openFilter(actor uuid.UUID, token string) (classicFilter, error) {
	var b filterBody
	if err := t.open(token, tokenFilter, &b); err != nil {
		return classicFilter{}, err
	}
	if b.A != actor {
		return classicFilter{}, ErrSyncToken
	}
	return b.F, nil
}
