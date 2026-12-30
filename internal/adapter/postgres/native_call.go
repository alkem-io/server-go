package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

const delayedCallKind = "delayed_call_leave"

func (s *Store) WithMatrixCalls(enabled bool) *Store {
	configured := *s
	configured.matrixCalls = enabled
	return &configured
}

func (s *Store) WriteCallEvent(ctx context.Context, event app.CallEvent) (id uuid.UUID, err error) {
	err = s.writeRoomMessage(ctx, func(ctx context.Context, bound *BoundStore) error {
		id, err = bound.writeCallEvent(ctx, event)
		return err
	})
	return id, mapErr(err)
}

func (s *BoundStore) admitCall(ctx context.Context, room uuid.UUID, kind string) error {
	_, err := s.q.NativeMessageSendAllowed(ctx, sqlc.NativeMessageSendAllowedParams{
		Room: room, Privilege: sqlc.AuthzPrivilegeCREATEMESSAGE, EventKind: kind,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrForbidden
	}
	return err
}

func (s *BoundStore) writeCallEvent(ctx context.Context, event app.CallEvent) (uuid.UUID, error) {
	kind, payload := "call_member", []byte(event.Content)
	if event.StateKey == nil {
		kind = "call_notify"
		var err error
		payload, err = json.Marshal(app.CallSignal{Type: event.Type, Content: event.Content})
		if err != nil {
			return uuid.Nil, err
		}
	}
	if err := s.admitCall(ctx, event.Room, kind); err != nil {
		return uuid.Nil, err
	}
	input := sqlc.InsertNativeMessageParams{Room: event.Room, EventKind: kind,
		StateKey: event.StateKey, Payload: payload}
	if event.Txn != "" {
		device, _ := app.MessageIdentityFrom(ctx)
		key := callSignalRetryKey(app.ActorFrom(ctx).Effective, device.DeviceID, event.Room, event.Txn)
		hash := sha256.Sum256(payload)
		input.RetryKey, input.RequestHash, input.TransactionID = key[:], hash[:], &event.Txn
	}
	result, _, err := s.persistNativeEvent(ctx, &input)
	if err != nil {
		return uuid.Nil, err
	}
	if result.Outcome == app.MessageInserted { // a retried signal inserts nothing, so it rings no one twice
		if err := s.recordCallRing(ctx, event, *result.RecordID); err != nil {
			return uuid.Nil, err
		}
		err = s.q.NotifyConversationUpdate(ctx, sqlc.NotifyConversationUpdateParams{
			RoomID: event.Room, WakeChannel: pgscope.NativeStreamChannel,
		})
	}
	return *result.RecordID, err
}

// recordCallRing commits a ringing signal's fact in its transaction, naming whom its m.mentions name; the ring purpose's
// ring rules decide who rings (#265).
func (s *BoundStore) recordCallRing(ctx context.Context, event app.CallEvent, message uuid.UUID) error {
	var ring struct {
		NotifyType       string `json:"notify_type"`
		NotificationType string `json:"notification_type"`
		Intent           string `json:"m.call.intent"`
		SentAt           int64  `json:"sender_ts"`
		Lifetime         int64  `json:"lifetime"`
	}
	if event.StateKey != nil || json.Unmarshal(event.Content, &ring) != nil || !app.MatrixRings(event.Type, ring.NotifyType, ring.NotificationType) {
		return nil
	}
	var mentions app.MessageMentions
	if event.Mentions != nil {
		mentions = *event.Mentions
	}
	_, refs := chatFactActors(ctx, event.Room, mentions.ActorIDs)
	// A ring that states when it was sent and how long it rings ends then (MSC4075 sender_ts and lifetime).
	var expires *int64
	if ring.SentAt > 0 && ring.Lifetime > 0 {
		expires = new(ring.SentAt + ring.Lifetime)
	}
	payload, _ := json.Marshal(struct {
		RoomID      uuid.UUID    `json:"room_id"`
		MessageID   uuid.UUID    `json:"message_id"`
		Operation   string       `json:"operation"`
		Mentioned   []uuid.UUID  `json:"mentioned_actor_ids,omitempty"`
		RoomMention bool         `json:"room_mention"`
		Refs        chatFactRefs `json:"refs"`
		Video       bool         `json:"video"` // a native app rings a video call as one (CallKit, TelecomManager)
		Expires     *int64       `json:"expires_ms,omitempty"`
	}{event.Room, message, "ring", mentions.ActorIDs, mentions.Room != nil && *mentions.Room, refs, ring.Intent == "video", expires})
	tx := transaction{BoundStore: s}
	return tx.enqueue(ctx, []kind.OutboxEvent{{Kind: chatCallRinging, AggregateID: event.Room, Payload: payload}}, nil, nil)
}

// callSignalRetryKey is the retry key of a call signal sent through PUT /send: one device's request, named by its
// transaction ID.
func callSignalRetryKey(actor uuid.UUID, device string, room uuid.UUID, transaction string) [32]byte {
	return sha256.Sum256([]byte("matrix-call-notify\x00" + actor.String() + "\x00" + device + "\x00" + room.String() + "\x00" + transaction))
}

func (s *Store) QueueCallLeave(ctx context.Context, leave app.DelayedCallLeave) (uuid.UUID, error) {
	key := uuid.New()
	if leave.Txn != "" {
		key = uuid.NewSHA1(app.VerdictActor(ctx), []byte("matrix-call-leave\x00"+leave.Room.String()+"\x00"+leave.Device+"\x00"+leave.Txn))
	}
	leave.Restart()
	value, _ := json.Marshal(leave) // fixed scalar fields
	err := s.writeRoomMessage(ctx, func(ctx context.Context, bound *BoundStore) error {
		if err := bound.admitCall(ctx, leave.Room, "call_member"); err != nil {
			return err
		}
		purpose, err := bound.q.NativeMatrixPreferenceBinding(ctx, delayedCallKind)
		if err != nil {
			return err
		}
		_, err = bound.q.CreateMatrixActorState(ctx, sqlc.CreateMatrixActorStateParams{Kind: purpose, Key: key.String(), Value: value})
		return err
	})
	return key, mapErr(err)
}

func (s *Store) UpdateCallLeave(ctx context.Context, key uuid.UUID, device, action string) error {
	return mapErr(s.writeRoomMessage(ctx, func(ctx context.Context, bound *BoundStore) error {
		purpose, err := bound.q.NativeMatrixPreferenceBinding(ctx, delayedCallKind)
		if err != nil {
			return err
		}
		raw, err := bound.q.ReadNativeCallLeave(ctx, sqlc.ReadNativeCallLeaveParams{Kind: purpose, Key: key})
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNotFound
		}
		if err != nil {
			return err
		}
		var leave app.DelayedCallLeave
		if err := json.Unmarshal(raw, &leave); err != nil {
			return err
		}
		if leave.Device != device {
			return domain.ErrNotFound
		}
		if action == "restart" {
			leave.Restart()
			value, _ := json.Marshal(leave) // fixed scalar fields
			changed, err := bound.q.UpdateMatrixActorState(ctx, sqlc.UpdateMatrixActorStateParams{
				Kind: purpose, Key: key.String(), Value: value, Previous: raw,
			})
			if err == nil && changed == 0 {
				return domain.ErrNotFound
			}
			return err
		}
		return bound.consumeCallLeave(ctx, purpose, key, raw, leave, action == "send")
	}))
}

func (s *BoundStore) consumeCallLeave(ctx context.Context, kind, key uuid.UUID, raw []byte, leave app.DelayedCallLeave, send bool) error {
	removed, err := s.q.ConsumeNativeCallLeave(ctx, sqlc.ConsumeNativeCallLeaveParams{Kind: kind, Key: key, Previous: raw})
	if err != nil {
		return err
	}
	if removed == 0 {
		return domain.ErrNotFound
	}
	if send {
		_, err = s.writeCallEvent(ctx, app.CallEvent{Room: leave.Room, StateKey: &leave.StateKey, Content: json.RawMessage(`{}`)})
		// Revoked room access consumes the old leave without publishing it.
		if errors.Is(err, domain.ErrForbidden) {
			return nil
		}
	}
	return err
}

func (s *Store) SweepCallLeaves(ctx context.Context) error {
	due, err := readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]sqlc.DueNativeCallLeavesRow, error) {
		return bound.q.DueNativeCallLeaves(ctx, delayedCallKind)
	})
	if err != nil {
		return err
	}
	for _, row := range due {
		var leave app.DelayedCallLeave
		if err := json.Unmarshal(row.Value, &leave); err != nil {
			return err
		}
		actor := app.WithActor(ctx, app.ActorContext{Requester: row.ActorID, Effective: row.ActorID})
		err := s.writeScopeMessage(actor, func(ctx context.Context, bound *BoundStore) error {
			return bound.consumeCallLeave(ctx, row.AttributeTypeID, row.DelayID, row.Value, leave, true)
		})
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return err
		}
	}
	return nil
}

// CallRoomStates is called with rooms already admitted in the same read snapshot.
func (s *Store) CallRoomStates(ctx context.Context, rooms []uuid.UUID) (map[uuid.UUID][]app.SyncStateEvent, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (map[uuid.UUID][]app.SyncStateEvent, error) {
		rows, err := bound.q.NativeCallRoomStates(ctx, rooms)
		if err != nil {
			return nil, err
		}
		states := make(map[uuid.UUID][]app.SyncStateEvent)
		for _, row := range rows {
			states[row.ScopeID] = append(states[row.ScopeID], app.SyncStateEvent{
				Type: app.MatrixCallMember, StateKey: *row.StateKey, Ref: *row.SenderID,
				Content: row.Payload, EventID: row.ID, At: time.UnixMilli(row.OriginServerTs),
			})
		}
		return states, nil
	})
}
