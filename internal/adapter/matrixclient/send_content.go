package matrixclient

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

type sendContent struct {
	MsgType       string                     `json:"msgtype"`
	Body          string                     `json:"body"`
	Filename      *string                    `json:"filename"`
	Format        string                     `json:"format"`
	FormattedBody string                     `json:"formatted_body"`
	Mentions      json.RawMessage            `json:"m.mentions"`
	Relation      json.RawMessage            `json:"m.relates_to"`
	NewContent    json.RawMessage            `json:"m.new_content"`
	URL           json.RawMessage            `json:"url"`
	Info          json.RawMessage            `json:"info"`
	Extra         map[string]json.RawMessage `json:"-"`
}

// decodeContent returns the keys Core reads; every other key is kept as sent, as Synapse keeps event content
// (Element's m.url_previews, MSC3245 voice markers).
func decodeContent(raw []byte, read ...string) (sendContent, map[string]json.RawMessage, error) {
	var content sendContent
	fields, err := decodeExact(raw, &content, read...)
	content.Extra = maps.Clone(fields)
	for _, key := range read {
		delete(content.Extra, key)
	}
	return content, fields, err
}

// decodeExact decodes only the exact keys into target and returns every key as sent: encoding/json would also match a key that
// differs only in case, and an extension key must not overwrite the one Core reads.
func decodeExact(raw []byte, target any, keys ...string) (map[string]json.RawMessage, error) {
	fields, err := app.DecodeJSONObject(raw, &struct{}{})
	if err != nil {
		return fields, err
	}
	exact := make(map[string]json.RawMessage, len(keys))
	for key, value := range fields {
		if slices.Contains(keys, key) {
			exact[key] = value
		} else if !storable(key, value) {
			return fields, fmt.Errorf("text of JSON key %q cannot be stored", key)
		}
	}
	known, err := json.Marshal(exact)
	if err == nil {
		err = json.Unmarshal(known, target)
	}
	return fields, err
}

// storable reports whether jsonb takes a key kept as sent. It refuses a NUL, and what encoding/json reads as U+FFFD:
// invalid UTF-8 and half a surrogate pair.
func storable(key string, value json.RawMessage) bool {
	tokens := jsontext.NewDecoder(bytes.NewReader(value), jsontext.AllowDuplicateNames(true))
	for text := key; !strings.ContainsRune(text, 0); {
		token, err := tokens.ReadToken()
		if err != nil {
			return errors.Is(err, io.EOF)
		}
		text = token.String()
	}
	return false
}

type sendRelation struct {
	Type        string          `json:"rel_type"`
	EventID     string          `json:"event_id"`
	Key         string          `json:"key"`
	Reply       json.RawMessage `json:"m.in_reply_to"`
	FallingBack *bool           `json:"is_falling_back"`
}

func (h *SendHandler) sendEvent(ctx context.Context, room uuid.UUID, eventType, txn string, body []byte) (app.MessageWriteResult, error) {
	read := []string{"msgtype", "body", "format", "formatted_body", "m.mentions", "m.relates_to", "m.new_content", "url", "info", "filename"}
	if eventType == "m.reaction" {
		read = []string{"m.relates_to"} // e.g. a custom emoji's shortcode is kept
	}
	content, fields, err := decodeContent(body, read...)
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
		if len(relationFields) != 3 || relation.Type != "m.annotation" || relationFields["key"] == nil || string(relationFields["key"]) == "null" {
			return app.MessageWriteResult{}, InvalidParam("invalid reaction")
		}
		// Synapse's bound (handlers/message.py): the key is stored and kept unique per sender, so it stays short.
		if n := utf8.RuneCountInString(relation.Key); n > 500 {
			return app.MessageWriteResult{}, &Error{Status: http.StatusBadRequest, Code: "M_UNKNOWN",
				Message: fmt.Sprintf("Aggregation key is too long: %d characters, maximum is 500", n)}
		}
		target, err := ParseEvent(relation.EventID)
		if err != nil {
			return app.MessageWriteResult{}, InvalidParam("invalid reaction target")
		}
		return h.Messages.AddReaction(ctx, app.AddReactionInput{RoomID: room, MessageID: target, Key: relation.Key, Extra: content.Extra, TransactionID: txn})
	default:
		return app.MessageWriteResult{}, InvalidParam("unsupported event type")
	}
}

// textTypes are the text msgtypes Core stores, by wire name; m.text is stored as none. Element sends m.emote for /me.
var textTypes = map[string]string{"m.text": "", "m.emote": "emote", "m.notice": "notice"}

func (h *SendHandler) sendText(ctx context.Context, room uuid.UUID, txn string, content sendContent, fields map[string]json.RawMessage, relation sendRelation, relationFields map[string]json.RawMessage) (app.MessageWriteResult, error) {
	if _, text := textTypes[content.MsgType]; !text {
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
	in := app.SendMessageInput{RoomID: room, Body: content.Body, TextType: textTypes[content.MsgType], Format: format, FormattedBody: content.FormattedBody, Mentions: mentions, Extra: content.Extra, TransactionID: txn}
	if err := decodeMessageRelation(&in, relation, relationFields); err != nil {
		return app.MessageWriteResult{}, err
	}
	return h.Messages.Send(ctx, in)
}

func (h *SendHandler) sendMedia(ctx context.Context, room uuid.UUID, txn string, content sendContent, fields map[string]json.RawMessage, relation sendRelation, relationFields map[string]json.RawMessage) (app.MessageWriteResult, error) {
	format, err := bodyFormat(content, fields) // a caption may be formatted, as Element X sends it
	if err != nil {
		return app.MessageWriteResult{}, err
	}
	attachment, err := h.mediaAttachment(content)
	if err != nil {
		return app.MessageWriteResult{}, err
	}
	in := app.SendMessageInput{RoomID: room, Body: content.Body, Format: format, FormattedBody: content.FormattedBody, Attachment: &attachment, Extra: content.Extra, TransactionID: txn}
	if err := decodeMessageRelation(&in, relation, relationFields); err != nil {
		return app.MessageWriteResult{}, err
	}
	in.Mentions, err = h.mentions(content.Mentions)
	if err != nil {
		return app.MessageWriteResult{}, err
	}
	return h.Messages.Send(ctx, in)
}

func (h *SendHandler) mediaAttachment(content sendContent) (app.SendMessageAttachment, error) {
	mediaType := ""
	for native, wire := range mediaMsgTypes {
		if content.MsgType == wire {
			mediaType = native
		}
	}
	if mediaType == "" || content.NewContent != nil {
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
	attachment.Info, err = decodeMediaAssertions(content.Info, content.Extra)
	return attachment, err
}

// decodeMediaAssertions checks the info a client asserts and adds the info keys Core does not write to keep.
func decodeMediaAssertions(raw json.RawMessage, keep map[string]json.RawMessage) (app.MessageMediaAssertions, error) {
	var info app.MessageMediaAssertions
	if raw != nil {
		asserted, err := decodeExact(raw, &info, "mimetype", "size", "w", "h")
		if err != nil {
			return app.MessageMediaAssertions{}, BadJSON("invalid media info")
		}
		if info.Size != nil && *info.Size < 0 ||
			info.Width != nil && *info.Width <= 0 || info.Height != nil && *info.Height <= 0 {
			return app.MessageMediaAssertions{}, InvalidParam("invalid media assertion")
		}
		// Core writes the file's own type, size and dimensions; a thumbnail the client uploaded is never attached to
		// the room, so its readers could not load it. Every other key is kept as sent, a null included.
		for _, key := range []string{"mimetype", "size", "w", "h", "thumbnail_url", "thumbnail_info", "thumbnail_file"} {
			if string(asserted[key]) == "null" {
				return app.MessageMediaAssertions{}, InvalidParam("null media assertion")
			}
			delete(asserted, key)
		}
		if len(asserted) > 0 {
			keep["info"], err = json.Marshal(asserted)
		}
		return info, err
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
	if _, text := textTypes[content.MsgType]; !text || content.URL != nil || content.Info != nil {
		return "", InvalidParam("unsupported message content")
	}
	return bodyFormat(content, fields)
}

// bodyFormat checks a body and its optional HTML form, of a text message or a media caption.
func bodyFormat(content sendContent, fields map[string]json.RawMessage) (string, error) {
	if fields["body"] == nil || string(fields["body"]) == "null" {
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
	replacement, fields, err := decodeContent(content.NewContent, "msgtype", "body", "format", "formatted_body", "m.mentions", "m.relates_to", "url", "info")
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
	return h.Messages.Edit(ctx, app.EditMessageInput{RoomID: room, MessageID: target, Body: replacement.Body, TextType: textTypes[replacement.MsgType], Format: format, FormattedBody: replacement.FormattedBody, Mentions: mentions, NewMentions: newMentions, Extra: replacement.Extra, TransactionID: txn})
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
