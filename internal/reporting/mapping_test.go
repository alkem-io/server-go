package reporting

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/kind"
)

const testEnv = "sandbox"

var (
	testNow                                                  = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	platform, l0, sub                                        = uuid.New(), uuid.New(), uuid.New()
	pollCallout, formCallout, boardCallout, textCallout      = uuid.New(), uuid.New(), uuid.New(), uuid.New()
	textResponse, taskResponse, linkResponse, boardResponse  = uuid.New(), uuid.New(), uuid.New(), uuid.New()
	memoResponse, formResponse, event, officePost            = uuid.New(), uuid.New(), uuid.New(), uuid.New()
	link, whiteboard, memo, office                           = uuid.New(), uuid.New(), uuid.New(), uuid.New()
	calloutRoom, responseRoom, taskRoom, updatesRoom, direct = uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	member, writer2, reader                                  = uuid.New(), uuid.New(), uuid.New()
)

var (
	nPlatform = Node{ID: platform, EntityType: "platform"}
	nL0       = Node{ID: l0, EntityType: "space", Name: "Top space", Handle: "top"}
	nSub      = Node{ID: sub, EntityType: "space", Name: "Sub space", Handle: "sub"}
	inSub     = []Node{nSub, nL0, nPlatform}
	nPoll     = Node{ID: pollCallout, EntityType: "post", Handle: "poll-callout", Name: "Poll callout", PostKind: "poll",
		State: "published", PollQuestion: "Which one?"}
	nForm = Node{ID: formCallout, EntityType: "post", Handle: "form-callout", PostKind: "form", State: "published",
		FormTitle: "Form title"}
	nBoard     = Node{ID: boardCallout, EntityType: "post", Handle: "board-callout", PostKind: "task_board", State: "published"}
	nText      = Node{ID: textCallout, EntityType: "post", Handle: "text-callout", PostKind: "text", State: "published"}
	nResponse  = Node{ID: textResponse, EntityType: "post", Handle: "text-response", Name: "Text response", PostKind: "text"}
	nTask      = Node{ID: taskResponse, EntityType: "post", Handle: "task-response", Name: "Task response", PostKind: "task"}
	users      = []Actor{{ID: member, EntityType: "user", Alkemio: true}, {ID: writer2, EntityType: "user"}, {ID: reader, EntityType: "virtual_contributor"}}
	allRows    = func(chain ...Node) rows { return rows{chain: chain, actors: actorMap(users)} }
	under      = func(nodes ...Node) []Node { return append(nodes, inSub...) }
	postParent = map[uuid.UUID]uuid.UUID{textResponse: pollCallout, taskResponse: boardCallout, linkResponse: textCallout,
		boardResponse: textCallout, memoResponse: textCallout, formResponse: formCallout}
)

func actorMap(actors []Actor) map[uuid.UUID]Actor {
	out := map[uuid.UUID]Actor{}
	for _, actor := range actors {
		out[actor.ID] = actor
	}
	return out
}

// message builds the outbox message of a fact: the producer's payload plus the fields the database stamps on it.
func message(t *testing.T, id int64, event kind.OutboxEvent, stamped map[string]any) app.OutboxMessage {
	t.Helper()
	payload := map[string]any{"authoring": false}
	require.NoError(t, json.Unmarshal(event.Payload, &payload))
	for key, value := range stamped {
		payload[key] = value
	}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	return app.OutboxMessage{ID: id, Kind: event.Kind, AggregateID: event.AggregateID, Payload: raw, CreatedAt: testNow}
}

func rawFact(t *testing.T, name string, payload map[string]any) kind.OutboxEvent {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	return kind.OutboxEvent{Kind: name, Payload: raw}
}

func postFact(t *testing.T, name string, post uuid.UUID, postKind string) kind.OutboxEvent {
	t.Helper()
	parent := postParent[post]
	if parent == uuid.Nil {
		parent = sub
	}
	event, err := app.PostSubjectFact(name, member, post, parent, &l0, postKind, "", "", testNow, true)
	require.NoError(t, err)
	return event
}

func spaced(extra map[string]any) map[string]any {
	out := map[string]any{"parent_type": "space", "parent_set_kind": "space", "parent_visibility": "published", "scope_id": sub, "root_space_id": l0}
	for key, value := range extra {
		out[key] = value
	}
	return out
}

func openedFact(t *testing.T, document, actor uuid.UUID) kind.OutboxEvent {
	t.Helper()
	event, err := app.DocumentOpened(document, actor)
	require.NoError(t, err)
	return event
}

func windowFact(t *testing.T, document uuid.UUID, modified bool, write, readonly []uuid.UUID) kind.OutboxEvent {
	t.Helper()
	event, err := app.DocumentWindowEvent(document, modified, write, readonly)
	require.NoError(t, err)
	return event
}

func chatFact(t *testing.T, room uuid.UUID, operation string, extra map[string]any) kind.OutboxEvent {
	payload := map[string]any{"room_id": room, "message_id": uuid.New(), "operation": operation, "attribution": map[string]any{"effective": member},
		"refs": map[string]any{"actors": []uuid.UUID{member}, "subjects": []uuid.UUID{room}}}
	for key, value := range extra {
		payload[key] = value
	}
	return rawFact(t, "chat.message.changed.v1", payload)
}

// author is the single-author fields of the member, a user with an @alkem.io address.
func doc(typ string, id uuid.UUID, name string, space uuid.UUID, eventID string) map[string]any {
	return map[string]any{"type": typ, "id": id.String(), "name": name, "space": space.String(), "@timestamp": "2026-12-01T10:00:00Z",
		"environment": testEnv, "author": member.String(), "authorType": "user", "anonymous": false, "guest": false, "alkemio": true,
		"eventId": eventID, "schemaVersion": float64(1), "source": "phoenix"}
}

func eid(key any, typ string, suffix ...string) string {
	id := fmt.Sprintf("phoenix:%s:%v:%s", testEnv, key, typ)
	for _, part := range suffix {
		id += ":" + part
	}
	return id
}

func produce(t *testing.T, msg app.OutboxMessage, r rows) ([]map[string]any, bool) {
	t.Helper()
	f, reportable, err := decode(msg)
	require.NoError(t, err)
	if !reportable {
		return nil, true
	}
	documents, built := mapFact(msg, f, r, testEnv, testNow)
	var out []map[string]any
	for _, document := range documents {
		raw, err := json.Marshal(document.body)
		require.NoError(t, err)
		var body map[string]any
		require.NoError(t, json.Unmarshal(raw, &body))
		require.Equal(t, document.key, body["eventId"], "the document id is the eventId")
		out = append(out, body)
	}
	return out, built
}

type golden struct {
	name string
	msg  app.OutboxMessage
	rows rows
	want []map[string]any
}

func goldenTable(t *testing.T) []golden {
	joined := func(resource uuid.UUID) kind.OutboxEvent {
		return rawFact(t, "member.joined.v1", map[string]any{"resource_id": resource, "resource_type": "space", "roles": []string{"member"},
			"attribution": map[string]any{"effective": member, "member": member}, "root_space_id": l0, "scope_id": resource})
	}
	activity := func(name string, subject, scope uuid.UUID) kind.OutboxEvent {
		return rawFact(t, name, map[string]any{"subject_id": subject, "scope_id": scope, "root_space_id": l0, "parent_set_kind": "space",
			"attribution": map[string]any{"effective": member}})
	}
	change := func(name string, subject uuid.UUID, origin string) app.OutboxMessage {
		return message(t, 7, rawFact(t, name, map[string]any{"subject_id": subject, "origin": origin,
			"attribution": map[string]any{"effective": member}}), nil)
	}
	officeChain := under(Node{ID: office, EntityType: "document", Name: "Budget", DocType: "office_sheet"},
		Node{ID: officePost, EntityType: "post", PostKind: "document"})
	officeResponse := under(officeChain[0], officeChain[1], nText)
	officeGroups := func(typ string) map[string]any {
		body := doc(typ, office, "Budget", l0, eid(7, typ))
		for _, key := range []string{"author", "authorType", "anonymous", "guest"} {
			delete(body, key)
		}
		body["writeActors"] = map[string]any{"user": []any{member.String(), writer2.String()}}
		body["readonlyActors"] = map[string]any{"virtual-contributor": []any{reader.String()}}
		body["alkemio"] = false
		return body
	}
	whiteboardChain := under(Node{ID: whiteboard, EntityType: "document", Name: "Board", DocType: "excalidraw"},
		Node{ID: boardResponse, EntityType: "post", PostKind: "document"}, nText)
	second := doc("WHITEBOARD_CONTRIBUTION", whiteboard, "Board", l0, eid(7, "WHITEBOARD_CONTRIBUTION", writer2.String()))
	second["author"], second["alkemio"] = writer2.String(), false
	return []golden{
		{"SPACE_CONTENT_EDITED", change(kind.SpaceContentEdited, sub, ""), allRows(inSub...),
			[]map[string]any{doc("SPACE_CONTENT_EDITED", sub, "Sub space", sub, eid(7, "SPACE_CONTENT_EDITED"))}},
		{"COLLABORA_DOCUMENT_CREATED", change(kind.OfficeCreated, office, kind.OfficeOriginCreated), allRows(officeResponse...),
			[]map[string]any{doc("COLLABORA_DOCUMENT_CREATED", office, "Budget", l0, eid(7, "COLLABORA_DOCUMENT_CREATED"))}},
		{"COLLABORA_DOCUMENT_UPLOADED", change(kind.OfficeCreated, office, kind.OfficeOriginUploaded), allRows(officeResponse...),
			[]map[string]any{doc("COLLABORA_DOCUMENT_UPLOADED", office, "Budget", l0, eid(7, "COLLABORA_DOCUMENT_UPLOADED"))}},
		{"COLLABORA_DOCUMENT_REPLACED", change(kind.OfficeReplaced, office, ""), allRows(officeChain...),
			[]map[string]any{doc("COLLABORA_DOCUMENT_REPLACED", office, "Budget", l0, eid(7, "COLLABORA_DOCUMENT_REPLACED"))}},
		{"MEDIA_GALLERY_CONTRIBUTION", change(kind.GalleryImageAdded, textCallout, ""), allRows(under(Node{ID: textCallout, EntityType: "post", Name: "Framing"})...),
			[]map[string]any{doc("MEDIA_GALLERY_CONTRIBUTION", textCallout, "Media Gallery of Framing", l0, eid(7, "MEDIA_GALLERY_CONTRIBUTION"))}},
		{"SPACE_JOINED", message(t, 7, joined(l0), nil), allRows(nL0, nPlatform), []map[string]any{doc("SPACE_JOINED", l0, "Top space", l0, eid(7, "SPACE_JOINED"))}},
		{"SUBSPACE_JOINED", message(t, 7, joined(sub), nil), allRows(inSub...), []map[string]any{doc("SUBSPACE_JOINED", sub, "Sub space", l0, eid(7, "SUBSPACE_JOINED"))}},
		{"SUBSPACE_CREATED", message(t, 7, activity("activity.subspace.created.v1", sub, l0), nil), allRows(inSub...),
			[]map[string]any{doc("SUBSPACE_CREATED", sub, "Sub space", l0, eid(7, "SUBSPACE_CREATED"))}},
		{"CALENDAR_EVENT_CREATED", message(t, 7, activity("activity.calendar.event.created.v1", event, sub), nil),
			allRows(under(Node{ID: event, EntityType: "post", Name: "Kick-off", PostKind: "event"})...),
			[]map[string]any{doc("CALENDAR_EVENT_CREATED", event, "Kick-off", sub, eid(7, "CALENDAR_EVENT_CREATED"))}},
		{"CALLOUT_CREATED + POLL", message(t, 7, postFact(t, "post.published.v1", pollCallout, "poll"), spaced(nil)), allRows(under(nPoll)...),
			[]map[string]any{doc("CALLOUT_CREATED", pollCallout, "poll-callout", l0, eid(pollCallout, "CALLOUT_CREATED")),
				doc("CALLOUT_POLL_CREATED", pollCallout, "Which one?", l0, eid(pollCallout, "CALLOUT_POLL_CREATED"))}},
		{"CALLOUT_CREATED + FORM", message(t, 7, postFact(t, "post.published.v1", formCallout, "form"), spaced(nil)), allRows(under(nForm)...),
			[]map[string]any{doc("CALLOUT_CREATED", formCallout, "form-callout", l0, eid(formCallout, "CALLOUT_CREATED")),
				doc("CALLOUT_FORM_CREATED", formCallout, "Form title", l0, eid(formCallout, "CALLOUT_FORM_CREATED"))}},
		{"CALLOUT_FORM_CREATED falls back to the handle", message(t, 7, postFact(t, "post.published.v1", formCallout, "form"), spaced(nil)),
			allRows(under(Node{ID: formCallout, EntityType: "post", Handle: "form-callout", PostKind: "form"})...),
			[]map[string]any{doc("CALLOUT_CREATED", formCallout, "form-callout", l0, eid(formCallout, "CALLOUT_CREATED")),
				doc("CALLOUT_FORM_CREATED", formCallout, "form-callout", l0, eid(formCallout, "CALLOUT_FORM_CREATED"))}},
		{"CALLOUT_CREATED + TASK_BOARD", message(t, 7, postFact(t, "post.published.v1", boardCallout, "task_board"), spaced(nil)), allRows(under(nBoard)...),
			[]map[string]any{doc("CALLOUT_CREATED", boardCallout, "board-callout", l0, eid(boardCallout, "CALLOUT_CREATED")),
				doc("TASK_BOARD_CREATED", boardCallout, "board-callout", l0, eid(boardCallout, "TASK_BOARD_CREATED"))}},
		{"CALLOUT_CREATED + TASK_BOARD + POLL", message(t, 7,
			postFact(t, "post.published.v1", boardCallout, "task_board"), spaced(map[string]any{"framing_kind": "poll"})),
			allRows(under(Node{ID: boardCallout, EntityType: "post", Handle: "board-callout", PostKind: "task_board", PollQuestion: "Which one?"})...),
			[]map[string]any{doc("CALLOUT_CREATED", boardCallout, "board-callout", l0, eid(boardCallout, "CALLOUT_CREATED")),
				doc("TASK_BOARD_CREATED", boardCallout, "board-callout", l0, eid(boardCallout, "TASK_BOARD_CREATED")),
				doc("CALLOUT_POLL_CREATED", boardCallout, "Which one?", l0, eid(boardCallout, "CALLOUT_POLL_CREATED"))}},
		{"CALLOUT_POST_CREATED", message(t, 7, postFact(t, "post.response.created.v1", textResponse, "text"), spaced(nil)), allRows(under(nResponse, nPoll)...),
			[]map[string]any{doc("CALLOUT_POST_CREATED", textResponse, "Text response", l0, eid(7, "CALLOUT_POST_CREATED"))}},
		{"TASK_CREATED", message(t, 7, postFact(t, "post.response.created.v1", taskResponse, "task"), spaced(nil)), allRows(under(nTask, nBoard)...),
			[]map[string]any{doc("TASK_CREATED", taskResponse, "Task response", l0, eid(7, "TASK_CREATED"))}},
		{"CALLOUT_LINK_CREATED", message(t, 7, postFact(t, "post.response.created.v1", linkResponse, "link"), spaced(nil)),
			rows{chain: under(Node{ID: linkResponse, EntityType: "post", PostKind: "link"}, nText), actors: actorMap(users),
				links: []Link{{ID: link, Title: "A useful link"}}},
			[]map[string]any{doc("CALLOUT_LINK_CREATED", link, "A useful link", l0, eid(7, "CALLOUT_LINK_CREATED"))}},
		{"CALLOUT_WHITEBOARD_CREATED", message(t, 7, postFact(t, "post.response.created.v1", boardResponse, "document"), spaced(nil)),
			rows{chain: under(Node{ID: boardResponse, EntityType: "post", Handle: "board-post", PostKind: "document"}, nText),
				actors: actorMap(users), docs: []Document{{ID: whiteboard, DocType: "excalidraw", Handle: "board-doc"}}},
			[]map[string]any{doc("CALLOUT_WHITEBOARD_CREATED", whiteboard, "board-doc", l0, eid(7, "CALLOUT_WHITEBOARD_CREATED"))}},
		{"CALLOUT_MEMO_CREATED falls back to the response handle", message(t, 7, postFact(t, "post.response.created.v1", memoResponse, "document"), spaced(nil)),
			rows{chain: under(Node{ID: memoResponse, EntityType: "post", Handle: "memo-post", PostKind: "document"}, nText),
				actors: actorMap(users), docs: []Document{{ID: memo, DocType: "richtext"}}},
			[]map[string]any{doc("CALLOUT_MEMO_CREATED", memo, "memo-post", l0, eid(7, "CALLOUT_MEMO_CREATED"))}},
		{"FORM_RESPONSE_SUBMITTED under a draft parent", message(t, 7, postFact(t, "post.response.created.v1", formResponse, "form_response"),
			spaced(map[string]any{"parent_visibility": "draft"})),
			allRows(under(Node{ID: formResponse, EntityType: "post", PostKind: "form_response"}, nForm)...),
			[]map[string]any{doc("FORM_RESPONSE_SUBMITTED", formResponse, "Form title", l0, eid(7, "FORM_RESPONSE_SUBMITTED"))}},
		{"POLL_VOTE_CONTRIBUTION", message(t, 7, rawFact(t, "post.poll_voted.v1", map[string]any{
			"post_id": pollCallout, "attribution": map[string]uuid.UUID{"effective": member}}), nil), allRows(under(nPoll)...),
			[]map[string]any{doc("POLL_VOTE_CONTRIBUTION", pollCallout, "Which one?", l0, eid(7, "POLL_VOTE_CONTRIBUTION"))}},
		{"POLL_RESPONSE_ADDED_CONTRIBUTION", message(t, 7, rawFact(t, "post.poll_edited.v1", map[string]any{
			"post_id": pollCallout, "option_added": true, "attribution": map[string]uuid.UUID{"effective": member}}), nil), allRows(under(nPoll)...),
			[]map[string]any{doc("POLL_RESPONSE_ADDED_CONTRIBUTION", pollCallout, "Which one?", l0, eid(7, "POLL_RESPONSE_ADDED_CONTRIBUTION"))}},
		{"CALLOUT_COMMENT_CREATED", message(t, 7, chatFact(t, calloutRoom, "sent", nil), nil),
			allRows(under(Node{ID: calloutRoom, EntityType: "room", RoomKind: "comments"}, nPoll)...),
			[]map[string]any{doc("CALLOUT_COMMENT_CREATED", pollCallout, "poll-callout", l0, eid(7, "CALLOUT_COMMENT_CREATED"))}},
		{"CALLOUT_POST_COMMENT_CREATED for a reply", message(t, 7, chatFact(t, responseRoom, "sent", map[string]any{"reply_to_id": uuid.New()}), nil),
			allRows(under(Node{ID: responseRoom, EntityType: "room", RoomKind: "comments"}, nResponse, nPoll)...),
			[]map[string]any{doc("CALLOUT_POST_COMMENT_CREATED", textResponse, "Text response", l0, eid(7, "CALLOUT_POST_COMMENT_CREATED"))}},
		{"TASK_COMMENT_CREATED", message(t, 7, chatFact(t, taskRoom, "sent", nil), nil),
			allRows(under(Node{ID: taskRoom, EntityType: "room", RoomKind: "comments"}, nTask, nBoard)...),
			[]map[string]any{doc("TASK_COMMENT_CREATED", taskResponse, "Task response", l0, eid(7, "TASK_COMMENT_CREATED"))}},
		{"UPDATE_CREATED", message(t, 7, chatFact(t, updatesRoom, "sent", nil), nil),
			allRows(append([]Node{{ID: updatesRoom, EntityType: "room", RoomKind: "updates", Name: "Updates"}}, inSub...)...),
			[]map[string]any{doc("UPDATE_CREATED", updatesRoom, "", l0, eid(7, "UPDATE_CREATED"))}},
		{"COLLABORA_DOCUMENT_OPENED", message(t, 7, openedFact(t, office, member), nil), allRows(officeChain...),
			[]map[string]any{doc("COLLABORA_DOCUMENT_OPENED", office, "Budget", l0, eid(7, "COLLABORA_DOCUMENT_OPENED"))}},
		{"COLLABORA_DOCUMENT_OPENED names an unnamed document by its id", message(t, 7, openedFact(t, office, member), nil),
			allRows(under(Node{ID: office, EntityType: "document", DocType: "office_text"}, Node{ID: officePost, EntityType: "post"})...),
			[]map[string]any{doc("COLLABORA_DOCUMENT_OPENED", office, office.String(), l0, eid(7, "COLLABORA_DOCUMENT_OPENED"))}},
		{"OFFICE_DOCUMENT_CONTRIBUTION", message(t, 7, windowFact(t, office, true, []uuid.UUID{member, writer2}, []uuid.UUID{reader}), nil),
			allRows(officeChain...), []map[string]any{officeGroups("OFFICE_DOCUMENT_CONTRIBUTION")}},
		{"OFFICE_DOCUMENT_VIEW", message(t, 7, windowFact(t, office, false, []uuid.UUID{member, writer2}, []uuid.UUID{reader}), nil),
			allRows(officeChain...), []map[string]any{officeGroups("OFFICE_DOCUMENT_VIEW")}},
		{"WHITEBOARD_CONTRIBUTION per write actor", message(t, 7, windowFact(t, whiteboard, true, []uuid.UUID{member, writer2}, nil), nil),
			allRows(whiteboardChain...), []map[string]any{doc("WHITEBOARD_CONTRIBUTION", whiteboard, "Board", l0, eid(7, "WHITEBOARD_CONTRIBUTION", member.String())), second}},
		{"MEMO_CONTRIBUTION", message(t, 7, windowFact(t, memo, true, []uuid.UUID{member}, nil), nil),
			allRows(under(Node{ID: memo, EntityType: "document", Name: "Notes", DocType: "richtext"},
				Node{ID: memoResponse, EntityType: "post"}, nText)...),
			[]map[string]any{doc("MEMO_CONTRIBUTION", memo, "Notes", l0, eid(7, "MEMO_CONTRIBUTION", member.String()))}},
	}
}

func TestMappingGoldenTable(t *testing.T) {
	types := map[string]bool{}
	for _, row := range goldenTable(t) {
		t.Run(row.name, func(t *testing.T) {
			got, built := produce(t, row.msg, row.rows)
			require.True(t, built)
			require.Equal(t, row.want, got)
			for _, body := range got {
				types[body["type"].(string)] = true
			}
		})
	}
	require.Len(t, types, 30, "every shipped legacy type has a golden row")
}

// A subject gone by consume time: a fact whose payload decides the type, the id, the space and every gate is written with
// an empty name; a fact whose room or document chain decides any of them (rows 10-12, 15-23) writes nothing.
func TestMappingSubjectGone(t *testing.T) {
	payloadDecided := map[string]bool{"SPACE_JOINED": true, "SUBSPACE_JOINED": true, "SUBSPACE_CREATED": true, "CALENDAR_EVENT_CREATED": true,
		"CALLOUT_CREATED": true, "CALLOUT_POLL_CREATED": true, "CALLOUT_FORM_CREATED": true, "TASK_BOARD_CREATED": true,
		"CALLOUT_POST_CREATED": true, "TASK_CREATED": true, "FORM_RESPONSE_SUBMITTED": true}
	written := map[string]bool{}
	for _, row := range goldenTable(t) {
		t.Run(row.name, func(t *testing.T) {
			got, built := produce(t, row.msg, rows{actors: row.rows.actors})
			if !payloadDecided[row.want[0]["type"].(string)] {
				require.False(t, built, "the chain decides the type, the space or a gate: the handler warns")
				require.Empty(t, got)
				return
			}
			require.True(t, built)
			want := make([]map[string]any, 0, len(row.want))
			for _, body := range row.want {
				body = maps.Clone(body)
				body["name"] = ""
				want = append(want, body)
				written[body["type"].(string)] = true
			}
			require.Equal(t, want, got)
		})
	}
	require.Len(t, written, len(payloadDecided))
}

// The key set of every document is exactly the single-author shape (with or without author/guestName) or the office one.
func TestMappingDocumentShape(t *testing.T) {
	single := []string{"type", "id", "name", "space", "@timestamp", "environment", "authorType", "anonymous", "guest", "alkemio", "eventId", "schemaVersion", "source"}
	office := []string{"type", "id", "name", "space", "@timestamp", "environment", "writeActors", "readonlyActors", "alkemio", "eventId", "schemaVersion", "source"}
	ids := regexp.MustCompile(`^phoenix:sandbox:([0-9]+|[0-9a-f-]{36}):[A-Z_]+(:[0-9a-f-]{36})?$`)
	for _, row := range goldenTable(t) {
		got, _ := produce(t, row.msg, row.rows)
		for _, body := range got {
			keys := map[string]bool{}
			for key := range body {
				keys[key] = true
			}
			want := single
			if _, aggregate := body["writeActors"]; aggregate {
				want = office
			} else if _, ok := body["author"]; ok {
				want = append(append([]string{}, single...), "author")
			}
			require.Len(t, keys, len(want), row.name)
			for _, key := range want {
				require.True(t, keys[key], "%s: %s", row.name, key)
			}
			require.Equal(t, "phoenix", body["source"])
			require.Equal(t, float64(1), body["schemaVersion"])
			require.Regexp(t, ids, body["eventId"])
		}
	}
}

// Facts reporting acknowledges without a document.
func TestMappingProducesNothing(t *testing.T) {
	authoring := map[string]any{"authoring": true}
	commentsIn := func(state, setHolder string) rows {
		callout := nPoll
		callout.State = state
		holder := nSub
		holder.EntityType = setHolder
		return allRows(Node{ID: calloutRoom, EntityType: "room", RoomKind: "comments"}, callout, holder, nL0, nPlatform)
	}
	cases := []struct {
		name string
		msg  app.OutboxMessage
		rows rows
	}{
		{"template content", message(t, 7, postFact(t, "post.published.v1", pollCallout, "poll"), authoring), allRows(under(nPoll)...)},
		{"template join", message(t, 7, rawFact(t, "member.joined.v1", map[string]any{"resource_id": sub, "resource_type": "space", "roles": []string{"member"},
			"attribution": map[string]any{"effective": member, "member": member}}), authoring), allRows(inSub...)},
		{"a re-published response", message(t, 7, postFact(t, "post.published.v1", textResponse, "text"), spaced(map[string]any{"parent_type": "post"})), allRows(under(nResponse, nPoll)...)},
		{"a callout in a knowledge base", message(t, 7, postFact(t, "post.published.v1", pollCallout, "poll"), spaced(map[string]any{"parent_set_kind": "knowledge_base"})), allRows(under(nPoll)...)},
		{"a calendar event's publication", message(t, 7, postFact(t, "post.published.v1", event, "event"), spaced(nil)), allRows(inSub...)},
		{"a response to a draft callout", message(t, 7, postFact(t, "post.response.created.v1", textResponse, "text"), spaced(map[string]any{"parent_visibility": "draft"})), allRows(under(nResponse, nPoll)...)},
		{"a response in a knowledge base", message(t, 7, postFact(t, "post.response.created.v1", textResponse, "text"), spaced(map[string]any{"parent_set_kind": "knowledge_base"})), allRows(under(nResponse, nPoll)...)},
		{"an office document response", message(t, 7, postFact(t, "post.response.created.v1", boardResponse, "document"), spaced(nil)),
			rows{chain: under(Node{ID: boardResponse, EntityType: "post"}, nText), actors: actorMap(users), docs: []Document{{ID: office, DocType: "office_text"}}}},
		{"a removed message", message(t, 7, chatFact(t, calloutRoom, "removed", nil), nil), commentsIn("published", "space")},
		{"a direct message", message(t, 7, chatFact(t, direct, "sent", nil), nil), allRows(Node{ID: direct, EntityType: "room", RoomKind: "direct"}, Node{EntityType: "messaging"}, nPlatform)},
		{"a group message", message(t, 7, chatFact(t, direct, "sent", nil), nil), allRows(Node{ID: direct, EntityType: "room", RoomKind: "group"}, Node{EntityType: "messaging"}, nPlatform)},
		{"a comment on a draft callout", message(t, 7, chatFact(t, calloutRoom, "sent", nil), nil), commentsIn("draft", "space")},
		{"a comment outside a space", message(t, 7, chatFact(t, calloutRoom, "sent", nil), nil), commentsIn("published", "knowledge_base")},
		{"a comment in a calendar event's room", message(t, 7, chatFact(t, calloutRoom, "sent", nil), nil),
			allRows(under(Node{ID: calloutRoom, EntityType: "room", RoomKind: "comments"},
				Node{ID: event, EntityType: "post", Handle: "event", PostKind: "event", State: "published"})...)},
		{"a viewed whiteboard", message(t, 7, windowFact(t, whiteboard, false, nil, []uuid.UUID{member}), nil),
			allRows(under(Node{ID: whiteboard, EntityType: "document", DocType: "excalidraw"}, Node{ID: boardResponse, EntityType: "post"}, nText)...)},
		{"an edited whiteboard without write actors", message(t, 7, windowFact(t, whiteboard, true, nil, []uuid.UUID{member}), nil),
			allRows(under(Node{ID: whiteboard, EntityType: "document", DocType: "excalidraw"}, Node{ID: boardResponse, EntityType: "post"}, nText)...)},
		{"an organization join", message(t, 7, rawFact(t, "member.joined.v1", map[string]any{"resource_id": uuid.New(), "resource_type": "organization", "roles": []string{"member"},
			"attribution": map[string]any{"effective": member, "member": member}}), nil), allRows(nPlatform)},
		{"a join without the member role", message(t, 7, rawFact(t, "member.joined.v1", map[string]any{"resource_id": sub, "resource_type": "space", "roles": []string{"lead"},
			"attribution": map[string]any{"effective": member, "member": member}, "root_space_id": l0}), nil), allRows(inSub...)},
		{"a calendar event outside a space", message(t, 7, rawFact(t, "activity.calendar.event.created.v1", map[string]any{"subject_id": event, "parent_set_kind": "knowledge_base",
			"attribution": map[string]any{"effective": member}}), nil), allRows(inSub...)},
		{"a document outside a space", message(t, 7, openedFact(t, office, member), nil), allRows(Node{ID: office, EntityType: "document", DocType: "office_text"}, nSub, nL0, nPlatform)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, built := produce(t, tc.msg, tc.rows)
			require.True(t, built)
			require.Empty(t, got)
		})
	}
	t.Run("a document or room whose chain is empty", func(t *testing.T) {
		for _, msg := range []app.OutboxMessage{message(t, 7, openedFact(t, office, member), nil), message(t, 7, chatFact(t, calloutRoom, "sent", nil), nil)} {
			got, built := produce(t, msg, rows{actors: actorMap(users)})
			require.False(t, built, "an unbuildable document is reported to the handler, which warns")
			require.Empty(t, got)
		}
	})
	t.Run("a link response whose link is gone", func(t *testing.T) {
		got, built := produce(t, message(t, 7, postFact(t, "post.response.created.v1", linkResponse, "link"), spaced(nil)),
			allRows(under(Node{ID: linkResponse, EntityType: "post", PostKind: "link"}, nText)...))
		require.False(t, built, "the link decides the id: without it nothing can be written")
		require.Empty(t, got)
	})
}

func TestMappingRefusesBrokenFacts(t *testing.T) {
	for name, payload := range map[string]string{
		"post.published.v1":       `{"post_id":"not-a-uuid","authoring":false}`,
		"member.joined.v1":        `{"resource_type":"space","roles":["member"]}`,
		"chat.message.changed.v1": `{"authoring":false,"operation":"sent","attribution":{"effective":"` + member.String() + `"}}`,
		"document.edited.v1":      `{"authoring":false,"write_actors":[]}`,
		"post.response.created.v1": `{"authoring":false,"post_id":"` + textResponse.String() + `","parent_set_kind":"space",` +
			`"parent_visibility":"published","root_space_id":"` + l0.String() + `","refs":{"actors":[]}}`,
		"space.created.v1": `{"authoring":false}`,
	} {
		_, _, err := decode(app.OutboxMessage{Kind: name, Payload: json.RawMessage(payload)})
		require.Error(t, err, name)
	}
}

// Ids are deterministic: the callout family is keyed on the post, the rest on the outbox id and never on the
// redelivery number.
func TestMappingIDs(t *testing.T) {
	ids := func(id int64, redelivery int16, event kind.OutboxEvent, extra map[string]any, r rows) []string {
		msg := message(t, id, event, extra)
		msg.Redelivery = redelivery
		got, _ := produce(t, msg, r)
		out := make([]string, 0, len(got))
		for _, body := range got {
			out = append(out, body["eventId"].(string))
		}
		return out
	}
	for _, callout := range []struct {
		post uuid.UUID
		kind string
		node Node
	}{{pollCallout, "poll", nPoll}, {formCallout, "form", nForm}, {boardCallout, "task_board", nBoard}} {
		first := ids(7, 0, postFact(t, "post.published.v1", callout.post, callout.kind), spaced(nil), allRows(under(callout.node)...))
		require.Len(t, first, 2)
		require.Equal(t, first, ids(8, 3, postFact(t, "post.published.v1", callout.post, callout.kind), spaced(nil), allRows(under(callout.node)...)),
			"a re-publication keeps the callout family's ids")
	}
	response := postFact(t, "post.response.created.v1", textResponse, "text")
	chain := allRows(under(nResponse, nPoll)...)
	require.Equal(t, ids(7, 0, response, spaced(nil), chain), ids(7, 4, response, spaced(nil), chain), "the redelivery number is never in an id")
	require.NotEqual(t, ids(7, 0, response, spaced(nil), chain), ids(9, 0, response, spaced(nil), chain))
	board := ids(7, 0, windowFact(t, whiteboard, true, []uuid.UUID{member, writer2}, nil), nil,
		allRows(under(Node{ID: whiteboard, EntityType: "document", DocType: "excalidraw"}, Node{ID: boardResponse, EntityType: "post"}, nText)...))
	require.Len(t, board, 2)
	require.NotEqual(t, board[0], board[1], "two write actors, two ids")
}
