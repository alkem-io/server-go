package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The device that sent a message, an edit, a reaction, a redaction or a call signal finds its transaction ID in the event's
// unsigned data in classic sync, sliding sync and history (ClientEvent.unsigned.transaction_id). The sender's other
// device and the other member find none.
func TestMatrixTransactionIDReachesOnlyTheSendingDevice(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	store := registeredStore(t, pgscope.New(pool)).WithNativeRoster(ReadNativeRosterHolders)
	writer, peer, _ := creationTestActors(t, pool)
	room, err := (&app.ConversationService{Rooms: store}).CreateConversation(conversationCreateActor(ctx, writer),
		app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{peer}})
	require.NoError(t, err)
	var system uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='service_actor' LIMIT 1`).Scan(&system))
	ids := matrixclient.MatrixIDs{Server: "transaction.test", System: system}
	tokens, err := matrixclient.NewSyncTokens(make([]byte, 32))
	require.NoError(t, err)
	routes := &matrixclient.SyncRoutes{Envelopes: matrixclient.Envelopes{IDs: ids}, Tokens: tokens,
		Logger: zap.NewNop(), MaxRequestBytes: 65536, Deliveries: store}
	router := chi.NewRouter()
	router.Route("/_matrix/client", func(r chi.Router) {
		routes.ConversationStrictRoutes(store, nil)(r)
		routes.ConversationPeekRoutes(store)(r)
		routes.Sliding(r, store, nil, nil)
	})
	device := func(actor uuid.UUID, id string) context.Context {
		actorCtx := conversationCreateActor(ctx, actor)
		identity, _ := app.MessageIdentityFrom(actorCtx)
		identity.DeviceID = id
		actorCtx = app.WithMessageIdentity(actorCtx, identity)
		return matrixclient.WithSession(actorCtx, matrixclient.Session{ActorID: actor, DeviceID: id, Authority: identity.Authority})
	}
	sending, sibling, other := device(writer, "sending-device"), device(writer, "sibling-device"), device(peer, "peer-device")

	messages := app.NativeMessageService{Repository: store.NativeMessageWriter(matrixclient.Envelopes{IDs: ids})}
	sent, err := messages.Send(sending, app.SendMessageInput{RoomID: room, Body: "hello", TransactionID: "txn-send"})
	require.NoError(t, err)
	edited, err := messages.Edit(sending, app.EditMessageInput{RoomID: room, MessageID: *sent.RecordID, Body: "hello again",
		TransactionID: "txn-edit"})
	require.NoError(t, err)
	reacted, err := messages.AddReaction(sending, app.AddReactionInput{RoomID: room, MessageID: *sent.RecordID, Key: "👍",
		TransactionID: "txn-reaction"})
	require.NoError(t, err)
	removable, err := messages.Send(sending, app.SendMessageInput{RoomID: room, Body: "to remove", TransactionID: "txn-removable"})
	require.NoError(t, err)
	redacted, err := messages.Redact(sending, app.RedactMessageInput{RoomID: room, MessageID: *removable.RecordID,
		TransactionID: "txn-redaction"})
	require.NoError(t, err)
	called, err := store.WriteCallEvent(sending, app.CallEvent{Room: room, Type: "org.matrix.msc4075.rtc.notification",
		Content: json.RawMessage(`{"notification_type":"ring","lifetime":30000}`), Txn: "txn-call"})
	require.NoError(t, err)
	want := map[string]string{
		matrixclient.Event(*sent.RecordID): "txn-send", matrixclient.Event(*edited.RecordID): "txn-edit",
		matrixclient.Event(*reacted.RecordID): "txn-reaction", matrixclient.Event(*removable.RecordID): "txn-removable",
		matrixclient.Event(*redacted.RecordID): "txn-redaction", matrixclient.Event(called): "txn-call",
	}

	request := func(as context.Context, method, path, body string) []byte {
		t.Helper()
		reply := httptest.NewRecorder()
		router.ServeHTTP(reply, httptest.NewRequestWithContext(as, method, "/_matrix/client"+path, strings.NewReader(body)))
		require.Equal(t, http.StatusOK, reply.Code, "%s: %s", path, reply.Body)
		return reply.Body.Bytes()
	}
	type event struct {
		EventID  string `json:"event_id"`
		Unsigned struct {
			TransactionID *string `json:"transaction_id"`
		}
	}
	// transactions returns the transaction IDs the events carry, after checking that every write is among them.
	transactions := func(t *testing.T, events []event) map[string]string {
		t.Helper()
		seen, out := map[string]bool{}, map[string]string{}
		for _, e := range events {
			seen[e.EventID] = true
			if e.Unsigned.TransactionID != nil {
				out[e.EventID] = *e.Unsigned.TransactionID
			}
		}
		for id := range want {
			require.True(t, seen[id], "the response holds %s", id)
		}
		return out
	}
	roomID := ids.Room(room)
	reads := map[string]func(t *testing.T, as context.Context) []event{
		"classic sync": func(t *testing.T, as context.Context) []event {
			var body struct {
				Rooms struct {
					Join map[string]struct{ Timeline struct{ Events []event } }
				}
			}
			filter := url.QueryEscape(`{"room":{"timeline":{"limit":20}}}`)
			require.NoError(t, json.Unmarshal(request(as, http.MethodGet, "/v3/sync?filter="+filter, ""), &body))
			return body.Rooms.Join[roomID].Timeline.Events
		},
		"sliding sync": func(t *testing.T, as context.Context) []event {
			var body struct {
				Rooms map[string]struct{ Timeline []event }
			}
			subscription := fmt.Sprintf(`{"conn_id":"transaction","room_subscriptions":{%q:{"timeline_limit":20}}}`, roomID)
			require.NoError(t, json.Unmarshal(request(as, http.MethodPost, "/unstable/org.matrix.simplified_msc3575/sync", subscription), &body))
			return body.Rooms[roomID].Timeline
		},
		"history": func(t *testing.T, as context.Context) []event {
			var body struct{ Chunk []event }
			require.NoError(t, json.Unmarshal(request(as, http.MethodGet, "/v3/rooms/"+url.PathEscape(roomID)+"/messages?dir=b&limit=20", ""), &body))
			return body.Chunk
		},
	}
	for name, read := range reads {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, want, transactions(t, read(t, sending)), "the sending device")
			require.Empty(t, transactions(t, read(t, sibling)), "the sender's other device")
			require.Empty(t, transactions(t, read(t, other)), "the other member")
		})
	}
}
