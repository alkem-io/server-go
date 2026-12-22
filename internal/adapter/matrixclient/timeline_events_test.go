package matrixclient

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

// Native timeline kinds render as the Matrix events the pinned clients consume.
func TestTimelineEventsRenderRelationsAndRedaction(t *testing.T) {
	sender, room, target, root := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	r := eventRender{Envelopes: Envelopes{IDs: MatrixIDs{Server: "test"}}, now: time.Now()}
	tgt := Event(target)
	rec := func(kind, payload string) app.MessageRecord {
		return app.MessageRecord{ID: uuid.New(), Kind: kind, SenderID: &sender, Payload: json.RawMessage(payload)}
	}

	edit := rec("replace", `{"body":"new","format":"html","formatted_body":"<b>new</b>"}`)
	edit.RelationID = &target
	ev, err := r.record(room, edit)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"msgtype": "m.text", "body": "* new", "format": "org.matrix.custom.html",
		"formatted_body": "* <b>new</b>", "m.new_content": map[string]any{"msgtype": "m.text", "body": "new",
			"format": "org.matrix.custom.html", "formatted_body": "<b>new</b>"},
		"m.relates_to": map[string]any{"rel_type": "m.replace", "event_id": tgt}}, ev["content"])

	redaction := rec("redaction", `{"reason":"spam"}`)
	redaction.RelationID = &target
	ev, err = r.record(room, redaction)
	require.NoError(t, err)
	assert.Equal(t, tgt, ev["redacts"])
	assert.Equal(t, map[string]any{"redacts": tgt, "reason": "spam"}, ev["content"])

	gone := rec("text", `{"body":"secret"}`)
	gone.Redacted = true
	ev, err = r.record(room, gone)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{}, ev["content"], "a redacted record keeps only its type")
	assert.Contains(t, ev["unsigned"], "redacted_because")

	edit.Redacted, edit.Payload = true, nil
	ev, err = r.record(room, edit)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"m.relates_to": map[string]any{"rel_type": "m.replace", "event_id": tgt}}, ev["content"],
		"a redacted edit keeps what it edited and nothing it said")
	assert.Contains(t, ev["unsigned"], "redacted_because")

	leave := rec("member", `{"membership":"leave","refs":{"actors":[],"subjects":[]}}`)
	_, err = r.record(room, leave)
	require.ErrorContains(t, err, "member event has no target")
	invalid := "not-a-member-id"
	leave.StateKey = &invalid
	_, err = r.record(room, leave)
	require.ErrorContains(t, err, "invalid member target")
	kicked := target.String()
	leave.StateKey = &kicked
	ev, err = r.record(room, leave)
	require.NoError(t, err)
	assert.Equal(t, "m.room.member", ev["type"])
	assert.Equal(t, Event(leave.ID), ev["event_id"])
	assert.Equal(t, r.IDs.User(sender), ev["sender"])
	assert.Equal(t, r.IDs.User(target), ev["state_key"])
	assert.Equal(t, map[string]any{"membership": "leave"}, ev["content"])

	join := rec("member", `{"membership":"join","refs":{"actors":[],"subjects":[]}}`)
	join.StateKey = &kicked
	ev, err = r.record(room, join)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"membership": "join"}, ev["content"], "no visible face, no face")
	avatar := uuid.New()
	faced := r
	faced.faces = map[uuid.UUID]app.SyncProfile{target: {DisplayName: "T", AvatarLocatorID: &avatar}}
	ev, err = faced.record(room, join)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"membership": "join", "displayname": "T", "avatar_url": r.IDs.Media(avatar)}, ev["content"],
		"a join names its member as the state member event does")
	ev, err = faced.record(room, leave)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"membership": "leave"}, ev["content"], "a leave carries no face")
	canonical, err := r.canonicalEvent(room, join)
	require.NoError(t, err)
	assert.NotContains(t, string(canonical), "displayname", "the face is response data, not the admitted envelope")
	invited := rec("member", `{"membership":"invite","refs":{"actors":[],"subjects":[]}}`)
	invited.StateKey = &kicked
	_, err = r.record(room, invited)
	require.ErrorContains(t, err, "undeclared membership")

	quoted := rec("text", `{"body":"re"}`)
	quoted.RelationID, quoted.RelationKind = &target, "reply"
	ev, err = r.record(room, quoted)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"m.in_reply_to": map[string]any{"event_id": tgt}}, ev["content"].(map[string]any)["m.relates_to"])
	quoted.ReplyRootID = &root
	quoted.Payload = json.RawMessage(`{"body":"re","is_falling_back":false}`)
	ev, err = r.record(room, quoted)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"m.in_reply_to": map[string]any{"event_id": tgt}, "rel_type": "m.thread", "event_id": Event(root), "is_falling_back": false,
	}, ev["content"].(map[string]any)["m.relates_to"], "the thread root, rich target and explicit false remain distinct")
	quoted.RelationID, quoted.RelationKind = nil, ""
	quoted.Payload = json.RawMessage(`{"body":"re"}`)
	ev, err = r.record(room, quoted)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"rel_type": "m.thread", "event_id": Event(root)}, ev["content"].(map[string]any)["m.relates_to"])

	file, locator := uuid.New(), uuid.New()
	facts := app.MessageFileView{FileID: file, LocatorID: locator, MimeType: "image/png", Size: 2048,
		ContentMetadata: json.RawMessage(`{"format":"image/png","format_version":1,"imageWidth":640,"imageHeight":480}`)}
	media := rec("media", `{"body":"cat.png","media_type":"image"}`)
	media.Media = &facts
	ev, err = r.timeline(room, app.MessageView{Original: media})
	require.NoError(t, err)
	content := ev["content"].(map[string]any)
	assert.Equal(t, "m.image", content["msgtype"])
	assert.Equal(t, r.IDs.Media(locator), content["url"], "the url is the admitted locator through the one codec")
	decoded, err := r.IDs.ParseMedia(content["url"].(string))
	require.NoError(t, err)
	assert.Equal(t, locator, decoded)
	assert.Equal(t, map[string]any{"mimetype": "image/png", "size": int64(2048), "w": 640, "h": 480}, content["info"],
		"info is the file's canonical facts: MIME type, size and recorded dimensions")
	raw, err := json.Marshal(content)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), file.String(), "the file identity never reaches the wire")

	plain := facts
	plain.ContentMetadata = json.RawMessage(`{"format":"application/pdf","format_version":1}`)
	plain.MimeType = "application/pdf"
	media.Media = &plain
	ev, err = r.record(room, media)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"mimetype": "application/pdf", "size": int64(2048)}, ev["content"].(map[string]any)["info"],
		"no recorded dimensions, no w/h")

	plain.DisplayName = "report.pdf"
	ev, err = r.record(room, media)
	require.NoError(t, err)
	content = ev["content"].(map[string]any)
	assert.Equal(t, "report.pdf", content["filename"], "readers see the attachment's name")
	assert.Equal(t, "cat.png", content["body"], "a caption keeps body")
	uncaptioned := rec("media", `{"body":"","media_type":"file"}`)
	uncaptioned.Media = &plain
	ev, err = r.record(room, uncaptioned)
	require.NoError(t, err)
	assert.Equal(t, "report.pdf", ev["content"].(map[string]any)["body"], "without a caption the name is the body")

	legacy := rec("media", `{"body":"x","file_id":"`+file.String()+`","locator_id":"`+locator.String()+`","media_type":"file"}`)
	ev, err = r.record(room, legacy)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"msgtype": "m.file", "body": "x"}, ev["content"], "payload IDs cannot authorize a locator")
	_, err = r.record(room, rec("tick", `{}`))
	assert.Error(t, err, "an undeclared kind fails")
	_, err = r.record(room, rec("text", `{"body":`))
	assert.Error(t, err, "a malformed payload fails")
}

type fakeComputed struct{}

func (fakeComputed) RoomStates(_ context.Context, _ uuid.UUID, rooms []uuid.UUID) (map[uuid.UUID][]app.SyncStateEvent, error) {
	out := map[uuid.UUID][]app.SyncStateEvent{}
	for _, id := range rooms {
		out[id] = []app.SyncStateEvent{{Type: "m.room.name", Content: json.RawMessage(`{"name":"n"}`)}}
	}
	return out, nil
}
func (fakeComputed) Cleared(string) json.RawMessage { return json.RawMessage(`{}`) }

// Powers name only explicit users plus the server's own, members carry their face, history is world_readable
// exactly when the anonymous READ verdict holds (else shared), and a room without a current membership verdict has
// no state. A member's avatar_url is the selected avatar's locator through the one media codec, never
// its file; a face without a locator has no avatar_url.
func TestSyncStatesSerializeMembershipAndPowers(t *testing.T) {
	viewer, mod, room, orphan := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	locator := uuid.New()
	s := SyncStates{IDs: MatrixIDs{Server: "test", System: systemActor}, Computed: fakeComputed{}}
	members := map[uuid.UUID]app.RoomMembership{room: {RoomID: room, Members: []app.RoomMember{
		{ActorID: viewer, Membership: "join"}, {ActorID: mod, Membership: "leave"}},
		PowerLevels: app.RoomPowerLevels{Users: map[uuid.UUID]int{viewer: -1, mod: 50}, EventsDefault: 0, StateDefault: 100, NotifyRoom: 50}}}
	profiles := map[uuid.UUID]app.SyncProfile{viewer: {DisplayName: "V", AvatarLocatorID: &locator}, mod: {DisplayName: "M"}}

	out, err := s.RoomStates(context.Background(), viewer, []uuid.UUID{room, orphan}, app.SyncRoomFacts{Members: members,
		Profiles: profiles, WorldReadable: map[uuid.UUID]bool{orphan: true}})
	require.NoError(t, err)
	assert.NotContains(t, out, orphan)
	byType := map[string][]app.SyncStateEvent{}
	for _, ev := range out[room] {
		byType[ev.Type] = append(byType[ev.Type], ev)
	}
	assert.JSONEq(t, `{"join_rule":"invite"}`, string(byType["m.room.join_rules"][0].Content))
	assert.JSONEq(t, `{"history_visibility":"shared"}`, string(byType["m.room.history_visibility"][0].Content))
	assert.JSONEq(t, `{"guest_access":"forbidden"}`, string(byType["m.room.guest_access"][0].Content))
	var powers map[string]any
	require.NoError(t, json.Unmarshal(byType["m.room.power_levels"][0].Content, &powers))
	assert.Equal(t, map[string]any{"@" + systemActor.String() + ":test": 100.0, s.IDs.User(viewer): -1.0, s.IDs.User(mod): 50.0}, powers["users"],
		"M5's exceptions as given, plus the server")
	assert.Equal(t, map[string]any{"room": 50.0}, powers["notifications"])
	require.Len(t, byType["m.room.member"], 2)
	assert.JSONEq(t, `{"membership":"join","displayname":"V","avatar_url":"mxc://test/`+locator.String()+`"}`, string(byType["m.room.member"][0].Content))
	var joined struct {
		AvatarURL string `json:"avatar_url"`
	}
	require.NoError(t, json.Unmarshal(byType["m.room.member"][0].Content, &joined))
	parsed, err := s.IDs.ParseMedia(joined.AvatarURL)
	require.NoError(t, err)
	assert.Equal(t, locator, parsed, "the avatar URL decodes to its locator through the one codec")
	assert.JSONEq(t, `{"membership":"leave"}`, string(byType["m.room.member"][1].Content), "a leave carries no face")
	assert.Equal(t, mod, byType["m.room.member"][1].Ref)

	out, err = s.RoomStates(context.Background(), viewer, []uuid.UUID{room}, app.SyncRoomFacts{Members: members,
		Profiles: map[uuid.UUID]app.SyncProfile{}, WorldReadable: map[uuid.UUID]bool{room: true}})
	require.NoError(t, err)
	assert.JSONEq(t, `{"membership":"join"}`, string(out[room][len(out[room])-2].Content), "no visible face, no face")
	for _, ev := range out[room] {
		if ev.Type == "m.room.history_visibility" {
			assert.JSONEq(t, `{"history_visibility":"world_readable"}`, string(ev.Content), "anonymous READ holds")
		}
	}

	out, err = s.RoomStates(context.Background(), viewer, []uuid.UUID{room}, app.SyncRoomFacts{Members: members,
		Profiles: map[uuid.UUID]app.SyncProfile{viewer: {DisplayName: "V"}}})
	require.NoError(t, err)
	assert.JSONEq(t, `{"membership":"join","displayname":"V"}`, string(out[room][len(out[room])-2].Content),
		"a face without a minted locator has no avatar_url")
}

// D3-A mentions render as m.mentions: a message's declared set; an edit's newly mentioned at the top level and the
// complete set inside m.new_content; nothing when the record declares none.
func TestTimelineEventsRenderDeclaredMentions(t *testing.T) {
	sender, room, target, a, b := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	r := eventRender{Envelopes: Envelopes{IDs: MatrixIDs{Server: "test"}}, now: time.Now()}
	msg := app.MessageRecord{ID: uuid.New(), Kind: "text", SenderID: &sender,
		Payload: json.RawMessage(`{"body":"hi @a","mentions":{"actors":["` + a.String() + `"],"room":true}}`)}
	ev, err := r.record(room, msg)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"user_ids": []string{r.IDs.User(a)}, "room": true}, ev["content"].(map[string]any)["m.mentions"])

	edit := app.MessageRecord{ID: uuid.New(), Kind: "replace", SenderID: &sender, RelationID: &target,
		Payload: json.RawMessage(`{"body":"hi @a @b","mentions":{"actors":["` + b.String() + `"]},"new_mentions":{"actors":["` + a.String() + `","` + b.String() + `"]}}`)}
	ev, err = r.record(room, edit)
	require.NoError(t, err)
	c := ev["content"].(map[string]any)
	assert.Equal(t, map[string]any{"user_ids": []string{r.IDs.User(b)}}, c["m.mentions"], "the edit names the newly mentioned")
	assert.Equal(t, map[string]any{"user_ids": []string{r.IDs.User(a), r.IDs.User(b)}}, c["m.new_content"].(map[string]any)["m.mentions"])

	plain := app.MessageRecord{ID: uuid.New(), Kind: "text", SenderID: &sender, Payload: json.RawMessage(`{"body":"hi"}`)}
	ev, err = r.record(room, plain)
	require.NoError(t, err)
	assert.NotContains(t, ev["content"], "m.mentions", "no declared set, no m.mentions")
}
