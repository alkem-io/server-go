package matrixclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type stateWriter struct {
	batches [][]app.MessageWrite
	err     error
	id      app.MessageIdentity
}

func (s *stateWriter) QueueState(ctx context.Context, writes []app.MessageWrite) ([]app.MessageWriteResult, error) {
	s.batches = append(s.batches, writes)
	s.id, _ = app.MessageIdentityFrom(ctx)
	return make([]app.MessageWriteResult, len(writes)), s.err
}

func stateRouter() (*StateHandler, *stateWriter, *authProvider, http.Handler) {
	a, provider := newAuthFixture()
	m := &stateWriter{}
	h := &StateHandler{Messages: m, IDs: MatrixIDs{Server: "example.test"}, Logger: a.Logger, MaxRequestBytes: 1 << 20,
		ReceiptKinds: map[string]uuid.UUID{"m.read": uuid.New(), "m.read.private": uuid.New(), "m.fully_read": uuid.New()},
	}
	r := chi.NewRouter()
	Mount(r, RouteGroup{Authenticate: testBearer(a), Routes: func(r chi.Router) {
		h.ReadMarkerRoutes(r)
		h.TypingRoutes(r)
		r.Put(conversationAccountDataPath, func(w http.ResponseWriter, r *http.Request) {
			putAccountData(w, r, h.IDs, h.MaxRequestBytes, nil, h.Logger)
		})
	}})
	return h, m, provider, r
}

func postState(router http.Handler, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/_matrix/client/v3/rooms/"+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer resource-token")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

func TestReceiptCategoriesRemainDistinctAndUseTheStateWriter(t *testing.T) {
	room, target, root := uuid.New(), uuid.New(), uuid.New()
	for _, tc := range []struct{ typ, body, category string }{
		{"m.read", `{}`, "unthreaded"},
		{"m.read", `{"thread_id":"main"}`, "main"},
		{"m.read.private", fmt.Sprintf(`{"thread_id":%q}`, Event(root)), "root:" + root.String()},
	} {
		t.Run(tc.category, func(t *testing.T) {
			h, m, provider, router := stateRouter()
			w := postState(router, h.IDs.Room(room)+"/receipt/"+tc.typ+"/"+Event(target), tc.body)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			assert.JSONEq(t, `{}`, w.Body.String())
			require.Len(t, m.batches, 1)
			require.Len(t, m.batches[0], 1)
			write := m.batches[0][0]
			assert.Equal(t, room, write.ScopeID)
			assert.Equal(t, h.ReceiptKinds[tc.typ], write.KindID)
			require.NotNil(t, write.RelationID)
			assert.Equal(t, target, *write.RelationID)
			assert.Empty(t, write.ClientTxnID)
			var payload map[string]any
			require.NoError(t, json.Unmarshal(write.Payload, &payload))
			assert.Equal(t, tc.category, payload["category"])
			ref := provider.grant.DeviceGrantRef
			assert.Equal(t, app.MessageIdentity{Authority: app.MessageAuthorityBearer, DeviceID: "DEVICE", Transport: app.MessageTransportMatrix, GrantRef: &ref}, m.id)
		})
	}
}

func TestReadMarkersAreOneAtomicThreeInputIntent(t *testing.T) {
	h, m, _, router := stateRouter()
	room, fully, read, private := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	body := fmt.Sprintf(`{"m.fully_read":%q,"m.read":%q,"m.read.private":%q}`, Event(fully), Event(read), Event(private))
	w := postState(router, h.IDs.Room(room)+"/read_markers", body)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Len(t, m.batches, 1, "one QueueState call owns the transaction")
	require.Len(t, m.batches[0], 3)
	for i, typ := range []string{"m.fully_read", "m.read", "m.read.private"} {
		assert.Equal(t, h.ReceiptKinds[typ], m.batches[0][i].KindID)
	}
	assert.Equal(t, fully, *m.batches[0][0].RelationID)
	assert.NotContains(t, string(m.batches[0][0].Payload), "category")
	assert.Equal(t, read, *m.batches[0][1].RelationID)
	assert.Equal(t, private, *m.batches[0][2].RelationID)
	m.err = domain.ErrForbidden
	w = postState(router, h.IDs.Room(room)+"/read_markers", body)
	assert.Equal(t, http.StatusForbidden, w.Code, "the entire batch's refusal propagates")
}

func TestFullyReadReceiptWritesWhatReadMarkersWrites(t *testing.T) {
	h, m, _, router := stateRouter()
	room, target := uuid.New(), uuid.New()
	w := postState(router, h.IDs.Room(room)+"/receipt/m.fully_read/"+Event(target), `{}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.JSONEq(t, `{}`, w.Body.String())
	w = postState(router, h.IDs.Room(room)+"/read_markers", fmt.Sprintf(`{"m.fully_read":%q}`, Event(target)))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Len(t, m.batches, 2)
	require.Len(t, m.batches[0], 1)
	assert.Equal(t, h.ReceiptKinds["m.fully_read"], m.batches[0][0].KindID)
	assert.Equal(t, m.batches[1], m.batches[0], "the receipt and read_markers queue the same write")
}

func TestInvalidStateWritesNeverPartiallyQueue(t *testing.T) {
	for _, tc := range []struct{ path, body string }{
		{"receipt/m.read/$bad", `{}`},
		{"receipt/unknown/" + Event(uuid.New()), `{}`},
		{"receipt/m.read/" + Event(uuid.New()), `{"thread_id":"foreign"}`},
		{"receipt/m.read/" + Event(uuid.New()), `{"thread_id":null}`},
		{"receipt/m.read/" + Event(uuid.New()), `{"extra":true}`},
		{"receipt/m.fully_read/" + Event(uuid.New()), `{"thread_id":"main"}`},
		{"receipt/m.fully_read/$bad", `{}`},
		{"read_markers", `{"m.read":"$bad"}`},
		{"read_markers", fmt.Sprintf(`{"m.fully_read":%q,"m.read":"$bad"}`, Event(uuid.New()))},
		{"read_markers", `{"m.read":"$bad","extra":true}`},
		{"read_markers", `null`},
	} {
		t.Run(tc.path+tc.body, func(t *testing.T) {
			h, m, _, router := stateRouter()
			w := postState(router, h.IDs.Room(uuid.New())+"/"+tc.path, tc.body)
			assert.Equal(t, http.StatusBadRequest, w.Code)
			assert.Empty(t, m.batches)
		})
	}
}
