package graphql_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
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

// collectionCardsDocument selects a collection post's fields read beside its content: whether a CUSTOM target is hidden from
// the reader, and the editor's selection.
const collectionCardsDocument = `query($first:Int!){notifications(first:$first){edges{node{
  id
  subject{id ... on Post{content{... on SpacesContent{hasHiddenSpaces selectedIds} ... on ContributorsContent{selectedIds}}}}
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

// statementCapture keeps the named statements a request ran, beside the product tracer.
type statementCapture struct {
	postgres.SQLTracer
	mu    sync.Mutex
	seen  map[string]bool
	named []string
}

func (c *statementCapture) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	c.mu.Lock()
	name := pgscope.StatementName(data.SQL)
	c.seen[name] = true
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

// take reports whether the named statement ran since it was last taken, and forgets it.
func (c *statementCapture) take(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	ran := c.seen[name]
	delete(c.seen, name)
	return ran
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
	capture := &statementCapture{seen: map[string]bool{}}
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
	_ = capture.statements()
	without := f.do(t, f.member, `query($first:Int!){notifications(first:$first){edges{node{id type}}}}`, map[string]any{"first": 20})
	require.Empty(t, without.Errors)
	require.NoError(t, json.Unmarshal(without.Data["notifications"], &plain.Notifications))
	require.Positive(t, without.Extensions.SQLQueries)
	require.Equal(t, []string{"NotificationInbox"}, capture.statements(), "an unselected reference reads nothing beyond the inbox")
	require.Less(t, without.Extensions.SQLQueries, wholePage, "an unselected reference reads nothing beyond the inbox")

	// the card page reads its page and its cards' faces in one statement (#467), then one read per kind of content, and
	// answers as the generic path (TestNotificationCardsAnswerAsTheGenericPathForEveryPostKind); a card selecting a field
	// outside the card envelope reads ReadKeyedFaces after the page
	_ = capture.take("ReadKeyedFaces")
	_ = capture.statements()
	read(f.member, 20)
	// the card inbox request the Pi measured (#419 fields, first:20) runs the card statement and one read per kind of content,
	// and no other named statement
	require.Equal(t, []string{"NotificationCards", "ReadDocumentFaces", "ReadPlainPostFace"}, capture.statements(),
		"the measured card inbox request reads its page and faces in one statement")
	require.True(t, capture.take("NotificationCards"), "the card page reads the card statement")
	require.False(t, capture.take("ReadKeyedFaces"), "the card page reads no ReadKeyedFaces")
	tagged := strings.Replace(notificationCardsDocument, "space{id url about{displayName}}", "space{id url about{displayName} tags}", 1)
	require.NotEqual(t, notificationCardsDocument, tagged)
	response := f.do(t, f.member, tagged, map[string]any{"first": 20})
	require.Empty(t, response.Errors, "%+v", response.Errors)
	require.True(t, capture.take("ReadKeyedFaces"), "a card selecting a field outside the card envelope reads ReadKeyedFaces")
	require.False(t, capture.take("NotificationCards"), "a card selecting a field outside the card envelope reads no card statement")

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

// genericInbox is the inbox repository without its card statement: a card selection reads its faces after the page.
type genericInbox struct{ app.NotificationRepository }

func (genericInbox) NotificationCards(context.Context, uuid.UUID, app.NotificationInboxQuery, app.SpaceSelection) (*app.NotificationCardPage, error) {
	return nil, nil
}

// The card statement answers every card as the generic path does (#467): a page whose subjects are posts of every content
// kind, a document post, a poll the viewer voted on, a form's response (its form faced only for the response's url), a post
// in a space the member cannot read and a notification naming no refs, read by the member and by the space's admin.
// The card path reads its page and faces in one statement, and then the generic path's own post and document reads: the
// verdicts it returns decide in Go which fields each post shows, as they do after the generic path's inbox and face reads.
func TestNotificationCardsAnswerAsTheGenericPathForEveryPostKind(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	post := func(parent uuid.UUID, handle, kind string) (id uuid.UUID) {
		// an event is dated (post_check) and a form takes responses
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,starts_on,response_kind)
		 SELECT create_entity_with_profile('post',$1,$2,$2,NULL,NULL,$3),$4::text::authz_entity_kind,
		  CASE WHEN $4::text='event' THEN current_date END,CASE WHEN $4::text='form' THEN 'form_response'::authz_entity_kind END RETURNING id`,
			parent, handle, f.admin, kind).Scan(&id))
		return id
	}
	kinds := []string{"text", "link", "cta", "gallery", "event", "contributors", "spaces", "form", "task_board", "poll", "document"}
	subjects := make([]uuid.UUID, 0, len(kinds)+2) // and a form's response and a hidden space's post
	for _, kind := range kinds {
		subjects = append(subjects, post(f.space, strings.ReplaceAll(kind, "_", "-")+"-card", kind))
	}
	form, poll, holder := subjects[7], subjects[9], subjects[10]
	response := post(form, "form-response-card", "form_response")
	_, err := f.pool.Exec(ctx, `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
	 SELECT $1,id,'[{"questionID":"q1","prompt":"Why?","type":"short_text","text":"Because"}]',$2 FROM attribute_type
	 WHERE namespace='core' AND name='form_answers'`, response, f.admin)
	require.NoError(t, err)
	subjects = append(subjects, response)
	var set, option uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO choice_set(attribute_type_id,owner_entity_id,name,settings)
	 SELECT a.id,$1,'default','{"question":"Which?"}' FROM attribute_type a WHERE a.namespace='core' AND a.name='poll_option' RETURNING id`, poll).Scan(&set))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO choice(choice_set_id,value,sort_order,created_by) SELECT $1,'Yes',0,$2 RETURNING id`, set, f.admin).Scan(&option))
	_, err = f.pool.Exec(ctx, `INSERT INTO label(entity_id,value_id,actor_id) VALUES($1,$2,$3),($1,$2,$4)`, poll, option, f.admin, f.member)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO document(id,doc_type,role)
	 SELECT create_entity_with_profile('document',$1,NULL,'document-card-body',NULL,NULL,$2,'excalidraw'),'excalidraw','content'`, holder, f.admin)
	require.NoError(t, err)
	var hidden uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Hidden cards',$2::jsonb,$3,$4)`,
		"hidden-"+uuid.NewString()[:12], spaceWriteFacts, f.hostAccount, f.admin).Scan(&hidden))
	subjects = append(subjects, post(hidden, "hidden-card", "text"))
	// CUSTOM collections: the spaces post lists the hidden space (READ for its admin only), the contributors post the member
	for _, custom := range []struct{ post, target uuid.UUID }{{subjects[6], hidden}, {subjects[5], f.member}} {
		_, err = f.pool.Exec(ctx, `UPDATE post SET settings=jsonb_set(COALESCE(settings,'{}'),'{selection}','{"mode":"custom"}'),updated_at=now() WHERE id=$1`, custom.post)
		require.NoError(t, err)
		_, err = f.pool.Exec(ctx, `INSERT INTO entity_reference(owner_entity_id,target_entity_id,role,sort_order) VALUES($1,$2,'item',0)`, custom.post, custom.target)
		require.NoError(t, err)
	}
	now := time.Now().UTC()
	for i, subject := range append(subjects, uuid.Nil) {
		refs := `{}`
		if subject != uuid.Nil {
			refs = fmt.Sprintf(`{"actors":[%q],"spaces":[%q],"posts":[%q]}`, f.admin, f.space, subject)
		}
		for _, recipient := range []uuid.UUID{f.member, f.admin} {
			_, err := f.pool.Exec(ctx, `INSERT INTO notification(id,recipient_id,outbox_id,type_id,payload,state,created_at)
			 SELECT $1,$2,$3,id,$4::jsonb,'unread',$5 FROM attribute_type WHERE namespace='core' AND name='mention'`,
				uuid.New(), recipient, i+1, fmt.Sprintf(`{"refs":%s}`, refs), now.Add(-time.Duration(i)*time.Second))
			require.NoError(t, err)
		}
	}

	cfg := f.pool.Config().Copy()
	capture := &statementCapture{seen: map[string]bool{}}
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
	handler := func(repo app.NotificationRepository) http.Handler {
		return graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(), Resolvers: &resolver.Resolver{
			Svc: &app.Services{Subtree: reader, Notifications: &app.NotificationService{Repo: repo, Reader: reader}}}}), true, false)
	}
	cards, generic := handler(store.Notifications()), handler(genericInbox{store.Notifications()})
	read := func(caller uuid.UUID, with http.Handler, document string) (json.RawMessage, []string) {
		f.handler = with
		_ = capture.statements()
		response := f.do(t, caller, document, map[string]any{"first": 20})
		require.Empty(t, response.Errors, "%+v", response.Errors)
		return response.Data["notifications"], capture.statements()
	}
	read(f.member, cards, notificationCardsDocument) // the first request of a handler loads its lazily read declarations
	read(f.member, generic, notificationCardsDocument)
	for _, caller := range []uuid.UUID{f.member, f.admin} {
		got, statements := read(caller, cards, notificationCardsDocument)
		want, genericStatements := read(caller, generic, notificationCardsDocument)
		require.Subset(t, genericStatements, []string{"NotificationInbox", "ReadCardFaces", "ReadDocumentFaces", "ReadPostFace"},
			"the generic path reads the faces after the page, the full post read for contributors and spaces posts")
		content := slices.DeleteFunc(slices.Clone(genericStatements), func(name string) bool { return name == "NotificationInbox" || name == "ReadCardFaces" })
		require.Equal(t, slices.Sorted(slices.Values(append(content, "NotificationCards"))), statements,
			"the card page reads its page and faces in one statement, then the generic path's post and document reads")
		require.JSONEq(t, string(want), string(got), "the card statement answers as the generic path")
		shown, edges := cardSubjects(t, got)
		require.Equal(t, len(subjects)+1, edges)
		if caller == f.admin { // the author of every post: the comparison covers the arms the two paths read differently
			for _, id := range []uuid.UUID{subjects[5], subjects[6], form, response, poll, holder} {
				require.Contains(t, shown, id, "the contributors, spaces, form, response, poll and document cards are shown")
			}
			// the card selects no response field; its content still resolves, which needs the answers the face read carries
			require.JSONEq(t, `{}`, string(shown[response]), "the form's response resolves its content")
			require.Contains(t, string(shown[poll]), `"myVotes"`, "the poll carries the viewer's votes")
			require.Contains(t, string(shown[holder]), `"EXCALIDRAW"`, "the document card carries its document")
		}
	}
	// the collection fields beside the content: the member sees the hidden CUSTOM target only as hasHiddenSpaces, the editor
	// reads its selection; both paths answer alike
	collections := map[uuid.UUID]map[uuid.UUID]string{
		f.member: {subjects[6]: `{"hasHiddenSpaces":true,"selectedIds":null}`, subjects[5]: `{"selectedIds":null}`},
		f.admin: {subjects[6]: `{"hasHiddenSpaces":false,"selectedIds":["` + hidden.String() + `"]}`,
			subjects[5]: `{"selectedIds":["` + f.member.String() + `"]}`},
	}
	for caller, expected := range collections {
		got, statements := read(caller, cards, collectionCardsDocument)
		want, _ := read(caller, generic, collectionCardsDocument)
		require.Contains(t, statements, "NotificationCards", "the collection fields stay inside the card envelope")
		require.JSONEq(t, string(want), string(got), "the card statement answers the collection fields as the generic path")
		shown, _ := cardSubjects(t, got)
		for id, content := range expected {
			require.JSONEq(t, content, string(shown[id]))
		}
	}
}

// cardSubjects is a card page's subject contents by subject id, and its number of cards.
func cardSubjects(t *testing.T, notifications json.RawMessage) (map[uuid.UUID]json.RawMessage, int) {
	t.Helper()
	var page struct {
		Edges []struct{ Node notificationCard }
	}
	require.NoError(t, json.Unmarshal(notifications, &page))
	shown := map[uuid.UUID]json.RawMessage{}
	for _, edge := range page.Edges {
		if edge.Node.Subject != nil {
			shown[edge.Node.Subject.ID] = edge.Node.Subject.Content
		}
	}
	return shown, len(page.Edges)
}
