package main

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/app"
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
	client, err := httpadapter.NewFileCoreClient(server.URL, 5*time.Second)
	require.NoError(t, err)
	defer client.Close()
	batch := func(scope app.AccessScope, pairs []app.LiveAccessPair) map[app.LiveAccessPair]app.LiveAccessLevel {
		t.Helper()
		got, err := client.LiveAccess(ctx, app.LiveAccessRequest{Scope: scope, Pairs: pairs})
		require.NoError(t, err)
		select {
		case count := <-counts:
			require.Equal(t, 2, count, "the identity bind and one verdict statement")
		case <-time.After(time.Second):
			t.Fatal("missing statement count")
		}
		return got
	}

	pair := func(doc, actor uuid.UUID) app.LiveAccessPair { return app.LiveAccessPair{Document: doc, Actor: actor} }
	full := []app.LiveAccessPair{pair(f.office, f.admin), pair(f.office, f.member), pair(f.office, f.outsider), pair(f.office, inactive)}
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
	platform := app.AccessScope{Kind: "subtree", ID: entity.PlatformID}
	require.Len(t, batch(platform, full), len(full))

	missing := uuid.New()
	many := slices.Clone(full)
	many = append(many, pair(f.whiteboard, f.member), pair(f.memo, f.admin), pair(f.publicBoard, f.outsider),
		pair(missing, f.member), pair(f.publicBoard, inactive), pair(f.office, f.admin))
	got := batch(platform, many)
	require.Len(t, got, len(many)-1)
	require.Equal(t, app.AccessNone, got[pair(missing, f.member)])
	require.Equal(t, app.AccessNone, got[pair(f.publicBoard, inactive)])
	for _, p := range many {
		if p.Actor == inactive || p.Document == missing {
			continue
		}
		actor := app.WithActor(ctx, app.ActorContext{Requester: p.Actor, Effective: p.Actor})
		state, err := f.store.DocumentSessionState(actor, p.Document)
		require.NoError(t, err)
		want := app.AccessNone
		if state.Readable {
			want = app.AccessRead
			if state.Editable {
				want = app.AccessEdit
			}
		}
		require.Equal(t, want, got[p], p)
	}
	deep := batch(app.AccessScope{Kind: "subtree", ID: f.officePost}, many)
	require.Equal(t, got[pair(f.office, f.admin)], deep[pair(f.office, f.admin)])
	require.Equal(t, app.AccessUnchanged, deep[pair(f.whiteboard, f.member)])
	root := batch(app.AccessScope{Kind: "subtree", ID: f.office}, full)
	require.Equal(t, got[pair(f.office, f.admin)], root[pair(f.office, f.admin)])

	_, err = f.pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2`, f.admin, f.space)
	require.NoError(t, err)
	scoped := batch(app.AccessScope{Kind: "actor", ID: f.admin}, full)
	require.Equal(t, app.AccessEdit, scoped[pair(f.office, f.admin)], "the document creator retains edit")
	require.Equal(t, app.AccessUnchanged, scoped[pair(f.office, f.member)])
}
