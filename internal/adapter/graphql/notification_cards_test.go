package graphql_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

const notificationCardsDocument = `query($first:Int!){notifications(first:$first){edges{node{
  id
  actor{id}
  space{id url about{displayName}}
  subject{id ... on Post{url about{displayName} room{id} can{read} content{
    ... on PollContent{question status deadline totalVotes myVotes options{id value sortOrder votes percentage mine}}
    ... on DocumentContent{document{id docType engine can{read edit}}}}}}
}}}}`

type notificationCard struct {
	ID    uuid.UUID
	Actor *struct{ ID uuid.UUID }
	Space *struct {
		ID    uuid.UUID
		URL   string
		About struct{ DisplayName string }
	}
	// a node's id, and the Post fields a card selects
	Subject *struct {
		ID      uuid.UUID
		URL     string
		About   struct{ DisplayName string }
		Room    *struct{ ID uuid.UUID }
		Can     struct{ Read bool }
		Content json.RawMessage
	}
}

// statementCapture keeps the SQL text and arguments of each named statement a request ran, beside the product tracer.
type statementCapture struct {
	postgres.SQLTracer
	mu    sync.Mutex
	seen  map[string]capturedStatement
	named []string
}

type capturedStatement struct {
	sql  string
	args []any
}

func (c *statementCapture) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	c.mu.Lock()
	name := pgscope.StatementName(data.SQL)
	c.seen[name] = capturedStatement{data.SQL, data.Args}
	if name != "raw SQL" {
		c.named = append(c.named, name)
	}
	c.mu.Unlock()
	return c.SQLTracer.TraceQueryStart(ctx, conn, data)
}

// statements returns the named statements traced since the last call, sorted, and forgets them.
func (c *statementCapture) statements() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	named := c.named
	c.named = nil
	slices.Sort(named)
	return named
}

func (c *statementCapture) take(name string) (capturedStatement, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	statement, ok := c.seen[name]
	delete(c.seen, name)
	return statement, ok
}

// Notification.actor, space and subject face the page's refs in one batch and only where the viewer may see them: an
// inline poll card gets its options and the viewer's votes, a document card its type, a post the viewer cannot read is null.
func TestNotificationCardsHydrateTheWholePageOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	post := func(space uuid.UUID, handle, kind string) (id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind) SELECT create_entity_with_profile('post',$1,$2,$2,NULL,NULL,$3),$4 RETURNING id`,
			space, handle, f.admin, kind).Scan(&id))
		return id
	}
	poll := func(space uuid.UUID, handle string, voters ...uuid.UUID) (id, yes, no uuid.UUID) {
		id = post(space, handle, "poll")
		var set uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO choice_set(attribute_type_id,owner_entity_id,name,settings)
		 SELECT a.id,$1,'default','{"question":"Which?"}' FROM attribute_type a WHERE a.namespace='core' AND a.name='poll_option' RETURNING id`, id).Scan(&set))
		for i, option := range []struct {
			value string
			id    *uuid.UUID
		}{{"Yes", &yes}, {"No", &no}} {
			require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO choice(choice_set_id,value,sort_order,created_by) SELECT $1,$2,$3,$4 RETURNING id`,
				set, option.value, i, f.admin).Scan(option.id))
		}
		for _, voter := range voters {
			_, err := f.pool.Exec(ctx, `INSERT INTO label(entity_id,value_id,actor_id) VALUES($1,$2,$3)`, id, yes, voter)
			require.NoError(t, err)
		}
		return id, yes, no
	}
	document := func(space uuid.UUID, handle, docType string) (holder, id uuid.UUID) {
		holder = post(space, handle, "document")
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
		 SELECT create_entity_with_profile('document',$1,NULL,$2,NULL,NULL,$3,$4),$4,'content' RETURNING id`, holder, handle, f.admin, docType).Scan(&id))
		return holder, id
	}
	var hidden uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Hidden polls',$2::jsonb,$3,$4)`,
		"hidden-"+uuid.NewString()[:12], spaceWriteFacts, f.hostAccount, f.admin).Scan(&hidden))
	open, yes, no := poll(f.space, "open-poll", f.admin, f.member)
	hiddenPoll, _, _ := poll(hidden, "hidden-poll", f.admin)
	memo, memoDocument := document(f.space, "memo-card", "richtext")
	whiteboard, whiteboardDocument := document(f.space, "whiteboard-card", "excalidraw")
	// data the cards profile's compiled-out arms would read if the page selected them: tags here, and the space's lead, its
	// creator
	for _, owner := range []uuid.UUID{f.space, open} {
		_, err := f.pool.Exec(ctx, `WITH tagset AS (
 INSERT INTO choice_set(owner_entity_id,attribute_type_id,name)
 SELECT $1,id,COALESCE(options->>'instance_name','default') FROM attribute_type WHERE namespace='core' AND name='tags' RETURNING id
 ), added AS (INSERT INTO choice(choice_set_id,value) SELECT id,'urgent' FROM tagset RETURNING id)
 INSERT INTO label(entity_id,value_id) SELECT $1,id FROM added`, owner)
		require.NoError(t, err)
	}

	now := time.Now().UTC()
	seeded := map[uuid.UUID]string{}
	notify := func(recipient uuid.UUID, order int, purpose, refs string) uuid.UUID {
		id := uuid.New()
		inserted, err := f.pool.Exec(ctx, `INSERT INTO notification(id,recipient_id,outbox_id,type_id,payload,state,created_at)
		 SELECT $1,$2,$3,id,$4::jsonb,'unread',$5 FROM attribute_type WHERE namespace='core' AND name=$6`,
			id, recipient, order, fmt.Sprintf(`{"refs":%s}`, refs), now.Add(-time.Duration(order)*time.Second), purpose)
		require.NoError(t, err)
		require.EqualValues(t, 1, inserted.RowsAffected(), purpose)
		seeded[id] = refs
		return id
	}
	refs := func(actor, space, post uuid.UUID) string {
		return fmt.Sprintf(`{"actors":[%q],"spaces":[%q],"posts":[%q]}`, actor, space, post)
	}
	pollCard := notify(f.member, 1, "space_collaboration_poll_vote_cast_on_poll_i_voted_on", refs(f.admin, f.space, open))
	memoCard := notify(f.member, 2, "mention", refs(f.admin, f.space, memo))
	whiteboardCard := notify(f.member, 3, "mention", refs(f.admin, f.space, whiteboard))
	unreadablePost := notify(f.member, 4, "space_collaboration_poll_modified_on_poll_i_voted_on", refs(f.admin, f.space, hiddenPoll))
	bare := notify(f.member, 5, "mention", `{}`)
	// more distinct polls and documents behind the first page's three kinds of card
	for i := range 4 {
		more, _, _ := poll(f.space, fmt.Sprintf("more-poll-%d", i), f.admin, f.member)
		notify(f.member, 6+3*i, "mention", refs(f.admin, f.space, more))
		moreMemo, _ := document(f.space, fmt.Sprintf("more-memo-%d", i), "richtext")
		notify(f.member, 7+3*i, "mention", refs(f.admin, f.space, moreMemo))
		moreWhiteboard, _ := document(f.space, fmt.Sprintf("more-whiteboard-%d", i), "excalidraw")
		notify(f.member, 8+3*i, "mention", refs(f.admin, f.space, moreWhiteboard))
	}
	require.Len(t, seeded, 17)

	// count the page's SQL statements
	cfg := f.pool.Config().Copy()
	capture := &statementCapture{seen: map[string]capturedStatement{}}
	cfg.ConnConfig.Tracer = capture
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	source := pgscope.New(traced)
	store := postgres.NewStore(source, deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	reader := &app.SubtreeService{Repository: store, Faces: store, Accounts: store}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(), Resolvers: &resolver.Resolver{
		Svc: &app.Services{Subtree: reader, Notifications: &app.NotificationService{Repo: store.Notifications(), Reader: reader}}}}), true, false)

	read := func(caller uuid.UUID, first int) (map[uuid.UUID]notificationCard, int) {
		response := f.do(t, caller, notificationCardsDocument, map[string]any{"first": first})
		require.Empty(t, response.Errors, "%+v", response.Errors)
		var page struct {
			Edges []struct{ Node notificationCard }
		}
		require.NoError(t, json.Unmarshal(response.Data["notifications"], &page))
		cards := map[uuid.UUID]notificationCard{}
		for _, edge := range page.Edges {
			cards[edge.Node.ID] = edge.Node
		}
		return cards, response.Extensions.SQLQueries
	}
	read(f.member, 1) // the first request of a handler loads its lazily read declarations
	cards, wholePage := read(f.member, 20)
	require.Len(t, cards, 17)

	card := cards[pollCard]
	require.NotNil(t, card.Actor)
	require.Equal(t, f.admin, card.Actor.ID)
	require.NotNil(t, card.Space)
	require.Equal(t, f.space, card.Space.ID)
	require.NotNil(t, card.Subject)
	require.Equal(t, open, card.Subject.ID)
	require.Equal(t, "open-poll", card.Subject.About.DisplayName)
	require.NotEmpty(t, card.Subject.URL)
	require.NotEmpty(t, card.Space.URL)
	require.True(t, card.Subject.Can.Read)
	require.JSONEq(t, fmt.Sprintf(`{"question":"Which?","status":"OPEN","deadline":null,"totalVotes":2,"myVotes":[%q],"options":[
	 {"id":%q,"value":"Yes","sortOrder":0,"votes":2,"percentage":100,"mine":true},{"id":%q,"value":"No","sortOrder":1,"votes":0,"percentage":0,"mine":false}]}`,
		yes, yes, no), string(card.Subject.Content), "an inline poll card carries its options and the viewer's votes")
	for id, want := range map[uuid.UUID]struct {
		document uuid.UUID
		docType  string
		name     string
	}{memoCard: {memoDocument, "RICHTEXT", "memo-card"}, whiteboardCard: {whiteboardDocument, "EXCALIDRAW", "whiteboard-card"}} {
		require.NotNil(t, cards[id].Subject)
		var content struct {
			Document struct {
				ID      uuid.UUID
				DocType string
				Engine  string
				Can     struct{ Read, Edit bool }
			}
		}
		require.NoError(t, json.Unmarshal(cards[id].Subject.Content, &content))
		require.Equal(t, want.document, content.Document.ID, "a document card names its document before it is opened")
		require.Equal(t, want.docType, content.Document.DocType)
		require.Equal(t, "yjs", content.Document.Engine)
		require.True(t, content.Document.Can.Read)
		require.Equal(t, want.name, cards[id].Subject.About.DisplayName, "the holding post names the card")
		require.NotEmpty(t, cards[id].Subject.URL)
	}
	require.Nil(t, cards[unreadablePost].Subject, "a post the viewer cannot read is null, with the rest of the card intact")
	require.NotNil(t, cards[unreadablePost].Actor)
	require.NotNil(t, cards[unreadablePost].Space)
	require.Equal(t, notificationCard{ID: bare}, cards[bare], "a notification that names no refs has none of the three")

	// the null was the viewer's missing READ: with it, the same card carries the poll
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,role,resource_id,issued_by) VALUES($1,'member'::text::authz_credential_role,$2,$1)`, f.member, hidden)
	require.NoError(t, err)
	cards, _ = read(f.member, 20)
	require.NotNil(t, cards[unreadablePost].Subject)
	require.Equal(t, hiddenPoll, cards[unreadablePost].Subject.ID)
	require.Contains(t, string(cards[unreadablePost].Subject.Content), `"question":"Which?"`)

	// the cost of the references does not grow with the page
	firstThree, threeCards := read(f.member, 3)
	require.Len(t, firstThree, 3)
	require.Equal(t, threeCards, wholePage, "the same statements for 3 cards and for 17, one batched read per kind of content")
	var plain struct{ Notifications json.RawMessage }
	without := f.do(t, f.member, `query($first:Int!){notifications(first:$first){edges{node{id type}}}}`, map[string]any{"first": 20})
	require.Empty(t, without.Errors)
	require.NoError(t, json.Unmarshal(without.Data["notifications"], &plain.Notifications))
	require.Positive(t, without.Extensions.SQLQueries)
	require.Less(t, without.Extensions.SQLQueries, wholePage, "an unselected reference reads nothing beyond the inbox")

	// the card page reads the cards profile, and ReadKeyedFaces answers the page's own parameters with the same rows: the
	// arms the profile compiles out are empty for them; a card selecting a field outside the card envelope reads ReadKeyedFaces
	_, _ = capture.take("ReadKeyedFaces")
	_ = capture.statements()
	read(f.member, 20)
	// the card inbox request the Pi measured (#419 fields, first:20) runs the inbox, the cards profile and one read per kind
	// of content, and no other named statement
	require.Equal(t, []string{"NotificationInbox", "ReadCardFaces", "ReadDocumentFaces", "ReadPlainPostFace"}, capture.statements(),
		"the measured card inbox request keeps its statements")
	cardRead, ok := capture.take("ReadCardFaces")
	require.True(t, ok, "the card page reads the cards profile")
	_, ok = capture.take("ReadKeyedFaces")
	require.False(t, ok, "the card page reads no ReadKeyedFaces")
	tagged := strings.Replace(notificationCardsDocument, "space{id url about{displayName}}", "space{id url about{displayName} tags}", 1)
	require.NotEqual(t, notificationCardsDocument, tagged)
	response := f.do(t, f.member, tagged, map[string]any{"first": 20})
	require.Empty(t, response.Errors, "%+v", response.Errors)
	keyedRead, ok := capture.take("ReadKeyedFaces")
	require.True(t, ok, "a card selecting a field outside the card envelope reads ReadKeyedFaces")
	_, ok = capture.take("ReadCardFaces")
	require.False(t, ok, "a card selecting a field outside the card envelope reads no cards profile")
	rowsOf := func(sql string) [][]any {
		tx, err := f.pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		_, err = tx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, f.member.String())
		require.NoError(t, err)
		rows, err := tx.Query(ctx, sql, cardRead.args...)
		require.NoError(t, err)
		defer rows.Close()
		var out [][]any
		for rows.Next() {
			values, err := rows.Values()
			require.NoError(t, err)
			out = append(out, values)
		}
		require.NoError(t, rows.Err())
		return out
	}
	faced := rowsOf(cardRead.sql)
	require.NotEmpty(t, faced, "the page's faces")
	require.Equal(t, rowsOf(keyedRead.sql), faced, "the cards profile answers as ReadKeyedFaces")

	// the root's budget covers the page that selects all three references
	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for range cap(samples) {
		started := time.Now()
		timed := f.do(t, f.member, notificationCardsDocument, map[string]any{"first": 20})
		samples = append(samples, testkit.BudgetSample{SQLQueries: timed.Extensions.SQLQueries, SQLControls: timed.Extensions.SQLControls, Elapsed: time.Since(started)})
		require.Empty(t, timed.Errors)
	}
	testkit.AssertBudget(t, notificationCardsDocument, "a page of 17 inbox cards with actor, space and subject", samples)
}
