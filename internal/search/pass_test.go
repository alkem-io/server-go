package search

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestSearchPassHealsTheIndex(t *testing.T) {
	es := newFakeElastic(t)
	ids := make([]uuid.UUID, 0, 7)
	store := newFakeStore()
	for i := range 7 {
		id := uuid.New()
		ids = append(ids, id)
		store.rows[id] = node(id, "post", "Callout", inSpace, platform)
		if i > 0 {
			es.docs[id.String()] = map[string]any{"display_name": "Callout"}
		}
	}
	missing, altered, ghost := ids[0], ids[1], uuid.New()
	es.docs[altered.String()] = map[string]any{"display_name": "Stale"}
	es.docs[ghost.String()] = map[string]any{"display_name": "Gone"}
	template := uuid.New()
	store.rows[template] = node(template, "post", "Template", inSpace, platform)
	templateRow := store.rows[template]
	templateRow.Authoring = true
	store.rows[template] = templateRow
	s := newTestService(t, store, es.server.URL)
	command := app.OutboxMessage{Kind: app.SearchReindexKind}
	require.NoError(t, s.Handle(t.Context(), command))
	want := make([]string, len(ids))
	for i, id := range ids {
		want[i] = id.String()
	}
	require.ElementsMatch(t, want, es.ids(), "afterwards the index ids equal the indexable ids")
	require.Equal(t, "Callout", es.docs[altered.String()]["display_name"], "the altered entry is corrected")
	require.Contains(t, es.ids(), missing.String(), "the missing entry is restored")
	var phases []string
	for _, r := range es.log() {
		if strings.Contains(r, "/_bulk") {
			phases = append(phases, map[bool]string{true: "index", false: "delete"}[strings.Contains(r, `{"index"`)])
			require.False(t, strings.Contains(r, `{"index"`) && strings.Contains(r, `{"delete"`), "a batch never mixes the phases")
		}
	}
	require.Equal(t, []string{"index", "delete"}, phases)
	require.NoError(t, s.Handle(t.Context(), command), "redelivery is safe")
	require.ElementsMatch(t, want, es.ids())
	require.Equal(t, "Callout", es.docs[altered.String()]["display_name"])
}

func TestSearchInterruptedPassDeletesNothingThatExists(t *testing.T) {
	for _, interruption := range []string{"cancelled", "bulk failure"} {
		t.Run(interruption, func(t *testing.T) {
			es := newFakeElastic(t)
			es.alias = "test-entities-v1"
			store := newFakeStore()
			for range passBatch + 1 { // two batches in the first phase
				id := uuid.New()
				store.rows[id] = node(id, "post", "Callout", inSpace, platform)
				es.docs[id.String()] = map[string]any{}
			}
			bulks := 0
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			es.fail = func(path string) int {
				if !strings.HasSuffix(path, "/_bulk") {
					return 0
				}
				if bulks++; bulks > 1 {
					if interruption == "cancelled" {
						cancel()
						return 0
					}
					return 500
				}
				return 0
			}
			s := newTestService(t, store, es.server.URL)
			require.Error(t, s.Handle(ctx, app.OutboxMessage{Kind: app.SearchReindexKind}))
			es.mu.Lock()
			require.Equal(t, "test-entities-v1", es.alias, "an interrupted fill never publishes v2")
			es.mu.Unlock()
			for _, r := range es.log() {
				require.NotContains(t, r, `{"delete"`, "no entry of an existing entity is deleted")
			}
		})
	}
}

func TestSearchProjectionTargets(t *testing.T) {
	one, two := uuid.New(), uuid.New()
	targets, err := Keys(app.OutboxMessage{Kind: "space.created.v1", AggregateID: one})
	require.NoError(t, err)
	require.Equal(t, []app.ReconcileTarget{{ID: one, Subtree: true}}, targets)
	event := app.OutboxMessage{Kind: app.EntityChangedKind, AggregateID: one,
		Payload: []byte(`{"refs":{"subjects":["` + one.String() + `","` + two.String() + `"],"subtrees":["` + two.String() + `"]}}`)}
	targets, err = Keys(event)
	require.NoError(t, err)
	require.Equal(t, []app.ReconcileTarget{{ID: one}, {ID: two, Subtree: true}}, targets)
	event.Payload = []byte(`{"refs":{"subjects":["` + one.String() + `"],"subtrees":["` + two.String() + `"]}}`)
	_, err = Keys(event)
	require.ErrorContains(t, err, "missing from subjects")

	es := newFakeElastic(t)
	store := newFakeStore(node(one, "post", "Current text", inSpace, platform))
	s := newTestService(t, store, es.server.URL)
	var backfills int
	s.deps.QueueBackfill = func(context.Context) error {
		backfills++
		require.Empty(t, es.ids(), "backfill is queued before the first incremental write")
		return nil
	}
	outcomes, err := s.Reconcile(t.Context(), []app.ReconcileTarget{{ID: one}})
	require.NoError(t, err)
	require.Empty(t, outcomes)
	require.Equal(t, "Current text", es.docs[one.String()]["display_name"])
	require.Equal(t, 1, backfills)
	delete(store.rows, one)
	outcomes, err = s.Reconcile(t.Context(), []app.ReconcileTarget{{ID: one}})
	require.NoError(t, err)
	require.Empty(t, outcomes)
	require.Empty(t, es.ids())
}
