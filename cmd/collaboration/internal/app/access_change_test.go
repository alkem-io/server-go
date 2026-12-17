package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/antst/go-yjs/protocol"
	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/collaboration/internal/config"
	"github.com/alkem-io/server-go/cmd/collaboration/internal/domain/model"
	corehttp "github.com/alkem-io/server-go/internal/adapter/http"
	natsadapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	coreconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestAccessChangeFanout(t *testing.T) {
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	f := seedBoards(t, pool)
	var memo uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Memo',NULL,NULL,$2,'richtext'),'richtext','standalone' RETURNING id`,
		f.space, f.editorA).Scan(&memo))
	_, err := pool.Exec(ctx, `INSERT INTO criterion(id,subject_match,mode,resource,view)
 VALUES(500000,'identity','exact',$1,'direct')`, f.editorB)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade) VALUES
 (500000,$1,500000,'READ',false),(500001,$1,500000,'UPDATE_CONTENT',false)`, memo)
	require.NoError(t, err)
	store := postgres.NewStore(pgscope.New(pool), coreconfig.DefaultCorePolicy())
	system, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	connection, err := url.Parse(pool.Config().ConnString())
	require.NoError(t, err)
	connection.Path = "/" + pool.Config().ConnConfig.Database
	origin := coreconfig.IntegrationNATSURL()
	require.NotEmpty(t, origin)
	broker, err := natsadapter.Connect(ctx, origin, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = broker.Close(context.Background()) })

	var attempts atomic.Int32
	snapshot, release := make(chan struct{}), make(chan struct{})
	start := func(check func(context.Context, app.LiveAccessRequest) ([]app.LiveAccessVerdict, error)) string {
		t.Helper()
		router := chi.NewRouter()
		corehttp.EntityCheckRoutes(router, &app.EntityAuthzCheckService{Guard: &app.AuthzGuard{Access: store.Credentials(), Logger: zap.NewNop()}})
		router.Post(corehttp.LiveAccessRoute(system, check))
		core := httptest.NewUnstartedServer(router)
		core.Config.Protocols = new(http.Protocols)
		core.Config.Protocols.SetUnencryptedHTTP2(true)
		core.Start()
		t.Cleanup(core.Close)

		cfg := standaloneConfig()
		cfg.MetadataStore = config.MetadataStorePostgres
		cfg.DB = coreconfig.DB{URL: connection.String(), TransactionTimeout: 10 * time.Second}
		cfg.NATSURL = origin
		cfg.AuthMode, cfg.AuthZMode, cfg.Auth.ActorIDHeader = config.AuthModeHeader, config.AuthZModeEval, "X-Alkemio-Actor-Id"
		cfg.AuthZEval = config.AuthZEvalConfig{ServiceURL: core.URL, BreakerFailureThreshold: 3, BreakerTimeoutSeconds: 5, BreakerHalfOpenMaxReqs: 1}
		collab, err := New(ctx, cfg, zap.NewNop())
		require.NoError(t, err)
		t.Cleanup(collab.Close)
		public := httptest.NewServer(collab.Handler)
		t.Cleanup(public.Close)
		return public.URL
	}
	left := start(func(ctx context.Context, req app.LiveAccessRequest) ([]app.LiveAccessVerdict, error) {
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
	right := start(store.LiveAccess)
	leftBoard := dialAccessSocket(t, left, f.editorB, strings.ToUpper(f.board.String()), "whiteboard")
	leftMemo := dialAccessSocket(t, left, f.editorB, memo.String(), "memo")
	rightBoard := dialAccessSocket(t, right, f.editorB, f.board.String(), "whiteboard")
	rightMemo := dialAccessSocket(t, right, f.editorB, strings.ReplaceAll(memo.String(), "-", ""), "memo")
	survivor := dialAccessSocket(t, left, f.editorA, f.board.String(), "whiteboard")

	_, err = pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2`, f.editorB, f.space)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `DELETE FROM grant_rule WHERE id IN (500000,500001)`)
	require.NoError(t, err)
	require.NoError(t, broker.Publish(ctx, app.OutboxMessage{ID: time.Now().UnixNano(), Kind: natsadapter.AccessChangedKind,
		AggregateID: f.space, Payload: []byte(`{"scope":"subtree"}`), CreatedAt: time.Now()}))
	rightBoard.awaitEnd(t)
	rightMemo.awaitEnd(t)
	select {
	case <-snapshot:
	case <-time.After(5 * time.Second):
		t.Fatal("access change was not redelivered")
	}
	_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, f.editorB, f.space)
	require.NoError(t, err)
	fresh := dialAccessSocket(t, left, f.editorB, f.board.String(), "whiteboard")
	close(release)
	leftBoard.awaitEnd(t)
	leftMemo.awaitEnd(t)
	require.EqualValues(t, 2, attempts.Load())
	ping, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	require.NoError(t, survivor.conn.Ping(ping))
	require.NoError(t, fresh.conn.Ping(ping), "a session admitted after the snapshot remains connected")
}

type accessSocket struct {
	conn *websocket.Conn
	end  <-chan model.ControlMessage
}

func dialAccessSocket(t *testing.T, server string, actor uuid.UUID, document, kind string) accessSocket {
	t.Helper()
	ctx := t.Context()
	conn, upgrade, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server, "http")+"/collab/"+document+"?type="+kind,
		&websocket.DialOptions{HTTPHeader: http.Header{"X-Alkemio-Actor-Id": {actor.String()}}})
	require.NoError(t, err)
	if upgrade.Body != nil {
		require.NoError(t, upgrade.Body.Close())
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	sync := make(chan struct{}, 1)
	end := make(chan model.ControlMessage, 1)
	go func() {
		for {
			_, frame, err := conn.Read(ctx)
			if err != nil {
				return
			}
			msgType, payload, err := protocol.ReadMessage(bytes.NewBuffer(frame))
			if err != nil {
				continue
			}
			switch model.WireMessageType(msgType) {
			case model.WireSync:
				select {
				case sync <- struct{}{}:
				default:
				}
			case model.WireControl:
				var control model.ControlMessage
				if json.Unmarshal(payload, &control) == nil && control.Kind == model.ControlSessionEnd {
					end <- control
					return
				}
			}
		}
	}()
	select {
	case <-sync:
	case <-time.After(5 * time.Second):
		t.Fatal("no initial room sync")
	}
	return accessSocket{conn, end}
}

func (s accessSocket) awaitEnd(t *testing.T) {
	t.Helper()
	select {
	case control := <-s.end:
		require.Equal(t, model.CodeForbidden, control.Code)
		require.Equal(t, model.DispositionTerminal, control.Disposition)
	case <-time.After(5 * time.Second):
		t.Fatal("no session end")
	}
}
