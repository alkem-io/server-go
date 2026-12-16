package kind

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type MessageDeclaration struct {
	ID        uuid.UUID
	Namespace string
	Name      string
	Options   json.RawMessage
}

type MessageTarget struct {
	ID           uuid.UUID
	ScopeID      uuid.UUID
	SenderID     *uuid.UUID
	RelationKind *string
}

type MessageNormalizeInput struct {
	Schemas     MessageSchemaValidator
	Declaration MessageDeclaration
	ActorID     uuid.UUID
	DeviceID    string
	ScopeID     uuid.UUID
	Payload     json.RawMessage
	Target      *MessageTarget
	ReplyRootID *uuid.UUID // the explicit m.thread root, independent of Target (MSG-ELEMENT-THREADS)
}

type MessageSchemaValidator interface {
	Validate(namespace, name string, doc []byte) error
}

type NativeMessageIntent struct {
	Action        string
	Body          string
	TextType      string
	Format        string
	FormattedBody string
	FallingBack   *bool
	Key           string
	Reason        string
	FileID        *uuid.UUID
	LocatorID     *uuid.UUID
	MediaType     string
	Filename      *string
	Mentions      *MessageMentions
	NewMentions   *MessageMentions
	Extra         map[string]json.RawMessage
}

type MessageMentions struct {
	ActorIDs []uuid.UUID
	Room     *bool
}

func (m MessageMentions) MarshalJSON() ([]byte, error) {
	value := make(map[string]any)
	if m.ActorIDs != nil {
		value["actors"] = m.ActorIDs
	}
	if m.Room != nil {
		value["room"] = *m.Room
	}
	return json.Marshal(value)
}

func PrepareNativeMessage(in NativeMessageIntent) (string, json.RawMessage, error) {
	value := map[string]any{"refs": map[string]any{"actors": []uuid.UUID{}, "subjects": []uuid.UUID{}}}
	var name string
	switch in.Action {
	case "send", "edit":
		name = "text"
		if in.Action == "edit" {
			name = "replace"
			if in.NewMentions != nil {
				value["new_mentions"] = in.NewMentions
			}
		}
		value["body"] = in.Body
		for key, set := range map[string]string{"text_type": in.TextType, "format": in.Format, "formatted_body": in.FormattedBody} {
			if set != "" {
				value[key] = set
			}
		}
		if in.FallingBack != nil {
			value["is_falling_back"] = *in.FallingBack
		}
		if in.Mentions != nil {
			value["mentions"] = in.Mentions
		}
		if in.FileID != nil {
			if err := prepareNativeMedia(in, value); err != nil {
				return "", nil, err
			}
			name = "media"
		}
	case "reaction":
		name, value["key"] = "reaction", in.Key
	case "remove_reaction", "redact":
		name = "redaction"
		if in.Reason != "" {
			value["reason"] = in.Reason
		}
	default:
		return "", nil, domain.ErrInvalid
	}
	if len(in.Extra) > 0 {
		value["extra"] = in.Extra
	}
	payload, err := json.Marshal(value)
	if err == nil {
		payload, err = normalizeMessageReferences(payload)
	}
	return name, payload, err
}

func prepareNativeMedia(in NativeMessageIntent, value map[string]any) error {
	if in.Action != "send" || *in.FileID == uuid.Nil || in.LocatorID == nil || *in.LocatorID == uuid.Nil || in.MediaType == "" {
		return domain.ErrInvalid
	}
	value["file_id"], value["locator_id"], value["media_type"] = in.FileID, in.LocatorID, in.MediaType
	if in.Filename != nil {
		value["filename"] = *in.Filename
	}
	return nil
}

func normalizeMessageReferences(payload json.RawMessage) (json.RawMessage, error) {
	var value map[string]json.RawMessage
	if err := json.Unmarshal(payload, &value); err != nil {
		return nil, domain.ErrInvalid
	}
	var refs struct {
		Actors   []uuid.UUID `json:"actors"`
		Subjects []uuid.UUID `json:"subjects"`
	}
	if err := json.Unmarshal(value["refs"], &refs); err != nil {
		return nil, domain.ErrInvalid
	}
	for _, key := range []string{"mentions", "new_mentions"} {
		if raw, present := value[key]; present {
			var mentions struct {
				Actors []uuid.UUID `json:"actors"`
			}
			if err := json.Unmarshal(raw, &mentions); err != nil {
				return nil, domain.ErrInvalid
			}
			refs.Actors = append(refs.Actors, mentions.Actors...)
		}
	}
	actors := make([]uuid.UUID, 0, len(refs.Actors))
	seen := make(map[uuid.UUID]bool, len(refs.Actors))
	for _, actor := range refs.Actors {
		if !seen[actor] {
			actors, seen[actor] = append(actors, actor), true
		}
	}
	refs.Actors = actors
	encoded, err := json.Marshal(refs)
	if err != nil {
		return nil, err
	}
	value["refs"] = encoded
	return json.Marshal(value)
}

func NativeMessageOperation(transport, action string, target *uuid.UUID) (string, error) {
	if transport == "matrix" {
		switch action {
		case "send", "edit":
			return "matrix/send/m.room.message", nil
		case "reaction":
			return "matrix/send/m.reaction", nil
		case "remove_reaction", "redact":
			if target != nil {
				return "matrix/redact/" + target.String(), nil
			}
		}
		return "", domain.ErrInvalid
	}
	if transport != "server" {
		return "", domain.ErrForbidden
	}
	return transport + "/" + action, nil
}

type MessageColumns struct {
	Kind          string
	Channel       string
	Payload       json.RawMessage
	LocatorID     *uuid.UUID
	FileID        *uuid.UUID
	SenderID      *uuid.UUID
	OwnerActorID  *uuid.UUID
	StateKey      *string
	RelationID    *uuid.UUID
	RelationKind  *string
	ReplyRootID   *uuid.UUID
	ClientRetry   bool
	ServerControl bool
	ServerOnly    bool
}

type MessageHandler interface {
	Normalize(context.Context, MessageNormalizeInput) (MessageColumns, error)
}

var messageHandlers = map[string]MessageHandler{}

func RegisterMessage(name string, handler MessageHandler) {
	if _, exists := messageHandlers[name]; exists {
		panic("kind: duplicate message handler " + name)
	}
	messageHandlers[name] = handler
}

func Message(name string) (MessageHandler, error) {
	handler, ok := messageHandlers[name]
	if !ok {
		return nil, fmt.Errorf("message handler %q: %w", name, domain.ErrKindUnbound)
	}
	return handler, nil
}

type NativeMessageOptions struct {
	Channel          string `json:"channel"`
	Private          bool   `json:"private"`
	State            string `json:"state"`
	Relation         string `json:"relation"`
	OptionalRelation string `json:"optional_relation"`
	WireType         string `json:"wire_type"`
	Action           string `json:"action"`
	Retry            string `json:"retry"`
	Control          string `json:"control"`
}

func ParseNativeMessageOptions(raw json.RawMessage) (NativeMessageOptions, error) {
	var options NativeMessageOptions
	if err := json.Unmarshal(raw, &options); err != nil {
		return NativeMessageOptions{}, fmt.Errorf("message declaration: %w", err)
	}
	// Every message declaration is handled by the native message handler; rows name no handler.
	if options.Control != "" && options.Control != "server" {
		return NativeMessageOptions{}, domain.ErrInvalid
	}
	if options.Channel == "" {
		return NativeMessageOptions{}, domain.ErrKindUnbound
	}
	return options, nil
}

type nativeMessageHandler struct{}

func init() { RegisterMessage("native_message", nativeMessageHandler{}) }

func (nativeMessageHandler) Normalize(_ context.Context, in MessageNormalizeInput) (MessageColumns, error) {
	if in.ActorID == uuid.Nil || in.ScopeID == uuid.Nil || in.Declaration.ID == uuid.Nil {
		return MessageColumns{}, domain.ErrInvalid
	}
	payload, err := normalizeMessagePayload(in)
	if err != nil {
		return MessageColumns{}, err
	}
	options, err := ParseNativeMessageOptions(in.Declaration.Options)
	if err != nil {
		return MessageColumns{}, err
	}
	var value struct {
		Category  string     `json:"category"`
		Kind      string     `json:"kind"`
		Class     string     `json:"class"`
		FileID    *uuid.UUID `json:"file_id"`
		LocatorID *uuid.UUID `json:"locator_id"`
	}
	if err := json.Unmarshal(in.Payload, &value); err != nil {
		return MessageColumns{}, domain.ErrInvalid
	}
	columns := MessageColumns{Kind: in.Declaration.Name, Channel: options.Channel, Payload: payload, FileID: value.FileID, LocatorID: value.LocatorID, SenderID: &in.ActorID, ClientRetry: options.Retry == "client", ServerControl: options.Control == "server", ServerOnly: options.Action == "server"}
	if options.Private {
		columns.OwnerActorID = &in.ActorID
	}
	if options.State == "marker" {
		columns.SenderID = nil
	}
	if err := normalizeMessageState(in, options, value.Category, value.Kind, value.Class, &columns); err != nil {
		return MessageColumns{}, err
	}
	if err := normalizeMessageRelation(in, options, &columns); err != nil {
		return MessageColumns{}, err
	}
	return columns, nil
}

func normalizeMessagePayload(in MessageNormalizeInput) (json.RawMessage, error) {
	if in.Schemas == nil {
		return nil, domain.ErrKindUnbound
	}
	if err := in.Schemas.Validate(in.Declaration.Namespace, in.Declaration.Name, in.Payload); err != nil {
		return nil, fmt.Errorf("message payload: %w: %w", domain.ErrInvalid, err)
	}
	payload, err := normalizeMessageReferences(in.Payload)
	if err != nil {
		return nil, err
	}
	if err := in.Schemas.Validate(in.Declaration.Namespace, in.Declaration.Name, payload); err != nil {
		return nil, fmt.Errorf("message references: %w: %w", domain.ErrInvalid, err)
	}
	return payload, nil
}

func normalizeMessageState(in MessageNormalizeInput, options NativeMessageOptions, category, tick, marker string, out *MessageColumns) error {
	var key string
	switch options.State {
	case "none":
		return nil
	case "empty":
	case "wire_type":
		key = options.WireType
	case "device":
		key = in.DeviceID
	case "device_wire_type":
		key = options.WireType + in.DeviceID
	case "tick":
		key = tick
	case "marker":
		key = marker
	case "receipt":
		key = options.WireType + "|" + category
		if !options.Private {
			key = in.ActorID.String() + "|" + key
		}
		if root, ok := strings.CutPrefix(category, "root:"); ok {
			id, err := uuid.Parse(root)
			if err != nil {
				return domain.ErrInvalid
			}
			out.ReplyRootID = &id
		}
	default:
		return fmt.Errorf("undeclared message state %q: %w", options.State, domain.ErrInvalid)
	}
	if options.State != "empty" && key == "" {
		return domain.ErrInvalid
	}
	out.StateKey = &key
	return nil
}

func normalizeMessageRelation(in MessageNormalizeInput, options NativeMessageOptions, out *MessageColumns) error {
	if in.ReplyRootID != nil {
		if *in.ReplyRootID == uuid.Nil || options.OptionalRelation != "reply" {
			return domain.ErrInvalid
		}
		out.ReplyRootID = in.ReplyRootID
	}
	if in.Target == nil {
		if options.Relation != "" {
			return domain.ErrInvalid
		}
		return nil
	}
	if in.Target.ScopeID != in.ScopeID || in.Target.ID == uuid.Nil {
		return domain.ErrInvalid
	}
	relation := options.Relation
	if relation == "" {
		relation = options.OptionalRelation
	}
	if relation == "" {
		return domain.ErrInvalid
	}
	out.RelationID, out.RelationKind = &in.Target.ID, &relation
	return nil
}
