package app

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/antst/go-yjs/protocol"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

// Revoking a board's offer ends the live session of the guest it admitted, over the WebSocket, with a terminal
// forbidden session-end; the guest's later update reaches nobody. A member who also redeemed the offer keeps editing by
// their own access under Core's real verdict, and a reader stays connected. The guest dials an uppercase spelling of the
// board id, which the revocation's canonical id must still reach.
func TestRevokedOfferEndsTheGuestsLiveSessionOverWebSocket(t *testing.T) {
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	f := seedBoards(t, pool)
	editorA, viewer, board := f.editorA, f.viewer, f.board
	guest, verdicts := guestContributor(t, pool, f.space, board)
	store, _, system := coreStore(t, pool)
	var offer uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT r.id FROM membership_request r JOIN entity e ON e.id=r.id
 WHERE r.kind='membership_offer' AND e.parent_id=$1`, board).Scan(&offer))
	asEditor := app.WithActor(ctx, app.ActorContext{Requester: editorA, Effective: editorA})
	_, err := app.OfferService{Repository: store, CoreServiceActor: system}.Exchange(asEditor, "", board)
	require.NoError(t, err)
	viaOffer := func() (n int) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM credential WHERE actor_id=$1 AND granted_via=$2`, editorA, offer).Scan(&n))
		return n
	}
	require.Equal(t, 1, viaOffer(), "editorA also holds a role through the offer")
	allowed := func(entity uuid.UUID, privilege string) bool {
		ok, err := verdicts.Check(ctx, app.EntityAuthzCheckRequest{Entity: entity, Privilege: privilege, Actor: editorA})
		require.NoError(t, err)
		return ok
	}
	require.True(t, allowed(board, "READ"), "editorA reads the board by their own access")
	require.True(t, allowed(board, "UPDATE_CONTENT"), "editorA edits the board by their own access")
	require.True(t, allowed(offer, "DELETE"), "editorA, the board's creator, may revoke its offer")
	attachContent(t, pool, board, editorA, 0)

	core := authzStub(t, viewer, guest, verdicts, editorA)
	collab, err := New(ctx, eventConfig(t, pool, core.URL), zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(collab.Close)
	public := httptest.NewServer(collab.Handler)
	t.Cleanup(public.Close)
	relayOutbox(t, pool, store, system, board)

	changeSaved := func(s *liveSocket) {
		t.Helper()
		for len(s.controls) > 0 {
			<-s.controls
		}
		require.NoError(t, writeBoardChange(t, s.conn))
		s.await(t, model.ControlSaved)
	}

	visitor, editor, reader := dialLive(t, public.URL, guest, strings.ToUpper(board.String())),
		dialLive(t, public.URL, editorA, board.String()), dialLive(t, public.URL, viewer, board.String())
	changeSaved(visitor)
	changeSaved(editor)
	_, err = (&app.MembershipService{Repository: store, Repo: store, Reader: store}).RevokeOffer(asEditor, offer)
	require.NoError(t, err)

	end := visitor.await(t, model.ControlSessionEnd)
	require.Equal(t, model.CodeForbidden, end.Code)
	require.Equal(t, model.ScopeMember, end.Scope)
	require.Equal(t, model.DispositionTerminal, end.Disposition)
	syncs := editor.syncs.Load()
	// A late write after the session end. The socket may already refuse it, which proves nothing beyond the close
	// asserted next; if it is sent, editorA's sync count below shows it reached nobody.
	_ = writeBoardChange(t, visitor.conn)
	select {
	case err := <-visitor.closed:
		require.Equal(t, websocket.StatusPolicyViolation, websocket.CloseStatus(err), "%v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the guest's socket was not closed")
	}
	require.Zero(t, viaOffer(), "the revoke retired editorA's offer-derived role")
	changeSaved(editor)
	require.Equal(t, syncs, editor.syncs.Load(), "the guest's late update reached editorA")
	require.False(t, editor.ended.Load(), "editorA's session ended")
	require.False(t, reader.ended.Load(), "the reader's session ended")
	for _, s := range []*liveSocket{editor, reader} {
		_ = s.conn.Close(websocket.StatusNormalClosure, "")
	}
}

// liveSocket is a whiteboard client's WebSocket as the room sees it: the controls it reads, whether one ended the
// session, how many Yjs sync frames (other members' updates) reached it, and the error its read ended with.
type liveSocket struct {
	conn     *websocket.Conn
	controls chan model.ControlMessage
	ended    atomic.Bool
	syncs    atomic.Int32
	closed   chan error
}

func dialLive(t *testing.T, server string, actor uuid.UUID, document string) *liveSocket {
	t.Helper()
	ctx := t.Context()
	conn, upgrade, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server, "http")+"/collab/"+document+"?type=whiteboard",
		&websocket.DialOptions{HTTPHeader: http.Header{"X-Alkemio-Actor-Id": {actor.String()}}})
	require.NoError(t, err)
	if upgrade.Body != nil {
		require.NoError(t, upgrade.Body.Close())
	}
	s := &liveSocket{conn: conn, controls: make(chan model.ControlMessage, 256), closed: make(chan error, 1)}
	go func() {
		for {
			typ, frame, err := conn.Read(ctx)
			if err != nil {
				s.closed <- err
				return
			}
			if typ == websocket.MessageBinary {
				s.observe(frame)
			}
		}
	}()
	return s
}

func (s *liveSocket) observe(frame []byte) {
	msgType, payload, err := protocol.ReadMessage(bytes.NewBuffer(frame))
	if err != nil {
		return
	}
	switch model.WireMessageType(msgType) {
	case model.WireSync:
		s.syncs.Add(1)
	case model.WireControl:
		var control model.ControlMessage
		if json.Unmarshal(payload, &control) != nil {
			return
		}
		if control.Kind == model.ControlSessionEnd {
			s.ended.Store(true)
		}
		s.controls <- control
	}
}

func (s *liveSocket) await(t *testing.T, kind model.ControlKind) model.ControlMessage {
	t.Helper()
	for deadline := time.After(10 * time.Second); ; {
		select {
		case got := <-s.controls:
			if got.Kind == kind {
				return got
			}
		case <-deadline:
			t.Fatalf("no %s control", kind)
		}
	}
}
