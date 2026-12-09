package matrixclient

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

// The measured object is the served envelope without unsigned, in Matrix canonical JSON —
// sorted keys, no whitespace, UTF-8 and HTML characters raw, U+2028/U+2029 raw, only the required escapes.
func TestCanonicalEventVector(t *testing.T) {
	sender, room := uuid.MustParse("11111111-1111-4111-8111-111111111111"), uuid.MustParse("22222222-2222-4222-8222-222222222222")
	rec := app.MessageRecord{ID: uuid.MustParse("33333333-3333-4333-8333-333333333333"), Kind: "text", SenderID: &sender,
		OriginServerTS: time.UnixMilli(1760000000000),
		Payload:        json.RawMessage(`{"body":"<b>&é\u2028\u2029\\u2028\n\u0001","format":"html","formatted_body":"<i>x</i>","mentions":{"room":true}}`)}

	got, err := Envelopes{IDs: MatrixIDs{Server: "test"}}.canonicalEvent(room, rec)
	require.NoError(t, err)
	assert.Equal(t, `{"content":{"body":"<b>&é`+"\u2028\u2029"+`\\u2028\n\u0001","format":"org.matrix.custom.html",`+
		`"formatted_body":"<i>x</i>","m.mentions":{"room":true},"msgtype":"m.text"},`+
		`"event_id":"$33333333-3333-4333-8333-333333333333","origin_server_ts":1760000000000,`+
		`"room_id":"!22222222-2222-4222-8222-222222222222:test","sender":"@11111111-1111-4111-8111-111111111111:test",`+
		`"type":"m.room.message"}`, string(got))
}

// Admission measures with the function sync serves — every kind's served event minus unsigned is byte-identical to
// canonicalEvent and ClientEventBytes is its length in the record's own room; bundles and unsigned data never count,
// and the size does not depend on the message ID or send time it gets at commit.
func TestCanonicalEventIsTheServedEnvelope(t *testing.T) {
	sender, room, target := uuid.New(), uuid.New(), uuid.New()
	env := Envelopes{IDs: MatrixIDs{Server: "alkemio.test"}}
	r := eventRender{Envelopes: env, now: time.Now()}
	file, locator, reply := uuid.New(), uuid.New(), "reply"
	rec := func(kind, payload string) app.MessageRecord {
		return app.MessageRecord{ID: uuid.New(), ScopeID: room, Kind: kind, SenderID: &sender, RelationID: &target,
			OriginServerTS: time.Now().Add(-time.Minute), Payload: json.RawMessage(payload)}
	}
	text := rec("text", `{"body":"hi","mentions":{"actors":["`+sender.String()+`"]}}`)
	text.RelationKind = reply
	redacted := rec("text", `{"body":"gone"}`)
	redacted.Redacted = true
	keyed, empty := rec("text", `{"body":"keyed"}`), ""
	keyed.StateKey = &empty
	edit := rec("replace", `{"body":"new <b>","format":"html","formatted_body":"<b>new</b>","new_mentions":{"room":true}}`)
	media := rec("media", `{"body":"f.png","media_type":"image","file_id":"`+file.String()+`","locator_id":"`+locator.String()+`"}`)
	facts := app.MessageFileView{FileID: file, LocatorID: locator, MimeType: "image/png", Size: 7,
		ContentMetadata: json.RawMessage(`{"imageWidth":2,"imageHeight":3}`)}
	media.Media = &facts // admission binds the held canonical file facts
	records := []app.MessageRecord{text, edit, redacted, keyed, media, rec("reaction", `{"key":"👍"}`), rec("redaction", `{"reason":"spam"}`)}

	for _, original := range records {
		served, err := r.timeline(room, app.MessageView{Original: original, Replacement: &edit})
		require.NoError(t, err)
		delete(served, "unsigned")
		want, err := canonicalJSON(served)
		require.NoError(t, err)
		got, err := env.canonicalEvent(room, original)
		require.NoError(t, err)
		assert.Equal(t, string(want), string(got), original.Kind)
		n, err := env.ClientEventBytes(original)
		require.NoError(t, err)
		assert.Equal(t, len(want), n, original.Kind)

		later := original
		later.ID, later.OriginServerTS = uuid.New(), time.Now().Add(time.Hour)
		again, err := env.ClientEventBytes(later)
		require.NoError(t, err)
		assert.Equal(t, n, again, "size is fixed before the ID and send time are final")
	}

	keyedEvent, err := env.canonicalEvent(room, keyed)
	require.NoError(t, err)
	assert.Contains(t, string(keyedEvent), `"state_key":""`, "a present state key is part of the measured event")
}

// The deployment's one Envelopes comes from the validated Matrix config and the startup-resolved core service actor:
// computed state is sent by '@<core service actor>:<server>'; an invalid server name or an unresolved actor refuses.
func TestNewEnvelopesFromConfigAndCoreServiceActor(t *testing.T) {
	core := uuid.New()
	cfg := config.Matrix{ServerName: "alkemio.example", PublicHomeserverURL: "https://alkemio.example", MaxRequestBytes: 1 << 20}
	env, err := NewEnvelopes(cfg, core)
	require.NoError(t, err)
	assert.Equal(t, "@"+core.String()+":alkemio.example", env.IDs.User(env.IDs.System))
	assert.Equal(t, "!"+core.String()+":alkemio.example", env.IDs.Room(core))

	bad := cfg
	bad.ServerName = "not a host"
	_, err = NewEnvelopes(bad, core)
	require.Error(t, err, "an invalid server name refuses startup")
	_, err = NewEnvelopes(cfg, uuid.Nil)
	require.Error(t, err, "an unresolved core service actor refuses startup")
}
