package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/fileref"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The statements below used to build or edit JSON in SQL (S27-NO-JSON-IN-DB). Each test keeps the replaced SQL as its
// oracle and requires the value Go computes and stores to be the one that SQL produced.

func TestAboutLocationWritesMatchTheirSQLForms(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	registry, err := LoadRegistryDeclarations(t.Context(), pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	const replacedPatch = `SELECT (CASE WHEN $2::jsonb IS NULL THEN $1::jsonb ELSE CASE WHEN
  COALESCE($2::jsonb->'city',$1::jsonb->'city','null'::jsonb) IS DISTINCT FROM COALESCE($1::jsonb->'city','null'::jsonb)
  OR COALESCE($2::jsonb->'country',$1::jsonb->'country','null'::jsonb) IS DISTINCT FROM COALESCE($1::jsonb->'country','null'::jsonb)
 THEN jsonb_build_object('city',COALESCE($2::jsonb->'city',$1::jsonb->'city'),'country',COALESCE($2::jsonb->'country',$1::jsonb->'country'))
 ELSE $1::jsonb END END)::text`
	located := `{"city":"Delft","country":"NL","lat":52.011577,"lng":4.357068}`
	for _, c := range []struct{ stored, patch string }{
		{"", `{"city":"Delft"}`}, {"", `{"city":null}`}, {"", `{}`},
		{located, `{"city":"Delft"}`}, {located, `{"city":"Leiden"}`}, {located, `{"country":null}`},
		{located, `{"city":"Delft","country":"NL"}`}, {`{"city":"Delft"}`, `{"city":null,"country":"NL"}`},
		{`{"city":"A \"<b>\u00e9"}`, `{"city":"A \"<b>\u00e9"}`}, {`{"city":5,"country":"NL"}`, `{"city":"5"}`},
		{`{"city":null,"country":null}`, `{"city":null}`},
	} {
		t.Run(c.stored+" "+c.patch, func(t *testing.T) {
			actor, _ := modelUser(t, pool)
			ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
			_, err := pool.Exec(ctx, `UPDATE profile SET location=$2::jsonb WHERE entity_id=$1`, actor, nullText(c.stored))
			require.NoError(t, err)
			var want, got *string
			require.NoError(t, pool.QueryRow(ctx, replacedPatch, nullText(c.stored), c.patch).Scan(&want))
			require.NoError(t, store.Actors().UpdateActor(ctx, app.UpdateActorInput{ID: actor, Profile: &app.ProfilePatch{Location: json.RawMessage(c.patch)}}))
			require.NoError(t, pool.QueryRow(ctx, `SELECT location::text FROM profile WHERE entity_id=$1`, actor).Scan(&got))
			require.Equal(t, want, got)
		})
	}
	actor, _ := modelUser(t, pool)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	for _, point := range []app.Coordinates{{Latitude: 52.011577, Longitude: 4.357068}, {Latitude: 0.1 + 0.2, Longitude: -1e-7},
		{Latitude: -33.8688197, Longitude: 151.2092955}, {Latitude: 1e21, Longitude: 0}} {
		_, err := pool.Exec(ctx, `UPDATE profile SET location=$2::jsonb WHERE entity_id=$1`, actor, located)
		require.NoError(t, err)
		var want, got string
		require.NoError(t, pool.QueryRow(ctx, `SELECT ($1::jsonb||jsonb_build_object('lat',$2::float8,'lng',$3::float8))::text`,
			located, point.Latitude, point.Longitude).Scan(&want))
		require.NoError(t, store.StoreAboutCoordinates(ctx, actor, json.RawMessage(located), point))
		require.NoError(t, pool.QueryRow(ctx, `SELECT location::text FROM profile WHERE entity_id=$1`, actor).Scan(&got))
		require.Equal(t, want, got)
	}
	require.NoError(t, store.StoreAboutCoordinates(ctx, actor, json.RawMessage(`{"city":"Elsewhere"}`), app.Coordinates{Latitude: 1}))
	var kept string
	require.NoError(t, pool.QueryRow(ctx, `SELECT location->>'city' FROM profile WHERE entity_id=$1`, actor).Scan(&kept))
	require.NotEqual(t, "Elsewhere", kept, "an address changed since the geocoding read keeps its value")
}

func nullText(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// replacedScheduleNotificationWindows is ScheduleNotificationWindows as it was before S27-NO-JSON-IN-DB.
const replacedScheduleNotificationWindows = `WITH plan AS MATERIALIZED (
    SELECT (v->>'recipient')::uuid AS recipient,v->>'state_key' AS state_key,v->>'mode' AS mode,
           (v->>'position')::int AS position,(v->>'outbox_id')::bigint AS outbox_id,
           (v->>'quiet')::int AS quiet,(v->>'max')::int AS max,t.id AS type_id
    FROM jsonb_array_elements($1::jsonb) v
    CROSS JOIN attribute_type t
    WHERE t.namespace='core' AND t.name='notification_debounce' AND t.kind='actor_state'
), armed AS (
    INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
    SELECT p.recipient,p.recipient,p.type_id,p.state_key,jsonb_build_object('last_sent_at',statement_timestamp(),
              'quiet_until',statement_timestamp()+make_interval(secs=>p.quiet))
    FROM plan p WHERE p.mode='leading'
    ON CONFLICT(entity_id,actor_id,attribute_type_id,state_key) DO UPDATE SET value=EXCLUDED.value,updated_at=now()
    WHERE (entity_actor_attribute.value->>'quiet_until')::timestamptz<=statement_timestamp()
    RETURNING actor_id,state_key
), pending AS (
    INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
    SELECT p.recipient,p.recipient,p.type_id,p.state_key,
           jsonb_build_object('pending_outbox_id',p.outbox_id,'first_pending_at',statement_timestamp(),
               'quiet_until',statement_timestamp()+make_interval(secs=>p.quiet))
    FROM plan p WHERE p.mode='digest'
    ON CONFLICT(entity_id,actor_id,attribute_type_id,state_key) DO UPDATE SET
        value=jsonb_set(entity_actor_attribute.value,'{quiet_until}',to_jsonb(LEAST(
            (EXCLUDED.value->>'quiet_until')::timestamptz,
            (entity_actor_attribute.value->>'first_pending_at')::timestamptz+make_interval(secs=>(
                SELECT p.max FROM plan p WHERE p.recipient=EXCLUDED.actor_id AND p.state_key=EXCLUDED.state_key
            ))))),
        updated_at=now()
)
SELECT p.position FROM plan p JOIN armed a ON a.actor_id=p.recipient AND a.state_key=p.state_key`

func TestNotificationWindowsMatchTheScheduleStatement(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	core, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core})
	var debounce uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM attribute_type WHERE namespace='core' AND name='notification_debounce'`).Scan(&debounce))
	purpose := uuid.New()
	for _, c := range []struct {
		name, mode, prior string
		quiet, max        int32
		exact             bool
	}{
		{"leading opens an absent window", "leading", "", 60, 0, true},
		{"leading keeps a quiet window", "leading", `jsonb_build_object('last_sent_at',now(),'quiet_until',now()+interval '1 hour')`, 60, 0, true},
		{"leading reopens a passed window", "leading", `jsonb_build_object('last_sent_at',now()-interval '2 hours','quiet_until',now()-interval '1 hour')`, 60, 0, true},
		{"digest starts an absent window", "digest", "", 120, 600, true},
		{"digest stops at its first pending time plus the maximum", "digest",
			`jsonb_build_object('pending_outbox_id',3,'first_pending_at',now()-interval '599.5 seconds','quiet_until',now())`, 120, 600, true},
		{"digest moves a recent window", "digest",
			`jsonb_build_object('pending_outbox_id',3,'first_pending_at',now()-interval '10 seconds','quiet_until',now()+interval '1 second')`, 120, 3600, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			key := "test_purpose/email"
			if c.mode == "digest" {
				key += "/digest"
			}
			replaced, adapter := scheduleFixture(t, pool, debounce, key, c.prior)
			plan, err := json.Marshal([]map[string]any{{"recipient": replaced, "state_key": key, "mode": c.mode, "position": 0,
				"outbox_id": 7, "quiet": c.quiet, "max": c.max}})
			require.NoError(t, err)
			rows, err := pool.Query(ctx, replacedScheduleNotificationWindows, plan)
			require.NoError(t, err)
			armed, err := pgx.CollectRows(rows, pgx.RowTo[int])
			require.NoError(t, err)
			ready, err := writeValue(ctx, store, func(ctx context.Context, bound *BoundStore) ([]bool, error) {
				return bound.scheduleNotifications(ctx, 7, []notificationTarget{{
					row: sqlc.NotificationRecipientDecisionsRow{RecipientID: adapter, PurposeID: purpose, Purpose: "test_purpose"}, channel: "email",
				}}, map[uuid.UUID]notificationPurposePlan{purpose: {Debounce: app.NotificationTimings{"email": {Mode: c.mode, Quiet: c.quiet, Max: c.max}}}})
			})
			require.NoError(t, err)
			require.Equal(t, slices.Contains(armed, 0), ready[0])
			want, got := debounceWindow(t, pool, debounce, replaced, key), debounceWindow(t, pool, debounce, adapter, key)
			requireSameWindow(t, pool, want, got, c.exact)
		})
	}
}

func scheduleFixture(t *testing.T, pool *pgxpool.Pool, debounce uuid.UUID, key, prior string) (uuid.UUID, uuid.UUID) {
	replaced, _ := modelUser(t, pool)
	adapter, _ := modelUser(t, pool)
	if prior != "" {
		_, err := pool.Exec(t.Context(), `WITH v AS (SELECT `+prior+` AS value)
INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
SELECT r,r,$2,$3,v.value FROM v CROSS JOIN unnest($1::uuid[]) r`, []uuid.UUID{replaced, adapter}, debounce, key)
		require.NoError(t, err)
	}
	return replaced, adapter
}

func debounceWindow(t *testing.T, pool *pgxpool.Pool, debounce, recipient uuid.UUID, key string) map[string]json.RawMessage {
	var raw []byte
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT value FROM entity_actor_attribute
WHERE entity_id=$1 AND actor_id=$1 AND attribute_type_id=$2 AND state_key=$3`, recipient, debounce, key).Scan(&raw))
	var window map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &window))
	return window
}

// requireSameWindow compares two windows written at different statement times: the same keys, the same other values, each
// time written as PostgreSQL writes it, and the same distance between any two of its times (exact unless one is the time
// of writing and the other a stored one).
func requireSameWindow(t *testing.T, pool *pgxpool.Pool, want, got map[string]json.RawMessage, exact bool) {
	t.Helper()
	times := func(window map[string]json.RawMessage) map[string]time.Time {
		out := map[string]time.Time{}
		for key, raw := range window {
			at, err := windowTime(raw)
			if key == "pending_outbox_id" || at == nil {
				continue
			}
			require.NoError(t, err)
			var rendered string
			require.NoError(t, pool.QueryRow(t.Context(), `SELECT to_jsonb(($1::jsonb#>>'{}')::timestamptz)::text`, string(raw)).Scan(&rendered))
			require.Equal(t, rendered, string(raw), "%s is written as PostgreSQL writes a timestamptz", key)
			out[key] = *at
		}
		return out
	}
	require.ElementsMatch(t, slices.Collect(maps.Keys(want)), slices.Collect(maps.Keys(got)))
	wantTimes, gotTimes := times(want), times(got)
	for key := range want {
		if _, timed := wantTimes[key]; !timed {
			require.JSONEq(t, string(want[key]), string(got[key]), key)
		}
	}
	for a := range wantTimes {
		for b := range wantTimes {
			distance := wantTimes[a].Sub(wantTimes[b]) - gotTimes[a].Sub(gotTimes[b])
			if exact {
				require.Zero(t, distance, "%s - %s", a, b)
			} else {
				require.Less(t, distance.Abs(), 5*time.Second, "%s - %s", a, b)
			}
		}
	}
}

func TestFileRepairPagesMatchTheBuiltObjectRead(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	actor, _ := modelUser(t, pool)
	_, _ = modelUser(t, pool)
	core, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core})
	_, err = pool.Exec(ctx, `UPDATE profile SET description=NULL,tagline='a "quoted" \\ tagline' WHERE entity_id=$1`, actor)
	require.NoError(t, err)
	read := 0
	for _, carrier := range fileref.StorageCarriers() {
		plan := repairPlan(carrier)
		rows, err := readValue(ctx, store, func(ctx context.Context, bound *BoundStore) ([]fileRepairRow, error) {
			return plan.page(ctx, bound, fileRepairCursor{})
		})
		require.NoError(t, err, carrier.Table)
		// The replaced read built each row's carrier columns into one object.
		objects := make([]string, 0, len(carrier.Columns))
		for _, name := range carrier.Columns {
			objects = append(objects, fmt.Sprintf("'%s',c.%s::text", name, name))
		}
		order := plan.keyColumn
		if carrier.Table == "entity_attribute" {
			order += "," + plan.secondaryColumn
		}
		built, err := pool.Query(ctx, "SELECT jsonb_build_object("+strings.Join(objects, ",")+") FROM "+carrier.Table+" c"+plan.joinSQL+
			" ORDER BY "+order+" LIMIT 100")
		require.NoError(t, err, carrier.Table)
		want := []map[string]*string{}
		for built.Next() {
			var values map[string]*string
			require.NoError(t, built.Scan(&values))
			want = append(want, values)
		}
		require.NoError(t, built.Err())
		got := make([]map[string]*string, len(rows))
		for i, row := range rows {
			got[i] = row.values
		}
		require.Equal(t, want, got, carrier.Table)
		read += len(rows)
	}
	require.NotZero(t, read, "the fixture holds carrier rows")
}

func TestStoredJSONRewriteRetriesOnlyAfterACommittedChange(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	actor, _ := modelUser(t, pool)
	room := uuid.New()
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	_, err := pool.Exec(ctx, `INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value)
SELECT $1,$1,id,$2,'{"tags":{"m.favourite":{}}}' FROM attribute_type WHERE namespace='native' AND kind='actor_state' AND name='room_tags'`,
		actor, room.String())
	require.NoError(t, err)
	tags := func() string {
		var value string
		require.NoError(t, pool.QueryRow(ctx, `SELECT value::text FROM entity_actor_attribute WHERE entity_id=$1 AND state_key=$2`,
			actor, room.String()).Scan(&value))
		return value
	}
	reads := 0
	require.NoError(t, writeOnly(ctx, store, func(ctx context.Context, b *BoundStore) error {
		_, err := rewriteStoredJSONRow(ctx, func(ctx context.Context) ([]byte, error) {
			value, err := b.q.MatrixMemberRoomTags(ctx, sqlc.MatrixMemberRoomTagsParams{Member: actor, Room: room})
			if reads++; reads == 1 { // another writer commits between this read and the write
				_, concurrent := pool.Exec(ctx, `UPDATE entity_actor_attribute SET value='{"tags":{"m.favourite":{},"u.work":{}}}'
WHERE entity_id=$1 AND state_key=$2`, actor, room.String())
				require.NoError(t, concurrent)
			}
			return value, err
		}, func(value map[string]json.RawMessage) (bool, error) {
			value["read"] = json.RawMessage("true")
			return true, nil
		}, func(ctx context.Context, observed, next []byte) (int64, error) {
			return b.q.ReplaceMatrixMemberRoomTags(ctx, sqlc.ReplaceMatrixMemberRoomTagsParams{Member: actor, Room: room, Observed: observed, Value: next})
		})
		return err
	}))
	require.Equal(t, 2, reads, "the write missed the changed value once and was read again")
	require.JSONEq(t, `{"read":true,"tags":{"m.favourite":{},"u.work":{}}}`, tags(), "the edit applies over the concurrent change")

	err = writeOnly(ctx, store, func(ctx context.Context, b *BoundStore) error {
		_, err := rewriteStoredJSONRow(ctx, func(ctx context.Context) ([]byte, error) {
			return b.q.MatrixMemberRoomTags(ctx, sqlc.MatrixMemberRoomTagsParams{Member: actor, Room: room})
		}, func(map[string]json.RawMessage) (bool, error) { return true, nil },
			func(context.Context, []byte, []byte) (int64, error) { return 0, nil })
		return err
	})
	require.ErrorIs(t, err, domain.ErrConflict, "a write that misses an unchanged value fails instead of looping")
}

// TestRewrittenStatementsPlanAsKeyedReads runs, once and with absent keys, rewritten statements that no other test of this
// package reaches, so the plan guard checks their executed and generic plans. The erasure reads (ReadActorMessageBodies,
// FrozenActorFactPayloads, DropErasedActorNotifications) keep develop's filters, which the guard cannot prove as keys.
func TestRewrittenStatementsPlanAsKeyedReads(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	user, _ := modelUser(t, pool)
	core, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core})
	absent, now, rollback := uuid.New(), time.Now(), errors.New("rolled back")
	refs, object := [][]byte{[]byte(`["` + absent.String() + `"]`)}, [][]byte{[]byte(`{}`)}
	err = writeOnly(ctx, store, func(ctx context.Context, b *BoundStore) error {
		q := b.q
		require.NoError(t, q.SeedInvitationLanguage(ctx, sqlc.SeedInvitationLanguageParams{Actor: user, Author: core,
			Value: []byte(`{"language":"nl","language_offer_answered":true}`)}))
		_, err := q.DueNativeCallLeaves(ctx, sqlc.DueNativeCallLeavesParams{KindName: delayedCallKind, NowUnix: []byte("0")})
		require.NoError(t, err)
		_, err = q.ChatMessageSender(ctx, absent)
		require.ErrorIs(t, err, pgx.ErrNoRows)
		_, err = q.RemoveChatNotificationRows(ctx, sqlc.RemoveChatNotificationRowsParams{MessageID: absent,
			SourceKinds: []string{"absent"}, SenderRefs: refs[0]})
		require.NoError(t, err)
		_, err = q.FileContentMetadata(ctx, absent)
		require.ErrorIs(t, err, pgx.ErrNoRows)
		_, err = q.SetImageAspectRatio(ctx, sqlc.SetImageAspectRatioParams{File: absent, Observed: object[0], Metadata: object[0]})
		require.NoError(t, err)
		require.NoError(t, q.ReorderWriteChoices(ctx, sqlc.ReorderWriteChoicesParams{SetID: absent, Ids: []uuid.UUID{absent}}))
		_, err = q.WriteChoiceSettings(ctx, sqlc.WriteChoiceSettingsParams{SetID: absent, Ids: []uuid.UUID{absent}})
		require.NoError(t, err)
		_, err = q.SetWriteChoiceSettings(ctx, sqlc.SetWriteChoiceSettingsParams{Ids: []uuid.UUID{absent}, Observed: object, Next: object})
		require.NoError(t, err)
		_, err = q.RemoveFrozenActorFacts(ctx, sqlc.RemoveFrozenActorFactsParams{
			OutboxIds: []int64{0}, OutboxObserved: object, OutboxNext: object,
			FeedRows: []int64{0}, FeedCreated: []time.Time{now}, FeedObserved: object, FeedNext: object,
			InboxIds: []uuid.UUID{absent}, InboxCreated: []time.Time{now}, InboxObserved: object, InboxNext: object,
		})
		require.NoError(t, err)
		return rollback
	})
	require.ErrorIs(t, err, rollback)
}
