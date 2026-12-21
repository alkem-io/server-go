package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestLiveAccessPlanWalksRequestedDocuments(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	base := t.Context()
	owner := createTestUser(t, base, pool, "live-plan-owner", "owner@live.test").UserID
	other := createTestUser(t, base, pool, "live-plan-other", "other@live.test").UserID
	var space, post, deep, board uuid.UUID
	require.NoError(t, pool.QueryRow(base, `SELECT create_space_graph(platform_id(),'live-plan','Live plan',
 '{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, owner).Scan(&space))
	require.NoError(t, pool.QueryRow(base, `INSERT INTO post(id,content_kind)
 SELECT create_entity_with_profile('post',$1,NULL,'Post',NULL,NULL,$2),'document' RETURNING id`, space, owner).Scan(&post))
	create := func(parent uuid.UUID, role string, id *uuid.UUID) {
		t.Helper()
		require.NoError(t, pool.QueryRow(base, `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Board',NULL,NULL,$2,'excalidraw'),'excalidraw',$3 RETURNING id`, parent, owner, role).Scan(id))
	}
	create(post, "content", &deep)
	create(space, "standalone", &board)

	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	ctx, cancel := context.WithTimeout(app.WithActor(base, app.ActorContext{Requester: owner, Effective: owner}), 10*time.Second)
	defer cancel()
	deepPair := domain.LiveAccessPair{Document: deep, Actor: owner}
	boardPair := domain.LiveAccessPair{Document: board, Actor: other}
	missing := domain.LiveAccessPair{Document: uuid.New(), Actor: owner}
	platform := domain.LiveAccessPair{Document: entity.PlatformID, Actor: owner}
	for _, scope := range []domain.AccessScope{{Kind: "subtree", ID: entity.PlatformID}, {Kind: "subtree", ID: post}, {Kind: "actor", ID: owner}} {
		pairs := []domain.LiveAccessPair{platform, deepPair, missing}
		if scope.Kind == "subtree" {
			pairs = append(pairs, boardPair)
		}
		verdicts, err := store.LiveAccess(ctx, domain.LiveAccessRequest{Scope: scope, Pairs: pairs})
		require.NoError(t, err)
		got := make(map[domain.LiveAccessPair]domain.LiveAccessLevel, len(verdicts))
		for _, verdict := range verdicts {
			got[verdict.LiveAccessPair] = verdict.Level
		}
		require.Len(t, got, len(pairs))
		require.Equal(t, domain.AccessEdit, got[deepPair])
		require.Equal(t, domain.AccessNone, got[platform])
		require.Equal(t, domain.AccessNone, got[missing])
		if scope.ID == entity.PlatformID {
			require.Equal(t, domain.AccessNone, got[boardPair])
		} else if scope.Kind == "subtree" {
			require.Equal(t, domain.AccessUnchanged, got[boardPair])
		}
	}
}
