package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestNativeConversationThreadPagesAndBundlesUseExplicitRoots(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	store := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	creator, peer, member := creationTestActors(t, pool)
	ctx := conversationCreateActor(t.Context(), creator)
	newRoom := func(t *testing.T) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `INSERT INTO entity(entity_type,parent_id,created_by)
			SELECT 'room',id,$1 FROM entity WHERE entity_type='messaging' AND parent_id=platform_id() RETURNING id`, creator).Scan(&id); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO room(id,kind) VALUES($1,'group')`, id); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type)
			SELECT actor,$2,'member','user','room' FROM unnest($1::uuid[]) actor`, []uuid.UUID{creator, peer, member}, id)
			return err
		}))
		return id
	}
	room := newRoom(t)
	nextTimestamp := int64(1000)
	write := func(in modelMessageWrite) uuid.UUID {
		t.Helper()
		nextTimestamp++
		var id uuid.UUID
		require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `INSERT INTO message(scope_id, origin_server_ts, kind_id, sender_id, reply_root_id, relation_id, relation_kind,
				relation_root_id, payload)
				SELECT $1,$2,t.id,$3,$4,$5,$6,(SELECT COALESCE(p.relation_root_id, p.reply_root_id, p.id) FROM message p
				  WHERE p.id = $5 AND $6::text IN ('reaction', 'replace')),$7::jsonb FROM attribute_type t
				WHERE t.namespace='native' AND t.kind='message' AND t.name=$8 RETURNING id`,
				room, nextTimestamp, in.actor, in.root, in.target, in.relation, in.body, in.kind).Scan(&id)
		}))
		return id
	}
	body := `{"body":"text","refs":{"actors":[],"subjects":[]}}`
	first := write(modelMessageWrite{actor: creator, kind: "text", body: body})
	second := write(modelMessageWrite{actor: peer, kind: "text", body: body})
	threadReply := write(modelMessageWrite{actor: member, kind: "text", root: &first, body: body})
	reply, reaction := "reply", "reaction"
	plainReply := write(modelMessageWrite{actor: peer, kind: "text", target: &first, relation: &reply, body: body})
	write(modelMessageWrite{actor: peer, kind: "text", root: &second, body: body})
	annotation := write(modelMessageWrite{actor: peer, kind: "reaction", target: &threadReply, relation: &reaction,
		body: `{"key":"👍","refs":{"actors":[],"subjects":[]}}`})

	want := func(t *testing.T, page app.ConversationEventPage, ids ...uuid.UUID) {
		t.Helper()
		got := make([]uuid.UUID, len(page.Events))
		for i, event := range page.Events {
			got[i] = event.ID
		}
		require.Equal(t, ids, got)
	}

	page, err := store.ReadConversationThreads(ctx, app.ConversationThreadRead{Room: room, Limit: 1})
	require.NoError(t, err)
	want(t, page, second)
	require.Positive(t, page.Next)
	page, err = store.ReadConversationThreads(ctx, app.ConversationThreadRead{Room: room, Limit: 1, Before: &page.Next})
	require.NoError(t, err)
	want(t, page, first)
	require.Zero(t, page.Next)
	require.NotNil(t, page.Events[0].Thread)
	assert.Equal(t, 1, page.Events[0].Thread.Count)
	assert.Equal(t, threadReply, page.Events[0].Thread.Latest.ID)
	assert.True(t, page.Events[0].Thread.Participated)
	page, err = store.ReadConversationThreads(ctx, app.ConversationThreadRead{Room: room, Limit: 5, Participated: true})
	require.NoError(t, err)
	want(t, page, first)

	q := app.ConversationRelationRead{Room: room, Event: first, Depth: app.MaxRelationDepth, Limit: 2,
		Kinds: []string{"thread", "reaction", "replace"}}
	page, err = store.ReadConversationRelations(ctx, q)
	require.NoError(t, err)
	want(t, page, annotation, threadReply)
	assert.Equal(t, []app.MessageReactionSummary{{Key: "👍", Count: 1}}, page.Events[1].Annotations)
	assert.NotEqual(t, plainReply, page.Events[1].ID)
	contextPage, err := store.ReadConversationContext(ctx, app.RoomContextRequest{Room: room, Event: threadReply, Limit: 4})
	require.NoError(t, err)
	assert.Equal(t, threadReply, contextPage.Event.Original.ID)
	require.Len(t, contextPage.Before, 2)
	assert.Equal(t, second, contextPage.Before[0].Original.ID)
	assert.Equal(t, first, contextPage.Before[1].Original.ID)
	require.Len(t, contextPage.After, 2)
	assert.Equal(t, plainReply, contextPage.After[0].Original.ID)
	assert.Equal(t, []app.MessageReactionSummary{{Key: "👍", Count: 1}}, contextPage.Event.Original.Annotations)
	contextPage, err = store.ReadConversationContext(ctx, app.RoomContextRequest{Room: room, Event: threadReply})
	require.NoError(t, err)
	assert.Equal(t, threadReply, contextPage.Event.Original.ID)
	assert.Empty(t, contextPage.Before)
	assert.Empty(t, contextPage.After)
	assert.Equal(t, "1003", contextPage.Start)
	assert.Equal(t, contextPage.Start, contextPage.End)

	q.Forward, q.Limit = true, 1
	page, err = store.ReadConversationRelations(ctx, q)
	require.NoError(t, err)
	want(t, page, threadReply)
	q.From = &page.Next
	page, err = store.ReadConversationRelations(ctx, q)
	require.NoError(t, err)
	want(t, page, annotation)
	require.Zero(t, page.Next)

	outsider, _ := modelUser(t, pool)
	_, err = store.ReadConversationThreads(conversationCreateActor(t.Context(), outsider), app.ConversationThreadRead{Room: room, Limit: 5})
	require.ErrorIs(t, err, domain.ErrNotFound)

	t.Run("selective recursion and page bounds", func(t *testing.T) {
		req := app.ConversationRelationRead{Room: room, Event: first, Kinds: []string{"reaction"}, Limit: 5}
		page, err := store.ReadConversationRelations(ctx, req)
		require.NoError(t, err)
		require.Empty(t, page.Events, "the direct reply is not an annotation")
		req.Depth = app.MaxRelationDepth
		page, err = store.ReadConversationRelations(ctx, req)
		require.NoError(t, err)
		want(t, page, annotation)
		req.Limit = 0
		page, err = store.ReadConversationRelations(ctx, req)
		require.NoError(t, err)
		require.Empty(t, page.Events)
		require.Zero(t, page.Next)
		req.Limit = -1
		_, err = store.ReadConversationRelations(ctx, req)
		require.ErrorIs(t, err, domain.ErrInvalid)
		req.Limit, req.Kinds = 5, nil
		page, err = store.ReadConversationRelations(ctx, req)
		require.NoError(t, err)
		require.Empty(t, page.Events, "an unsupported relation kind never broadens the selection")
	})

	t.Run("an oversized context limit is served as 500 events split between the sides", func(t *testing.T) {
		center := newRoom(t)
		var event uuid.UUID
		require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `WITH events AS (
				INSERT INTO message(scope_id, origin_server_ts, kind_id, sender_id, payload)
				SELECT $1, ts, t.id, $2, $3::jsonb FROM generate_series(2000,3204) ts
				CROSS JOIN attribute_type t WHERE t.namespace='native' AND t.kind='message' AND t.name='text'
				RETURNING id, origin_server_ts
			) SELECT id FROM events WHERE origin_server_ts=2602`, center, creator, body).Scan(&event)
		}))
		// The client's one limit is clamped to 500 before it is split, never refused; each edge token is at its side's end.
		for _, tc := range []struct {
			limit, before, after int
			start, end           string
		}{{1000, 250, 250, "2352", "2852"}, {501, 250, 250, "2352", "2852"}, {499, 249, 250, "2353", "2852"}} {
			page, err := store.ReadConversationContext(ctx, app.RoomContextRequest{Room: center, Event: event, Limit: tc.limit})
			require.NoError(t, err)
			require.Len(t, page.Before, tc.before, "limit %d", tc.limit)
			require.Len(t, page.After, tc.after, "limit %d", tc.limit)
			assert.Equal(t, tc.start, page.Start, "limit %d", tc.limit)
			assert.Equal(t, tc.end, page.End, "limit %d", tc.limit)
		}
	})

	t.Run("an erased actor's replies, reactions and edits take what hangs below them", func(t *testing.T) {
		chat := newRoom(t)
		erased, _ := modelUser(t, pool)
		post := func(actor uuid.UUID, kind string, root, target *uuid.UUID) uuid.UUID {
			t.Helper()
			nextTimestamp++
			var relation *string
			if target != nil {
				relation = &kind
			}
			var id uuid.UUID
			require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id, origin_server_ts, kind_id, sender_id, reply_root_id,
				relation_id, relation_kind, relation_root_id, payload)
				SELECT $1,$2,t.id,$3,$4,$5,$6,(SELECT COALESCE(p.relation_root_id, p.reply_root_id, p.id) FROM message p WHERE p.id = $5),
				'{"body":"text","key":"👍","refs":{"actors":[],"subjects":[]}}' FROM attribute_type t
				WHERE t.namespace='native' AND t.kind='message' AND t.name=$7 RETURNING id`,
				chat, nextTimestamp, actor, root, target, relation, kind).Scan(&id))
			return id
		}
		root := post(creator, "text", nil, nil)
		reply := post(erased, "text", &root, nil)
		onReply := post(peer, "reaction", nil, &reply)
		onReaction := post(member, "reaction", nil, &onReply)
		replyEdit := post(erased, "replace", nil, &reply)
		onEdit := post(peer, "reaction", nil, &replyEdit)
		reaction := post(erased, "reaction", nil, &root)
		onErasedReaction := post(peer, "reaction", nil, &reaction)
		own := post(erased, "text", nil, nil)
		onOwn := post(peer, "reaction", nil, &own)
		ownAnswer := post(peer, "text", &own, nil)
		recursive := func(event uuid.UUID) []uuid.UUID {
			t.Helper()
			page, err := store.ReadConversationRelations(ctx, app.ConversationRelationRead{Room: chat, Event: event,
				Depth: app.MaxRelationDepth, Limit: 50, Kinds: []string{"thread", "reaction", "replace"}})
			require.NoError(t, err)
			ids := make([]uuid.UUID, 0, len(page.Events))
			for _, record := range page.Events {
				ids = append(ids, record.ID)
			}
			return ids
		}
		require.Equal(t, []uuid.UUID{onErasedReaction, reaction, onEdit, replyEdit, onReaction, onReply, reply}, recursive(root))
		require.Equal(t, []uuid.UUID{onEdit, replyEdit, onReaction, onReply}, recursive(reply), "an event inside a chain walks its own levels")

		require.NoError(t, store.inTx(ctx, store.source, func(ctx context.Context, tx *pgscope.View) error {
			return (&transaction{store.BindView(tx)}).scrubActorMessageBodies(ctx, []uuid.UUID{erased})
		}))
		rows, err := pool.Query(ctx, `SELECT id FROM message WHERE scope_id = $1`, chat)
		require.NoError(t, err)
		kept, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		require.NoError(t, err)
		require.ElementsMatch(t, []uuid.UUID{root, reply, reaction, own, onOwn, ownAnswer}, kept,
			"the erased reply and reaction stay as stubs; what hung below them is gone; the erased root keeps its relations")
		require.Empty(t, recursive(root), "the walk skipped the erased stubs and all below them")
		require.Equal(t, []uuid.UUID{ownAnswer, onOwn}, recursive(own), "an erased root's relations stay readable, as before")
	})

	t.Run("room boundaries and current read", func(t *testing.T) {
		otherRoom := newRoom(t)
		_, err := store.ReadConversationContext(ctx, app.RoomContextRequest{Room: otherRoom, Event: first})
		require.ErrorIs(t, err, domain.ErrNotFound)
		_, err = store.ReadConversationRelations(ctx, app.ConversationRelationRead{Room: otherRoom, Event: first, Limit: 5, Kinds: []string{"thread"}})
		require.ErrorIs(t, err, domain.ErrNotFound)
		prior, err := store.ReadConversationThreads(ctx, app.ConversationThreadRead{Room: room, Limit: 1})
		require.NoError(t, err)
		require.Positive(t, prior.Next)
		require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2`, creator, room)
			return err
		}))
		_, err = store.ReadConversationThreads(ctx, app.ConversationThreadRead{Room: room, Limit: 1, Before: &prior.Next})
		require.ErrorIs(t, err, domain.ErrNotFound, "a page boundary cannot carry yesterday's access")
		_, err = store.ReadConversationContext(ctx, app.RoomContextRequest{Room: room, Event: first})
		require.ErrorIs(t, err, domain.ErrNotFound)
	})
}
