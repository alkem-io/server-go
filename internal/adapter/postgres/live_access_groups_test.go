package postgres

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

// holdersStatement is one holders evaluation a pool sent: the pairs it carried, and the combinations the evaluation
// weighs, which are its distinct documents times its distinct actors.
type holdersStatement struct{ pairs, weighed int }

// holdersTracer records the holders evaluations a pool sends.
type holdersTracer struct {
	mu         sync.Mutex
	statements []holdersStatement
}

func (h *holdersTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (h *holdersTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (h *holdersTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}

func (h *holdersTracer) TraceBatchQuery(_ context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	if !strings.Contains(data.SQL, "authz_holders") {
		return
	}
	documents, actors := data.Args[0].([]uuid.UUID), data.Args[1].([]uuid.UUID)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.statements = append(h.statements, holdersStatement{len(documents), distinctIDs(documents) * distinctIDs(actors)})
}

func distinctIDs(ids []uuid.UUID) int {
	seen := make(map[uuid.UUID]struct{}, len(ids))
	for _, id := range ids {
		seen[id] = struct{}{}
	}
	return len(seen)
}

func (h *holdersTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func (h *holdersTracer) take() []holdersStatement {
	h.mu.Lock()
	defer h.mu.Unlock()
	taken := h.statements
	h.statements = nil
	return taken
}

// Documents asked about the same actors are evaluated in one statement, and a statement carries exactly the pairs asked:
// nothing is weighed that was not requested, and a statement's own cost is paid once for the documents that share it.
func TestLiveAccessSharesAStatementAmongDocumentsAskedAboutTheSameActors(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	base := t.Context()
	owner := createTestUser(t, base, pool, "live-group-owner", "owner@group.test").UserID
	stranger := createTestUser(t, base, pool, "live-group-stranger", "stranger@group.test").UserID
	var space uuid.UUID
	require.NoError(t, pool.QueryRow(base, `SELECT create_space_graph(platform_id(),'live-group','Live group',
 '{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, owner).Scan(&space))
	documents := make([]uuid.UUID, 7)
	for i := range documents {
		require.NoError(t, pool.QueryRow(base, `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Board',NULL,NULL,$2,'excalidraw'),'excalidraw','standalone' RETURNING id`, space, owner).Scan(&documents[i]))
	}

	var crowd []uuid.UUID // a document many actors hold a session on
	rows, err := pool.Query(base, `SELECT (create_user_graph(NULL,'crowd'||g||'@group.test','Crowd','User','Crowd')->>'user_id')::uuid FROM generate_series(1,100) g`)
	require.NoError(t, err)
	crowd, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)

	// A planner that knows a table is empty plans a scan of it inside a loop; the guest lookup must be keyed all the same.
	_, err = pool.Exec(base, `ANALYZE guest`)
	require.NoError(t, err)

	poolConfig := pool.Config()
	tracer := &holdersTracer{}
	poolConfig.ConnConfig.Tracer = tracer
	traced, err := pgxpool.NewWithConfig(base, poolConfig)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := NewStore(pgscope.New(traced), config.DefaultCorePolicy())
	ctx, cancel := context.WithTimeout(app.WithActor(base, app.ActorContext{Requester: owner, Effective: owner}), 30*time.Second)
	defer cancel()

	pair := func(document int, actor uuid.UUID) domain.LiveAccessPair {
		return domain.LiveAccessPair{Document: documents[document], Actor: actor}
	}
	// Three documents asked about the owner and the stranger (in either order), two about the owner, one about the stranger.
	asked := append(make([]domain.LiveAccessPair, 0, 9+len(crowd)), pair(0, owner), pair(0, stranger), pair(1, stranger), pair(1, owner),
		pair(2, owner), pair(2, stranger), pair(3, owner), pair(4, owner), pair(5, stranger))
	for _, actor := range crowd {
		asked = append(asked, pair(6, actor))
	}
	verdicts, err := store.LiveAccess(ctx, domain.LiveAccessRequest{Scope: domain.AccessScope{Kind: "subtree", ID: space}, Pairs: asked})
	require.NoError(t, err)
	require.ElementsMatch(t, []holdersStatement{{6, 6}, {2, 2}, {1, 1}, {100, 100}}, tracer.take(),
		"four statements, carrying 109 pairs in all, and each weighs exactly the combinations it carries: no pair nobody asked")

	levels := map[domain.LiveAccessPair]domain.LiveAccessLevel{}
	for _, verdict := range verdicts {
		levels[verdict.LiveAccessPair] = verdict.Level
	}
	require.Len(t, levels, len(asked))
	for _, one := range asked { // the verdict of a pair does not depend on the pairs asked beside it
		alone, err := store.LiveAccess(ctx, domain.LiveAccessRequest{Scope: domain.AccessScope{Kind: "subtree", ID: space}, Pairs: []domain.LiveAccessPair{one}})
		require.NoError(t, err)
		require.Equal(t, []domain.LiveAccessVerdict{{LiveAccessPair: one, Level: levels[one]}}, alone, "%v", one)
	}
	require.Equal(t, domain.AccessEdit, levels[pair(0, owner)])
	require.Equal(t, domain.AccessNone, levels[pair(0, stranger)])
	require.Equal(t, domain.AccessNone, levels[pair(6, crowd[99])])
}
