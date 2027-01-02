package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/push"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestIOSPushBadgeOverHTTP(t *testing.T) {
	// Serial: asserts wall time.
	faults := &badgeResetTrace{}
	config := testkit.RegistryDatabase(t).Config().Copy()
	config.ConnConfig.Tracer = faults
	config.AfterConnect = pgscope.PrepareConnection
	config.MaxConns = 3
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	f := documentFixtureWithPool(t, pool, false)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.coreActor, Effective: f.coreActor})
	const reset = `mutation { resetPushBadgeCount }`
	var data json.RawMessage
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, entity.AnonymousActorID, reset, nil, &data))
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.space, reset, nil, &data))
	require.Empty(t, f.call(t, f.outsider, reset, nil, &data))
	const setting = `mutation($id:UUID!,$value:JSON!){setSettings(id:$id,namespace:"core",name:"user_settings",value:$value){id}}`
	settings := func(value map[string]any) []string {
		return f.call(t, f.member, setting, map[string]any{"id": f.member, "value": value}, &data)
	}
	require.Empty(t, settings(map[string]any{"language": "en"}))
	for _, endpoint := range []string{"ios-one", "ios-two"} {
		require.Empty(t, f.call(t, f.member, `mutation($endpoint:String!){subscribePush(transport:"apns",endpoint:$endpoint){id}}`,
			map[string]any{"endpoint": endpoint}, &data))
	}
	// Each row's event is past its seven days, so its outbox row is gone.
	_, err = f.pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,state,attempts,created_at,updated_at)
VALUES (900000101,'recent',$1,'actor','push','sent',1,now()-interval '29 days',now()-interval '29 days'),
       (900000102,'old',$1,'actor','push','sent',1,now()-interval '31 days',now()-interval '31 days'),
       (900000103,'email',$1,'actor','email','sent',1,now()-interval '8 days',now()),
       (900000104,'suppressed',$1,'actor','push','suppressed',1,now()-interval '8 days',now())`, f.member)
	require.NoError(t, err)
	// A read receipt's counts-only push to a Matrix pusher raised no alert: the badge does not count it.
	_, err = f.pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,state,outcome,attempts,created_at,updated_at)
VALUES (900000105,'counts',$1,'actor','push','sent','counts_only',1,now()-interval '1 day',now()-interval '1 day')`, f.member)
	require.NoError(t, err)
	require.NoError(t, f.store.SweepNotifications(ctx))
	var surviving []string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT purpose FROM notification_delivery WHERE outbox_id>=900000101 ORDER BY purpose)`).Scan(&surviving))
	require.Equal(t, []string{"counts", "recent"}, surviving)

	type receivedPush struct {
		path  string
		Badge *int64
		URL   string
	}
	received := make(chan receivedPush, 2)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var message struct {
			APS struct{ Badge *int64 }
			URL string
		}
		if err := json.NewDecoder(r.Body).Decode(&message); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		received <- receivedPush{r.URL.Path, message.APS.Badge, message.URL}
		w.WriteHeader(http.StatusOK)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	sender := push.APNs{Client: server.Client(), Endpoint: server.URL, Topic: "example.test",
		Tokens: push.SharedTokens(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "fixture-token"}))}
	transports := notificationTransports{store: f.store, blocksEmail: emptyTestEmailBlacklist, senders: testSenders(map[string]any{"apns": sender.Send})}
	worker := app.NotificationDeliveryWorker{Store: f.store, Send: transports.send, Policy: fixtureDeliveryPolicy}
	dispatch := func(want int64) {
		t.Helper()
		var fact int64
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload)
VALUES ('fixture.notification.v1',$1,'{}') RETURNING id`, f.member).Scan(&fact))
		_, err := f.pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,payload)
VALUES($1,'mention',$2,'actor','push','{"title":"Update","body":"One push","url":"/"}')`, fact, f.member)
		require.NoError(t, err)
		require.NoError(t, worker.Drain(ctx))
		require.Len(t, received, 2)
		first, second := <-received, <-received
		require.ElementsMatch(t, []string{"/3/device/ios-one", "/3/device/ios-two"}, []string{first.path, second.path})
		require.Equal(t, "/", first.URL)
		require.Equal(t, "/", second.URL)
		if want == 0 {
			require.Nil(t, first.Badge)
			require.Nil(t, second.Badge)
		} else {
			require.Equal(t, &want, first.Badge)
			require.Equal(t, &want, second.Badge)
		}
		var finalized bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT state='sent' AND payload IS NULL AND destination IS NULL
FROM notification_delivery WHERE outbox_id=$1`, fact).Scan(&finalized))
		require.True(t, finalized)
	}

	dispatch(2)
	dispatch(3)

	const saved = `SELECT a.updated_at FROM entity_actor_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
WHERE a.entity_id=$1 AND a.actor_id=$1 AND a.state_key='' AND t.namespace='core' AND t.name='notification_badge_opened'`
	readOpened := func() time.Time {
		t.Helper()
		var opened time.Time
		require.NoError(t, f.pool.QueryRow(ctx, saved, f.member).Scan(&opened))
		return opened
	}
	readLanguage := func() string {
		t.Helper()
		var language string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT a.value->>'language' FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='user_settings'`, f.member).Scan(&language))
		return language
	}
	overlap := func(statement, query string, variables map[string]any, whilePaused func()) fileAnswer {
		t.Helper()
		pause := &badgeWritePause{statement: statement, started: make(chan struct{}), release: make(chan struct{})}
		faults.pause.Store(pause)
		requestCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
		require.NoError(t, err)
		request := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(string(body)))
		request.Header.Set("Content-Type", "application/json")
		request = request.WithContext(app.WithActor(requestCtx, app.ActorContext{Requester: f.member, Effective: f.member}))
		response := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			recorder := httptest.NewRecorder()
			f.served.ServeHTTP(recorder, request)
			response <- recorder
		}()
		select {
		case <-pause.started:
		case <-requestCtx.Done():
			t.Fatal("mutation did not reach " + statement)
		}
		whilePaused()
		close(pause.release)
		var answer fileAnswer
		select {
		case result := <-response:
			require.NoError(t, json.Unmarshal(result.Body.Bytes(), &answer))
			require.Empty(t, answer.codes())
		case <-requestCtx.Done():
			t.Fatal("mutation did not complete")
		}
		return answer
	}

	resetAnswer := overlap("ResetPushBadgeCount", reset, nil, func() {
		require.Empty(t, settings(map[string]any{"language": "nl"}))
	})
	require.JSONEq(t, `{"resetPushBadgeCount":true}`, string(resetAnswer.Data))
	firstOpen := readOpened()
	require.WithinDuration(t, time.Now(), firstOpen, time.Minute)
	require.Equal(t, "nl", readLanguage())

	var opened time.Time
	overlap("SetEntitySetting", setting, map[string]any{"id": f.member, "value": map[string]any{"language": "fr"}}, func() {
		require.Empty(t, f.call(t, f.member, reset, nil, &data))
		opened = readOpened()
		require.True(t, opened.After(firstOpen))
	})
	require.Equal(t, opened, readOpened())
	require.Equal(t, "fr", readLanguage())
	dispatch(1)

	write := "ResetPushBadgeCount"
	faults.fail.Store(&write)
	require.NotEmpty(t, f.call(t, f.member, reset, nil, &data))
	faults.fail.Store(nil)
	require.Equal(t, opened, readOpened())

	count := "NotificationPushBadge"
	faults.fail.Store(&count)
	dispatch(0)
	faults.fail.Store(nil)

	// A push only a pusher or a VoIP app takes reads no badge: neither shows one (sanity on #450).
	require.Positive(t, faults.badges.Load(), "an APNs alert reads the badge")
	sent := make(chan *int64, 1)
	record := func(_ context.Context, _, _ string, _ json.RawMessage, message app.PushMessage) error {
		sent <- message.Badge
		return nil
	}
	transports.senders["matrix"] = fixedSender(record)
	transports.apps = map[string]pushApp{"messenger.voip": {send: fixedSender(record), voip: true}}
	worker.Send = transports.send
	for _, only := range []struct{ purpose, transport, endpoint, app string }{
		{kind.ChatPusherPurpose, "matrix", "https://gateway.example.test/_matrix/push/v1/notify", "io.element.fixture"},
		{kind.ChatCallPurpose, "apns", "voip-token", "messenger.voip"},
	} {
		_, err = f.pool.Exec(ctx, `DELETE FROM push_subscription WHERE user_id=$1 AND app IS NOT NULL`, f.member)
		require.NoError(t, err)
		_, err = f.pool.Exec(ctx, `INSERT INTO push_subscription(user_id,transport_id,endpoint,status,last_active_at,app)
SELECT $1,id,$2,'active',now(),$3 FROM attribute_type WHERE namespace='push' AND kind='setting' AND name='transport.'||$4`,
			f.member, only.endpoint, only.app, only.transport)
		require.NoError(t, err)
		var fact int64
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload)
VALUES ('fixture.notification.v1',$1,'{}') RETURNING id`, f.member).Scan(&fact))
		_, err = f.pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,payload)
VALUES($1,$2,$3,'actor','push','{"title":"Update","body":"One push","url":"/"}')`, fact, only.purpose, f.member)
		require.NoError(t, err)
		before := faults.badges.Load()
		require.NoError(t, worker.Drain(ctx))
		require.Nil(t, <-sent, only.purpose)
		require.Equal(t, before, faults.badges.Load(), "%s, taken only by its %s registration, reads no badge", only.purpose, only.transport)
	}
}

type badgeWritePause struct {
	statement        string
	started, release chan struct{}
}

type badgeResetTrace struct {
	fileFaults
	pause  atomic.Pointer[badgeWritePause]
	badges atomic.Int32
}

func (f *badgeResetTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "-- name: NotificationPushBadge ") {
		f.badges.Add(1)
	}
	if pause := f.pause.Load(); pause != nil && strings.HasPrefix(data.SQL, "-- name: "+pause.statement+" ") && f.pause.CompareAndSwap(pause, nil) {
		close(pause.started)
		select {
		case <-ctx.Done():
		case <-pause.release:
		}
	}
	return f.fileFaults.TraceQueryStart(ctx, conn, data)
}
