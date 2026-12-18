package main

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

func TestActorLifecycleRemovesVCFromSearchOverHTTP(t *testing.T) {
	// Serial: starts its own service containers.
	endpoint := config.IntegrationElasticsearchURL()
	require.NotEmpty(t, endpoint, "ELASTICSEARCH_URL required")
	index := newSearchIndex(t, endpoint, "vc-parking-"+uuid.NewString())
	var store *postgres.Store
	var services *app.Services
	f := newFileFixture(t, func(s *app.Services, st *postgres.Store) { services, store = s, st })
	ctx, stop := context.WithTimeout(t.Context(), 45*time.Second)
	defer stop()
	ctx = app.WithActor(ctx, app.ActorContext{Requester: services.CoreServiceActor, Effective: services.CoreServiceActor})

	_, err := f.pool.Exec(ctx, `UPDATE choice c
 SET settings=jsonb_set(c.settings,'{type_set}',(c.settings->'type_set') ||
   '[{"kinds":[],"position":"any","entity_type":"virtual_contributor"}]'::jsonb)
 FROM choice_set s JOIN attribute_type t ON t.id=s.attribute_type_id
 WHERE c.choice_set_id=s.id AND s.owner_entity_id=platform_id()
  AND t.namespace='core' AND t.name='search_categories' AND c.value='contributors';
 UPDATE entity_type_config SET listing_exclusions=array_remove(listing_exclusions,'search')
 WHERE entity_type='virtual_contributor'`)
	require.NoError(t, err)
	services.Search.Declarations, err = store.SearchDeclarations(ctx)
	require.NoError(t, err)
	services.Search.Index = index.Index
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES ($1,platform_id(),'content-full-access')`, f.admin)
	require.NoError(t, err)
	vc, _, _ := w7cContributor(t, f, f.member, f.space)
	input := map[string]any{"input": map[string]any{
		"terms": []string{"parking", "witness"}, "categories": []string{"CONTRIBUTORS"},
	}}
	const query = `query($input:SearchInput!) { search(input:$input) { hits { node { id } } } }`
	outbox := explorerSearchOutbox(t, ctx, store, pgscope.New(f.pool), index.Index)
	broker := testBroker(t, runtimeStartupNATS(t))
	require.NoError(t, serveWithOutbox(ctx, store, outbox, broker, zap.NewNop(), func(ctx context.Context) error {
		go runSearchMaintenance(ctx, store, outbox.search, zap.NewNop())
		require.Eventually(t, func() bool {
			hits, err := index.Stored(ctx, []uuid.UUID{vc})
			return err == nil && len(hits) == 1
		}, 8*time.Second, 100*time.Millisecond)
		index.raw(ctx, http.MethodPost, "/_refresh")
		before := f.do(t, f.admin, query, input)
		require.Empty(t, before.Errors)
		require.Contains(t, string(before.Data), vc.String())

		parked := f.do(t, f.admin, `mutation($id:UUID!) { parkActor(id:$id,mode:KEPT) { id } }`, map[string]any{"id": vc})
		require.Empty(t, parked.Errors)
		require.Contains(t, string(parked.Data), vc.String())
		require.Eventually(t, func() bool {
			hits, err := index.Stored(ctx, []uuid.UUID{vc})
			return err == nil && len(hits) == 0
		}, 8*time.Second, 100*time.Millisecond)
		index.raw(ctx, http.MethodPost, "/_refresh")
		after := f.do(t, f.admin, query, input)
		require.Empty(t, after.Errors)
		require.NotContains(t, string(after.Data), vc.String())
		restored := f.do(t, f.admin, `mutation($id:UUID!) { restoreActor(id:$id) { id } }`, map[string]any{"id": vc})
		require.Equal(t, []string{"RESTORE_NOT_AVAILABLE"}, restored.codes())
		var parkedKept bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM parked_actor WHERE id=$1 AND mode='kept')`, vc).Scan(&parkedKept))
		require.True(t, parkedKept, "the refused restore leaves the VC parked")
		require.NoError(t, restoreActorForTest(t, store, f.admin, vc))
		require.Eventually(t, func() bool {
			hits, err := index.Stored(ctx, []uuid.UUID{vc})
			return err == nil && len(hits) == 1
		}, 8*time.Second, 100*time.Millisecond)
		return nil
	}))
}
