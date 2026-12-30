package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit"
)

func TestCardMessageTextProbesFollowPageAndSelection(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user := createTestUser(t, ctx, pool, "card-plan", "card-plan@example.test")
	other := createTestUser(t, ctx, pool, "card-plan-other", "card-plan-other@example.test")
	var space, room uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'card-plan','Card plan',$1,$2,$3)`,
		activityFacts, user.AccountID, user.UserID).Scan(&space))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO room(id,kind)
		VALUES(create_entity_with_profile('room',$1,NULL,'Updates',p_created_by=>$2),'updates') RETURNING id`,
		space, user.UserID).Scan(&room))
	_, err := pool.Exec(ctx, `WITH originals AS (
	  INSERT INTO message (scope_id,kind_id,sender_id,origin_server_ts,payload)
	  SELECT $1,id,$2,n,'{"body":"Original","refs":{}}'
	  FROM attribute_type CROSS JOIN generate_series(1,100) n WHERE namespace='native' AND kind='message' AND name='text'
	  RETURNING id,origin_server_ts
	), edits AS (
	  INSERT INTO message (scope_id,kind_id,sender_id,origin_server_ts,payload,relation_id,relation_kind)
	  SELECT $1,t.id,$2,100+m.origin_server_ts,'{"body":"Edited","refs":{}}',m.id,'replace'
	  FROM originals m CROSS JOIN attribute_type t WHERE t.namespace='native' AND t.kind='message' AND t.name='replace'
	), inbox AS (
	  INSERT INTO notification(id,recipient_id,outbox_id,type_id,payload,created_at)
	  SELECT uuidv7(),$2,m.origin_server_ts,t.id,
	    jsonb_build_object('refs',jsonb_build_object('spaces',ARRAY[$3::uuid],'rooms',ARRAY[$1::uuid],'messages',ARRAY[m.id])),
	    now() - m.origin_server_ts*interval '1 second'
	  FROM originals m CROSS JOIN attribute_type t WHERE t.namespace='core' AND t.kind='notification' AND t.name='space_communication_updates'
	)
	INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,payload,created_at)
	SELECT 'update-sent',$2,$1,$3,$3,jsonb_build_object('message_id',id),now()-origin_server_ts*interval '1 second'
	FROM originals`, room, user.UserID, space)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `WITH older_inbox AS (
	  INSERT INTO notification(id,recipient_id,outbox_id,type_id,payload)
	  SELECT uuidv7(),$1,n,id,'{}' FROM attribute_type CROSS JOIN generate_series(1,3000) n
	  WHERE namespace='core' AND kind='notification' AND name='space_communication_updates'
	)
	INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,payload)
	SELECT 'seen',$1,$2,platform_id(),platform_id(),'{}' FROM generate_series(1,3000)`, other.UserID, space)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `ANALYZE message,notification,activity`)
	require.NoError(t, err)

	tx := activityViewerTx(t, pool, user.UserID, "force_custom_plan")
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	probe := &cardMessagePlan{Tx: tx}
	q := sqlc.New(probe)
	inbox := sqlc.NotificationInboxParams{
		Recipient: user.UserID, InboxDays: 90, InboxCap: 100, ContactSource: "contact.message.v1", Privilege: "READ",
	}
	for _, tc := range []struct {
		name        string
		limit       *int32
		text, media bool
		wantRows    int
		wantReads   int
		wantEdits   int
		space       *uuid.UUID
		states      []string
	}{
		{"page", new(int32(11)), true, true, 11, 10, 10, nil, nil},
		{"page with media kind only", new(int32(11)), false, true, 11, 10, 0, nil, nil},
		{"page without message fields", new(int32(11)), false, false, 11, 0, 0, nil, nil},
		{"count and mark eligibility", nil, false, false, 100, 0, 0, nil, nil},
		{"page in the space", new(int32(11)), true, true, 11, 10, 10, &space, []string{"unread"}},
		{"page in another space", new(int32(11)), true, true, 0, 0, 0, new(uuid.New()), nil},
		{"unread counts", nil, false, false, 100, 0, 0, nil, []string{"unread"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inbox.PageLimit, inbox.WithMessageText = tc.limit, tc.text
			inbox.WithMessageMediaKind, inbox.Space, inbox.States = tc.media, tc.space, tc.states
			rows, err := q.NotificationInbox(ctx, inbox)
			require.NoError(t, err)
			require.Len(t, rows, tc.wantRows)
			probe.assertMessageProbes(t, tc.wantReads, tc.wantEdits)
			for i, row := range rows {
				require.Equal(t, i < tc.wantEdits, row.HasMessageText)
				require.Empty(t, row.MessageMediaType)
			}
		})
	}
	for _, withText := range []bool{false, true} {
		want := 0
		if withText {
			want = 10
		}
		rows, err := q.ReadActivityPage(ctx, sqlc.ReadActivityPageParams{Space: &space, PageLimit: 11, WithMessageText: withText})
		require.NoError(t, err)
		require.Len(t, rows, 11)
		probe.assertMessageProbes(t, want, want)
	}
}

func TestContactBodyProbesFollowPageAndSelection(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user := createTestUser(t, ctx, pool, "contact-plan", "contact-plan@example.test")
	sender := createTestUser(t, ctx, pool, "contact-plan-sender", "contact-plan-sender@example.test")
	_, err := pool.Exec(ctx, `WITH contacts AS (
	  INSERT INTO message (scope_id,kind_id,sender_id,origin_server_ts,payload)
	  SELECT $1,id,$2,n,'{"body":"Contact message","refs":{"actors":[],"subjects":[]}}'
	  FROM attribute_type CROSS JOIN generate_series(1,100) n WHERE namespace='native' AND kind='message' AND name='contact'
	  RETURNING id,origin_server_ts
	)
	INSERT INTO notification(id,recipient_id,outbox_id,type_id,payload,created_at)
	SELECT uuidv7(),$1,m.origin_server_ts,t.id,jsonb_build_object('refs',jsonb_build_object('messages',ARRAY[m.id])),
	       now()-m.origin_server_ts*interval '1 second'
	FROM contacts m CROSS JOIN attribute_type t WHERE t.namespace='core' AND t.kind='notification' AND t.name='message_received'`,
		user.UserID, sender.UserID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `WITH other_messages AS (
	  INSERT INTO message (scope_id,kind_id,sender_id,origin_server_ts,payload)
	  SELECT $1,id,$2,n,'{"body":"Unrelated","refs":{"actors":[],"subjects":[]}}'
	  FROM attribute_type CROSS JOIN generate_series(1,3000) n WHERE namespace='native' AND kind='message' AND name='contact'
	)
	INSERT INTO notification(id,recipient_id,outbox_id,type_id,payload)
	SELECT uuidv7(),$1,n,id,'{}' FROM attribute_type CROSS JOIN generate_series(1,3000) n
	WHERE namespace='core' AND kind='notification' AND name='message_received'`, sender.UserID, user.UserID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `ANALYZE message,notification`)
	require.NoError(t, err)

	tx := activityViewerTx(t, pool, user.UserID, "force_custom_plan")
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	probe := &cardMessagePlan{Tx: tx}
	q := sqlc.New(probe)
	inbox := sqlc.NotificationInboxParams{
		Recipient: user.UserID, InboxDays: 90, InboxCap: 100, ContactSource: "contact.message.v1", Privilege: "READ",
	}
	for _, tc := range []struct {
		name       string
		limit      *int32
		categories []string
		payload    bool
		wantRows   int
		wantBodies int
	}{
		{"empty page with payload", new(int32(11)), []string{"platform"}, true, 0, 0},
		{"page without payload", new(int32(11)), nil, false, 11, 0},
		{"page with payload", new(int32(11)), nil, true, 11, 10},
		{"count and mark eligibility", nil, nil, false, 100, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inbox.PageLimit, inbox.Categories, inbox.WithPayload = tc.limit, tc.categories, tc.payload
			rows, err := q.NotificationInbox(ctx, inbox)
			require.NoError(t, err)
			require.Len(t, rows, tc.wantRows)
			reads := probe.messageProbes()
			t.Logf("contact scope probes %.0f, contact body probes %.0f", reads["contact_scope_message"], reads["contact_body_message"])
			require.Equal(t, float64(100), reads["contact_scope_message"])
			require.Equal(t, float64(tc.wantBodies), reads["contact_body_message"])
			for i, row := range rows {
				require.Equal(t, i < tc.wantBodies, row.HasContact)
				if row.HasContact {
					require.Equal(t, "Contact message", row.ContactBody)
				} else {
					require.Empty(t, row.ContactBody)
				}
			}
		})
	}
}

// A populated inbox mixing purposes reads each purpose at most once, by key, on every page, under the generic plan a
// cached statement runs: the retained rows are scanned once to name their purposes and once for the page, never once
// per row or per purpose.
func TestNotificationInboxReadsEachPurposeOnce(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user := createTestUser(t, ctx, pool, "inbox-purposes", "inbox-purposes@example.test")
	var space uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'inbox-purposes','Inbox purposes',$1,$2,$3)`,
		activityFacts, user.AccountID, user.UserID).Scan(&space))
	// a full inbox among others like it, five purposes in turn
	_, err := pool.Exec(ctx, `WITH others AS (
	  SELECT (create_user_graph('inbox-purposes-'||g,'inbox-purposes-'||g||'@example.test','Test','User','inbox-purposes-'||g)->>'user_id')::uuid AS id
	  FROM generate_series(1,25) g
	)
	INSERT INTO notification(id,recipient_id,outbox_id,type_id,payload,created_at)
	SELECT uuidv7(),r.id,n,t.id,jsonb_build_object('refs',jsonb_build_object('spaces',ARRAY[$2::uuid])),now()-n*interval '1 minute'
	FROM (SELECT $1::uuid UNION ALL SELECT id FROM others) r(id) CROSS JOIN generate_series(1,100) n
	JOIN attribute_type t ON t.namespace='core' AND t.kind='notification' AND t.name=(ARRAY['mention','forum_discussion',
	 'platform_admin_space_created','space_communication_updates','post_published'])[n%5+1]`, user.UserID, space)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `ANALYZE notification,attribute_type`)
	require.NoError(t, err)

	tx := activityViewerTx(t, pool, user.UserID, "force_generic_plan")
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	probe := &cardMessagePlan{Tx: tx}
	q := sqlc.New(probe)
	inbox := sqlc.NotificationInboxParams{
		Recipient: user.UserID, InboxDays: 90, InboxCap: 100, ContactSource: "contact.message.v1", Privilege: "READ",
	}
	for _, tc := range []struct {
		name     string
		limit    *int32
		wantRows int
	}{
		{"page", new(int32(11)), 11},
		{"max page", new(int32(100)), 100},
		{"unpaged", nil, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inbox.PageLimit = tc.limit
			rows, err := q.NotificationInbox(ctx, inbox)
			require.NoError(t, err)
			require.Len(t, rows, tc.wantRows)
			reads := map[string]float64{}
			var visit func(planNode)
			visit = func(scan planNode) {
				if scan.Relation == "attribute_type" || scan.CTE == "retained" {
					reads[scan.Relation+scan.CTE] += scan.loops()
				}
				if scan.Relation == "attribute_type" { // by its key: an index or bitmap condition on the purpose id, never a scan of the table
					require.Contains(t, scan.IndexCond+scan.RecheckCond, "id = ", "%s on attribute_type", scan.Kind)
				}
				for _, child := range scan.Children {
					visit(child)
				}
			}
			visit(probe.plan)
			require.LessOrEqual(t, reads["attribute_type"], float64(5), "at most one keyed read per purpose")
			require.Equal(t, float64(2), reads["retained"], "the retained rows read once for their purposes and once for the page")
		})
	}
}

type cardMessagePlan struct {
	pgx.Tx
	plan planNode
}

func (p *cardMessagePlan) Query(ctx context.Context, query string, args ...any) (pgx.Rows, error) {
	var raw []byte
	if err := p.Tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+query, args...).Scan(&raw); err != nil {
		return nil, err
	}
	var plan []planNotice
	if err := json.Unmarshal(raw, &plan); err != nil {
		return nil, err
	}
	p.plan = plan[0].Plan
	return p.Tx.Query(ctx, query, args...)
}

func (p *cardMessagePlan) messageProbes() map[string]float64 {
	reads := map[string]float64{}
	var visit func(planNode)
	visit = func(scan planNode) {
		if scan.Relation == "message" {
			if scan.Index == "idx_message_relation" {
				reads["edits"] += scan.loops()
			} else {
				reads[scan.Alias] += scan.loops()
			}
		}
		for _, child := range scan.Children {
			visit(child)
		}
	}
	visit(p.plan)
	return reads
}

func (p *cardMessagePlan) assertMessageProbes(t *testing.T, wantReads, wantEdits int) {
	t.Helper()
	reads := p.messageProbes()
	delete(reads, "contact_scope_message")
	delete(reads, "contact_body_message")
	edits := reads["edits"]
	delete(reads, "edits")
	var messages float64
	for _, count := range reads {
		messages += count
	}
	t.Logf("message probes %.0f, edit probes %.0f", messages, edits)
	require.Equal(t, float64(wantReads), messages)
	require.Equal(t, float64(wantEdits), edits)
}

// The card statement reads an inbox page and the faces of its first rows' references only (#467): the over-fetched row
// tells whether a next page exists and its reference is not faced. The package's plan audit checks the statement's executed
// and generic plans.
func TestNotificationCardsFaceOnlyTheFirstRowsReferences(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user := createTestUser(t, ctx, pool, "inbox-cards", "inbox-cards@example.test")
	var space uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'inbox-cards','Inbox cards',$1,$2,$3)`,
		activityFacts, user.AccountID, user.UserID).Scan(&space))
	posts := make([]uuid.UUID, 3)
	for i := range posts {
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO post(id,content_kind) VALUES(
 create_entity_with_profile('post',$1,NULL,'Inbox card post',p_created_by=>$2),'text') RETURNING id`, space, user.UserID).Scan(&posts[i]))
	}
	// newest first: two cards, a row naming no reference, and the over-fetched row of a three-card page
	for i, refs := range []string{
		fmt.Sprintf(`{"actors":[%q],"spaces":[%q],"posts":[%q]}`, user.UserID, space, posts[0]),
		fmt.Sprintf(`{"actors":[%q],"spaces":[%q],"posts":[%q]}`, user.UserID, space, posts[1]), `{}`,
		fmt.Sprintf(`{"posts":[%q]}`, posts[2]),
	} {
		_, err := pool.Exec(ctx, `INSERT INTO notification(id,recipient_id,outbox_id,type_id,payload,created_at)
		 SELECT uuidv7(),$1,$2::bigint,id,jsonb_build_object('refs',$3::jsonb),now()-$2::int*interval '1 minute'
		 FROM attribute_type WHERE namespace='core' AND kind='notification' AND name='mention'`, user.UserID, i+1, refs)
		require.NoError(t, err)
	}
	store := registeredStore(t, pgscope.New(pool))
	card := app.SpaceSelection{Fields: []string{"id", "url", "about", "displayName", "can", "content", "docType", "engine", "contentKind"},
		Can: []string{"read", "edit"}, ActorFields: []string{"id"}, Parents: true, ReferencePaths: []string{"about.displayName", "can.read"},
		CommentRoom: &app.SpaceSelection{Fields: []string{"id"}}, PostFields: app.PostReadFields{Content: true,
			Selected: []string{"url", "about", "can", "content"}, DocumentFields: []string{"id", "docType", "engine", "can"}, PollVotes: true,
			ContributorRefsOnly: true, PostCan: []string{"read"}, DocumentCan: []string{"read", "edit"}}}
	limit := int32(4)
	var page *app.NotificationCardPage
	bound := app.WithActor(ctx, app.ActorContext{Requester: user.UserID, Effective: user.UserID})
	require.NoError(t, store.WithReadScope(bound, func(ctx context.Context) error {
		var err error
		page, err = store.Notifications().NotificationCards(ctx, user.UserID, app.NotificationInboxQuery{Limit: &limit}, card)
		return err
	}))
	require.NotNil(t, page, "the card inbox's selection is inside the card envelope")
	require.Len(t, page.Rows, 4, "the page holds its first rows and the over-fetched one")
	for _, id := range []uuid.UUID{user.UserID, space, posts[0], posts[1]} {
		require.Contains(t, page.Listing.Headers, id, "a first row's reference is faced")
	}
	require.NotContains(t, page.Listing.Headers, posts[2], "the over-fetched row's reference is not faced")
	// after the two cards, a one-row page holds the row naming nothing; only its over-fetched row names a post
	limit, after := int32(2), page.Rows[1]
	require.NoError(t, store.WithReadScope(bound, func(ctx context.Context) error {
		var err error
		page, err = store.Notifications().NotificationCards(ctx, user.UserID,
			app.NotificationInboxQuery{Limit: &limit, AfterCreated: &after.CreatedAt, AfterID: &after.ID}, card)
		return err
	}))
	require.Len(t, page.Rows, 2, "the row naming nothing and the over-fetched one")
	require.Empty(t, page.Listing.Headers)
	require.Empty(t, page.Listing.Order, "no first row names a reference: the statement returns no face row, not even the face read's envelope")
}

// A post's content link carries its file only when a link's file is selected: a card selecting no link field reads the link
// (its content still resolves) and asks no file read verdict, while a selection of Link.file reads the file as before.
func TestContentLinksReadTheirFileOnlyWhenSelected(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	user := createTestUser(t, ctx, pool, "link-files", "link-files@example.test")
	var space, post, file uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'link-files','Link files',$1,$2,$3)`,
		activityFacts, user.AccountID, user.UserID).Scan(&space))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO post(id,content_kind) VALUES(
 create_entity_with_profile('post',$1,NULL,'Link post',p_created_by=>$2),'link') RETURNING id`, space, user.UserID).Scan(&post))
	hash := sha256.Sum256([]byte("link file " + post.String()))
	_, err := pool.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,gen_random_uuid()::text,4,true)`, hash[:])
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,owner_entity_id,content_metadata)
	 VALUES(entity_bucket($1),$2,'application/pdf',4,'link.pdf',$3,$1,'{"format":"x","format_version":1}') RETURNING id`, post, hash[:], user.UserID).Scan(&file))
	_, err = pool.Exec(ctx, `INSERT INTO link(owner_entity_id,role,uri,file_id,created_by)
	 SELECT $1,t.id,'https://link.test/',$2,$3 FROM attribute_type t WHERE t.namespace='core.link_role' AND t.name='item'`, post, file, user.UserID)
	require.NoError(t, err)
	store := registeredStore(t, pgscope.New(pool))
	card := app.SpaceSelection{Fields: []string{"id", "url", "about", "displayName", "can", "content", "contentKind"}, Can: []string{"read"},
		ActorFields: []string{"id"}, PostFields: app.PostReadFields{Content: true, Selected: []string{"url", "about", "can", "content"}}}
	contentLink := func(selection app.SpaceSelection) (*bool, *string, *uuid.UUID) {
		t.Helper()
		query := app.SubtreeQuery{IDs: []uuid.UUID{post}, Keyed: true, Selection: selection}
		params, _ := store.fullPageParams(&query, nil, nil, 1)
		require.True(t, cardFaces(params))
		var uri *string
		var linked *uuid.UUID
		bound := app.WithActor(ctx, app.ActorContext{Requester: user.UserID, Effective: user.UserID})
		require.NoError(t, store.WithReadTransaction(bound, func(ctx context.Context, b *BoundStore) error {
			rows, err := b.q.ReadCardFaces(ctx, cardFacesParams(params))
			for _, row := range rows {
				if row.MetaCarrier == "link_role" && row.MetaOwner.Valid && uuid.UUID(row.MetaOwner.Bytes) == post {
					uri, linked = row.MetaURI, row.MetaFileID
				}
			}
			return err
		}))
		return params.MetaLinkFiles, uri, linked
	}
	files, uri, linked := contentLink(card)
	require.Equal(t, new(bool), files, "a card selecting no link file asks for none")
	require.Equal(t, "https://link.test/", *uri, "the content link is read, so its content resolves")
	require.Nil(t, linked, "its file is not read")
	card.PostFields.LinkFiles = true
	files, uri, linked = contentLink(card)
	require.Nil(t, files, "a selected Link.file keeps the read")
	require.Equal(t, "https://link.test/", *uri)
	require.Equal(t, &file, linked, "the content link carries its readable file")
}
