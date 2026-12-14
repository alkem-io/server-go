package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestMessageIndependentRoomCommitAndSnapshotVisibility(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	firstRoom, firstAuthor, _ := modelRoom(t, pool)
	secondRoom, secondAuthor, _ := modelRoom(t, pool)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	first, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = first.Rollback(context.WithoutCancel(ctx)) }()
	const body = `{"body":"independent room","refs":{"actors":[],"subjects":[]}}`
	firstID, err := stageModelMessage(ctx, first, modelMessageWrite{
		actor: firstAuthor, scope: firstRoom, kind: "text", txn: "first", body: body,
	})
	require.NoError(t, err)

	var secondID uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var err error
		secondID, err = stageModelMessage(ctx, tx, modelMessageWrite{
			actor: secondAuthor, scope: secondRoom, kind: "text", txn: "second", body: body,
		})
		return err
	}), "a different room commits while the first transaction is open")

	var snapshot string
	var delivered []uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT pg_current_snapshot()::text,
 ARRAY(SELECT id FROM message WHERE id=ANY($1::uuid[]))`, []uuid.UUID{firstID, secondID}).Scan(&snapshot, &delivered))
	require.Equal(t, []uuid.UUID{secondID}, delivered)

	require.NoError(t, first.Commit(ctx))
	var unseen []uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT ARRAY(SELECT id FROM message
 WHERE id=ANY($1::uuid[]) AND NOT pg_visible_in_snapshot(tx,$2::text::pg_snapshot))`,
		[]uuid.UUID{firstID, secondID}, snapshot).Scan(&unseen))
	require.Equal(t, []uuid.UUID{firstID}, unseen, "the next sync sees the late commit without repeating the other room")
}

func modelUser(t *testing.T, pool *pgxpool.Pool) (uuid.UUID, uuid.UUID) {
	t.Helper()
	var actor, account uuid.UUID
	ctx := t.Context()
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM create_user_graph($1,$2,'Native','User','Native User') g`, "native-"+uuid.NewString(), uuid.NewString()+"@test.invalid").Scan(&actor, &account)
	}))
	return actor, account
}

func modelRoom(t *testing.T, pool *pgxpool.Pool) (uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	owner, account := modelUser(t, pool)
	a, _ := modelUser(t, pool)
	b, _ := modelUser(t, pool)
	var room uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_write_actor($1)`, owner); err != nil {
			return err
		}
		var space uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Native model room',
 '{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 p_account=>$2,p_created_by=>$3)`, "native-"+uuid.NewString(), account, owner).Scan(&space); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT create_entity_with_profile('room',$1,NULL,'Messages',p_created_by=>'00000000-0000-0000-0000-00000000000b')`, space).Scan(&room); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO room(id,kind) VALUES($1,'comments')`, room); err != nil {
			return err
		}
		// a comments room holds no credentials: its participants are the members of its parent
		_, err := tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) SELECT unnest($1::uuid[]),$2,'member'`, []uuid.UUID{a, b}, space)
		return err
	}))
	return room, a, b
}

type modelMessageWrite struct {
	actor, scope uuid.UUID
	kind, key    string
	owner        *uuid.UUID
	target       *uuid.UUID
	relation     *string
	root         *uuid.UUID
	body         string
	txn          string
	recordID     *uuid.UUID
	createdAt    *time.Time
	transport    string
}

func writeModelMessage(pool *pgxpool.Pool, in modelMessageWrite) (uuid.UUID, error) {
	ctx := context.Background()
	var result uuid.UUID
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var err error
		result, err = stageModelMessage(ctx, tx, in)
		return err
	})
	return result, err
}

func stageModelMessage(ctx context.Context, tx pgx.Tx, in modelMessageWrite) (uuid.UUID, error) {
	var result uuid.UUID
	if in.transport == "" {
		in.transport = "matrix"
	}
	if err := pgscope.SetActorContext(ctx, tx, app.ActingIdentity{Requester: in.actor, Effective: in.actor}); err != nil {
		return uuid.Nil, err
	}
	if _, err := tx.Exec(ctx, `SELECT set_write_actor($1),set_config('app.message_transport',$2,true),set_config('app.message_device','fixture',true)`, in.actor, in.transport); err != nil {
		return uuid.Nil, err
	}
	var kind uuid.UUID
	var retry []byte
	var policy string
	var state *string
	if err := tx.QueryRow(ctx, `SELECT id,options->>'retry',
	 CASE WHEN options->>'state'='none' THEN NULL ELSE $1::text END FROM attribute_type WHERE namespace='native' AND name=$2`, in.key, in.kind).Scan(&kind, &policy, &state); err != nil {
		return uuid.Nil, err
	}
	if policy == "client" {
		if err := tx.QueryRow(ctx, `SELECT sha256(convert_to($1::uuid::text||$2::uuid::text||$3::text,'UTF8'))`, in.actor, in.scope, in.txn).Scan(&retry); err != nil {
			return uuid.Nil, err
		}
	}
	err := tx.QueryRow(ctx, `INSERT INTO message(id,scope_id,kind_id,sender_id,owner_actor_id,state_key,relation_id,relation_kind,payload,dedupe_key,request_hash,created_at,reply_root_id,origin_server_ts)
	 VALUES(COALESCE($1,uuidv7()),$2,$3,$4,$5,$6,$7,$8,$9::jsonb,$10,sha256(convert_to($9::jsonb::text,'UTF8')),COALESCE($11,clock_timestamp()),$12,
	         COALESCE((SELECT max(origin_server_ts)+1 FROM message WHERE scope_id=$2),1)) RETURNING id`,
		in.recordID, in.scope, kind, in.actor, in.owner, state, in.target, in.relation, in.body, retry, in.createdAt, in.root).Scan(&result)
	return result, err
}

func TestMessageRelationOwnershipAndRetainedHeaders(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	room, author, other := modelRoom(t, pool)
	id, err := writeModelMessage(pool, modelMessageWrite{actor: author, scope: room, kind: "text", body: `{"body":"original","refs":{"actors":[],"subjects":[]}}`, txn: "message"})
	require.NoError(t, err)
	reaction := "reaction"
	_, err = writeModelMessage(pool, modelMessageWrite{actor: other, scope: room, kind: "reaction", target: &id, relation: &reaction, body: `{"key":"like","refs":{"actors":[],"subjects":[]}}`, txn: "reaction"})
	require.NoError(t, err)
	replace := "replace"
	_, err = writeModelMessage(pool, modelMessageWrite{actor: author, scope: room, kind: "replace", target: &id, relation: &replace, body: `{"body":"own edit","refs":{"actors":[],"subjects":[]}}`, txn: "edit"})
	require.NoError(t, err)
	var event uuid.UUID
	var timestamp int64
	var writer string
	var hash []byte
	require.NoError(t, pool.QueryRow(ctx, `SELECT id,origin_server_ts,tx::text,request_hash FROM message WHERE id=$1`, id).Scan(&event, &timestamp, &writer, &hash))
	_, err = pool.Exec(ctx, `UPDATE message SET id=uuidv7(),sender_id=$2,owner_actor_id=$2,request_hash=sha256('forged'::bytea) WHERE id=$1`, id, other)
	require.Error(t, err)
	for _, update := range []string{
		`UPDATE message SET origin_server_ts=origin_server_ts+1 WHERE id=$1`,
		`UPDATE message SET tx=pg_current_xact_id() WHERE id=$1`,
	} {
		_, err = pool.Exec(ctx, update, id)
		var pe *pgconn.PgError
		require.ErrorAs(t, err, &pe)
		require.Equal(t, "AKX02", pe.Code)
	}
	var same bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT id=$2 AND origin_server_ts=$3 AND tx::text=$4
 AND request_hash=$5 AND sender_id=$6 AND owner_actor_id IS NULL FROM message WHERE id=$1`, id, event, timestamp, writer, hash, author).Scan(&same))
	require.True(t, same)
	_, err = pool.Exec(ctx, `DELETE FROM message WHERE id=$1`, id)
	var pe *pgconn.PgError
	require.ErrorAs(t, err, &pe)
	require.Equal(t, "23503", pe.Code)
}

func TestMessageTerminalRedactionPreservesStructuralIntegrity(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	room, author, _ := modelRoom(t, pool)
	body := func(v string) string { return `{"body":"` + v + `","refs":{"actors":[],"subjects":[]}}` }
	original, err := writeModelMessage(pool, modelMessageWrite{actor: author, scope: room, kind: "text", body: body("original"), txn: "original"})
	require.NoError(t, err)
	replace, redact := "replace", "redaction"
	edits := make([]uuid.UUID, 0, 2)
	for _, v := range []string{"edit1", "edit2"} {
		id, e := writeModelMessage(pool, modelMessageWrite{actor: author, scope: room, kind: "replace", target: &original, relation: &replace, body: body(v), txn: v})
		require.NoError(t, e)
		edits = append(edits, id)
	}
	for _, target := range []uuid.UUID{edits[1], edits[0], original} {
		_, err = writeModelMessage(pool, modelMessageWrite{actor: author, scope: room, kind: "redaction", target: &target, relation: &redact, body: `{"refs":{"actors":[],"subjects":[]}}`, txn: "redact-" + target.String()})
		require.NoError(t, err)
	}
	var retained int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message WHERE (id=$1 OR relation_id=$1) AND payload ? 'body'`, original).Scan(&retained))
	require.Zero(t, retained)
	receipt := "receipt"
	_, err = writeModelMessage(pool, modelMessageWrite{actor: author, scope: room, kind: "receipt", target: &original, relation: &receipt, key: author.String() + "|m.read|unthreaded", body: `{"category":"unthreaded","refs":{"actors":[],"subjects":[]}}`})
	require.NoError(t, err, "read progress may target a redacted timeline position")
}

func TestMessageBodiesRefuseDirectOverwriteAndScrub(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := context.Background()
	room, author, _ := modelRoom(t, pool)
	original, err := writeModelMessage(pool, modelMessageWrite{actor: author, scope: room, kind: "text", body: `{"body":"original","refs":{"actors":[],"subjects":[]}}`, txn: "original"})
	require.NoError(t, err)
	replace := "replace"
	revision, err := writeModelMessage(pool, modelMessageWrite{actor: author, scope: room, kind: "replace", target: &original, relation: &replace, body: `{"body":"revision","refs":{"actors":[],"subjects":[]}}`, txn: "revision"})
	require.NoError(t, err)
	for _, id := range []uuid.UUID{original, revision} {
		for _, payload := range []string{`{"body":"overwritten","refs":{"actors":[],"subjects":[]}}`, `{"refs":{"actors":[],"subjects":[]}}`} {
			_, err = pool.Exec(ctx, `UPDATE message SET payload=$2::jsonb WHERE id=$1`, id, payload)
			require.Error(t, err, "raw overwrite and raw scrub must both fail")
		}
	}
}

func TestReadProgressTargetsTimelineOnly(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	room, author, other := modelRoom(t, pool)
	original, err := writeModelMessage(pool, modelMessageWrite{actor: author, scope: room, kind: "text", body: `{"body":"original","refs":{"actors":[],"subjects":[]}}`, txn: "original"})
	require.NoError(t, err)
	redaction, receipt, fullyRead := "redaction", "receipt", "fully_read"
	_, err = writeModelMessage(pool, modelMessageWrite{actor: author, scope: room, kind: "redaction", target: &original, relation: &redaction, body: `{"refs":{"actors":[],"subjects":[]}}`, txn: "redaction"})
	require.NoError(t, err)
	for _, progress := range []modelMessageWrite{
		{actor: other, scope: room, kind: "receipt", relation: &receipt, key: other.String() + "|m.read|unthreaded", body: `{"category":"unthreaded","refs":{"actors":[],"subjects":[]}}`},
		{actor: other, owner: &other, scope: room, kind: "private_receipt", relation: &receipt, key: "m.read.private|unthreaded", body: `{"category":"unthreaded","refs":{"actors":[],"subjects":[]}}`},
		{actor: other, owner: &other, scope: room, kind: "fully_read", relation: &fullyRead, key: "m.fully_read", body: `{"refs":{"actors":[],"subjects":[]}}`},
	} {
		progress.target = &original
		_, e := writeModelMessage(pool, progress)
		require.NoError(t, e, "redacted timeline positions remain valid read progress")
	}
}

func TestMessageThreadRootAndRichTargetAreIndependent(t *testing.T) {
	t.Parallel()
	// relation_id+reply is the optional rich target, reply_root_id the explicit m.thread root.
	pool := testkit.RegistryDatabase(t)
	room, author, other := modelRoom(t, pool)
	reply, receipt := "reply", "receipt"
	write := func(in modelMessageWrite) (uuid.UUID, error) {
		if in.kind == "" {
			in.kind, in.txn = "text", uuid.NewString()
		}
		if in.scope == uuid.Nil {
			in.actor, in.scope = author, room
		}
		if in.target != nil && in.relation == nil {
			in.relation = &reply
		}
		if in.body == "" {
			in.body = `{"body":"m","refs":{"actors":[],"subjects":[]}}`
		}
		return writeModelMessage(pool, in)
	}
	ok := func(in modelMessageWrite) uuid.UUID {
		id, err := write(in)
		require.NoError(t, err)
		return id
	}
	flag := func(v string) string {
		return `{"body":"m","is_falling_back":` + v + `,"refs":{"actors":[],"subjects":[]}}`
	}
	root := ok(modelMessageWrite{})
	plain := ok(modelMessageWrite{target: &root})
	bare := ok(modelMessageWrite{root: &root})
	ok(modelMessageWrite{target: &root, root: &root, body: flag("true")})
	ok(modelMessageWrite{target: &bare, root: &root, body: flag("true")})
	ok(modelMessageWrite{root: &root, body: flag("false")})
	ok(modelMessageWrite{root: &plain})
	ok(modelMessageWrite{target: &plain})
	var stored [2]*uuid.UUID
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT relation_id,reply_root_id FROM message WHERE id=$1`, plain).Scan(&stored[0], &stored[1]))
	require.Equal(t, [2]*uuid.UUID{&root, nil}, stored, "a plain rich reply keeps its target and gains no root")
	category := "root:" + root.String()
	ok(modelMessageWrite{actor: other, scope: room, kind: "receipt", target: &bare, relation: &receipt, root: &root, key: other.String() + "|m.read|" + category, body: `{"category":"` + category + `","refs":{"actors":[],"subjects":[]}}`})
	reaction := "reaction"
	ok(modelMessageWrite{actor: author, scope: room, kind: "reaction", txn: "reaction", target: &bare, relation: &reaction, body: `{"key":"like","refs":{"actors":[],"subjects":[]}}`})
}
