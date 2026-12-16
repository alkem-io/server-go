package main

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	natsadapter "github.com/alkem-io/server-go/internal/adapter/nats"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	searchadapter "github.com/alkem-io/server-go/internal/adapter/search"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/search"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func TestExplorerSearchRebuildAndSpaceChangesThroughOutbox(t *testing.T) {
	// Serial: starts its own service containers.
	f := newProducerFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	ctx = app.WithActor(ctx, app.ActorContext{Requester: f.svc.CoreServiceActor, Effective: f.svc.CoreServiceActor})
	endpoint := config.IntegrationElasticsearchURL()
	require.NotEmpty(t, endpoint, "ELASTICSEARCH_URL required")
	prefix := "explorer-rebuild-" + uuid.NewString()
	index := newSearchIndex(t, endpoint, prefix)
	current, err := index.ServesCurrent(ctx)
	require.NoError(t, err)
	require.True(t, current, "the fresh alias points to an empty v2")
	alias := "/_alias/" + prefix + "-entities"
	prior := prefix + "-entities-v1"
	index.raw(ctx, http.MethodDelete, alias)
	index.rawIndex(ctx, http.MethodPut, prior, "")
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		index.rawIndex(cleanup, http.MethodDelete, prior, "")
	})
	require.NoError(t, index.EnsureReadAlias(ctx))
	current, err = index.ServesCurrent(ctx)
	require.NoError(t, err)
	require.False(t, current, "an upgrade keeps its v1 target until the pass succeeds")
	f.svc.Search.Index = index.Index
	var target uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'explorer-target','ExplorerRebuildWitness',
 '{"allow_subspaces":true,"allow_callouts":true,"parent_rights_policy":"inherit","visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, f.outsider).Scan(&target))
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'resource-admin')`, f.admin)
	require.NoError(t, err)

	outbox := explorerSearchOutbox(t, ctx, f.store, pgscope.New(f.pool), index.Index)
	broker := testBroker(t, runtimeStartupNATS(t))
	require.NoError(t, serveWithOutbox(ctx, f.store, outbox, broker, zap.NewNop(), func(ctx context.Context) error {
		go runSearchMaintenance(ctx, f.store, outbox.search, zap.NewNop())
		awaitSearchIDs(t, ctx, index.Index, "ExplorerRebuildWitness", target)
		assertExplorerSearchHit(t, f, target)

		child := createExplorerSearchSpace(t, f)
		awaitSearchIDs(t, ctx, index.Index, "ExplorerCreationWitness", child)
		updateExplorerSearchSpace(t, f, child)
		awaitSearchIDs(t, ctx, index.Index, "ExplorerUpdatedWitness", child)
		awaitSearchIDs(t, ctx, index.Index, "ExplorerCreationWitness")
		updateExplorerSearchPurpose(t, f, child, "PurposeReasonWitness", "PurposePeopleWitness")
		awaitSearchIDs(t, ctx, index.Index, "PurposeReasonWitness", child)
		awaitSearchIDs(t, ctx, index.Index, "PurposePeopleWitness", child)
		updateExplorerSearchPurpose(t, f, child, "", "")
		awaitSearchIDs(t, ctx, index.Index, "PurposeReasonWitness")
		awaitSearchIDs(t, ctx, index.Index, "PurposePeopleWitness")
		moveExplorerSearchSpace(t, ctx, f, index.Index, child, target)
		exerciseRetiredSpaceReconcile(t, ctx, f, index)
		return nil
	}))
}

func assertExplorerSearchHit(t *testing.T, f *producerFixture, target uuid.UUID) {
	t.Helper()
	answer := f.do(t, f.admin, `query($input:SearchInput!) { search(input:$input) { category hits { node { id } } } }`,
		map[string]any{"input": map[string]any{"terms": []string{"ExplorerRebuildWitness"}, "categories": []string{"SPACES"}}})
	require.Empty(t, answer.Errors)
	require.Contains(t, string(answer.Data), target.String(), "Explorer sees the pre-existing space after the empty-index rebuild")
}

func updateExplorerSearchSpace(t *testing.T, f *producerFixture, child uuid.UUID) {
	t.Helper()
	answer := f.do(t, f.admin, `mutation($id:UUID!){updateSpace(id:$id,about:{displayName:"ExplorerUpdatedWitness"}){id}}`,
		map[string]any{"id": child})
	require.Empty(t, answer.Errors)
}

func updateExplorerSearchPurpose(t *testing.T, f *producerFixture, id uuid.UUID, why, who string) {
	t.Helper()
	answer := f.do(t, f.admin, `mutation($id:UUID!,$purpose:JSON!){updateSpace(id:$id,
		about:{facets:[{namespace:"core",name:"purpose",value:$purpose}]}){id}}`,
		map[string]any{"id": id, "purpose": map[string]string{"why": why, "who": who}})
	require.Empty(t, answer.Errors)
}

func moveExplorerSearchSpace(t *testing.T, ctx context.Context, f *producerFixture, index *searchadapter.Index, child, target uuid.UUID) {
	t.Helper()
	answer := f.do(t, f.admin, `mutation($id:UUID!,$parent:UUID!){moveSpace(id:$id,parent:$parent){id}}`,
		map[string]any{"id": child, "parent": target})
	require.Empty(t, answer.Errors)
	require.Eventually(t, func() bool {
		keys, err := index.Stored(ctx, []uuid.UUID{child})
		return err == nil && slices.Contains(keys[child].Ancestors, target) && !slices.Contains(keys[child].Ancestors, f.space)
	}, 8*time.Second, 100*time.Millisecond)
}

func exerciseRetiredSpaceReconcile(t *testing.T, ctx context.Context, f *producerFixture, index *searchIndex) {
	t.Helper()
	// A stale hit and its retirement fact exercise the real consumer with no live database row.
	id := uuid.New()
	index.put(t, searchadapter.Document{ID: id, EntityType: "space", Kind: "space", DisplayName: "ExplorerRetiredWitness"})
	awaitSearchIDs(t, ctx, index.Index, "ExplorerRetiredWitness", id)
	require.NoError(t, f.store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		return app.EntityChanged(ctx, tx, id)
	}))
	awaitSearchIDs(t, ctx, index.Index, "ExplorerRetiredWitness")
}

func createExplorerSearchSpace(t *testing.T, f *producerFixture) uuid.UUID {
	t.Helper()
	answer := f.do(t, f.admin, `mutation($input:CreateSpaceInput!){createSpace(input:$input){node{id}}}`, map[string]any{"input": map[string]any{
		"parent":    f.space,
		"blueprint": json.RawMessage(`{"v":1,"root":"s","nodes":[{"key":"s","parent":null,"type":"space","profile":{"display_name":"ExplorerCreationWitness"}}]}`),
	}})
	require.Empty(t, answer.Errors)
	var data struct {
		CreateSpace struct{ Node struct{ ID uuid.UUID } }
	}
	require.NoError(t, json.Unmarshal(answer.Data, &data))
	require.NotEqual(t, uuid.Nil, data.CreateSpace.Node.ID)
	return data.CreateSpace.Node.ID
}

func explorerSearchOutbox(t *testing.T, ctx context.Context, store *postgres.Store, db *pgscope.Source, index *searchadapter.Index) coreOutbox {
	t.Helper()
	registry, err := postgres.LoadRegistry(ctx, db, kind.GeneratedMirror(), consumers.Core(ctx, t, store))
	require.NoError(t, err)
	bindings := slices.DeleteFunc(registry.Bindings, func(b kind.Binding) bool {
		return b.Capability != search.ProjectionCapability && b.Capability != search.ReindexCapability
	})
	declarations, err := store.SearchDeclarations(ctx)
	require.NoError(t, err)
	worker := search.New(search.Deps{Index: index, Store: store, Declarations: declarations,
		QueueBackfill: func(ctx context.Context) error { return enqueueSearchReindex(ctx, store) }})
	return coreOutbox{bindings: bindings, deadLetters: store, backoff: []time.Duration{time.Second}, search: worker,
		handlers: map[string]app.ConsumerHandler{search.ReindexCapability: worker}}
}

func awaitSearchIDs(t *testing.T, ctx context.Context, index *searchadapter.Index, term string, want ...uuid.UUID) {
	t.Helper()
	criteria := app.SearchCriteria{Terms: []string{strings.ToLower(term)},
		Tuples: []app.SearchTuple{{EntityType: "space", Position: "any"}}}
	require.Eventually(t, func() bool {
		ranks, err := index.Rank(ctx, criteria)
		if err != nil || len(ranks) != len(want) {
			return false
		}
		for _, rank := range ranks {
			if !slices.Contains(want, rank.ID) {
				return false
			}
		}
		return true
	}, 8*time.Second, 100*time.Millisecond, "search term %s", term)
}

func TestSearchProjectionWindowSQLSends(t *testing.T) {
	// Serial: starts its own service containers.
	f := newProducerFixture(t)
	ctx := f.as(f.svc.CoreServiceActor)
	cfg := f.pool.Config().Copy()
	cfg.ConnConfig.Tracer = postgres.SQLTracer{}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store := postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	_, err = store.SearchEntities(ctx, nil) // Warm the connection before counting SQL for any fact.
	require.NoError(t, err)
	declarations, err := f.store.SearchDeclarations(ctx)
	require.NoError(t, err)
	endpoint := config.IntegrationElasticsearchURL()
	require.NotEmpty(t, endpoint, "ELASTICSEARCH_URL required")
	index := newSearchIndex(t, endpoint, "search-window-"+uuid.NewString())
	worker := search.New(search.Deps{Index: index.Index, Store: store, Declarations: declarations})
	// This fixture has its own outbox sequence. JetStream deduplicates those IDs across the entire stream.
	url := runtimeStartupNATS(t)
	broker := testBroker(t, url)
	conn, err := natsgo.Connect(url)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	js, err := jetstream.New(conn)
	require.NoError(t, err)

	for _, test := range []struct{ subjects, facts int }{{1, 1}, {12, 1}, {12, 6}} {
		targets := make([]uuid.UUID, test.subjects)
		for i := range targets {
			name := "window-" + uuid.NewString()
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_user_graph($1,$2,'A','User','Current name')->>'user_id')::uuid`,
				name, name+"@test.invalid").Scan(&targets[i]))
			index.put(t, searchadapter.Document{ID: targets[i], EntityType: "user", Kind: "user", DisplayName: "Stale name",
				Ancestors: []uuid.UUID{entity.PlatformID}})
		}
		assertSearchWindowSQLSends(t, ctx, f.store, store, worker, broker, js, index, targets, test.facts)
	}
}

func assertSearchWindowSQLSends(t *testing.T, ctx context.Context, producer, store *postgres.Store, worker *search.Service,
	broker *natsadapter.Client, js jetstream.JetStream, index *searchIndex, targets []uuid.UUID, facts int,
) {
	t.Helper()
	capability := "search-window-" + uuid.NewString()
	binding := kind.Binding{Kind: app.EntityChangedKind, Capability: capability, DeliverNew: true}
	consumer, err := broker.Consumer(ctx, capability, []kind.Binding{binding}, nil, store, []time.Duration{time.Second},
		natsadapter.ConsumerOptions{Coalescing: &natsadapter.Coalescing{Keys: search.Keys, Reconcile: worker.Reconcile, Window: 250 * time.Millisecond}})
	require.NoError(t, err)
	durable, err := js.Consumer(ctx, natsadapter.StreamName, capability)
	require.NoError(t, err)
	defer func() { require.NoError(t, js.DeleteConsumer(ctx, natsadapter.StreamName, capability)) }()
	for chunk := range slices.Chunk(targets, len(targets)/facts) {
		require.NoError(t, producer.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
			return app.EntityChanged(ctx, tx, chunk[0], chunk[1:]...)
		}))
	}
	sent, err := producer.PublishBatch(ctx, int32(facts), broker.Publish) // #nosec G115 -- fixtures use at most six facts.
	require.NoError(t, err)
	require.Equal(t, facts, sent)
	stats := &app.SQLStats{}
	run, stop := context.WithCancel(app.WithSQLStats(ctx, stats))
	done := make(chan error, 1)
	go func() { done <- consumer.Run(run) }()
	defer func() {
		stop()
		require.ErrorIs(t, <-done, context.Canceled)
	}()
	require.Eventually(t, func() bool {
		info, err := durable.Info(ctx)
		return err == nil && info.NumPending == 0 && info.NumAckPending == 0
	}, 5*time.Second, 10*time.Millisecond)
	info, err := durable.Info(ctx)
	require.NoError(t, err)
	require.EqualValues(t, facts, info.AckFloor.Consumer, "the broker accepted and acknowledged every fact on its first delivery")
	queries, _ := stats.Snapshot()
	t.Logf("%d facts, %d subjects: %d reads and %d transaction controls", facts, len(targets), queries, stats.Controls())
	require.Equal(t, 3, queries, "one attempt lookup and one bound search spine read")
	require.Equal(t, 2, stats.Controls())
	index.raw(ctx, "POST", "/_refresh")
	criteria := app.SearchCriteria{Terms: []string{"current"}, Tuples: []app.SearchTuple{{EntityType: "user", Position: "any"}}}
	ranks, err := index.Rank(ctx, criteria)
	require.NoError(t, err)
	for _, id := range targets {
		require.True(t, slices.ContainsFunc(ranks, func(rank app.SearchRank) bool { return rank.ID == id }))
	}
}
