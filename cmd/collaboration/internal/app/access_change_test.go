package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	corehttp "github.com/alkem-io/server-go/internal/adapter/http"
	natsadapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	coreconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestAccessChangeFanout(t *testing.T) {
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	f := seedBoards(t, pool)
	var private, memo, viewer uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph($1,'private-office','Private office',
 '{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 NULL,$2)`, f.space, f.editorA).Scan(&private))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Memo',NULL,NULL,$2,'richtext'),'richtext','standalone' RETURNING id`,
		private, f.editorA).Scan(&memo))
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,'viewer@live.test','Room','Viewer','Room viewer')->>'user_id')::uuid`).Scan(&viewer))
	_, err := pool.Exec(ctx, `INSERT INTO criterion(id,subject_match,mode,resource,view)
 VALUES(500000,'identity','exact',$1,'direct')`, f.editorB)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade) VALUES
 (500000,$1,500000,'READ',false),(500001,$1,500000,'UPDATE_CONTENT',false)`, memo)
	require.NoError(t, err)
	store := postgres.NewStore(pgscope.New(pool), coreconfig.DefaultCorePolicy())
	system, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	origin := coreconfig.IntegrationNATSURL()
	require.NotEmpty(t, origin)
	broker, err := natsadapter.Connect(ctx, origin, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = broker.Close(context.Background()) })

	var attempts atomic.Int32
	snapshot, release := make(chan struct{}), make(chan struct{})
	start := func(check func(context.Context, domain.LiveAccessRequest) ([]domain.LiveAccessVerdict, error)) (string, *App) {
		t.Helper()
		router := chi.NewRouter()
		corehttp.EntityCheckRoutes(router, &app.EntityAuthzCheckService{Guard: &app.AuthzGuard{Access: store.Credentials(), Logger: zap.NewNop()}})
		router.Post(corehttp.LiveAccessRoute(system, check))
		core := httptest.NewUnstartedServer(router)
		core.Config.Protocols = new(http.Protocols)
		core.Config.Protocols.SetUnencryptedHTTP2(true)
		core.Start()
		t.Cleanup(core.Close)

		collab := newEvalCollaboration(t, pool, core.URL)
		public := httptest.NewServer(collab.Handler)
		t.Cleanup(public.Close)
		return public.URL, collab
	}
	left, leftApp := start(func(ctx context.Context, req domain.LiveAccessRequest) ([]domain.LiveAccessVerdict, error) {
		if req.Scope.ID != f.space {
			return store.LiveAccess(ctx, req)
		}
		attempt := attempts.Add(1)
		if attempt == 1 {
			return nil, errors.New("test verdict unavailable")
		}
		verdicts, err := store.LiveAccess(ctx, req)
		if attempt == 2 {
			close(snapshot)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return verdicts, err
	})
	right, _ := start(store.LiveAccess)
	leftBoard := dialAccessSocket(t, left, f.editorB, strings.ToUpper(f.board.String()), "whiteboard", model.AdmissionWrite)
	leftMemo := dialAccessSocket(t, left, f.editorB, memo.String(), "memo", model.AdmissionWrite)
	rightBoard := dialAccessSocket(t, right, f.editorB, f.board.String(), "whiteboard", model.AdmissionWrite)
	rightMemo := dialAccessSocket(t, right, f.editorB, strings.ReplaceAll(memo.String(), "-", ""), "memo", model.AdmissionWrite)
	dialAccessSocket(t, left, f.editorA, f.board.String(), "whiteboard", model.AdmissionWrite)
	dialAccessSocket(t, left, viewer, f.board.String(), "whiteboard", model.AdmissionRead)
	require.Equal(t, 2, leftApp.Manager.RoomCount(), "the uppercase spelling shares the board room")

	_, err = pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2`, f.editorB, f.space)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `DELETE FROM grant_rule WHERE id IN (500000,500001)`)
	require.NoError(t, err)
	require.NoError(t, broker.Publish(ctx, app.OutboxMessage{ID: time.Now().UnixNano(), Kind: natsadapter.AccessChangedKind,
		AggregateID: f.space, Payload: []byte(`{"scope":"subtree"}`), CreatedAt: time.Now()}))
	ended := func(conns ...*websocket.Conn) {
		t.Helper()
		wait, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		for _, conn := range conns {
			end := readNativeControl(t, wait, conn, model.ControlSessionEnd)
			require.Equal(t, model.CodeForbidden, end.Code)
			require.Equal(t, model.DispositionTerminal, end.Disposition)
		}
	}
	ended(rightBoard, rightMemo)
	select {
	case <-snapshot:
	case <-time.After(5 * time.Second):
		t.Fatal("access change was not redelivered")
	}
	_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, f.editorB, f.space)
	require.NoError(t, err)
	dialAccessSocket(t, left, f.editorB, f.board.String(), "whiteboard", model.AdmissionWrite)
	close(release)
	ended(leftBoard, leftMemo)
	require.EqualValues(t, 2, attempts.Load())
	probe := dialAccessSocket(t, left, viewer, f.board.String(), "whiteboard", model.AdmissionRead)
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	require.Equal(t, 4, readNativeControl(t, wait, probe, model.ControlRoomUserChange).Users,
		"the unaffected writer, viewer, and session admitted during the recheck stayed connected")
}

func dialAccessSocket(t *testing.T, server string, actor uuid.UUID, document, kind, mode string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, upgrade, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server, "http")+"/collab/"+document+"?type="+kind,
		&websocket.DialOptions{HTTPHeader: http.Header{"X-Alkemio-Actor-Id": {actor.String()}}})
	require.NoError(t, err)
	if upgrade.Body != nil {
		require.NoError(t, upgrade.Body.Close())
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	require.Equal(t, mode, readNativeControl(t, ctx, conn, model.ControlAdmission).Mode)
	return conn
}
