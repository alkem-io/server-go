package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	natsadapter "github.com/alkem-io/server-go/internal/adapter/nats"
	searchadapter "github.com/alkem-io/server-go/internal/adapter/search"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/search"
)

type searchDependencyFailure struct {
	name, statement, route, response string
	reindex, retired, empty, subtree bool
	reject                           uuid.UUID
	excludeType                      string
}

func TestSearchOutboxRetriesDependencyFailures(t *testing.T) {
	// Serial: starts its own service containers.
	f := newProducerFixture(t)
	ctx := f.as(f.svc.CoreServiceActor)
	brokerURL := runtimeStartupNATS(t)
	broker := testBroker(t, brokerURL)
	conn, err := natsgo.Connect(brokerURL)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	js, err := jetstream.New(conn)
	require.NoError(t, err)
	endpoint := config.IntegrationElasticsearchURL()
	require.NotEmpty(t, endpoint, "ELASTICSEARCH_URL required")

	for _, failure := range []searchDependencyFailure{
		{name: "projection mapping", route: "/_mapping"},
		{name: "empty index check", route: "/_count"},
		{name: "projection source", statement: "SearchSpineRows"},
		{name: "prior entry transport", route: "/_mget", excludeType: "user"},
		{name: "prior entry response", route: "/_mget", response: `{"docs":[{"error":{"type":"shard_failure"}}]}`, excludeType: "user"},
		{name: "moving subtree", statement: "SearchDescendantIDs", subtree: true},
		{name: "moving subtree hydration", route: "/_mget", statement: "SearchSpineRows", subtree: true, excludeType: "space"},
		{name: "retired subtree refresh", route: "/_refresh", response: `{"_shards":{"failed":1}}`, retired: true},
		{name: "retired subtree sweep", route: "/_delete_by_query", retired: true},
		{name: "bulk item rejection", route: "/_bulk", response: `{"items":[{"index":{"status":400,"error":{"type":"mapper_parsing_exception"}}}]}`, retired: false},
		{name: "rebuild mapping", route: "/_mapping", reindex: true},
		{name: "rebuild enumeration", statement: "SearchEntityIDsAfter", reindex: true},
		{name: "rebuild source", statement: "SearchSpineRows", reindex: true},
		{name: "rebuild sweep source", route: "/_search", statement: "SearchSpineRows", reindex: true},
		{name: "rebuild deletes", route: "/_bulk", reindex: true},
		{name: "empty index backfill enqueue", statement: "InsertOutbox", empty: true},
	} {
		t.Run(failure.name, func(t *testing.T) {
			assertSearchOutboxRetry(t, ctx, f, broker, js, endpoint, failure)
		})
	}
}

func assertSearchOutboxRetry(t *testing.T, ctx context.Context, f *producerFixture, broker *natsadapter.Client,
	js jetstream.JetStream, endpoint string, fault searchDependencyFailure,
) {
	t.Helper()
	prefix := "search-retry-" + uuid.NewString()
	index := newSearchIndex(t, endpoint, prefix)
	stale, target := uuid.New(), f.outsider
	switch {
	case fault.retired:
		target = stale
	case fault.subtree:
		target = f.space
	}
	declarations, err := f.store.SearchDeclarations(ctx)
	require.NoError(t, err)
	if fault.excludeType != "" {
		declarations.Types[fault.excludeType] = app.SearchTypeRule{Excluded: true}
		stale = target
	}
	if !fault.empty {
		index.put(t, searchadapter.Document{ID: stale, EntityType: "user", Kind: "user", DisplayName: "Stale"})
	}

	active := &atomic.Bool{}
	proxy := searchDependencyProxy(t, endpoint, index.Name(), fault, active, f.faults)
	faulty, err := searchadapter.New(searchadapter.Config{URL: proxy.URL, Prefix: prefix})
	require.NoError(t, err)
	worker := search.New(search.Deps{Index: faulty, Store: f.store, Declarations: declarations,
		QueueBackfill: func(ctx context.Context) error { return enqueueSearchReindex(ctx, f.store) }})
	eventKind, handler := app.EntityChangedKind, app.ConsumerHandler(nil)
	options := natsadapter.ConsumerOptions{Coalescing: &natsadapter.Coalescing{
		Keys: search.Keys, Reconcile: worker.Reconcile, Window: 250 * time.Millisecond,
	}}
	if fault.reindex {
		eventKind, handler, options = app.SearchReindexKind, worker, natsadapter.ConsumerOptions{}
	}
	binding := kind.Binding{Kind: eventKind, Capability: prefix, DeliverNew: true}
	consumer, err := broker.Consumer(ctx, prefix, []kind.Binding{binding}, handler, f.store, []time.Duration{time.Millisecond}, options)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, js.DeleteConsumer(ctx, natsadapter.StreamName, prefix)) })
	durable, err := js.Consumer(ctx, natsadapter.StreamName, prefix)
	require.NoError(t, err)
	require.NoError(t, f.store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		if fault.reindex {
			return tx.Enqueue(ctx, []kind.OutboxEvent{app.SearchReindexCommand(nil)})
		}
		if fault.subtree {
			return app.EntitySubtreesChanged(ctx, tx, target)
		}
		return app.EntityChanged(ctx, tx, target)
	}))
	sent, err := f.store.PublishBatch(ctx, 1, broker.Publish)
	require.NoError(t, err)
	require.Equal(t, 1, sent)

	active.Store(true)
	t.Cleanup(func() { f.faults.fail.Store(nil) })
	if fault.route == "" {
		f.faults.fail.Store(&fault.statement)
	}
	first := fetchSearchDelivery(t, durable)
	require.NoError(t, consumer.Deliver(ctx, first))
	f.faults.fail.Store(nil)
	active.Store(false)
	info, err := durable.Info(ctx)
	require.NoError(t, err)
	require.Zero(t, info.AckFloor.Consumer, "the failed reconciliation has no acknowledgement")
	if !fault.empty {
		keys, err := index.Stored(ctx, []uuid.UUID{stale})
		require.NoError(t, err)
		require.Contains(t, keys, stale, "an incomplete reconcile preserves the old entry")
	}

	second := fetchSearchDelivery(t, durable)
	meta, err := second.Metadata()
	require.NoError(t, err)
	require.EqualValues(t, 2, meta.NumDelivered)
	require.NoError(t, consumer.Deliver(ctx, second))
	info, err = durable.Info(ctx)
	require.NoError(t, err)
	require.Zero(t, info.NumAckPending, "the recovered delivery is acknowledged")
	keys, err := index.Stored(ctx, []uuid.UUID{target, stale})
	require.NoError(t, err)
	require.Equal(t, !fault.retired && fault.excludeType == "", len(keys) > 0)
	if fault.reindex {
		require.NotContains(t, keys, stale, "replay completes the sweep")
	}
	if !fault.retired && fault.excludeType == "" {
		require.Contains(t, keys, target, "replay indexes current database state")
	}
}

func fetchSearchDelivery(t *testing.T, durable jetstream.Consumer) jetstream.Msg {
	t.Helper()
	batch, err := durable.Fetch(1, jetstream.FetchMaxWait(3*time.Second))
	require.NoError(t, err)
	for msg := range batch.Messages() {
		return msg
	}
	t.Fatalf("no search delivery: %v", batch.Error())
	return nil
}

func TestSearchOutboxRepairsPartialMoveBack(t *testing.T) {
	// Serial: starts its own service containers.
	f := newProducerFixture(t)
	ctx := f.as(f.svc.CoreServiceActor)
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'resource-admin')`, f.admin)
	require.NoError(t, err)
	var target, root uuid.UUID
	for _, space := range []struct {
		id     *uuid.UUID
		parent uuid.UUID
		name   string
	}{{&target, entity.PlatformID, "search-target"}, {&root, f.space, "search-root"}} {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,$2,$2,
 '{"allow_subspaces":true,"allow_callouts":true,"parent_rights_policy":"inherit","visibility":"active"}',
 CASE WHEN $1=platform_id() THEN (SELECT id FROM entity WHERE parent_id=$3 AND entity_type='account') END,$3,
 p_creator_roles=>($1=platform_id()))`,
			space.parent, space.name, f.outsider).Scan(space.id))
	}
	var rejected, sibling uuid.UUID
	for _, child := range []*uuid.UUID{&rejected, &sibling} {
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'Indexed child',p_created_by=>$2),'text') RETURNING id`,
			root, f.outsider).Scan(child))
	}

	prefix := "search-move-" + uuid.NewString()
	endpoint := config.IntegrationElasticsearchURL()
	require.NotEmpty(t, endpoint, "ELASTICSEARCH_URL required")
	index := newSearchIndex(t, endpoint, prefix)
	index.put(t, index.entry(t, ctx, f.store, root, "Search root", "space", ""),
		index.entry(t, ctx, f.store, rejected, "Rejected child", "text", "callout"),
		index.entry(t, ctx, f.store, sibling, "Written sibling", "text", "callout"))
	active := &atomic.Bool{}
	proxy := searchDependencyProxy(t, endpoint, index.Name(), searchDependencyFailure{route: "/_bulk", reject: rejected}, active, f.faults)
	faulty, err := searchadapter.New(searchadapter.Config{URL: proxy.URL, Prefix: prefix})
	require.NoError(t, err)
	declarations, err := f.store.SearchDeclarations(ctx)
	require.NoError(t, err)
	worker := search.New(search.Deps{Index: faulty, Store: f.store, Declarations: declarations})

	brokerURL := runtimeStartupNATS(t)
	broker := testBroker(t, brokerURL)
	connection, err := natsgo.Connect(brokerURL)
	require.NoError(t, err)
	t.Cleanup(connection.Close)
	js, err := jetstream.New(connection)
	require.NoError(t, err)
	binding := kind.Binding{Kind: app.EntityChangedKind, Capability: prefix, DeliverNew: true}
	consumer, err := broker.Consumer(ctx, prefix, []kind.Binding{binding}, nil, f.store, []time.Duration{time.Millisecond},
		natsadapter.ConsumerOptions{Coalescing: &natsadapter.Coalescing{Keys: search.Keys, Reconcile: worker.Reconcile, Window: 250 * time.Millisecond}})
	require.NoError(t, err)
	durable, err := js.Consumer(ctx, natsadapter.StreamName, prefix)
	require.NoError(t, err)

	move := func(parent uuid.UUID) {
		response := f.do(t, f.admin, `mutation($id:UUID!,$parent:UUID!){moveSpace(id:$id,parent:$parent){id}}`,
			map[string]any{"id": root, "parent": parent})
		require.Empty(t, response.Errors)
	}
	move(target)
	sent, err := f.store.PublishBatch(ctx, 1, broker.Publish)
	require.NoError(t, err)
	require.Equal(t, 1, sent)
	active.Store(true)
	first := fetchSearchDelivery(t, durable)
	require.True(t, strings.HasSuffix(first.Subject(), "."+root.String()))
	require.NoError(t, consumer.Deliver(ctx, first))
	ids := []uuid.UUID{root, rejected, sibling}
	stored, err := index.Stored(ctx, ids)
	require.NoError(t, err)
	require.Contains(t, stored[root].Ancestors, target)
	require.Contains(t, stored[rejected].Ancestors, f.space)
	require.Contains(t, stored[sibling].Ancestors, target, "Elasticsearch committed the sibling despite the rejected item")

	move(f.space)
	active.Store(false)
	reindexProxy := searchDependencyProxy(t, endpoint, index.Name(), searchDependencyFailure{route: "/_bulk", reject: sibling}, active, f.faults)
	reindexIndex, err := searchadapter.New(searchadapter.Config{URL: reindexProxy.URL, Prefix: prefix})
	require.NoError(t, err)
	reindex := search.New(search.Deps{Index: reindexIndex, Store: f.store, Declarations: declarations})
	active.Store(true)
	require.ErrorContains(t, reindex.Handle(ctx, app.OutboxMessage{Kind: app.SearchReindexKind}), "rejected 1 bulk items")
	active.Store(false)
	stored, err = index.Stored(ctx, ids)
	require.NoError(t, err)
	require.Contains(t, stored[root].Ancestors, f.space, "the incomplete pass restored a current root")
	require.Contains(t, stored[sibling].Ancestors, target, "the rejected descendant still has the old scope")
	second := fetchSearchDelivery(t, durable)
	metadata, err := second.Metadata()
	require.NoError(t, err)
	require.EqualValues(t, 2, metadata.NumDelivered)
	require.NoError(t, consumer.Deliver(ctx, second))
	info, err := durable.Info(ctx)
	require.NoError(t, err)
	require.Zero(t, info.NumAckPending)
	stored, err = index.Stored(ctx, ids)
	require.NoError(t, err)
	for _, id := range ids {
		require.Contains(t, stored[id].Ancestors, f.space)
		require.NotContains(t, stored[id].Ancestors, target)
	}
}

func searchDependencyProxy(t *testing.T, endpoint, index string, fault searchDependencyFailure, active *atomic.Bool, faults *fileFaults) *httptest.Server {
	t.Helper()
	upstream, err := url.Parse(endpoint)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := strings.TrimPrefix(r.URL.Path, "/"+index)
		if !active.Load() || fault.route == "" || route != fault.route {
			proxy.ServeHTTP(w, r)
			return
		}
		if fault.reject != uuid.Nil {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "read bulk request", http.StatusBadRequest)
				return
			}
			item := `{"index":{"_id":"` + fault.reject.String() + `"}}` + "\n{"
			body = bytes.Replace(body, []byte(item), []byte(item+`"unknown_search_field":true,`), 1)
			r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
			proxy.ServeHTTP(w, r)
			return
		}
		if fault.statement != "" {
			faults.fail.Store(&fault.statement) // The next SQL read is in the phase reached by this request.
			proxy.ServeHTTP(w, r)
			return
		}
		if fault.reindex && route == "/_bulk" {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "read bulk request", http.StatusBadRequest)
				return
			}
			if !bytes.HasPrefix(body, []byte(`{"delete"`)) {
				r.Body = io.NopCloser(bytes.NewReader(body))
				proxy.ServeHTTP(w, r)
				return
			}
		}
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		if fault.response == "" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"type":"dependency_unavailable"}}`)
			return
		}
		_, _ = io.WriteString(w, fault.response)
	}))
	t.Cleanup(server.Close)
	return server
}
