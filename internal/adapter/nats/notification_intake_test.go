package nats_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	adapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/user"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func TestNotificationIntakeThroughJetStream(t *testing.T) {
	t.Parallel()
	ctx, pool, client, js := infrastructure(t)
	source := pgscope.New(pool)
	store := postgres.NewStore(source, deploymentconfig.DefaultCorePolicy())
	actor := app.ActorFrom(ctx).Effective
	logCore, logs := observer.New(zap.InfoLevel)

	suffix := uuid.NewString()
	fact := "fixture.notice-" + suffix + ".v1"
	direct := "fixture_notice_" + suffix
	secondary := direct + "_push"
	capability := "notifications-" + suffix
	mirror := testkit.DeclareOutbox(t, ctx, pool, capability, "fact", false, fact)
	_, err := pool.Exec(ctx, `UPDATE attribute_type SET options=jsonb_set(
	 jsonb_set(options,ARRAY['bindings',$1,'owner'],'"core"'),ARRAY['bindings',$1,'handler'],to_jsonb($2::text))
	 WHERE namespace||'.'||name=$3`, capability, app.NotificationHandlerName, fact)
	require.NoError(t, err)
	// The fixture adds its own purpose rows to a throwaway registry.
	_, err = pool.Exec(ctx, `INSERT INTO attribute_type(namespace,name,kind,governs,value_schema,options) VALUES
	 ('fixture',$1,'notification','value','{}',
	  '{"category":"messages","channels":["inapp","email","push"],
	    "defaults":{"inapp":true,"email":true,"push":true},"locked":["inapp"],
	    "debounce":{"inapp":{"mode":"immediate"},"email":{"mode":"immediate"},"push":{"mode":"immediate"}}}'::jsonb
	  || jsonb_build_object('source_kinds',jsonb_build_array($3::text))),
	 ('fixture',$2,'notification','value','{}',
	  '{"category":"messages","channels":["push"],"defaults":{"push":true},"locked":[],
	    "debounce":{"push":{"mode":"immediate"}}}'::jsonb || jsonb_build_object('source_kinds',jsonb_build_array($3::text)))`, direct, secondary, fact)
	require.NoError(t, err)
	handlers := consumers.Core(ctx, t, store)
	handlers[app.NotificationHandlerName] = &app.NotificationConsumer{Apply: store.MaterializeNotification, Actor: actor, Logger: zap.New(logCore)}
	registry, err := postgres.LoadRegistry(ctx, source, mirror, handlers)
	require.NoError(t, err)
	store.SetRegistry(registry)
	var bindings []kind.Binding
	for _, b := range registry.Bindings {
		if b.Capability == capability {
			bindings = append(bindings, b)
		}
	}
	require.Len(t, bindings, 1)
	require.Equal(t, "core", bindings[0].Owner)

	var rejectOnce atomic.Bool
	render := func(_ context.Context, input kind.NotificationRenderInput) (json.RawMessage, error) {
		if input.Channel == "push" && rejectOnce.Swap(false) {
			return nil, errors.New("notification source temporarily unavailable")
		}
		if input.Channel == "inapp" {
			return json.RawMessage(`{"fixture":"inbox"}`), nil
		}
		if input.Channel == "email" {
			return json.Marshal([]byte("Subject: Test\r\n\r\nFixture"))
		}
		return json.Marshal(map[string]string{"title": "fixture", "tag": direct + ":" + input.Event.AggregateID.String()})
	}
	resolve := func(render kind.NotificationRenderer) kind.NotificationResolve {
		return func(_ context.Context, event kind.OutboxEvent, _ string, _ kind.NotificationReads) (kind.NotificationAudience, kind.NotificationRenderer, error) {
			var body struct {
				Recipients []uuid.UUID `json:"recipients"`
			}
			err := json.Unmarshal(event.Payload, &body)
			if err == nil && body.Recipients == nil {
				return kind.NotificationAudience{ResourceID: &event.AggregateID, Roles: []credential.Role{credential.RoleMember}}, render, nil
			}
			return kind.NotificationAudience{Recipients: body.Recipients, ReplaceKey: &event.AggregateID}, render, err
		}
	}
	kind.RegisterNotification(direct, kind.NotificationHandler{Resolve: resolve(render),
		Due: func(ctx context.Context, input kind.NotificationRenderInput, _ string, _ kind.NotificationReads) (json.RawMessage, error) {
			return render(ctx, input)
		},
	})
	kind.RegisterNotification(secondary, kind.NotificationHandler{Resolve: resolve(func(context.Context, kind.NotificationRenderInput) (json.RawMessage, error) {
		return json.RawMessage(`{"title":"fixture"}`), nil
	})})

	consumer, err := client.Consumer(ctx, capability, bindings, handlers[app.NotificationHandlerName], store, []time.Duration{10 * time.Millisecond})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, js.DeleteConsumer(context.Background(), adapter.StreamName, capability)) })
	durable, err := js.Consumer(ctx, adapter.StreamName, capability)
	require.NoError(t, err)
	deliver := func(t *testing.T) {
		t.Helper()
		batch, err := durable.Fetch(1, jetstream.FetchMaxWait(2*time.Second))
		require.NoError(t, err)
		for msg := range batch.Messages() {
			require.NoError(t, consumer.Deliver(ctx, msg))
			return
		}
		require.NoError(t, batch.Error())
		t.Fatal("no notification fact was delivered")
	}

	var owner, account, space uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid
	  FROM (SELECT create_user_graph(NULL,'intake-owner@example.test','Test','Owner','Test owner') g) x`).Scan(&owner, &account))
	const private = `{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,
		"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}`
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Private',$1::jsonb,$2,$3)`, private, account, owner).Scan(&space))
	other, err := testkit.SeedUserGraph(ctx, pool, &user.User{Email: "intake-other@example.test", FirstName: "Test", LastName: "Other"}, "Test other")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
	 SELECT $1,id,false,false,true FROM attribute_type WHERE namespace='fixture' AND name=$2`, owner, direct)
	require.NoError(t, err)

	publish := func(t *testing.T, age int, recipients ...uuid.UUID) app.OutboxMessage {
		t.Helper()
		payload, err := json.Marshal(map[string][]uuid.UUID{"recipients": recipients})
		require.NoError(t, err)
		event := app.OutboxMessage{Kind: fact, AggregateID: space, Payload: payload}
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO outbox(kind,aggregate_id,payload,created_at)
		 VALUES($1,$2,$3,now()-make_interval(hours=>$4::int)) RETURNING id,created_at`,
			fact, space, payload, age).Scan(&event.ID, &event.CreatedAt))
		require.NoError(t, client.Publish(ctx, event))
		return event
	}
	check := func(t *testing.T, event app.OutboxMessage, complete bool, inbox, deliveries int) {
		t.Helper()
		var done bool
		var inboxCount, deliveryCount int
		require.NoError(t, pool.QueryRow(ctx, `SELECT notification_intake_complete,
		 (SELECT count(*) FROM notification WHERE outbox_id=$1),
		 (SELECT count(*) FROM notification_delivery WHERE outbox_id=$1)
		 FROM outbox WHERE id=$1`, event.ID).Scan(&done, &inboxCount, &deliveryCount))
		require.Equal(t, complete, done, "recent intake failures: %v", logs.FilterMessage("notification intake failed").All())
		require.Equal(t, inbox, inboxCount)
		require.Equal(t, deliveries, deliveryCount)
	}

	t.Run("ReadPreferencesAndReplay", func(t *testing.T) {
		rejectOnce.Store(true)
		event := publish(t, 0, owner, other, owner)
		deliver(t)
		check(t, event, false, 0, 0)
		deliver(t)
		check(t, event, true, 1, 2)
		var id, recipient uuid.UUID
		var created time.Time
		require.NoError(t, pool.QueryRow(ctx, `SELECT id,recipient_id,created_at FROM notification WHERE outbox_id=$1`, event.ID).Scan(&id, &recipient, &created))
		require.Equal(t, owner, recipient)
		require.Equal(t, uuid.NewSHA1(owner, fmt.Appendf(nil, "%d:%s", event.ID, direct)), id)
		require.True(t, created.Equal(event.CreatedAt))

		_, err := pool.Exec(ctx, `UPDATE outbox SET redelivery=redelivery+1 WHERE id=$1`, event.ID)
		require.NoError(t, err)
		event.Redelivery++
		require.NoError(t, client.Publish(ctx, event))
		deliver(t)
		check(t, event, true, 1, 2)
	})

	t.Run("ConcurrentIntakeAgreesOnOneDecision", func(t *testing.T) {
		event := publish(t, 0, owner)
		var attempts sync.WaitGroup
		var outcomes [2]error
		for i := range outcomes {
			attempts.Go(func() { outcomes[i] = handlers[app.NotificationHandlerName].Handle(ctx, event) })
		}
		attempts.Wait()
		for _, err := range outcomes {
			require.NoError(t, err)
		}
		deliver(t)
		check(t, event, true, 1, 2)
	})

	t.Run("MembershipIsReadAtIntake", func(t *testing.T) {
		event := publish(t, 0)
		_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, other, space)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::authz_relation='member'`, other, space)
			require.NoError(t, err)
		})
		deliver(t)
		var notified bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM notification WHERE outbox_id=$1 AND recipient_id=$2)`,
			event.ID, other).Scan(&notified))
		require.True(t, notified)
	})

	t.Run("PushRate", func(t *testing.T) {
		_, err := pool.Exec(ctx, `DELETE FROM notification_delivery`)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO notification_delivery(outbox_id,purpose,recipient_id,destination_selector,channel,payload)
		 SELECT i,$1,$2,'actor','push','{}' FROM generate_series(1,9) i`, direct, owner)
		require.NoError(t, err)
		capped := publish(t, 0, owner)
		deliver(t)
		check(t, capped, true, 1, 1)
		_, err = pool.Exec(ctx, `UPDATE notification_delivery SET created_at=date_trunc('minute',now())-interval '1 second'`)
		require.NoError(t, err)
		reset := publish(t, 0, owner)
		deliver(t)
		check(t, reset, true, 1, 2)
	})

	t.Run("BrowserTagLeavesInboxHistory", func(t *testing.T) {
		first := publish(t, 0, owner)
		deliver(t)
		check(t, first, true, 1, 2)
		second := publish(t, 0, owner)
		deliver(t)
		check(t, second, true, 1, 2)
		var inbox, tagged, untagged int
		require.NoError(t, pool.QueryRow(ctx, `SELECT
		 (SELECT count(*) FROM notification WHERE outbox_id=ANY($1::bigint[]) AND state='unread' AND NOT jsonb_exists(payload,'tag')),
		 (SELECT count(*) FROM notification_delivery WHERE outbox_id=ANY($1::bigint[]) AND purpose=$2 AND payload->>'tag'=$3),
		 (SELECT count(*) FROM notification_delivery WHERE outbox_id=ANY($1::bigint[]) AND purpose=$4 AND NOT jsonb_exists(payload,'tag'))`,
			[]int64{first.ID, second.ID}, direct, direct+":"+space.String(), secondary).Scan(&inbox, &tagged, &untagged))
		require.Equal(t, 2, inbox)
		require.Equal(t, 2, tagged)
		require.Equal(t, 2, untagged)
	})

	t.Run("EmptyAndExpired", func(t *testing.T) {
		empty := publish(t, 0, other)
		deliver(t)
		check(t, empty, true, 0, 0)
		expired := publish(t, 25, owner)
		deliver(t)
		check(t, expired, true, 0, 0)
		require.Len(t, logs.FilterMessage("notification intake expired").All(), 1)
	})

	t.Run("Timing", func(t *testing.T) {
		_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, other, space)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `UPDATE attribute_type SET options=jsonb_set(options,'{debounce}',
		 '{"inapp":{"mode":"immediate"},"email":{"mode":"leading","quiet":300},"push":{"mode":"digest","quiet":60,"max":180}}')
		 WHERE namespace='fixture' AND name=$1`, direct)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `DELETE FROM notification_preference WHERE user_id=$1`, owner)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `UPDATE attribute_type SET options=jsonb_set(options,'{defaults,push}','false')
		 WHERE namespace='fixture' AND name=$1`, secondary)
		require.NoError(t, err)

		first := publish(t, 0, owner, other)
		deliver(t)
		check(t, first, true, 2, 2)

		key := direct + "/push/digest"
		_, err = pool.Exec(ctx, `UPDATE entity_actor_attribute
		  SET value=jsonb_set(value,'{first_pending_at}',to_jsonb(now()-interval '140 seconds'))
		  WHERE actor_id=ANY($1::uuid[]) AND state_key=$2`, []uuid.UUID{owner, other}, key)
		require.NoError(t, err)
		next := publish(t, 0, owner, other)
		deliver(t)
		check(t, next, true, 2, 0)
		var bounded int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM entity_actor_attribute
		  WHERE actor_id=ANY($1::uuid[]) AND state_key=$2 AND (value->>'pending_outbox_id')::bigint=$3
		  AND (value->>'quiet_until')::timestamptz-(value->>'first_pending_at')::timestamptz=interval '180 seconds'`,
			[]uuid.UUID{owner, other}, key, first.ID).Scan(&bounded))
		require.Equal(t, 2, bounded)
		fired, err := store.MaterializeDueNotification(ctx, "")
		require.NoError(t, err)
		require.False(t, fired)
		_, err = pool.Exec(ctx, `UPDATE entity_actor_attribute SET value=jsonb_set(value,'{quiet_until}',to_jsonb(now()-interval '1 second'))
		 WHERE actor_id=ANY($1::uuid[]) AND state_key=$2`, []uuid.UUID{owner, other}, direct+"/push/digest")
		require.NoError(t, err)
		rejectOnce.Store(true)
		fired, err = store.MaterializeDueNotification(ctx, "")
		require.ErrorContains(t, err, "notification source temporarily unavailable")
		require.False(t, fired)
		check(t, first, true, 2, 2)
		for range 2 {
			fired, err := store.MaterializeDueNotification(ctx, "")
			require.NoError(t, err)
			require.True(t, fired)
		}
		check(t, first, true, 2, 4)
		check(t, next, true, 2, 0)

		var sent []string
		var sending sync.Mutex // the drain sends each delivery on its own
		var policy app.NotificationDeliveryPolicy
		require.NoError(t, json.Unmarshal(registry.TypeOption("platform", "notifications"), &policy))
		worker := app.NotificationDeliveryWorker{Store: store, Policy: policy, Send: func(_ context.Context, row app.NotificationDelivery) error {
			sending.Lock()
			defer sending.Unlock()
			if row.OutboxID == first.ID {
				sent = append(sent, row.Channel)
			}
			return nil
		}}
		require.NoError(t, worker.Drain(ctx))
		require.ElementsMatch(t, []string{"email", "email", "push", "push"}, sent)
		var cleared int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM notification_delivery WHERE outbox_id=$1
		 AND state='sent' AND destination IS NULL AND payload IS NULL`, first.ID).Scan(&cleared))
		require.Equal(t, 4, cleared)
	})

	t.Run("UnsupportedScheduleRollsBackIntake", func(t *testing.T) {
		_, err := pool.Exec(ctx, `UPDATE attribute_type SET options=jsonb_set(options,'{debounce,email,mode}','"unknown"')
		  WHERE namespace='fixture' AND name=$1`, direct)
		require.NoError(t, err)
		event := publish(t, 0, owner)
		deliver(t)
		check(t, event, false, 0, 0)
		_, err = pool.Exec(ctx, `UPDATE attribute_type SET options=jsonb_set(options,'{debounce,email,mode}','"leading"')
		  WHERE namespace='fixture' AND name=$1`, direct)
		require.NoError(t, err)
		deliver(t)
		check(t, event, true, 1, 0)
	})

	t.Run("EmailDigestUsesTheAddressAtRender", func(t *testing.T) {
		_, err := pool.Exec(ctx, `UPDATE attribute_type SET options=jsonb_set(options,'{debounce,email}',
		  '{"mode":"digest","quiet":300,"max":1800}') WHERE namespace='fixture' AND name=$1`, direct)
		require.NoError(t, err)
		event := publish(t, 0, owner)
		deliver(t)
		key := direct + "/email/digest"
		var pendingID int64
		require.NoError(t, pool.QueryRow(ctx, `SELECT (value->>'pending_outbox_id')::bigint FROM entity_actor_attribute
		  WHERE actor_id=$1 AND state_key=$2`, owner, key).Scan(&pendingID))
		require.Equal(t, event.ID, pendingID)
		const verifiedAddress = "notification-digest@example.test"
		_, err = pool.Exec(ctx, `UPDATE "user" SET email=$2 WHERE id=$1`, owner, verifiedAddress)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `UPDATE entity_actor_attribute SET value=jsonb_set(value,'{quiet_until}',to_jsonb(now()-interval '1 second'))
		  WHERE actor_id=$1 AND state_key=$2`, owner, key)
		require.NoError(t, err)
		fired, err := store.MaterializeDueNotification(ctx, "")
		require.NoError(t, err)
		require.True(t, fired)
		var address string
		require.NoError(t, pool.QueryRow(ctx, `SELECT destination->>'address' FROM notification_delivery
		  WHERE outbox_id=$1 AND channel='email'`, event.ID).Scan(&address))
		require.Equal(t, verifiedAddress, address)
	})
}
