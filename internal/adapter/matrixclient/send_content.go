package matrixclient

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

type sendContent struct {
	MsgType       string          `json:"msgtype"`
	Body          string          `json:"body"`
	Filename      *string         `json:"filename"`
	Format        string          `json:"format"`
	FormattedBody string          `json:"formatted_body"`
	Mentions      json.RawMessage `json:"m.mentions"`
	Relation      json.RawMessage `json:"m.relates_to"`
	NewContent    json.RawMessage `json:"m.new_content"`
	URL           json.RawMessage `json:"url"`
	Info          json.RawMessage `json:"info"`
}

type sendRelation struct {
	Type        string          `json:"rel_type"`
	EventID     string          `json:"event_id"`
	Key         string          `json:"key"`
	Reply       json.RawMessage `json:"m.in_reply_to"`
	FallingBack *bool           `json:"is_falling_back"`
}

func (h *SendHandler) sendEvent(ctx context.Context, room uuid.UUID, eventType, txn string, body []byte) (app.MessageWriteResult, error) {
	var content sendContent
	fields, err := app.DecodeStrictJSON(body, &content, "msgtype", "body", "format", "formatted_body", "m.mentions", "m.relates_to", "m.new_content", "url", "info", "filename")
	if err != nil {
		return app.MessageWriteResult{}, BadJSON("invalid event content")
	}
	var relation sendRelation
	var relationFields map[string]json.RawMessage
	if content.Relation != nil {
		relationFields, err = app.DecodeStrictJSON(content.Relation, &relation, "rel_type", "event_id", "key", "m.in_reply_to", "is_falling_back")
		if err != nil {
			return app.MessageWriteResult{}, BadJSON("invalid event relation")
		}
	}
	switch eventType {
	case "m.room.message":
		return h.sendText(ctx, room, txn, content, fields, relation, relationFields)
	case "m.reaction":
		if len(fields) != 1 || len(relationFields) != 3 || relation.Type != "m.annotation" || relationFields["key"] == nil || string(relationFields["key"]) == "null" {
			return app.MessageWriteResult{}, InvalidParam("invalid reaction")
		}
		if utf8.RuneCountInString(relation.Key) > 500 {
			return app.MessageWriteResult{}, &Error{Status: http.StatusBadRequest, Code: "M_UNKNOWN", Message: "Aggregation key is too long"}
		}
		target, err := ParseEvent(relation.EventID)
		if err != nil {
			return app.MessageWriteResult{}, InvalidParam("invalid reaction target")
		}
		return h.Messages.AddReaction(ctx, app.AddReactionInput{RoomID: room, MessageID: target, Key: relation.Key, TransactionID: txn})
	default:
		return app.MessageWriteResult{}, InvalidParam("unsupported event type")
	}
}

func (h *SendHandler) sendText(ctx context.Context, room uuid.UUID, txn string, content sendContent, fields map[string]json.RawMessage, relation sendRelation, relationFields map[string]json.RawMessage) (app.MessageWriteResult, error) {
	if content.MsgType != "m.text" {
		return h.sendMedia(ctx, room, txn, content, fields, relation, relationFields)
	}
	format, err := textFormat(content, fields)
	if err != nil {
		return app.MessageWriteResult{}, err
	}
	mentions, err := h.mentions(content.Mentions)
	if err != nil {
		return app.MessageWriteResult{}, err
	}
	if relation.Type == "m.replace" {
		return h.editText(ctx, room, txn, content, relation, relationFields, mentions)
	}
	if content.NewContent != nil {
		return app.MessageWriteResult{}, InvalidParam("unsupported message relation")
	}
	in := app.SendMessageInput{RoomID: room, Body: content.Body, Format: format, FormattedBody: content.FormattedBody, Mentions: mentions, TransactionID: txn}
	if err := decodeMessageRelation(&in, relation, relationFields); err != nil {
		return app.MessageWriteResult{}, err
	}
	return h.Messages.Send(ctx, in)
}

func (h *SendHandler) sendMedia(ctx context.Context, room uuid.UUID, txn string, content sendContent, fields map[string]json.RawMessage, relation sendRelation, relationFields map[string]json.RawMessage) (app.MessageWriteResult, error) {
	attachment, err := h.mediaAttachment(content, fields)
	if err != nil {
		return app.MessageWriteResult{}, err
	}
	in := app.SendMessageInput{RoomID: room, Body: content.Body, Attachment: &attachment, TransactionID: txn}
	if err := decodeMessageRelation(&in, relation, relationFields); err != nil {
		return app.MessageWriteResult{}, err
	}
	in.Mentions, err = h.mentions(content.Mentions)
	if err != nil {
		return app.MessageWriteResult{}, err
	}
	return h.Messages.Send(ctx, in)
}

func (h *SendHandler) mediaAttachment(content sendContent, fields map[string]json.RawMessage) (app.SendMessageAttachment, error) {
	mediaType := ""
	for native, wire := range mediaMsgTypes {
		if content.MsgType == wire {
			mediaType = native
		}
	}
	if mediaType == "" || fields["body"] == nil || string(fields["body"]) == "null" || fields["format"] != nil || fields["formatted_body"] != nil || content.NewContent != nil {
		return app.SendMessageAttachment{}, InvalidParam("unsupported media content")
	}
	var uri string
	if err := json.Unmarshal(content.URL, &uri); err != nil {
		return app.SendMessageAttachment{}, InvalidParam("invalid media URI")
	}
	locator, err := h.IDs.ParseMedia(uri)
	if err != nil || locator == uuid.Nil {
		return app.SendMessageAttachment{}, InvalidParam("foreign or invalid media URI")
	}
	attachment := app.SendMessageAttachment{LocatorID: locator, ContentURI: h.IDs.Media, MediaType: mediaType, Filename: content.Filename}
	attachment.Info, err = decodeMediaAssertions(content.Info)
	return attachment, err
}

func decodeMediaAssertions(raw json.RawMessage) (app.MessageMediaAssertions, error) {
	var info app.MessageMediaAssertions
	if raw != nil {
		asserted, err := app.DecodeStrictJSON(raw, &info, "mimetype", "size", "w", "h",
			"duration", "thumbnail_url", "thumbnail_info", "xyz.amorgan.blurhash", "org.matrix.msc4230.is_animated")
		if err != nil {
			return app.MessageMediaAssertions{}, BadJSON("invalid media info")
		}
		for _, value := range asserted {
			if string(value) == "null" {
				return app.MessageMediaAssertions{}, InvalidParam("null media assertion")
			}
		}
		if info.Size != nil && *info.Size < 0 ||
			info.Width != nil && *info.Width <= 0 || info.Height != nil && *info.Height <= 0 {
			return app.MessageMediaAssertions{}, InvalidParam("invalid media assertion")
		}
	}
	return info, nil
}

func decodeMessageRelation(in *app.SendMessageInput, relation sendRelation, fields map[string]json.RawMessage) error {
	if fields == nil {
		return nil
	}
	if relation.Type == "m.thread" {
		if fields["key"] != nil || string(fields["is_falling_back"]) == "null" {
			return InvalidParam("invalid thread reply")
		}
		root, err := ParseEvent(relation.EventID)
		if err != nil {
			return InvalidParam("invalid thread root")
		}
		in.ThreadRoot = &root
		in.FallingBack = relation.FallingBack
	} else if len(fields) != 1 || fields["m.in_reply_to"] == nil {
		return InvalidParam("unsupported message relation")
	}
	target, err := replyTarget(relation.Reply)
	in.ReplyTo = target
	return err
}

func replyTarget(raw json.RawMessage) (*uuid.UUID, error) {
	if raw == nil {
		return nil, nil
	}
	var target struct {
		EventID string `json:"event_id"`
	}
	if _, err := app.DecodeStrictJSON(raw, &target, "event_id"); err != nil {
		return nil, BadJSON("invalid reply")
	}
	id, err := ParseEvent(target.EventID)
	if err != nil {
		return nil, InvalidParam("invalid reply target")
	}
	return &id, nil
}

func textFormat(content sendContent, fields map[string]json.RawMessage) (string, error) {
	if content.MsgType != "m.text" || fields["body"] == nil || string(fields["body"]) == "null" || content.URL != nil || content.Info != nil {
		return "", InvalidParam("unsupported message content")
	}
	if fields["format"] == nil && fields["formatted_body"] == nil {
		return "", nil
	}
	if content.Format != "org.matrix.custom.html" || fields["formatted_body"] == nil || string(fields["formatted_body"]) == "null" {
		return "", InvalidParam("unsupported formatted message")
	}
	return "html", nil
}

func (h *SendHandler) editText(ctx context.Context, room uuid.UUID, txn string, content sendContent, relation sendRelation, relationFields map[string]json.RawMessage, mentions *app.MessageMentions) (app.MessageWriteResult, error) {
	if len(relationFields) != 2 || content.NewContent == nil {
		return app.MessageWriteResult{}, InvalidParam("invalid replacement")
	}
	target, err := ParseEvent(relation.EventID)
	if err != nil {
		return app.MessageWriteResult{}, InvalidParam("invalid replacement target")
	}
	var replacement sendContent
	fields, err := app.DecodeStrictJSON(content.NewContent, &replacement, "msgtype", "body", "format", "formatted_body", "m.mentions", "m.relates_to")
	if err != nil {
		return app.MessageWriteResult{}, BadJSON("invalid replacement content")
	}
	format, err := textFormat(replacement, fields)
	if err != nil {
		return app.MessageWriteResult{}, err
	}
	if strings.TrimSpace(replacement.Body) == "" {
		return app.MessageWriteResult{}, InvalidParam("empty replacement")
	}
	newMentions, err := h.mentions(replacement.Mentions)
	if err != nil {
		return app.MessageWriteResult{}, err
	}
	// Matrix replacements preserve the original relation; m.new_content.m.relates_to is ignored (CS §Applying m.new_content).
	return h.Messages.Edit(ctx, app.EditMessageInput{RoomID: room, MessageID: target, Body: replacement.Body, Format: format, FormattedBody: replacement.FormattedBody, Mentions: mentions, NewMentions: newMentions, TransactionID: txn})
}

func (h *SendHandler) mentions(raw json.RawMessage) (*app.MessageMentions, error) {
	if raw == nil {
		return nil, nil
	}
	var wire struct {
		UserIDs []string `json:"user_ids"`
		Room    *bool    `json:"room"`
	}
	fields, err := app.DecodeStrictJSON(raw, &wire, "user_ids", "room")
	if err != nil || string(fields["user_ids"]) == "null" || string(fields["room"]) == "null" {
		return nil, BadJSON("invalid mentions")
	}
	mentions := &app.MessageMentions{Room: wire.Room}
	if wire.UserIDs != nil {
		mentions.ActorIDs = make([]uuid.UUID, 0, len(wire.UserIDs))
		seen := make(map[uuid.UUID]bool, len(wire.UserIDs))
		for _, user := range wire.UserIDs {
			id, err := h.IDs.ParseUser(user)
			if err != nil || seen[id] {
				return nil, InvalidParam("invalid mentioned user")
			}
			seen[id] = true
			mentions.ActorIDs = append(mentions.ActorIDs, id)
		}
	}
	return mentions, nil
}
