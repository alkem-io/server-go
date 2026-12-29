package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestFormResponseIsAlwaysPrivate(t *testing.T) {
	t.Parallel()
	f, ctx, ids := privacyRaceFixture(t)
	form, response := ids[0], ids[4]
	guest := ids[5]
	read := app.WithActor(ctx, app.ActorContext{Requester: guest, Effective: guest})
	store := NewStore(pgscope.New(f.pool), deploymentconfig.DefaultCorePolicy())
	for _, readers := range []string{"", "admin", "member"} {
		if readers != "" {
			_, err := f.pool.Exec(ctx, responseReadersSQL, readers, form)
			require.NoError(t, err)
		}
		err := store.WithReadTransaction(read, func(ctx context.Context, scoped *BoundStore) error {
			decisions, err := scoped.EvaluateAuthorization(ctx, []app.AuthorizationDemand{
				{Target: response, Privilege: "READ"},
			}, false)
			require.NoError(t, err)
			require.Len(t, decisions, 1)
			require.False(t, decisions[0].Allowed, "non-owner guest must not read the form response with readers %q", readers)
			return nil
		})
		require.NoError(t, err)
	}
}

const responseReadersSQL = `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES($2,'post','response_readers',ROW('string',NULL,NULL,$1)::public.authz_scalar)
 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`

// The form-reader policy and the physical draft/response carriers can change concurrently.
func TestContentPrivacyConcurrentWriters(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"response-create", "draft-toggle"} {
		t.Run(name, func(t *testing.T) {
			f, ctx, ids := privacyRaceFixture(t)
			policy := responseReadersSQL
			create := `INSERT INTO post(id,content_kind) VALUES(create_entity_with_profile('post',$2,NULL,'Response',NULL,NULL,$3),'form_response')`
			draft := `UPDATE document SET draft_expires_at=CASE WHEN $1::int%2=0 THEN now()+interval '1 day' ELSE NULL END WHERE id=$4`
			left, right := policy, create
			if name == "draft-toggle" {
				right = draft
			}
			runPrivacyRace(t, ctx, f, ids, left, right)
		})
	}
}

func privacyRaceFixture(t *testing.T) (*actorFactsFixture, context.Context, []uuid.UUID) {
	t.Helper()
	f, _ := newActorFactsFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	setup := f.begin(t, ctx)
	var space, form, other, response, doc, guest uuid.UUID
	actorFactsNoError(t, setup.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Privacy race','{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
    (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "race-"+uuid.NewString(), f.actors[0]).Scan(&space))
	for _, id := range []*uuid.UUID{&form, &other} {
		// Response readers are a fact on the form; its response is always private.
		actorFactsNoError(t, setup.QueryRow(ctx, `INSERT INTO post(id,content_kind,allowed_response_types)
    VALUES(create_entity_with_profile('post',$1,NULL,'Form',NULL,NULL,$2),'form','{}'::text[]) RETURNING id`, space, f.actors[0]).Scan(id))
	}
	actorFactsNoError(t, setup.QueryRow(ctx, `INSERT INTO post(id,content_kind)
    VALUES(create_entity_with_profile('post',$1,NULL,'Response',NULL,NULL,$2),'form_response') RETURNING id`, form, f.actors[1]).Scan(&response))
	actorFactsNoError(t, setup.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
    VALUES(create_entity_with_profile('document',$1,NULL,'Document',NULL,NULL,$2,'richtext'),'richtext','content') RETURNING id`, form, f.actors[1]).Scan(&doc))
	actorFactsNoError(t, setup.QueryRow(ctx, `SELECT create_guest_graph('Race guest',$1,now()+interval '1 day')`, uuid.NewString()).Scan(&guest))
	actorFactsNoError(t, setup.Commit(ctx))
	return f, ctx, []uuid.UUID{form, f.actors[1], doc, other, response, guest}
}

func runPrivacyRace(t *testing.T, ctx context.Context, f *actorFactsFixture, ids []uuid.UUID, left, right string) {
	t.Helper()
	config := f.pool.Config().Copy()
	config.ConnConfig.RuntimeParams["jit"] = "off"
	config.ConnConfig.RuntimeParams["statement_timeout"] = "5s"
	config.ConnConfig.RuntimeParams["deadlock_timeout"] = "100ms"
	pool, err := pgxpool.NewWithConfig(ctx, config)
	actorFactsNoError(t, err)
	t.Cleanup(pool.Close)
	source := pgscope.New(pool)
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, query := range []string{left, right} {
		actor := ids[1]
		writer := app.WithActor(ctx, app.ActorContext{Requester: actor, Effective: actor})
		if query != responseReadersSQL {
			query = "WITH fixture AS (SELECT $1::int,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6::uuid,$7::uuid) " + query
		}
		go func(ctx context.Context) {
			<-start
			for i := range 200 {
				// Each formerly autocommit statement remains one independently committed intent.
				err := privacyRaceWrite(ctx, source, query, i, ids)
				if err != nil {
					results <- fmt.Errorf("iteration %d: %w", i, err)
					return
				}
			}
			results <- nil
		}(writer)
	}
	close(start)
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
}

func privacyRaceWrite(ctx context.Context, source *pgscope.Source, query string, i int, ids []uuid.UUID) error {
	args := []any{i, ids[0], ids[1], ids[2], ids[3], ids[4], ids[5]}
	if query == responseReadersSQL {
		args = []any{[]string{"admin", "member"}[i%2], ids[0]}
	}
	return source.Write(ctx, source.TransactionBound(), func(ctx context.Context, view *pgscope.View) error {
		_, err := view.Exec(ctx, query, args...)
		return err
	})
}

func TestPostRepositoryTimestampWritesAndLifecycleRefusalStayAtomic(t *testing.T) {
	t.Parallel()
	f, ctx := newActorFactsFixture(t)
	setup := f.begin(t, ctx)
	var space, post, room uuid.UUID
	require.NoError(t, setup.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Post timestamps',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "post-timestamps-"+uuid.NewString(), f.actors[0]).Scan(&space))
	require.NoError(t, setup.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,'timestamped','Before',NULL,NULL,$2),'text') RETURNING id`, space, f.actors[0]).Scan(&post))
	require.NoError(t, setup.QueryRow(ctx, `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,'Before',p_created_by=>$2),'comments') RETURNING id`, post, f.actors[0]).Scan(&room))
	old := time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
	for _, query := range []string{`UPDATE post SET updated_at=$2 WHERE id=$1`, `UPDATE profile SET updated_at=$2 WHERE entity_id=$1`} {
		_, err := setup.Exec(ctx, query, post, old)
		require.NoError(t, err)
	}
	require.NoError(t, setup.Commit(ctx))
	padPostProfiles(t, f.pool)
	store := NewStore(pgscope.New(f.pool), deploymentconfig.DefaultCorePolicy())
	writer := app.WithActor(ctx, app.ActorContext{Requester: f.actors[0], Effective: f.actors[0]})
	name := "Renamed with explicit timestamps"
	err := store.WithTx(writer, func(ctx context.Context, port app.Transaction) error {
		return port.Posts().Update(ctx, post, app.UpdatePostInput{Profile: &app.ProfilePatch{DisplayName: &name}})
	})
	require.NoError(t, err)
	var displayName, status string
	var postTime, profileTime time.Time
	// The post status is its draft_filter fact.
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT p.display_name,(s.value).string_value,n.updated_at,p.updated_at
 FROM post n JOIN profile p ON p.entity_id=n.id JOIN entity_fact s ON s.entity_id=n.id AND s.fact_id='draft_filter'
 WHERE n.id=$1`, post).Scan(&displayName, &status, &postTime, &profileTime))
	var roomName string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT display_name FROM profile WHERE entity_id=$1`, room).Scan(&roomName))
	require.Equal(t, name, roomName)
	require.Equal(t, name, displayName)
	require.True(t, postTime.After(old))
	require.True(t, profileTime.After(old))
	err = store.WithTx(writer, func(ctx context.Context, port app.Transaction) error {
		_, err := port.Posts().ApplyStatus(ctx, post, f.actors[0], "undeclared-lifecycle-state")
		return err
	})
	require.ErrorIs(t, err, domain.ErrInvalid)
	var refusal *pgconn.PgError
	require.ErrorAs(t, err, &refusal)
	// An undeclared draft_filter state is rejected by the lifecycle foreign key.
	require.Equal(t, "23503", refusal.Code)
	var retainedStatus string
	var retainedTime time.Time
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (s.value).string_value,n.updated_at FROM post n
 JOIN entity_fact s ON s.entity_id=n.id AND s.fact_id='draft_filter' WHERE n.id=$1`, post).Scan(&retainedStatus, &retainedTime))
	require.Equal(t, status, retainedStatus)
	require.True(t, retainedTime.Equal(postTime), "a refused status transition must roll back its timestamp write")
}
