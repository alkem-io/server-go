package postgres

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

type presencePlanNode struct {
	Relation string             `json:"Relation Name"`
	Index    string             `json:"Index Name"`
	Cond     string             `json:"Index Cond"`
	Removed  float64            `json:"Rows Removed by Filter"`
	Plans    []presencePlanNode `json:"Plans"`
}

// A presence read keeps each peer's sync deliveries of the last few minutes. However many older deliveries a peer
// has, it visits only the live ones (C5): the per-actor index carries their last use. The classic sync's room facts,
// the sliding presence extension and GET presence status all read presence through this statement.
func TestPeerPresenceReadsOnlyLiveDeliveries(t *testing.T) {
	policy := config.DefaultCorePolicy()
	pool, _, purpose := matrixDeliveryFixture(t, policy)
	ctx := t.Context()
	store := registeredStore(t, pgscope.New(pool)).WithNativeRoster(ReadNativeRosterHolders)
	viewer, _ := modelUser(t, pool)
	live, _ := modelUser(t, pool)
	stale, _ := modelUser(t, pool)
	others := make([]uuid.UUID, 8)
	for i := range others {
		others[i], _ = modelUser(t, pool)
	}
	wakeConversationRoom(t, pool, viewer, live, stale)
	deliveries := func(actors []uuid.UUID, count int, age time.Duration) {
		t.Helper()
		_, err := pool.Exec(ctx, `INSERT INTO entity_actor_attribute(entity_id,actor_id,attribute_type_id,state_key,value,updated_at)
 SELECT a,a,$1,gen_random_uuid()::text,'{"presence":"online"}',now()-make_interval(secs=>$4)
 FROM unnest($2::uuid[]) a CROSS JOIN generate_series(1,$3)`, purpose, actors, count, age.Seconds())
		require.NoError(t, err)
	}
	deliveries([]uuid.UUID{live, stale}, 400, 24*time.Hour) // a week of page loads, long dead
	deliveries([]uuid.UUID{live}, 1, 0)
	deliveries(others, 50, 0) // other actors' live devices
	_, err := pool.Exec(ctx, `ANALYZE entity_actor_attribute`)
	require.NoError(t, err)

	wait := 30 * time.Second // the long poll, MATRIX_SYNC_MAX_WAIT
	peers := []uuid.UUID{viewer, live, stale}
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
			return err
		}
		var raw []byte
		if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+sqlc.NativeMatrixPeerPresence, peers,
			presenceActivity(policy.Matrix.Session.DeviceIdle, wait), policy.Matrix.Session.DeviceIdle.Seconds()).Scan(&raw); err != nil {
			return err
		}
		var plans []struct{ Plan presencePlanNode }
		require.NoError(t, json.Unmarshal(raw, &plans))
		var scans []presencePlanNode
		var walk func(presencePlanNode)
		walk = func(n presencePlanNode) {
			if n.Relation == "entity_actor_attribute" && strings.Contains(n.Cond+n.Index, "updated_at") || n.Index == "idx_eaa_actor" {
				scans = append(scans, n)
			}
			for _, kid := range n.Plans {
				walk(kid)
			}
		}
		walk(plans[0].Plan)
		require.NotEmpty(t, scans, "the deliveries are read through an index")
		for _, scan := range scans {
			if strings.Contains(scan.Cond, "updated_at") {
				require.Equal(t, "idx_eaa_actor", scan.Index)
				require.Zero(t, scan.Removed, "no dead delivery is visited")
				return nil
			}
		}
		t.Fatalf("no delivery scan bounds the last use in its index condition")
		return nil
	}))

	online := func(states []app.MatrixPresence) map[uuid.UUID]string {
		out := make(map[uuid.UUID]string, len(states))
		for _, state := range states {
			out[state.Actor] = state.Mode
		}
		return out
	}
	viewerCtx := app.WithMessageIdentity(app.WithActor(ctx, app.ActorContext{Requester: viewer, Effective: viewer}),
		app.MessageIdentity{DeviceID: "presence-index", Transport: app.MessageTransportMatrix, Authority: app.MessageAuthorityPlatformSession})
	// GET presence status and the sliding presence extension.
	direct, err := store.ReadMatrixPresence(viewerCtx, []uuid.UUID{live, stale}, wait)
	require.NoError(t, err)
	require.Equal(t, map[uuid.UUID]string{live: "online", stale: "offline"}, online(direct))
	// The classic sync's room facts.
	page, err := store.ReadConversationSync(viewerCtx, app.ConversationSyncRead{ConversationRooms: []uuid.UUID{}, Roster: true,
		PresenceWait: wait})
	require.NoError(t, err)
	require.NotNil(t, page.RoomFacts)
	modes := online(page.RoomFacts.Presence)
	require.Equal(t, "online", modes[live])
	require.Equal(t, "offline", modes[stale])
}
