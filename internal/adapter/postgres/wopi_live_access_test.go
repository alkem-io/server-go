package postgres

import (
	"context"
	"errors"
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
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestWOPIAccessSnapshotUsesFileOwners(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	ctx := t.Context()
	var owner, other uuid.UUID
	for email, actor := range map[string]*uuid.UUID{"owner@wopi.test": &owner, "other@wopi.test": &other} {
		require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,$1,'Office','User','Office user')->>'user_id')::uuid`, email).Scan(actor))
	}
	var space uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'wopi-access','Office',
 '{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, owner).Scan(&space))
	// The first six files each belong to one document. The last two have zero and two owners.
	files := make([]uuid.UUID, 8)
	docs := make(map[uuid.UUID]struct{}, 6)
	for i, owners := range []int{1, 1, 1, 1, 1, 1, 0, 2} {
		err := pool.QueryRow(ctx, `WITH b AS (
 INSERT INTO blob(content_hash,name,size,committed) VALUES(sha256(gen_random_bytes(32)),replace(gen_random_uuid()::text,'-',''),1,true)
 RETURNING content_hash)
 INSERT INTO file(bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 SELECT entity_bucket(platform_id()),content_hash,'application/rtf',1,'notes.rtf','{"format":"application/rtf","format_version":1}',$1,'attached'
 FROM b RETURNING id`, owner).Scan(&files[i])
		require.NoError(t, err)
		for range owners {
			var doc uuid.UUID
			require.NoError(t, pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role,content_file_id)
 SELECT create_entity_with_profile('document',$1,NULL,'Notes',NULL,NULL,$2,'office_text'),'office_text','standalone',$3
 RETURNING id`, space, owner, files[i]).Scan(&doc))
			if i < 6 {
				docs[doc] = struct{}{}
			}
		}
	}
	_, err := pool.Exec(ctx, `INSERT INTO access_tokens(token,file_id,actor_id,permissions,expires_at)
 SELECT gen_random_uuid()::text,f.id,$2::uuid,p.mode,now()+p.ttl
 FROM unnest($1::uuid[]) f(id) CROSS JOIN (VALUES
 ('read','1 hour'::interval),('read,write','1 hour'),('read,write','2 hours'),('read','-1 hour')) p(mode,ttl)
 UNION ALL SELECT gen_random_uuid()::text,$3::uuid,$4::uuid,'read,write',now()+interval '1 hour'`, files, owner, files[0], other)
	require.NoError(t, err)

	_, err = pool.Exec(ctx, "ANALYZE access_tokens, document")
	require.NoError(t, err)

	scope := domain.AccessScope{Kind: "actor", ID: owner}
	require.NoError(t, store.RecheckWOPITokens(ctx, scope, func(ctx context.Context, req domain.LiveAccessRequest, answered func(context.Context, map[domain.LiveAccessPair]domain.LiveAccessLevel)) error {
		require.Equal(t, scope, req.Scope)
		require.Len(t, req.Pairs, len(docs))
		levels := make(map[domain.LiveAccessPair]domain.LiveAccessLevel, len(docs))
		for _, pair := range req.Pairs {
			require.Equal(t, owner, pair.Actor)
			require.Contains(t, docs, pair.Document)
			levels[pair] = domain.AccessRead
		}
		answered(ctx, levels)
		return nil
	}))
	var reads, writes, expired, others int
	require.NoError(t, pool.QueryRow(ctx, `SELECT
 count(*) FILTER (WHERE actor_id=$1 AND expires_at>now() AND permissions='read'),
 count(*) FILTER (WHERE actor_id=$1 AND expires_at>now() AND permissions='read,write'),
 count(*) FILTER (WHERE expires_at<=now()),count(*) FILTER (WHERE actor_id=$2)
 FROM access_tokens`, owner, other).Scan(&reads, &writes, &expired, &others))
	require.Equal(t, 6, reads)
	require.Zero(t, writes)
	require.Equal(t, len(files), expired)
	require.Equal(t, 1, others)

	var anonymousToken uuid.UUID
	// Exercise a snapshot containing the gateway's anonymous sentinel.
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL session_replication_role=replica"); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO access_tokens(token,file_id,actor_id,permissions,expires_at)
 VALUES(gen_random_uuid()::text,$1,$2,'read',now()+interval '1 hour') RETURNING id`, files[0], uuid.Nil).Scan(&anonymousToken)
	}))
	core, err := store.ServiceActor(ctx, "core")
	require.NoError(t, err)
	require.NoError(t, store.RecheckWOPITokens(ctx, domain.AccessScope{Kind: "subtree", ID: entity.PlatformID},
		func(ctx context.Context, req domain.LiveAccessRequest, answered func(context.Context, map[domain.LiveAccessPair]domain.LiveAccessLevel)) error {
			actor := app.WithActor(ctx, app.ActorContext{Requester: core, Effective: core})
			verdicts, err := store.LiveAccess(actor, req)
			levels := make(map[domain.LiveAccessPair]domain.LiveAccessLevel, len(verdicts))
			for _, verdict := range verdicts {
				levels[verdict.LiveAccessPair] = verdict.Level
			}
			answered(ctx, levels)
			return err
		}))
	var survives bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM access_tokens WHERE id=$1)`, anonymousToken).Scan(&survives))
	require.True(t, survives)
}

// wopiBatchFixture is an owner with two office documents and a write token on each file: the one that loses its access in
// a recheck and the one whose batch gets no answer.
type wopiBatchFixture struct {
	pool                                     *pgxpool.Pool
	store                                    *Store
	owner                                    uuid.UUID
	lostFile, failedFile, lostDoc, failedDoc uuid.UUID
}

func newWOPIBatchFixture(t *testing.T) wopiBatchFixture {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), config.DefaultCorePolicy())
	ctx := t.Context()
	var owner, space uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_user_graph(NULL,'batch@wopi.test','Office','User','Office user')->>'user_id')::uuid`).Scan(&owner))
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'wopi-batch','Office',
 '{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, owner).Scan(&space))
	var lostFile, failedFile, lostDoc, failedDoc uuid.UUID
	for _, file := range []struct{ file, doc *uuid.UUID }{{&lostFile, &lostDoc}, {&failedFile, &failedDoc}} {
		require.NoError(t, pool.QueryRow(ctx, `WITH b AS (
 INSERT INTO blob(content_hash,name,size,committed) VALUES(sha256(gen_random_bytes(32)),replace(gen_random_uuid()::text,'-',''),1,true)
 RETURNING content_hash)
 INSERT INTO file(bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 SELECT entity_bucket(platform_id()),content_hash,'application/rtf',1,'notes.rtf','{"format":"application/rtf","format_version":1}',$1,'attached'
 FROM b RETURNING id`, owner).Scan(file.file))
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role,content_file_id)
 SELECT create_entity_with_profile('document',$1,NULL,'Notes',NULL,NULL,$2,'office_text'),'office_text','standalone',$3 RETURNING id`,
			space, owner, *file.file).Scan(file.doc))
		_, err := pool.Exec(ctx, `INSERT INTO access_tokens(token,file_id,actor_id,permissions,expires_at)
 VALUES(gen_random_uuid()::text,$1,$2,'read,write',now()+interval '1 hour')`, *file.file, owner)
		require.NoError(t, err)
	}
	return wopiBatchFixture{pool, store, owner, lostFile, failedFile, lostDoc, failedDoc}
}

func (f wopiBatchFixture) tokens(t *testing.T, file uuid.UUID) (n int) {
	t.Helper()
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM access_tokens WHERE file_id=$1`, file).Scan(&n))
	return n
}

// A failed batch leaves its pairs unanswered: the other batches' losses are still removed, the tokens of a pair no verdict
// names stay, and the failure is returned so the change is tried again.
func TestRecheckWOPITokensActsOnTheBatchesThatAnsweredAndReturnsTheFailure(t *testing.T) {
	t.Parallel()
	f := newWOPIBatchFixture(t)
	err := f.store.RecheckWOPITokens(t.Context(), domain.AccessScope{Kind: "actor", ID: f.owner},
		func(ctx context.Context, req domain.LiveAccessRequest, answered func(context.Context, map[domain.LiveAccessPair]domain.LiveAccessLevel)) error {
			levels := map[domain.LiveAccessPair]domain.LiveAccessLevel{}
			for _, pair := range req.Pairs {
				if pair.Document != f.failedDoc { // the failed batch's pairs get no verdict at all
					levels[pair] = domain.AccessNone
				}
			}
			answered(ctx, levels)
			return errors.New("one batch failed")
		})
	require.ErrorContains(t, err, "one batch failed")
	require.Zero(t, f.tokens(t, f.lostFile), "the batch that answered still removes its lost token")
	require.Equal(t, 1, f.tokens(t, f.failedFile), "the failed batch's token is left alone")
}

// A batch's lost tokens are removed as soon as the batch is answered, while a later batch is still unanswered.
func TestRecheckWOPITokensRemovesAnAnsweredBatchBeforeALaterOneAnswers(t *testing.T) {
	t.Parallel()
	f := newWOPIBatchFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- f.store.RecheckWOPITokens(ctx, domain.AccessScope{Kind: "actor", ID: f.owner},
			func(ctx context.Context, _ domain.LiveAccessRequest, answered func(context.Context, map[domain.LiveAccessPair]domain.LiveAccessLevel)) error {
				answered(ctx, map[domain.LiveAccessPair]domain.LiveAccessLevel{{Document: f.lostDoc, Actor: f.owner}: domain.AccessNone})
				<-ctx.Done() // the next batch gets no answer
				return ctx.Err()
			})
	}()
	require.Eventually(t, func() bool { return f.tokens(t, f.lostFile) == 0 }, 10*time.Second, 10*time.Millisecond,
		"the answered batch removes its lost token while the asking waits")
	select {
	case err := <-done:
		t.Fatalf("the recheck ended before its last batch answered: %v", err)
	default:
	}
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.Equal(t, 1, f.tokens(t, f.failedFile), "the unanswered pair's token stays")
}
