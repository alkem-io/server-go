package matrixclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type sendMessages struct {
	inputs []any
	actor  app.ActorContext
	id     app.MessageIdentity
	result app.MessageWriteResult
	err    error
}

func (s *sendMessages) write(ctx context.Context, input any) (app.MessageWriteResult, error) {
	s.inputs = append(s.inputs, input)
	s.actor = app.ActorFrom(ctx)
	s.id, _ = app.MessageIdentityFrom(ctx)
	return s.result, s.err
}

func (s *sendMessages) Send(ctx context.Context, in app.SendMessageInput) (app.MessageWriteResult, error) {
	return s.write(ctx, in)
}
func (s *sendMessages) Edit(ctx context.Context, in app.EditMessageInput) (app.MessageWriteResult, error) {
	return s.write(ctx, in)
}
func (s *sendMessages) AddReaction(ctx context.Context, in app.AddReactionInput) (app.MessageWriteResult, error) {
	return s.write(ctx, in)
}
func (s *sendMessages) Redact(ctx context.Context, in app.RedactMessageInput) (app.MessageWriteResult, error) {
	return s.write(ctx, in)
}

func sendRouter() (*SendHandler, *authProvider, *sendMessages, http.Handler) {
	a, p := newAuthFixture()
	record := uuid.New()
	m := &sendMessages{result: app.MessageWriteResult{RecordID: &record, Outcome: app.MessageInserted}}
	h := &SendHandler{Messages: m, IDs: MatrixIDs{Server: "example.test"}, Logger: a.Logger, MaxRequestBytes: 1 << 20}
	r := chi.NewRouter()
	Mount(r, RouteGroup{Authenticate: testBearer(a), Routes: h.ConversationMessageRoutes})
	return h, p, m, r
}

func putMessage(router http.Handler, path, content string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPut, "/_matrix/client/v3/rooms/"+path, strings.NewReader(content))
	r.Header.Set("Authorization", "Bearer resource-token")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

func TestSendRoutesBindVerifiedTransportAndReturnIdentityOnly(t *testing.T) {
	room, target, mentioned := uuid.New(), uuid.New(), uuid.New()
	h, p, m, router := sendRouter()
	user := "@" + mentioned.String() + ":example.test"
	for _, tc := range []struct {
		name string
		path string
		body string
	}{
		{"text", "send/m.room.message/txn", `{"msgtype":"m.text","body":"hello"}`},
		{"formatted", "send/m.room.message/txn", `{"msgtype":"m.text","body":"hello","format":"org.matrix.custom.html","formatted_body":"<strong>hello</strong>"}`},
		{"reply", "send/m.room.message/txn", fmt.Sprintf(`{"msgtype":"m.text","body":"reply","m.relates_to":{"m.in_reply_to":{"event_id":"$%s"}}}`, target)},
		{"reaction", "send/m.reaction/txn", fmt.Sprintf(`{"m.relates_to":{"rel_type":"m.annotation","event_id":"$%s","key":"👍"}}`, target)},
		{"redaction", "redact/$" + target.String() + "/txn", `{"reason":"remove it"}`},
		{"mentions", "send/m.room.message/txn", fmt.Sprintf(`{"msgtype":"m.text","body":"hello","m.mentions":{"user_ids":[%q],"room":false}}`, user)},
		{"explicit empty mentions", "send/m.room.message/txn", `{"msgtype":"m.text","body":"hello","m.mentions":{}}`},
		{"explicit empty actors", "send/m.room.message/txn", `{"msgtype":"m.text","body":"hello","m.mentions":{"user_ids":[]}}`},
		{"edit", "send/m.room.message/txn", fmt.Sprintf(`{"msgtype":"m.text","body":"* fallback","m.mentions":{},"m.relates_to":{"rel_type":"m.replace","event_id":"$%s"},"m.new_content":{"msgtype":"m.text","body":"changed","m.mentions":{"user_ids":[%q]},"m.relates_to":{"m.in_reply_to":{"event_id":"ignored by spec"}}}}`, target, user)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m.inputs = nil
			w := putMessage(router, h.IDs.Room(room)+"/"+tc.path, tc.body)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			assert.JSONEq(t, fmt.Sprintf(`{"event_id":%q}`, Event(*m.result.RecordID)), w.Body.String())
			require.Len(t, m.inputs, 1)
			assert.Equal(t, p.principal.EffectiveID, m.actor.Effective)
			assert.Equal(t, app.MessageIdentity{Authority: app.MessageAuthorityBearer, DeviceID: "DEVICE", Transport: app.MessageTransportMatrix, GrantRef: &p.grant.DeviceGrantRef}, m.id)
			switch in := m.inputs[0].(type) {
			case app.SendMessageInput:
				assert.Equal(t, room, in.RoomID)
				assert.Equal(t, "txn", in.TransactionID)
				if tc.name == "formatted" {
					assert.Equal(t, "html", in.Format)
					assert.Equal(t, "<strong>hello</strong>", in.FormattedBody)
				}
				if tc.name == "reply" {
					require.NotNil(t, in.ReplyTo)
					assert.Equal(t, target, *in.ReplyTo)
				}
				if tc.name == "mentions" {
					require.NotNil(t, in.Mentions)
					assert.Equal(t, []uuid.UUID{mentioned}, in.Mentions.ActorIDs)
					require.NotNil(t, in.Mentions.Room)
					assert.False(t, *in.Mentions.Room)
				}
				if tc.name == "explicit empty mentions" {
					require.NotNil(t, in.Mentions)
					assert.Nil(t, in.Mentions.ActorIDs)
				}
				if tc.name == "explicit empty actors" {
					require.NotNil(t, in.Mentions)
					assert.NotNil(t, in.Mentions.ActorIDs)
					assert.Empty(t, in.Mentions.ActorIDs)
				}
			case app.EditMessageInput:
				assert.Equal(t, room, in.RoomID)
				assert.Equal(t, target, in.MessageID)
				assert.Equal(t, "changed", in.Body, "fallback text never becomes the edited body")
				require.NotNil(t, in.Mentions)
				assert.Empty(t, in.Mentions.ActorIDs)
				require.NotNil(t, in.NewMentions)
				assert.Equal(t, []uuid.UUID{mentioned}, in.NewMentions.ActorIDs)
			case app.AddReactionInput:
				assert.Equal(t, room, in.RoomID)
				assert.Equal(t, target, in.MessageID)
				assert.Equal(t, "👍", in.Key)
			case app.RedactMessageInput:
				assert.Equal(t, room, in.RoomID)
				assert.Equal(t, target, in.MessageID)
				assert.Equal(t, "remove it", in.Reason)
			default:
				t.Fatalf("unexpected input %T", in)
			}
		})
	}
}

// Each stock client's exact content: the keys Core does not read are kept as sent, as Synapse keeps event content.
func TestSendKeepsContentKeysCoreDoesNotRead(t *testing.T) {
	room, target := uuid.New(), uuid.New()
	h, _, m, router := sendRouter()
	media := h.IDs.Media(uuid.New())
	previews := `[{"matrix:matched_url":"https://example.com"}]`
	audio := `{"duration":2140,"waveform":[0,256,1024]}`
	voice := map[string]string{"org.matrix.msc1767.audio": audio, "org.matrix.msc3245.voice": `{}`, "info": `{"duration":2140}`}
	iosFile := fmt.Sprintf(`{"size":7,"name":"a.pdf","url":%q,"mimetype":"application/pdf"}`, media)
	for _, tc := range []struct {
		name, body, format string
		kept               map[string]string
	}{
		{"Element Web link", `{"msgtype":"m.text","body":"see https://example.com for details","m.mentions":{},"m.url_previews":` + previews + `}`,
			"", map[string]string{"m.url_previews": previews}},
		{"Element Web link edit", fmt.Sprintf(`{"msgtype":"m.text","body":"* see https://example.com","m.new_content":{"msgtype":"m.text","body":"see https://example.com","m.mentions":{},"m.url_previews":%s},"m.mentions":{},"m.relates_to":{"rel_type":"m.replace","event_id":"$%s"}}`, previews, target),
			"", map[string]string{"m.url_previews": previews}},
		{"Element X voice", fmt.Sprintf(`{"msgtype":"m.audio","body":"voice.ogg","url":%q,"info":{"duration":2140,"mimetype":"audio/ogg","size":7},"org.matrix.msc1767.audio":%s,"org.matrix.msc3245.voice":{},"m.mentions":{}}`, media, audio),
			"", voice},
		{"Element Classic Android voice", fmt.Sprintf(`{"msgtype":"m.audio","body":"Voice message","url":%q,"info":{"mimetype":"audio/ogg","size":7,"duration":2140},"org.matrix.msc1767.audio":%s,"org.matrix.msc3245.voice":{}}`, media, audio),
			"", voice},
		{"Element X image", fmt.Sprintf(`{"msgtype":"m.image","body":"photo.jpg","url":%q,"info":{"mimetype":"image/jpeg","size":7,"w":64,"h":32,"thumbnail_url":%[1]q,"thumbnail_info":{"mimetype":"image/jpeg","size":3,"w":32,"h":16},"xyz.amorgan.blurhash":"LEHV6nWB2yk8","is_animated":false}}`, media),
			"", map[string]string{"info": `{"xyz.amorgan.blurhash":"LEHV6nWB2yk8","is_animated":false}`}},
		{"null on an unread info key", fmt.Sprintf(`{"msgtype":"m.file","body":"a.pdf","url":%q,"info":{"mimetype":"application/pdf","size":7,"org.example.note":null}}`, media),
			"", map[string]string{"info": `{"org.example.note":null}`}},
		{"custom emoji reaction", fmt.Sprintf(`{"m.relates_to":{"rel_type":"m.annotation","event_id":"$%s","key":%q},"com.beeper.reaction.shortcode":":party:"}`, target, media),
			"", map[string]string{"com.beeper.reaction.shortcode": `":party:"`}},
		{"Element Classic iOS voice", fmt.Sprintf(`{"msgtype":"m.audio","body":"Voice message","url":%q,"info":{"mimetype":"audio/ogg","size":7},"org.matrix.msc1767.text":"Voice message","org.matrix.msc1767.file":%s,"org.matrix.msc1767.audio":%s,"org.matrix.msc3245.voice":{}}`, media, iosFile, audio),
			"", map[string]string{"org.matrix.msc1767.text": `"Voice message"`, "org.matrix.msc1767.file": iosFile, "org.matrix.msc1767.audio": audio, "org.matrix.msc3245.voice": `{}`}},
		{"Element Classic iOS file", fmt.Sprintf(`{"msgtype":"m.file","body":"a.pdf","url":%q,"info":{"mimetype":"application/pdf","size":7},"org.matrix.msc1767.text":"a.pdf","org.matrix.msc1767.file":%s}`, media, iosFile),
			"", map[string]string{"org.matrix.msc1767.text": `"a.pdf"`, "org.matrix.msc1767.file": iosFile}},
		{"Element X formatted caption", fmt.Sprintf(`{"msgtype":"m.image","body":"look *here*","format":"org.matrix.custom.html","formatted_body":"look <em>here</em>","filename":"photo.jpg","url":%q,"info":{"mimetype":"image/jpeg","size":7,"w":64,"h":32,"xyz.amorgan.blurhash":"LEHV6nWB2yk8"},"m.mentions":{}}`, media),
			"html", map[string]string{"info": `{"xyz.amorgan.blurhash":"LEHV6nWB2yk8"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m.inputs = nil
			event := "m.room.message"
			if strings.HasSuffix(tc.name, "reaction") {
				event = "m.reaction"
			}
			w := putMessage(router, h.IDs.Room(room)+"/send/"+event+"/txn", tc.body)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Len(t, m.inputs, 1)
			var kept map[string]json.RawMessage
			var format string
			switch in := m.inputs[0].(type) {
			case app.SendMessageInput:
				kept, format = in.Extra, in.Format
			case app.EditMessageInput:
				kept, format = in.Extra, in.Format
			case app.AddReactionInput:
				kept = in.Extra
			}
			assert.Equal(t, tc.format, format)
			require.Len(t, kept, len(tc.kept))
			for key, value := range tc.kept {
				assert.JSONEq(t, value, string(kept[key]), key)
			}
		})
	}
}

// Element sends /me as m.emote, its edit included; bots send m.notice. Each is a text message that keeps its type.
func TestSendKeepsTextMessageTypes(t *testing.T) {
	room, target := uuid.New(), uuid.New()
	h, _, m, router := sendRouter()
	for body, want := range map[string]string{
		`{"msgtype":"m.emote","body":"waves","m.mentions":{}}`: "emote",
		`{"msgtype":"m.notice","body":"Build passed"}`:         "notice",
		fmt.Sprintf(`{"msgtype":"m.emote","body":"* waves again","m.new_content":{"msgtype":"m.emote","body":"waves again","m.mentions":{}},"m.mentions":{},"m.relates_to":{"rel_type":"m.replace","event_id":"$%s"}}`, target): "emote",
	} {
		m.inputs = nil
		w := putMessage(router, h.IDs.Room(room)+"/send/m.room.message/txn", body)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Len(t, m.inputs, 1)
		switch in := m.inputs[0].(type) {
		case app.SendMessageInput:
			assert.Equal(t, want, in.TextType, body)
		case app.EditMessageInput:
			assert.Equal(t, want, in.TextType, body)
		}
	}
}

func TestSendRejectsMalformedOrUnsupportedContentBeforeWrite(t *testing.T) {
	target := "$" + uuid.NewString()
	for _, tc := range []struct {
		name  string
		event string
		body  string
	}{
		{"not JSON", "m.room.message", `{`},
		{"not object", "m.room.message", `[]`},
		{"trailing object", "m.room.message", `{} {}`},
		{"duplicate key", "m.room.message", `{"msgtype":"m.text","body":"one","body":"two"}`},
		{"missing body", "m.room.message", `{"msgtype":"m.text"}`},
		{"null body", "m.room.message", `{"msgtype":"m.text","body":null}`},
		{"media needs M7", "m.room.message", `{"msgtype":"m.image","body":"image","url":"mxc://example.test/file"}`},
		{"unknown format", "m.room.message", `{"msgtype":"m.text","body":"x","format":"other","formatted_body":"x"}`},
		{"missing formatted body", "m.room.message", `{"msgtype":"m.text","body":"x","format":"org.matrix.custom.html"}`},
		{"unlabelled formatted body", "m.room.message", `{"msgtype":"m.text","body":"x","formatted_body":"x"}`},
		{"null format", "m.room.message", `{"msgtype":"m.text","body":"x","format":null}`},
		{"invalid relation JSON", "m.room.message", `{"msgtype":"m.text","body":"x","m.relates_to":[]}`},
		{"empty relation", "m.room.message", `{"msgtype":"m.text","body":"x","m.relates_to":{}}`},
		{"foreign relation type", "m.room.message", fmt.Sprintf(`{"msgtype":"m.text","body":"x","m.relates_to":{"rel_type":"custom","event_id":%q}}`, target)},
		{"invalid reply", "m.room.message", `{"msgtype":"m.text","body":"x","m.relates_to":{"m.in_reply_to":{}}}`},
		{"unknown reply field", "m.room.message", `{"msgtype":"m.text","body":"x","m.relates_to":{"m.in_reply_to":{"event_id":"$x","extra":true}}}`},
		{"missing replacement", "m.room.message", fmt.Sprintf(`{"msgtype":"m.text","body":"x","m.relates_to":{"rel_type":"m.replace","event_id":%q}}`, target)},
		{"orphan replacement", "m.room.message", `{"msgtype":"m.text","body":"x","m.new_content":{"body":"changed"}}`},
		{"bad edit target", "m.room.message", `{"msgtype":"m.text","body":"x","m.relates_to":{"rel_type":"m.replace","event_id":"$opaque"},"m.new_content":{}}`},
		{"bad replacement JSON", "m.room.message", fmt.Sprintf(`{"msgtype":"m.text","body":"x","m.relates_to":{"rel_type":"m.replace","event_id":%q},"m.new_content":[]}`, target)},
		{"replacement with a url", "m.room.message", fmt.Sprintf(`{"msgtype":"m.text","body":"x","m.relates_to":{"rel_type":"m.replace","event_id":%q},"m.new_content":{"msgtype":"m.text","body":"x","url":"mxc://example/x"}}`, target)},
		{"invalid replacement body", "m.room.message", fmt.Sprintf(`{"msgtype":"m.text","body":"x","m.relates_to":{"rel_type":"m.replace","event_id":%q},"m.new_content":{"msgtype":"m.image","body":"x"}}`, target)},
		{"reaction missing key", "m.reaction", fmt.Sprintf(`{"m.relates_to":{"rel_type":"m.annotation","event_id":%q}}`, target)},
		{"reaction target invalid", "m.reaction", `{"m.relates_to":{"rel_type":"m.annotation","event_id":"$opaque","key":"x"}}`},
		{"null mentions", "m.room.message", `{"msgtype":"m.text","body":"x","m.mentions":null}`},
		{"unknown mention field", "m.room.message", `{"msgtype":"m.text","body":"x","m.mentions":{"all":true}}`},
		{"null actors", "m.room.message", `{"msgtype":"m.text","body":"x","m.mentions":{"user_ids":null}}`},
		{"null room mention", "m.room.message", `{"msgtype":"m.text","body":"x","m.mentions":{"room":null}}`},
		{"foreign mentioned user", "m.room.message", fmt.Sprintf(`{"msgtype":"m.text","body":"x","m.mentions":{"user_ids":["@%s:foreign.test"]}}`, uuid.New())},
		{"duplicate mentioned user", "m.room.message", fmt.Sprintf(`{"msgtype":"m.text","body":"x","m.mentions":{"user_ids":["@%s:example.test","@%s:example.test"]}}`, uuid.Nil, uuid.Nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, m, router := sendRouter()
			w := putMessage(router, h.IDs.Room(uuid.New())+"/send/"+tc.event+"/txn", tc.body)
			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			assert.Empty(t, m.inputs)
		})
	}
}

// The database refuses these characters in a key kept as sent, so the client is told its content is bad and does not retry.
// An escaped backslash, a whole surrogate pair and a half pair in a key Core reads (stored as U+FFFD) are all accepted.
func TestSendRefusesKeptTextTheDatabaseCannotStore(t *testing.T) {
	media, target := MatrixIDs{Server: "example.test"}.Media(uuid.New()), uuid.New()
	message := `{"msgtype":"m.text","body":"hi","org.example.note":%s}`
	info := fmt.Sprintf(`{"msgtype":"m.file","body":"a.pdf","url":%q,"info":{"org.example.note":%%s}}`, media)
	edit := fmt.Sprintf(`{"msgtype":"m.text","body":"* hi","m.new_content":{"msgtype":"m.text","body":"hi","org.example.note":%%s},"m.relates_to":{"rel_type":"m.replace","event_id":"$%s"}}`, target)
	reaction := fmt.Sprintf(`{"m.relates_to":{"rel_type":"m.annotation","event_id":"$%s","key":"x"},"org.example.note":%%s}`, target)
	send := func(event, body string) (int, string, int) {
		h, _, m, router := sendRouter()
		w := putMessage(router, h.IDs.Room(uuid.New())+"/send/"+event+"/txn", body)
		return w.Code, w.Body.String(), len(m.inputs)
	}
	for _, content := range []string{message, info, edit, reaction} {
		event := "m.room.message"
		if content == reaction {
			event = "m.reaction"
		}
		for _, note := range []string{`"\ud83d"`, `"\ude00"`, `"\ud83d\n"`, `"\u0000"`, "\"\xff\"", `[{"a":["\ud83d"]}]`, `{"\u0000":1}`} {
			code, body, writes := send(event, fmt.Sprintf(content, note))
			assert.Equal(t, http.StatusBadRequest, code, "%s in %s", note, content)
			assert.Contains(t, body, "M_BAD_JSON")
			assert.Zero(t, writes)
		}
		for _, note := range []string{`"\ud83d\ude00"`, `"C:\\ud83d\\u0000"`, `{"a":1,"a":2}`} {
			code, body, writes := send(event, fmt.Sprintf(content, note))
			assert.Equal(t, http.StatusOK, code, "%s in %s: %s", note, content, body)
			assert.Equal(t, 1, writes)
		}
	}
	code, body, _ := send("m.room.message", `{"msgtype":"m.text","body":"hi","org.example\u0000":"x"}`)
	assert.Equal(t, http.StatusBadRequest, code, body)
	code, body, _ = send("m.room.message", `{"msgtype":"m.text","body":"cut \ud83d"}`)
	assert.Equal(t, http.StatusOK, code, body)
}

func TestEncryptedSendIsUnrecognizedOnTheMountedRoute(t *testing.T) {
	handler, _, messages, router := sendRouter()
	response := putMessage(router, handler.IDs.Room(uuid.New())+"/send/m.room.encrypted/txn", `{}`)
	require.Equal(t, http.StatusNotFound, response.Code)
	require.Contains(t, response.Body.String(), "M_UNRECOGNIZED")
	require.Empty(t, messages.inputs)
}

func TestSendResponseErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
	}{
		{"forbidden", domain.ErrForbidden, 403},
		{"missing target", domain.ErrNotFound, 404},
		{"invalid", domain.ErrInvalid, 400},
		{"canonical envelope too large", fmt.Errorf("admission: %w", &app.NativeEventTooLarge{Bytes: 70000}), 413},
		{"changed retry", domain.ErrConflict, 400},
		{"storage failure", errors.New("private database detail"), 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, m, router := sendRouter()
			m.err = tc.err
			w := putMessage(router, h.IDs.Room(uuid.New())+"/send/m.room.message/txn", `{"msgtype":"m.text","body":"hello"}`)
			assert.Equal(t, tc.status, w.Code, w.Body.String())
			assert.NotContains(t, w.Body.String(), "private database detail")
			if tc.status == http.StatusRequestEntityTooLarge {
				assert.Contains(t, w.Body.String(), "event is 70000 bytes, maximum is 65536")
			}
		})
	}
	h, _, m, router := sendRouter()
	m.result.RecordID = nil
	w := putMessage(router, h.IDs.Room(uuid.New())+"/send/m.room.message/txn", `{"msgtype":"m.text","body":"hello"}`)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, "no invented event identity after an incomplete receipt")
}

func TestSendTransportAndBodyLimits(t *testing.T) {
	h, _, m, router := sendRouter()
	for _, room := range []string{"!" + uuid.NewString() + ":foreign.test", "!not-uuid:example.test"} {
		w := putMessage(router, room+"/send/m.room.message/txn", `{"msgtype":"m.text","body":"hello"}`)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	}
	w := putMessage(router, h.IDs.Room(uuid.New())+"/redact/$opaque/txn", `{}`)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	w = putMessage(router, h.IDs.Room(uuid.New())+"/redact/$"+uuid.NewString()+"/txn", `{"sender":"spoof"}`)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	body, err := json.Marshal(map[string]string{"msgtype": "m.text", "body": strings.Repeat("x", int(h.MaxRequestBytes))})
	require.NoError(t, err)
	w = putMessage(router, h.IDs.Room(uuid.New())+"/send/m.room.message/txn", string(body))
	assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
	assert.Empty(t, m.inputs)
}

func TestBindingRejectionMapsBySQLStateWithoutParsingDetails(t *testing.T) {
	for _, tc := range []struct {
		code   string
		detail string
		status int
	}{
		{"AKX06", "private binding detail", http.StatusUnauthorized},
		{"AKX04", "AKX06", http.StatusForbidden},
	} {
		t.Run(tc.code, func(t *testing.T) {
			h, _, m, router := sendRouter()
			m.err = fmt.Errorf("native message write: %w", errors.Join(domain.ErrForbidden, &pgconn.PgError{Code: tc.code, Detail: tc.detail}))
			w := putMessage(router, h.IDs.Room(uuid.New())+"/send/m.room.message/bound", `{"msgtype":"m.text","body":"hello"}`)
			assert.Equal(t, tc.status, w.Code, w.Body.String())
			if tc.status == http.StatusUnauthorized {
				assert.Contains(t, w.Body.String(), `"soft_logout":false`)
			}
			assert.NotContains(t, w.Body.String(), tc.detail)
		})
	}
}

func TestRawRequestGuardDoesNotReplaceCanonicalAdmission(t *testing.T) {
	h, _, m, router := sendRouter()
	body := strings.Repeat(" ", 70000) + `{"msgtype":"m.text","body":"hello"}`
	w := putMessage(router, h.IDs.Room(uuid.New())+"/send/m.room.message/padded", body)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Len(t, m.inputs, 1)
	assert.Equal(t, "hello", m.inputs[0].(app.SendMessageInput).Body)
}

func TestDecodeContentKeepsAnExtensionKeyThatDiffersOnlyInCase(t *testing.T) {
	read := []string{"msgtype", "body"}
	content, fields, err := decodeContent([]byte(`{"msgtype":"m.text","body":"real","Body":"extension"}`), read...)
	require.NoError(t, err)
	require.Equal(t, "real", content.Body)
	require.Equal(t, json.RawMessage(`"extension"`), content.Extra["Body"])
	require.Len(t, content.Extra, 1)
	require.Contains(t, fields, "Body")
	content, _, err = decodeContent([]byte(`{"Body":"extension","body":"real"}`), read...)
	require.NoError(t, err)
	require.Equal(t, "real", content.Body)
}

func TestDecodeMediaAssertionsReadsOnlyExactKeys(t *testing.T) {
	_, err := decodeMediaAssertions(json.RawMessage(`{"size":-5,"Size":10}`), map[string]json.RawMessage{})
	require.Error(t, err, "the exact size is read, not the later Size")
	keep := map[string]json.RawMessage{}
	info, err := decodeMediaAssertions(json.RawMessage(`{"Size":10,"size":7}`), keep)
	require.NoError(t, err)
	require.EqualValues(t, 7, *info.Size)
	require.JSONEq(t, `{"Size":10}`, string(keep["info"]))
}
