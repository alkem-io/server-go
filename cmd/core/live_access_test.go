package main

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestLiveAccessMatchesAdmission(t *testing.T) {
	f := documentFixtureWithSQLStats(t, true)
	ctx := t.Context()
	var inactive uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_guest_graph('Visitor',$1,now()+interval '1 hour')`,
		uuid.NewString()).Scan(&inactive))
	_, err := f.pool.Exec(ctx, `UPDATE guest SET expires_at=now()-interval '1 minute' WHERE id=$1`, inactive)
	require.NoError(t, err)

	canvas := chi.NewRouter()
	counts := make(chan int, 8)
	canvas.Post(httpadapter.LiveAccessRoute(f.coreActor, f.store.LiveAccess))
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stats := new(app.SQLStats)
		canvas.ServeHTTP(w, r.WithContext(app.WithSQLStats(r.Context(), stats)))
		queries, _ := stats.Snapshot()
		counts <- queries
	}))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	defer server.Close()
	client, err := httpadapter.NewFileCoreClient(server.URL)
	require.NoError(t, err)
	defer client.Close()
	batch := func(scope domain.AccessScope, pairs []domain.LiveAccessPair) map[domain.LiveAccessPair]domain.LiveAccessLevel {
		t.Helper()
		got := map[domain.LiveAccessPair]domain.LiveAccessLevel{}
		require.NoError(t, client.LiveAccessEach(ctx, domain.LiveAccessRequest{Scope: scope, Pairs: pairs},
			func(_ context.Context, answered map[domain.LiveAccessPair]domain.LiveAccessLevel) {
				maps.Copy(got, answered)
			}))
		asked := map[uuid.UUID][]string{} // each document's actors
		for _, pair := range pairs {
			asked[pair.Document] = append(asked[pair.Document], pair.Actor.String())
		}
		groups := map[string]bool{} // documents asked about the same actors share a statement
		for _, actors := range asked {
			slices.Sort(actors)
			groups[strings.Join(slices.Compact(actors), ",")] = true
		}
		select {
		case count := <-counts:
			require.Equal(t, 2*len(groups), count, "the identity bind and one verdict statement for each group of documents asked about the same actors")
		case <-time.After(time.Second):
			t.Fatal("missing statement count")
		}
		return got
	}

	pair := func(doc, actor uuid.UUID) domain.LiveAccessPair {
		return domain.LiveAccessPair{Document: doc, Actor: actor}
	}
	full := []domain.LiveAccessPair{pair(f.office, f.admin), pair(f.office, f.member), pair(f.office, f.outsider), pair(f.office, inactive)}
	rows, err := f.pool.Query(ctx, `SELECT (create_user_graph(name,name||'@test.invalid',name,'Example',name)->>'user_id')::uuid
 FROM (SELECT 'live-reader-'||n||'-'||gen_random_uuid() AS name FROM generate_series(1,46) n) users`)
	require.NoError(t, err)
	for rows.Next() {
		var actor uuid.UUID
		require.NoError(t, rows.Scan(&actor))
		full = append(full, pair(f.office, actor))
	}
	require.NoError(t, rows.Err())
	require.Len(t, full, 50)
	platform := domain.AccessScope{Kind: "subtree", ID: entity.PlatformID}
	require.Len(t, batch(platform, full), len(full))

	missing := uuid.New()
	many := slices.Clone(full)
	many = append(many, pair(f.whiteboard, f.member), pair(f.memo, f.admin), pair(f.publicBoard, f.outsider),
		pair(missing, f.member), pair(f.publicBoard, inactive), pair(f.office, f.admin))
	got := batch(platform, many)
	require.Len(t, got, len(many)-1)
	require.Equal(t, domain.AccessNone, got[pair(missing, f.member)])
	require.Equal(t, domain.AccessNone, got[pair(f.publicBoard, inactive)])
	for _, p := range many {
		if p.Actor == inactive || p.Document == missing {
			continue
		}
		actor := app.WithActor(ctx, app.ActorContext{Requester: p.Actor, Effective: p.Actor})
		state, err := f.store.DocumentSessionState(actor, p.Document)
		require.NoError(t, err)
		want := domain.AccessNone
		if state.Readable {
			want = domain.AccessRead
			if state.Editable {
				want = domain.AccessEdit
			}
		}
		require.Equal(t, want, got[p], p)
	}
	deep := batch(domain.AccessScope{Kind: "subtree", ID: f.officePost}, many)
	require.Equal(t, got[pair(f.office, f.admin)], deep[pair(f.office, f.admin)])
	require.Equal(t, domain.AccessUnchanged, deep[pair(f.whiteboard, f.member)])
	root := batch(domain.AccessScope{Kind: "subtree", ID: f.office}, full)
	require.Equal(t, got[pair(f.office, f.admin)], root[pair(f.office, f.admin)])

	_, err = f.pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2`, f.admin, f.space)
	require.NoError(t, err)
	scoped := batch(domain.AccessScope{Kind: "actor", ID: f.admin}, []domain.LiveAccessPair{pair(f.office, f.admin), pair(f.memo, f.admin)})
	require.Equal(t, domain.AccessEdit, scoped[pair(f.office, f.admin)], "the document creator retains edit")
	require.Equal(t, got[pair(f.memo, f.admin)], scoped[pair(f.memo, f.admin)])
}
