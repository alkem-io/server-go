package postgres

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/reporting"
	"github.com/alkem-io/server-go/internal/testkit"
)

// reportingTree is a seeded L0 → subspace → callouts → responses tree with the rooms and content reporting reads.
type reportingTree struct {
	pool                                                                               *pgxpool.Pool
	store                                                                              *Store
	owner, l0, sub, updates, poll, form, text, task, linkPost, doc                     uuid.UUID
	whiteboard, link, pollRoom, textRoom, taskRoom, org, vc, guest, board, links, docs uuid.UUID
}

func newReportingTree(t *testing.T) reportingTree {
	t.Helper()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	tree := reportingTree{pool: pool}
	var account, platform uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT platform_id()`).Scan(&platform))
	require.NoError(t, pool.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid
 FROM create_user_graph($1,'Reporter@Alkem.io','Report','Owner','Report Owner') g`, "reporting-owner-"+uuid.NewString()[:8]).Scan(&tree.owner, &account))
	owner := app.ActingIdentity{Requester: tree.owner, Effective: tree.owner}
	require.NoError(t, pgx.BeginFunc(app.WithActor(ctx, app.ActorContext{Requester: tree.owner, Effective: tree.owner}), pool, func(tx pgx.Tx) error {
		if err := pgscope.SetActorContext(ctx, tx, owner); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT set_write_actor($1)`, tree.owner); err != nil {
			return err
		}
		space := func(parent uuid.UUID, name string, into *uuid.UUID) error {
			return tx.QueryRow(ctx, `SELECT create_space_graph($1,$2,$3,
 '{"allow_subspaces":true,"allow_callouts":true,"inherit_membership":true,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,"visibility":"active"}',
 p_account=>CASE WHEN $1=platform_id() THEN $4::uuid END,p_created_by=>$5)`,
				parent, "reporting-"+uuid.NewString()[:8], name, account, tree.owner).Scan(into)
		}
		post := func(parent uuid.UUID, kind, responses, name string, into *uuid.UUID) error {
			if err := tx.QueryRow(ctx, `INSERT INTO post(id,content_kind,allowed_response_types,response_defaults,response_policy)
 VALUES(create_entity_with_profile('post',$1,NULL,$4,p_created_by=>$5),$2::text::authz_entity_kind,
 CASE $3::text WHEN 'document' THEN ARRAY['whiteboard'] WHEN 'text' THEN ARRAY['post'] ELSE '{}'::text[] END,CASE WHEN $2::text='form' THEN '{"title":"Form title"}'::jsonb END,
 CASE WHEN $3::text='document' THEN '{"allowed_document_types":["excalidraw"]}'::jsonb ELSE '{}' END) RETURNING id`,
				parent, kind, responses, name, tree.owner).Scan(into); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'published')::authz_scalar
 WHERE entity_id=$1 AND fact_id='draft_filter'`, *into)
			return err
		}
		room := func(parent uuid.UUID, kind string, into *uuid.UUID) error {
			return tx.QueryRow(ctx, `INSERT INTO room(id,kind) VALUES(create_entity_with_profile('room',$1,NULL,'Room',p_created_by=>$3),$2::text::authz_entity_kind)
 RETURNING id`, parent, kind, tree.owner).Scan(into)
		}
		for _, step := range []func() error{
			func() error { return space(platform, "Reporting L0", &tree.l0) },
			func() error { return space(tree.l0, "Reporting subspace", &tree.sub) },
			func() error { return room(tree.l0, "updates", &tree.updates) },
			func() error { return post(tree.sub, "poll", "text", "Poll callout", &tree.poll) },
			func() error { return post(tree.sub, "form", "form_response", "Form callout", &tree.form) },
			func() error { return post(tree.sub, "task_board", "task", "Board callout", &tree.board) },
			func() error { return post(tree.sub, "text", "link", "Link callout", &tree.links) },
			func() error { return post(tree.sub, "text", "document", "Document callout", &tree.docs) },
			func() error { return room(tree.poll, "comments", &tree.pollRoom) },
			func() error { return post(tree.poll, "text", "", "Text response", &tree.text) },
			func() error { return post(tree.board, "task", "", "Task response", &tree.task) },
			func() error { return post(tree.links, "link", "", "Link response", &tree.linkPost) },
			func() error { return post(tree.docs, "document", "", "Board response", &tree.doc) },
			func() error { return room(tree.text, "comments", &tree.textRoom) },
			func() error { return room(tree.task, "comments", &tree.taskRoom) },
			func() error {
				_, err := tx.Exec(ctx, `INSERT INTO choice_set(attribute_type_id,owner_entity_id,settings)
 SELECT id,$1,'{"question":"Which one?"}' FROM attribute_type WHERE namespace='core' AND name='poll_option'`, tree.poll)
				return err
			},
			func() error {
				return tx.QueryRow(ctx, `INSERT INTO document(id,doc_type) VALUES(create_entity_with_profile('document',$1,'board-handle','Board',
 p_created_by=>$2,p_doc_type=>'excalidraw'),'excalidraw') RETURNING id`, tree.doc, tree.owner).Scan(&tree.whiteboard)
			},
			func() error {
				return tx.QueryRow(ctx, `INSERT INTO link(owner_entity_id,role,uri,title) SELECT $1,id,'https://example.test','Link title'
 FROM attribute_type WHERE namespace='core.link_role' AND name='item' RETURNING id`, tree.linkPost).Scan(&tree.link)
			},
		} {
			if err := step(); err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_organization($1,'Reporting org',p_created_by=>$2)->>'organization_id')::uuid`,
		"reporting-org-"+uuid.NewString()[:8], tree.owner).Scan(&tree.org))
	tree.vc = uuid.New()
	_, err := pool.Exec(ctx, `INSERT INTO entity(id,entity_type,parent_id,created_by) VALUES($1,'virtual_contributor',$3,$2)`, tree.vc, tree.owner, account)
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_guest_graph('Guest Name','reporting-session',now()+interval '1 hour')`).Scan(&tree.guest))
	source := pgscope.New(pool)
	data, err := LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	tree.store = NewStore(source, deploymentconfig.DefaultCorePolicy())
	tree.store.SetRegistry(data)
	return tree
}

func TestReportingFreezesProducerFacts(t *testing.T) {
	t.Parallel()
	tree := newReportingTree(t)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: tree.owner, Effective: tree.org})
	makePost := func(name string, id, parent uuid.UUID, kind string) kind.OutboxEvent {
		t.Helper()
		event, err := app.PostSubjectFact(name, app.VerdictActor(ctx), id, parent, &tree.l0, kind, "", "", time.Now(), false)
		require.NoError(t, err)
		return event
	}
	opened, err := app.DocumentOpened(tree.whiteboard, tree.owner)
	require.NoError(t, err)
	events := []kind.OutboxEvent{
		makePost("post.published.v1", tree.poll, tree.sub, "poll"),
		makePost("post.response.created.v1", tree.linkPost, tree.links, "link"),
		makePost("post.response.created.v1", tree.doc, tree.docs, "document"),
		opened,
	}
	var platform uuid.UUID
	require.NoError(t, tree.pool.QueryRow(ctx, `SELECT platform_id()`).Scan(&platform))
	require.NoError(t, tree.store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		root, err := tx.(*transaction).q.ReportingObservation(ctx, sqlc.ReportingObservationParams{Subjects: []uuid.UUID{platform}})
		require.NoError(t, err)
		require.Len(t, root, 1)
		require.Equal(t, platform, root[0].ParentID)
		return tx.Enqueue(ctx, events)
	}))
	type retained struct {
		Reporting reporting.Snapshot
		Actors    map[uuid.UUID]reporting.Actor `json:"actor_facts"`
	}
	load := func(event kind.OutboxEvent) retained {
		t.Helper()
		var raw []byte
		require.NoError(t, tree.pool.QueryRow(ctx, `SELECT payload FROM outbox WHERE kind=$1 AND aggregate_id=$2`, event.Kind, event.AggregateID).Scan(&raw))
		require.NotContains(t, string(raw), "Reporter@Alkem.io")
		var fact retained
		require.NoError(t, json.Unmarshal(raw, &fact))
		return fact
	}
	poll := load(events[0])
	require.Equal(t, "Which one?", poll.Reporting.Chain[0].PollQuestion)
	require.Equal(t, tree.l0, poll.Reporting.Chain[len(poll.Reporting.Chain)-2].ID)
	require.Equal(t, "platform", poll.Reporting.Chain[len(poll.Reporting.Chain)-1].EntityType)
	require.Len(t, poll.Actors, 1)
	require.Equal(t, "organization", poll.Actors[tree.org].EntityType)
	require.Equal(t, []reporting.Link{{ID: tree.link, Title: "Link title"}}, load(events[1]).Reporting.Links)
	require.Equal(t, []reporting.Document{{ID: tree.whiteboard, DocType: "excalidraw", Handle: "board-handle"}}, load(events[2]).Reporting.Docs)
	document := load(opened)
	require.Equal(t, "Board", document.Reporting.Chain[0].Name)
	require.True(t, document.Actors[tree.owner].Alkemio)
	_, err = tree.pool.Exec(ctx, `UPDATE profile SET display_name='Changed' WHERE entity_id=$1`, tree.whiteboard)
	require.NoError(t, err)
	require.Equal(t, document, load(opened))
}

func TestReportingContributionWritePlans(t *testing.T) {
	t.Parallel()
	tree := newReportingTree(t)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: tree.owner, Effective: tree.owner})
	var draft, post, gallery, file uuid.UUID
	require.NoError(t, tree.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role,draft_expires_at)
 VALUES(create_entity_with_profile('document',$1,NULL,'Office draft',p_created_by=>$2,p_doc_type=>'office_text'),
 'office_text','standalone',now()+interval '1 hour') RETURNING id`, tree.sub, tree.owner).Scan(&draft))
	require.NoError(t, tree.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'Office response',p_created_by=>$2),'document') RETURNING id`, tree.docs, tree.owner).Scan(&post))
	require.NoError(t, tree.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'Photos',p_created_by=>$2),'gallery') RETURNING id`, tree.sub, tree.owner).Scan(&gallery))
	require.NoError(t, tree.pool.QueryRow(ctx, `WITH b AS (
 INSERT INTO blob(content_hash,name,size,committed) VALUES(decode(repeat('a1',32),'hex'),repeat('a1',32),3,true) RETURNING content_hash)
 INSERT INTO file(bucket_id,content_hash,mime,size,name,content_metadata,created_by)
 SELECT $1,b.content_hash,'image/png',3,'photo.png','{"format":"image/png","format_version":1}',$2 FROM b RETURNING id`,
		gallery, tree.owner).Scan(&file))
	require.NoError(t, tree.store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		require.NoError(t, tx.Attributes().WriteAttributes(ctx, draft, tree.owner,
			[]app.AttributeInput{{Namespace: "core", Name: "office_draft_origin", Value: []byte(`"uploaded"`)}}))
		writer := tx.(*transaction)
		origin, err := writer.q.AdoptPostDraft(ctx, sqlc.AdoptPostDraftParams{
			Draft: draft, Space: tree.sub, Post: post, Role: "content", PostKind: sqlc.AuthzEntityKindDocument})
		require.NoError(t, err)
		require.Equal(t, "uploaded", origin)
		for _, want := range []int{1, 0} {
			events, err := writer.setGalleryItems(ctx, gallery, tree.owner, []galleryItem{{File: file, Name: "Photo", reportImage: true}})
			require.NoError(t, err)
			require.Len(t, events, want)
		}
		return tx.Enqueue(ctx, []kind.OutboxEvent{
			app.ContributionFact(ctx, kind.SpaceContentEdited, tree.sub, ""),
			app.ContributionFact(ctx, kind.OfficeCreated, draft, kind.OfficeOriginUploaded),
			app.ContributionFact(ctx, kind.OfficeReplaced, draft, ""),
			app.ContributionFact(ctx, kind.GalleryImageAdded, gallery, ""),
		})
	}))
}

func TestUpsertEntityAttributesMatchesRequestedPairs(t *testing.T) {
	t.Parallel()
	tree := newReportingTree(t)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: tree.owner, Effective: tree.owner})
	_, err := tree.pool.Exec(ctx, `INSERT INTO attribute_type(namespace,name,kind) VALUES
 ('test.first','one','setting'),('test.second','two','setting'),('test.first','two','setting')`)
	require.NoError(t, err)
	require.NoError(t, tree.store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		return tx.Attributes().WriteAttributes(ctx, tree.sub, tree.owner, []app.AttributeInput{
			{Namespace: "test.second", Name: "two", Value: []byte(`"second"`)},
			{Namespace: "test.first", Name: "one", Value: []byte(`"first"`)},
		})
	}))
	rows, err := tree.pool.Query(ctx, `SELECT t.namespace||'.'||t.name||':'||(a.value#>>'{}')
 FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE a.entity_id=$1 AND t.namespace IN ('test.first','test.second') ORDER BY t.namespace,t.name`, tree.sub)
	require.NoError(t, err)
	values, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Equal(t, []string{"test.first.one:first", "test.second.two:second"}, values)
}

func TestRetainedOutboxSourceChecksTheDeliveryGeneration(t *testing.T) {
	t.Parallel()
	tree := newReportingTree(t)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: tree.owner, Effective: tree.owner})
	fact, err := app.DocumentOpened(tree.whiteboard, tree.owner)
	require.NoError(t, err)
	require.NoError(t, tree.store.WithTx(ctx, func(ctx context.Context, tx app.Transaction) error {
		return tx.Enqueue(ctx, []kind.OutboxEvent{fact})
	}))
	var event app.OutboxMessage
	require.NoError(t, tree.pool.QueryRow(ctx, `UPDATE outbox SET redelivery=2 WHERE kind=$1 AND aggregate_id=$2
 RETURNING id,kind,aggregate_id,created_at`, fact.Kind, fact.AggregateID).Scan(
		&event.ID, &event.Kind, &event.AggregateID, &event.CreatedAt))
	for attempt, want := range map[int16]error{1: app.ErrOutboxAttemptStale, 3: app.ErrOutboxAttemptFuture} {
		event.Redelivery = attempt
		_, err := tree.store.ReportingPayload(ctx, event)
		require.ErrorIs(t, err, want)
		_, err = tree.store.MaterializeActivity(ctx, event)
		require.ErrorIs(t, err, want)
	}
	event.Redelivery = 2
	event.Payload = json.RawMessage(`{"document_id":null}`)
	payload, err := tree.store.ReportingPayload(ctx, event)
	require.NoError(t, err)
	require.Contains(t, string(payload), tree.whiteboard.String(), "the retained payload is authoritative")

	event.ID = -1
	_, err = tree.store.ReportingPayload(ctx, event)
	require.ErrorIs(t, err, app.ErrOutboxSourceMissing)
	_, err = tree.store.MaterializeActivity(ctx, event)
	require.ErrorIs(t, err, app.ErrOutboxSourceMissing)
}

type reportingTestRenderer struct{}

func (reportingTestRenderer) ClientEventBytes(record app.MessageRecord) (int, error) {
	return len(record.Payload), nil
}

// TestReportingChatFactForContentRooms proves the producer reporting relies on: a message (a reply included) in a
// comments or updates room writes chat.message.changed.v1 with operation sent, and an edit writes none.
func TestReportingChatFactForContentRooms(t *testing.T) {
	t.Parallel()
	tree := newReportingTree(t)
	f := (nativeIdentityFixture{pool: tree.pool, store: tree.store}).withBearer(t, tree.owner)
	ctx := f.context(t.Context())
	writer := app.NativeMessageService{Repository: tree.store.NativeMessageWriter(reportingTestRenderer{})}
	facts := func() (rooms []uuid.UUID) {
		rows, err := tree.pool.Query(ctx, `SELECT (payload->>'room_id')::uuid FROM outbox
 WHERE kind='chat.message.changed.v1' AND payload->>'operation'='sent' ORDER BY id`)
		require.NoError(t, err)
		rooms, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		require.NoError(t, err)
		return rooms
	}
	var first uuid.UUID
	for i, room := range []uuid.UUID{tree.pollRoom, tree.textRoom, tree.updates} {
		sent, err := writer.Send(ctx, app.SendMessageInput{RoomID: room, Body: "reported", TransactionID: "reporting-" + room.String()})
		require.NoError(t, err)
		if i == 0 {
			first = *sent.RecordID
		}
	}
	require.Equal(t, []uuid.UUID{tree.pollRoom, tree.textRoom, tree.updates}, facts())
	_, err := writer.Send(ctx, app.SendMessageInput{RoomID: tree.pollRoom, Body: "reply", ReplyTo: &first, TransactionID: "reporting-reply"})
	require.NoError(t, err)
	require.Len(t, facts(), 4, "a reply is reported as sent")
	_, err = writer.Edit(ctx, app.EditMessageInput{RoomID: tree.pollRoom, MessageID: first, Body: "edited", TransactionID: "reporting-edit"})
	require.NoError(t, err)
	var all int
	require.NoError(t, tree.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind='chat.message.changed.v1'`).Scan(&all))
	require.Equal(t, 4, all, "an edit writes no chat.message.changed.v1 fact")
	require.NoError(t, tree.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind LIKE 'activity.%'`).Scan(&all))
	require.Equal(t, 4, all, "a reply contributes once and an edit contributes nothing")
	delete(tree.store.producerKinds, "activity.discussion.comment.v1")
	_, err = writer.Send(ctx, app.SendMessageInput{RoomID: tree.pollRoom, Body: "rolled back", TransactionID: "failed-activity"})
	require.ErrorIs(t, err, domain.ErrKindUnbound)
	require.Len(t, facts(), 4, "failure of the activity enqueue rolls back the chat fact")
	var messages, summary int
	require.NoError(t, tree.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM message WHERE scope_id=$1), message_count FROM room WHERE id=$1`,
		tree.pollRoom).Scan(&messages, &summary))
	require.Equal(t, 3, messages, "only the original send, reply and edit committed")
	require.Equal(t, 2, summary, "the failed send did not bump the room summary")
}
