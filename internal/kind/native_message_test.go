package kind

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

func TestNativeMessageHandlerRequiresCanonicalSchema(t *testing.T) {
	handler, err := Message("native_message")
	require.NoError(t, err)
	_, err = handler.Normalize(context.Background(), MessageNormalizeInput{
		ActorID: uuid.New(), ScopeID: uuid.New(), Declaration: MessageDeclaration{ID: uuid.New()},
		Payload: []byte(`{"body":"refused without a schema"}`),
	})
	require.ErrorIs(t, err, domain.ErrKindUnbound)
	_, err = Message("unregistered_message_handler")
	require.ErrorIs(t, err, domain.ErrKindUnbound)
	schemas, err := CompileSchemas(nil)
	require.NoError(t, err)
	_, err = handler.Normalize(context.Background(), MessageNormalizeInput{
		Schemas: schemas, ActorID: uuid.New(), ScopeID: uuid.New(),
		Declaration: MessageDeclaration{ID: uuid.New(), Namespace: "native", Name: "undeclared"},
		Payload:     []byte(`{"body":"no compiled registry row"}`),
	})
	require.ErrorIs(t, err, domain.ErrInvalid)
}

func TestNativeMessageOptionsShareChannelWithoutChangingWireType(t *testing.T) {
	// Message declarations name no handler; a declaration without a channel stays unbound.
	options, err := ParseNativeMessageOptions(json.RawMessage(`{"channel":"receipt","wire_type":"m.read","state":"receipt"}`))
	require.NoError(t, err)
	require.Equal(t, "receipt", options.Channel)
	require.Equal(t, "m.read", options.WireType)
	_, err = ParseNativeMessageOptions(json.RawMessage(`{"channel":"timeline","control":"client"}`))
	require.ErrorIs(t, err, domain.ErrInvalid)
	_, err = ParseNativeMessageOptions(json.RawMessage(`{"channel":`))
	require.Error(t, err)
	_, err = ParseNativeMessageOptions(json.RawMessage(`{}`))
	require.ErrorIs(t, err, domain.ErrKindUnbound)
}

func TestMessageMentionsPreservePresenceAndIndependentSets(t *testing.T) {
	actor := uuid.New()
	f := false
	_, raw, err := PrepareNativeMessage(NativeMessageIntent{
		Action: "edit", Body: "same body", Format: "html", FormattedBody: "<b>unchanged</b>",
		Mentions:    &MessageMentions{ActorIDs: []uuid.UUID{}, Room: &f},
		NewMentions: &MessageMentions{ActorIDs: []uuid.UUID{actor}},
	})
	require.NoError(t, err)
	require.JSONEq(t, `{"body":"same body","format":"html","formatted_body":"<b>unchanged</b>","mentions":{"actors":[],"room":false},"new_mentions":{"actors":["`+actor.String()+`"]},"refs":{"actors":["`+actor.String()+`"],"subjects":[]}}`, string(raw))
	_, raw, err = PrepareNativeMessage(NativeMessageIntent{Action: "send", Mentions: &MessageMentions{}})
	require.NoError(t, err)
	var value map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &value))
	require.JSONEq(t, `{}`, string(value["mentions"]))
	require.NotContains(t, value, "new_mentions")
	_, raw, err = PrepareNativeMessage(NativeMessageIntent{Action: "send"})
	require.NoError(t, err)
	value = nil
	require.NoError(t, json.Unmarshal(raw, &value))
	require.NotContains(t, value, "mentions")
}

func TestNativeMediaIntentRequiresItsAdmittedFileAndLocator(t *testing.T) {
	file, locator := uuid.New(), uuid.New()
	valid := NativeMessageIntent{Action: "send", Body: "image.png", FileID: &file, LocatorID: &locator, MediaType: "image"}
	name, payload, err := PrepareNativeMessage(valid)
	require.NoError(t, err)
	require.Equal(t, "media", name)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(payload, &fields))
	require.JSONEq(t, `"`+file.String()+`"`, string(fields["file_id"]))
	require.JSONEq(t, `"`+locator.String()+`"`, string(fields["locator_id"]))
	require.NotContains(t, fields, "info")
	require.NotContains(t, fields, "url")
	for _, change := range []func(*NativeMessageIntent){
		func(in *NativeMessageIntent) { in.Action = "edit" },
		func(in *NativeMessageIntent) { id := uuid.Nil; in.FileID = &id },
		func(in *NativeMessageIntent) { in.LocatorID = nil },
		func(in *NativeMessageIntent) { id := uuid.Nil; in.LocatorID = &id },
		func(in *NativeMessageIntent) { in.MediaType = "" },
		func(in *NativeMessageIntent) { in.Format = "html" },
	} {
		in := valid
		change(&in)
		_, _, err := PrepareNativeMessage(in)
		require.ErrorIs(t, err, domain.ErrInvalid)
	}
}

func TestNativeMessageOperationRejectsImportTransport(t *testing.T) {
	for transport, want := range map[string]string{"matrix": "matrix/send/m.room.message", "server": "server/send"} {
		operation, err := NativeMessageOperation(transport, "send", nil)
		require.NoError(t, err)
		require.Equal(t, want, operation)
	}
	operation, err := NativeMessageOperation("import", "send", nil)
	require.ErrorIs(t, err, domain.ErrForbidden)
	require.Empty(t, operation)
}

func TestNativeMessageRootIsIndependentOfItsRichTarget(t *testing.T) {
	// The explicit m.thread root never derives from the rich-reply target.
	handler, err := Message("native_message")
	require.NoError(t, err)
	schemas, err := CompileSchemas(map[string][]byte{"native/text": []byte(`{"type":"object"}`), "native/receipt": []byte(`{"type":"object"}`)})
	require.NoError(t, err)
	scope, root, target := uuid.New(), uuid.New(), uuid.New()
	normalize := func(name, options, payload string, to, reply *uuid.UUID) (MessageColumns, error) {
		var relation *MessageTarget
		if to != nil {
			relation = &MessageTarget{ID: *to, ScopeID: scope}
		}
		return handler.Normalize(context.Background(), MessageNormalizeInput{Schemas: schemas, ActorID: uuid.New(), ScopeID: scope,
			Declaration: MessageDeclaration{ID: uuid.New(), Namespace: "native", Name: name, Options: json.RawMessage(options)},
			Payload:     []byte(payload), Target: relation, ReplyRootID: reply})
	}
	const text, body = `{"channel":"timeline","state":"none","optional_relation":"reply"}`, `{"body":"x","refs":{"actors":[],"subjects":[]}}`
	for _, ids := range [][2]*uuid.UUID{{&target, nil}, {nil, &root}, {&root, &root}, {&target, &root}} {
		columns, err := normalize("text", text, body, ids[0], ids[1])
		require.NoError(t, err)
		require.Equal(t, ids[0], columns.RelationID)
		require.Equal(t, ids[1], columns.ReplyRootID)
	}
	empty := uuid.Nil
	_, err = normalize("text", text, body, nil, &empty)
	require.ErrorIs(t, err, domain.ErrInvalid)
	const receipt = `{"channel":"receipt","state":"receipt","wire_type":"m.read","relation":"receipt"}`
	category := `{"category":"root:` + root.String() + `","refs":{"actors":[],"subjects":[]}}`
	columns, err := normalize("receipt", receipt, category, &target, nil)
	require.NoError(t, err)
	require.Equal(t, &root, columns.ReplyRootID, "a receipt's root stays its category's")
	_, err = normalize("receipt", receipt, category, &target, &root)
	require.ErrorIs(t, err, domain.ErrInvalid, "only original content takes a content root")
}
