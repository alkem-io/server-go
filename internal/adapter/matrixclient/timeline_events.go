package matrixclient

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

// eventRender renders native records as Matrix client events for one response: the shared envelope plus this
// response's unsigned data and a join's current face. Every address comes from the one ID codec.
type eventRender struct {
	Envelopes
	now time.Time
	// faces are the current faces a join event names its member with, as its state event does; nil serves none.
	faces map[uuid.UUID]app.SyncProfile
}

// timeline renders a timeline event with its current relationship aggregates.
func (r eventRender) timeline(room uuid.UUID, v app.MessageView) (map[string]any, error) {
	ev, err := r.record(room, v.Original)
	if err != nil {
		return nil, err
	}
	if v.Replacement != nil {
		replacement, err := r.record(room, *v.Replacement)
		if err != nil {
			return nil, err
		}
		unsigned := ev["unsigned"].(map[string]any)
		if unsigned["m.relations"] == nil {
			unsigned["m.relations"] = map[string]any{}
		}
		unsigned["m.relations"].(map[string]any)["m.replace"] = replacement
	}
	return ev, nil
}

func (r eventRender) record(room uuid.UUID, rec app.MessageRecord) (map[string]any, error) {
	ev, err := r.envelope(room, rec)
	if err != nil {
		return nil, err
	}
	// A client takes the member's name from the latest member event it applies, so a faceless join would rename them
	// to their user ID. The envelope has parsed the target.
	if content := ev["content"].(map[string]any); rec.Kind == "member" && content["membership"] == "join" {
		faceContent(r.IDs, r.faces[uuid.MustParse(*rec.StateKey)], content)
	}
	unsigned := map[string]any{"age": r.now.Sub(rec.OriginServerTS).Milliseconds()}
	if rec.Redacted {
		unsigned["redacted_because"] = map[string]any{"type": "m.room.redaction", "content": map[string]any{}}
	}
	bundles := map[string]any{}
	if thread := rec.Thread; thread != nil && thread.Latest != nil {
		latest, err := r.record(room, *thread.Latest)
		if err != nil {
			return nil, err
		}
		bundles["m.thread"] = map[string]any{
			"latest_event": latest, "count": thread.Count, "current_user_participated": thread.Participated,
		}
	}
	if len(rec.Annotations) > 0 {
		chunk := make([]map[string]any, 0, len(rec.Annotations))
		for _, item := range rec.Annotations {
			chunk = append(chunk, map[string]any{"type": "m.reaction", "key": item.Key, "count": item.Count})
		}
		bundles["m.annotation"] = map[string]any{"chunk": chunk}
	}
	if len(bundles) > 0 {
		unsigned["m.relations"] = bundles
	}
	ev["unsigned"] = unsigned
	return ev, nil
}

type nativePayload struct {
	FallingBack   *bool                      `json:"is_falling_back"`
	Body          string                     `json:"body"`
	TextType      string                     `json:"text_type"`
	Format        string                     `json:"format"`
	FormattedBody string                     `json:"formatted_body"`
	MediaType     string                     `json:"media_type"`
	Key           string                     `json:"key"`
	Reason        string                     `json:"reason"`
	Membership    string                     `json:"membership"`
	Mentions      *nativeMentions            `json:"mentions"`
	NewMentions   *nativeMentions            `json:"new_mentions"`
	Extra         map[string]json.RawMessage `json:"extra"`
}

// nativeMentions is the declared mention set (D3-A text/media/replace): mentioned actors and the room mention.
type nativeMentions struct {
	Actors *[]uuid.UUID `json:"actors"`
	Room   *bool        `json:"room"`
}

// mentionsContent renders a declared mention set as m.mentions, naming only what the record declares.
func (e Envelopes) mentionsContent(m *nativeMentions) map[string]any {
	out := map[string]any{}
	if m.Actors != nil {
		users := make([]string, 0, len(*m.Actors))
		for _, id := range *m.Actors {
			users = append(users, e.IDs.User(id))
		}
		out["user_ids"] = users
	}
	if m.Room != nil {
		out["room"] = *m.Room
	}
	return out
}

var mediaMsgTypes = map[string]string{"image": "m.image", "file": "m.file", "audio": "m.audio", "video": "m.video"}

// redactedContent is what a redacted record keeps: nothing, as the redaction algorithm leaves it, but for an edit what
// it edited, or a client would take it for a deleted message.
func redactedContent(rec app.MessageRecord) map[string]any {
	if rec.Kind == "replace" {
		return map[string]any{"m.relates_to": replaceRelation(Event(*rec.RelationID))}
	}
	return map[string]any{}
}

// content maps a native timeline kind (D3-A text/media/reaction/replace/redaction) to its Matrix event.
func (e Envelopes) content(rec app.MessageRecord) (string, map[string]any, error) {
	switch rec.Kind {
	case "call_member", "call_notify":
		return callContent(rec)
	}
	types := map[string]string{"text": "m.room.message", "media": "m.room.message", "replace": "m.room.message",
		"reaction": "m.reaction", "redaction": "m.room.redaction", "member": "m.room.member"}
	typ, ok := types[rec.Kind]
	if !ok {
		return "", nil, fmt.Errorf("undeclared timeline kind %q", rec.Kind)
	}
	if rec.Redacted {
		return typ, redactedContent(rec), nil
	}
	var p nativePayload
	if err := json.Unmarshal(rec.Payload, &p); err != nil {
		return "", nil, err
	}
	switch rec.Kind {
	case "member":
		if !slices.Contains([]string{"join", "leave", "ban"}, p.Membership) {
			return "", nil, fmt.Errorf("undeclared membership %q", p.Membership)
		}
		return typ, map[string]any{"membership": p.Membership}, nil
	case "reaction", "replace", "redaction":
		target := Event(*rec.RelationID)
		c := relationContent(rec.Kind, target, p)
		if rec.Kind == "replace" {
			e.addMentions(c, p.Mentions)
			e.addMentions(c["m.new_content"].(map[string]any), p.NewMentions)
		}
		return typ, c, nil
	}
	c := textContent("m.text", p, p.Extra)
	e.addMentions(c, p.Mentions)
	if rec.Kind == "media" {
		c["msgtype"] = mediaMsgTypes[p.MediaType]
		if m := rec.Media; m != nil {
			c["url"] = e.IDs.Media(m.LocatorID) // M7 serves the admitted locator.
			c["info"] = mediaInfo(*m, p.Extra["info"])
			// FC6: readers see the attachment's name, in body when the sender typed no caption.
			if m.DisplayName != "" {
				c["filename"] = m.DisplayName
				if p.Body == "" {
					c["body"] = m.DisplayName
				}
			}
		}
	}
	relates := replyRelation(rec, p.FallingBack)
	if relates != nil {
		c["m.relates_to"] = relates
	}
	return typ, c, nil
}

// mediaInfo is a media event's info: the keys its sender kept, under the file's canonical facts: its MIME type, size
// and the dimensions recorded at ingest.
func mediaInfo(m app.MessageFileView, kept json.RawMessage) map[string]any {
	var sent map[string]json.RawMessage
	_ = json.Unmarshal(kept, &sent) // Core wrote it; absent when the sender kept no info keys
	info := keptContent(sent)
	info["mimetype"], info["size"] = m.MimeType, m.Size
	var dims struct {
		Width  int `json:"imageWidth"`
		Height int `json:"imageHeight"`
	}
	if json.Unmarshal(m.ContentMetadata, &dims) == nil && dims.Width > 0 && dims.Height > 0 {
		info["w"], info["h"] = dims.Width, dims.Height
	}
	return info
}

// addMentions sets m.mentions when the record declares a mention set; an edit's top level carries the newly
// mentioned and its m.new_content the complete set (Matrix C-S user and room mentions).
func (e Envelopes) addMentions(content map[string]any, m *nativeMentions) {
	if m != nil {
		content["m.mentions"] = e.mentionsContent(m)
	}
}

func replaceRelation(target string) map[string]any {
	return map[string]any{"rel_type": "m.replace", "event_id": target}
}

func relationContent(kind, target string, p nativePayload) map[string]any {
	switch kind {
	case "reaction":
		c := keptContent(p.Extra)
		c["m.relates_to"] = map[string]any{"rel_type": "m.annotation", "event_id": target, "key": p.Key}
		return c
	case "replace":
		c := textContent("m.text", p, nil)
		c["body"] = "* " + p.Body
		if p.Format == "html" {
			c["formatted_body"] = "* " + p.FormattedBody
		}
		c["m.new_content"] = textContent("m.text", p, p.Extra) // an edit's kept keys are those of its m.new_content
		c["m.relates_to"] = replaceRelation(target)
		return c
	}
	c := map[string]any{"redacts": target}
	if p.Reason != "" {
		c["reason"] = p.Reason
	}
	return c
}

func textContent(msgtype string, p nativePayload, kept map[string]json.RawMessage) map[string]any {
	c := keptContent(kept)
	c["msgtype"], c["body"] = msgtype, p.Body
	if p.TextType != "" { // emote or notice, stored without the wire's m. prefix
		c["msgtype"] = "m." + p.TextType
	}
	if p.Format == "html" {
		c["format"], c["formatted_body"] = "org.matrix.custom.html", p.FormattedBody
	}
	return c
}

// keptContent starts a content object from the keys its sender kept, so every key Core writes after it takes precedence.
func keptContent(kept map[string]json.RawMessage) map[string]any {
	c := make(map[string]any, len(kept)+4)
	for key, value := range kept {
		c[key] = value
	}
	return c
}

// replyRelation preserves the distinct thread root and rich-reply target.
func replyRelation(rec app.MessageRecord, fallingBack *bool) map[string]any {
	relates := map[string]any{}
	if rec.ReplyRootID != nil {
		relates["rel_type"], relates["event_id"] = "m.thread", Event(*rec.ReplyRootID)
		if fallingBack != nil {
			relates["is_falling_back"] = *fallingBack
		}
	}
	if rec.RelationKind == "reply" && rec.RelationID != nil {
		relates["m.in_reply_to"] = map[string]any{"event_id": Event(*rec.RelationID)}
	}
	if len(relates) == 0 {
		return nil
	}
	return relates
}

// callContent forwards the wire fields without coercing numeric values.
func callContent(rec app.MessageRecord) (string, map[string]any, error) {
	call := app.CallSignal{Type: app.MatrixCallMember, Content: rec.Payload}
	if rec.Kind == "call_notify" {
		if err := json.Unmarshal(rec.Payload, &call); err != nil {
			return "", nil, err
		}
	}
	var content map[string]any
	decoder := json.NewDecoder(bytes.NewReader(call.Content))
	decoder.UseNumber()
	err := decoder.Decode(&content)
	return call.Type, content, err
}
