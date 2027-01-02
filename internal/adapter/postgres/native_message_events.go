package postgres

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/reporting"
)

const (
	chatMessageChanged = "chat.message.changed.v1"
	chatMessageSent    = "sent"
	chatMessageRemoved = "removed"
	chatCallRinging    = "chat.call.ringing.v1"
)

type chatMessageFact struct {
	RoomID            uuid.UUID   `json:"room_id"`
	MessageID         uuid.UUID   `json:"message_id"`
	Operation         string      `json:"operation"`
	ReplyToID         *uuid.UUID  `json:"reply_to_id,omitempty"`
	MentionedActorIDs []uuid.UUID `json:"mentioned_actor_ids,omitempty"`
	Attribution       struct {
		Effective uuid.UUID  `json:"effective"`
		Initiator *uuid.UUID `json:"initiator,omitempty"`
	} `json:"attribution"`
	Refs chatFactRefs `json:"refs"`
}

type chatFactRefs struct {
	Actors   []uuid.UUID `json:"actors"`
	Subjects []uuid.UUID `json:"subjects"`
}

func (s *BoundStore) recordNativeMessageChange(ctx context.Context, in nativeRoomMessage, record app.MessageRecord) error {
	switch record.Kind {
	case "text", "media":
		return s.recordNativeMessageText(ctx, in, record)
	case "replace":
		return s.recordNativeTextChange(ctx, in, *in.target, &record.ID)
	case "redaction":
		if in.admission.ReplacementRoot != uuid.Nil {
			return s.recordNativeTextChange(ctx, in, in.admission.ReplacementRoot, nil)
		}
		removed, err := s.recordNativeRedaction(ctx, in.room, *in.target, record.ID)
		if err != nil || !removed {
			return err
		}
		return s.recordNativeChatFact(ctx, in, *in.target, chatMessageRemoved, kind.OutboxEvent{}, nil)
	default:
		return nil
	}
}

// recordNativeTextChange records a message's text change: an edit, named by its own event, or a removed edit.
func (s *BoundStore) recordNativeTextChange(ctx context.Context, in nativeRoomMessage, original uuid.UUID, edit *uuid.UUID) error {
	fact := struct {
		RoomID            uuid.UUID    `json:"room_id"`
		MessageID         uuid.UUID    `json:"message_id"`
		EditID            *uuid.UUID   `json:"edit_id,omitempty"`
		MentionedActorIDs []uuid.UUID  `json:"mentioned_actor_ids,omitempty"`
		Refs              chatFactRefs `json:"refs"`
	}{RoomID: in.room, MessageID: original, EditID: edit}
	if in.intent.Mentions != nil { // an edit's top-level m.mentions: the people it newly mentions
		fact.MentionedActorIDs = in.intent.Mentions.ActorIDs
	}
	// Only the author edits a message, so the refs name the author an erasure suppresses the edit's deliveries for.
	_, fact.Refs = chatFactActors(ctx, in.room, fact.MentionedActorIDs)
	raw, _ := json.Marshal(fact)
	tx := transaction{BoundStore: s}
	return tx.enqueue(ctx, []kind.OutboxEvent{{Kind: app.NativeMessageTextChangedKind, AggregateID: in.room, Payload: raw}}, &in.admission.Authoring, nil)
}

func (s *BoundStore) recordNativeMessageText(ctx context.Context, in nativeRoomMessage, record app.MessageRecord) error {
	origin := record.OriginServerTS.UnixMilli()
	var activity kind.OutboxEvent
	a := in.admission
	source, ok := s.registry.roomActivity[[3]string{a.RoomKind, a.OwnerType, a.ContainerType}]
	if !ok && a.ContainerType != "" {
		source = s.registry.roomActivity[[3]string{a.RoomKind, a.OwnerType, ""}]
	}
	report := s.registry.reportingKinds[chatMessageChanged] && !a.Authoring && reporting.ChatRoom(a.RoomKind, a.OwnerType, a.ContainerType)
	observed := reporting.Snapshot{}
	if !a.Authoring && (source.Kind != "" || report) {
		path, err := s.q.RecordNativeMessageTextWithActivity(ctx, sqlc.RecordNativeMessageTextWithActivityParams{
			Room: in.room, OriginMs: origin, Owner: a.OwnerID, OwnerType: a.OwnerType,
			Container: a.ContainerID, ContainerType: a.ContainerType, Next: a.NextID, Report: report,
			OwnerHandle: a.OwnerHandle, ContainerHandle: a.ContainerHandle,
		})
		if err != nil {
			return err
		}
		if source.Kind != "" {
			activity = nativeRoomActivity(record, source, path, app.ActorFrom(ctx))
		}
		if report {
			observed = chatReportingSnapshot(in, path)
		}
	} else if err := s.q.RecordNativeMessageText(ctx, sqlc.RecordNativeMessageTextParams{Room: in.room, OriginMs: origin}); err != nil {
		return err
	}
	return s.recordNativeChatFact(ctx, in, record.ID, chatMessageSent, activity, &observed)
}

func (s *BoundStore) recordNativeChatFact(ctx context.Context, in nativeRoomMessage, messageID uuid.UUID, operation string, activity kind.OutboxEvent, observed *reporting.Snapshot) error {
	fact := chatMessageFact{RoomID: in.room, MessageID: messageID, Operation: operation}
	fact.Attribution.Effective = app.ActorFrom(ctx).Effective
	if operation == chatMessageSent {
		fact.ReplyToID = in.target
		if fact.ReplyToID == nil {
			fact.ReplyToID = in.root
		}
		if in.intent.Mentions != nil {
			fact.MentionedActorIDs = in.intent.Mentions.ActorIDs
		}
	}
	fact.Attribution.Initiator, fact.Refs = chatFactActors(ctx, in.room, fact.MentionedActorIDs)
	payload, _ := json.Marshal(fact) // Fixed typed fields always encode.
	events := []kind.OutboxEvent{{Kind: chatMessageChanged, AggregateID: in.room, Payload: payload}}
	if activity.Kind != "" {
		events = append(events, activity)
	}
	tx := transaction{BoundStore: s}
	return tx.enqueue(ctx, events, &in.admission.Authoring, observed)
}

// chatFactActors names the acting actor, whoever acted for it, and the mentioned actors.
func chatFactActors(ctx context.Context, room uuid.UUID, mentioned []uuid.UUID) (*uuid.UUID, chatFactRefs) {
	actor := app.ActorFrom(ctx)
	var initiator *uuid.UUID
	refs := chatFactRefs{Actors: []uuid.UUID{actor.Effective}, Subjects: []uuid.UUID{room}}
	if actor.Requester != actor.Effective {
		initiator = &actor.Requester
		refs.Actors = append(refs.Actors, actor.Requester)
	}
	if identity, ok := app.MessageIdentityFrom(ctx); ok && identity.Transport == app.MessageTransportServer {
		initiator = &identity.ServiceActorID
		refs.Actors = append(refs.Actors, identity.ServiceActorID)
	}
	for _, id := range mentioned {
		if !slices.Contains(refs.Actors, id) {
			refs.Actors = append(refs.Actors, id)
		}
	}
	return initiator, refs
}

func chatReportingSnapshot(in nativeRoomMessage, path []sqlc.RecordNativeMessageTextWithActivityRow) reporting.Snapshot {
	chain := make([]reporting.Node, 1, len(path)+1)
	chain[0] = reporting.Node{ID: in.room, EntityType: "room", RoomKind: in.admission.RoomKind}
	for _, row := range path {
		chain = append(chain, reporting.Node{ID: row.ID, EntityType: row.EntityType, Handle: row.Handle, Name: row.DisplayName,
			PostKind: row.PostKind, State: row.PostState})
	}
	return reporting.Snapshot{Chain: chain}
}
