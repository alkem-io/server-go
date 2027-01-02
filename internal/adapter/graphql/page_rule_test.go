package graphql_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

// pageList is one paginated list under the page rule (alkem-io/server-go#237). Its seed writes more than 500 rows the
// viewer may see, with rows the viewer may not see between them and at the end of the list; expected reads the visible
// ids in page order straight from the tables. Both take the family's named arguments.
type pageList struct {
	name, root string         // root is the response key; a dotted root names a field of it
	document   string         // takes $first and $after, selects edges{cursor node{id}} pageInfo{hasNextPage endCursor}
	total      bool           // the list has a totalCount, asserted on a document that selects it
	viewer     uuid.UUID      // reads the list
	variables  map[string]any // the list's own arguments; an after is the cursor the walk starts from
	seed       []string
	expected   string
}

// pageReply is the root's value, the statements the request ran and the code of its first error.
type pageReply struct {
	Data json.RawMessage
	SQL  int
	Code string
}

// countedPool is a pool of the fixture's database whose requests count their statements.
func countedPool(t *testing.T, pool *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = postgres.SQLTracer{}
	cfg.AfterConnect = pgscope.PrepareConnection
	counted, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(counted.Close)
	return counted
}

func pageServer(services *app.Services) http.Handler {
	return graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: services}}), true, false)
}

func servePage(t *testing.T, handler http.Handler, viewer uuid.UUID, root, document string, variables map[string]any) pageReply {
	t.Helper()
	body, err := json.Marshal(map[string]any{"query": document, "variables": variables})
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: viewer, Effective: viewer})
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var answer struct {
		Data       map[string]json.RawMessage
		Extensions struct{ SQLQueries int }
		Errors     []struct{ Extensions struct{ Code string } }
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer), response.Body.String())
	reply := pageReply{SQL: answer.Extensions.SQLQueries}
	if len(answer.Errors) > 0 {
		reply.Code = answer.Errors[0].Extensions.Code
		return reply
	}
	name, field, _ := strings.Cut(root, ".")
	reply.Data = answer.Data[name]
	if field != "" {
		var parent map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(reply.Data, &parent))
		reply.Data = parent[field]
	}
	return reply
}

// assertPageRule is the one driver of the page rule for a list: first 0 is invalid; first 1000 is served as the page
// maximum of 500 with a next page; the walk at three sizes serves every row the viewer may see once, in order, with the
// cursor of the last row served (assertServedCursors); one page of 50 runs no more statements than the root's budget row;
// a selected total is the length of the walk and costs one statement at most.
func assertPageRule(t *testing.T, handler http.Handler, l pageList, expected []uuid.UUID) {
	t.Helper()
	require.Greater(t, len(expected), 500, "the fixture lists more than a page")
	ask := func(document string, first int, after *string) pageReply {
		variables := map[string]any{}
		maps.Copy(variables, l.variables)
		variables["first"] = first
		if after != nil {
			variables["after"] = *after
		}
		return servePage(t, handler, l.viewer, l.root, document, variables)
	}
	page := func(first int, after *string) chunkPage {
		reply := ask(l.document, first, after)
		require.Empty(t, reply.Code)
		var served chunkPage
		require.NoError(t, json.Unmarshal(reply.Data, &served))
		return served
	}
	require.Equal(t, "VALIDATION", ask(l.document, 0, nil).Code, "first 0 is invalid")
	maximum := page(1000, nil)
	require.Equal(t, expected[:500], maximum.ids(), "first 1000 is served as the page maximum")
	require.True(t, maximum.PageInfo.HasNextPage)
	one := ask(l.document, 50, nil)
	require.Positive(t, one.SQL)
	require.LessOrEqual(t, one.SQL, testkit.Budget(t, l.document).MaxSQL, "one page stays within the root's budget row")
	if l.total {
		counted := ask(strings.Replace(l.document, "edges{", "totalCount edges{", 1), 50, nil)
		var served chunkPage
		require.NoError(t, json.Unmarshal(counted.Data, &served))
		require.Equal(t, len(expected), *served.TotalCount)
		require.LessOrEqual(t, counted.SQL, one.SQL+1, "a selected total costs one statement at most")
	}
	assertServedCursors(t, expected, servedSizes, page)
}

// assertPageLists seeds each list, reads its expected order and asserts the page rule for it, in turn: later lists
// find the rows of earlier ones, so each expected query names its own.
func assertPageLists(t *testing.T, pool *pgxpool.Pool, handler http.Handler, args pgx.NamedArgs, lists ...pageList) {
	t.Helper()
	for _, l := range lists {
		t.Run(l.name, func(t *testing.T) {
			for _, statement := range l.seed {
				_, err := pool.Exec(t.Context(), statement, args)
				require.NoError(t, err)
			}
			var expected []uuid.UUID
			require.NoError(t, pool.QueryRow(t.Context(), `SELECT array_agg(id) FROM (`+l.expected+`) x`, args).Scan(&expected))
			assertPageRule(t, handler, l, expected)
		})
	}
}

const listPage = `edges{cursor node{id}} pageInfo{hasNextPage endCursor}`

// The invite family: every list is read by the space's administrator, or by an operator whose transfer rights decide
// which accounts pass; the viewer may not face the agents seeded among the users.
func TestInviteListsKeepThePageRuleOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	ctx := t.Context()
	owner, account := inviteUser(t, f.pool, "Hidden agents' owner")
	operator, _ := inviteUser(t, f.pool, "Transfer operator")
	f.grant(t, operator, entity.PlatformID, "users-admin")
	_, err := f.pool.Exec(ctx, `DELETE FROM grant_rule WHERE target_type='virtual_contributor' AND privilege='READ_META'`)
	require.NoError(t, err)
	f.pool.Reset() // type-level rules are built once per backend: ask on fresh ones
	f.serving.Reset()
	boot := &app.BootService{Reader: &app.SubtreeService{Repository: f.store, Accounts: f.store}, Repository: f.store, Domain: "platform.test"}
	guard := &app.AuthzGuard{Access: f.store.Credentials(), Logger: zaptest.NewLogger(t)}
	handler := pageServer(&app.Services{Boot: boot, Guard: guard, ActorAdmin: &app.ActorAdminService{Repo: f.store},
		Membership:     &app.MembershipService{Repository: f.store, Boot: boot, Repo: f.store, Guard: guard, Reader: f.store},
		ActorDirectory: &app.ActorDirectory{Repo: f.store, Reader: f.store, MentionRooms: f.store}})

	// 600 invitees with a request each, and 800 ids among which every fourth is a guest
	var invitees, batch []uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg((create_user_graph(NULL,'req-'||n||'-'||gen_random_uuid()||'@example.test',
	 'Rows','Invitee','Rows invitee '||n)->>'user_id')::uuid ORDER BY n) FROM generate_series(1,600) n`).Scan(&invitees))
	f.invite(t, f.admin, map[string]any{"actors": invitees})
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg(CASE WHEN n%4=0
	  THEN create_guest_graph('Hidden guest '||n,gen_random_uuid()::text,now()+interval '1 hour')
	  ELSE (create_user_graph(NULL,'ids-'||n||'-'||gen_random_uuid()||'@example.test','Ids','User','Ids user '||n)->>'user_id')::uuid END
	 ORDER BY n) FROM generate_series(1,800) n`).Scan(&batch))
	// a directory walks what is created after the newest actor of its kinds
	last := func(kinds ...string) (cursor string, at time.Time, id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT created_at,id FROM entity WHERE entity_type::text=ANY($1) ORDER BY created_at DESC,id DESC LIMIT 1`,
			kinds).Scan(&at, &id))
		return app.DirectoryCursor{At: at, ID: id}.String(), at, id
	}
	menAfter, menAt, menID := last("user", "organization", "virtual_contributor", "guest")
	args := pgx.NamedArgs{"space": f.space, "admin": f.admin, "owner": owner, "account": account, "operator": operator, "batch": batch,
		"menAt": menAt, "menID": menID}

	assertPageLists(t, f.pool, handler, args,
		pageList{name: "mention candidates", root: "mentionCandidates", viewer: f.admin, variables: map[string]any{"room": f.room, "prefix": "", "after": menAfter},
			document: `query($room:UUID!,$prefix:String!,$first:Int!,$after:String){mentionCandidates(room:$room,prefix:$prefix,first:$first,after:$after){` + listPage + `}}`,
			// 1000 users of whom the first 600 and every second one after them are members of the room's space; the last one is not
			seed: []string{`WITH u AS MATERIALIZED (SELECT n,(create_user_graph(NULL,'men-'||n||'-'||gen_random_uuid()||'@example.test','Men','User',
			  'Men user '||lpad(n::text,4,'0'))->>'user_id')::uuid id FROM generate_series(1,1000) n)
			 INSERT INTO credential(actor_id,resource_id,role) SELECT id,@space::uuid,'member' FROM u WHERE n<=600 OR n%2=1`},
			expected: `SELECT e.id FROM entity e WHERE e.entity_type='user' AND (e.created_at,e.id)>(@menAt,@menID)
			 AND EXISTS(SELECT FROM credential c WHERE c.actor_id=e.id AND c.resource_id=@space) ORDER BY e.created_at,e.id`},
		pageList{name: "members", root: "members", viewer: f.admin, total: true, variables: map[string]any{"resource": f.space, "terms": "rowsmember"},
			document: `query($resource:UUID!,$terms:String,$first:Int,$after:String){members(resource:$resource,terms:$terms,first:$first,after:$after){` + listPage + `}}`,
			// 600 users and, after every third of them by name and at the end, an agent the viewer may not face
			seed: []string{`WITH u AS MATERIALIZED (SELECT (create_user_graph(NULL,'rowsmember-'||n||'@example.test','Rows','Member','rowsmember '||lpad(n::text,4,'0'))->>'user_id')::uuid id
			  FROM generate_series(1,600) n),
			 a AS MATERIALIZED (SELECT (create_agent_graph(@account,NULL,'rowsmember '||lpad(n::text,4,'0')||' agent','generic','{}','none',p_created_by=>@owner)->>'agent_id')::uuid id
			  FROM (SELECT generate_series(1,600,3) UNION ALL SELECT 9999) g(n))
			 INSERT INTO credential(actor_id,resource_id,role) SELECT id,@space::uuid,'member' FROM (SELECT id FROM u UNION ALL SELECT id FROM a) m`},
			expected: `SELECT e.id FROM entity e JOIN profile p ON p.entity_id=e.id WHERE e.entity_type='user' AND p.display_name ~ '^rowsmember [0-9]{4}$' ORDER BY p.display_name`},
		// every request of the space is read by its administrator: no row is hidden, the actor key below hides some
		pageList{name: "requests of a resource", root: "requests", viewer: f.admin, total: true, variables: map[string]any{"resource": f.space},
			document: `query($resource:UUID,$first:Int,$after:String){requests(resource:$resource,first:$first,after:$after){` + listPage + `}}`,
			expected: `SELECT id FROM entity WHERE entity_type='membership_request' AND parent_id=@space ORDER BY created_at DESC,id DESC`},
		// every fourth account refuses the operator's transfer: gaps between the accepting ones, the last of the 800 among them
		pageList{name: "admin actors that accept a transfer", root: "actors", viewer: operator, total: true, variables: map[string]any{"terms": "xfer", "accept": true},
			document: `query($terms:String,$accept:Boolean,$first:Int,$after:String){actors(filter:{types:["user"],terms:$terms,canAcceptTransfer:$accept},first:$first,after:$after){` + listPage + `}}`,
			seed: []string{`WITH u AS MATERIALIZED (SELECT n,create_user_graph('xfer-'||lpad(n::text,4,'0'),'xfer-'||n||'@example.test','Xfer','User',
			  'Xfer '||lpad(n::text,4,'0')||CASE WHEN n%4=0 THEN ' no' ELSE ' yes' END) g FROM generate_series(1,800) n)
			 INSERT INTO credential(actor_id,resource_id,role) SELECT @operator::uuid,(g->>'account_id')::uuid,'admin' FROM u WHERE n%4<>0`},
			expected: `SELECT e.id FROM entity e JOIN profile p ON p.entity_id=e.id WHERE e.handle ~ '^xfer-[0-9]{4}$' AND p.display_name LIKE '% yes' ORDER BY e.handle`},
		pageList{name: "actors by id", root: "actors", viewer: f.admin, variables: map[string]any{"ids": batch},
			document: `query($ids:[UUID!]!,$first:Int,$after:String){actors(filter:{ids:$ids},first:$first,after:$after){` + listPage + `}}`,
			expected: `SELECT id FROM entity WHERE id=ANY(@batch) AND entity_type='user' ORDER BY created_at,id`},
	)

	// the directory walks what is created after its start: 600 users, then 400 alternating hidden agents and users
	dirAfter, dirAt, dirID := last("user", "virtual_contributor")
	args["dirAt"], args["dirID"] = dirAt, dirID
	assertPageLists(t, f.pool, handler, args,
		pageList{name: "actor directory", root: "actors", viewer: f.admin, variables: map[string]any{"types": []string{"user", "virtual_contributor"}, "after": dirAfter},
			document: `query($types:[String!],$first:Int,$after:String){actors(filter:{types:$types},first:$first,after:$after){` + listPage + `}}`,
			// 600 users, then 400 alternating hidden agents and users; the last of them is an agent
			seed: []string{`SELECT count(*) FROM (SELECT CASE WHEN n<=600 OR n%2=1
			  THEN (create_user_graph(NULL,'dir-'||n||'-'||gen_random_uuid()||'@example.test','Dir','User','Dir user '||n)->>'user_id')::uuid
			  ELSE (create_agent_graph(@account,NULL,'Dir agent '||n,'generic','{}','none',p_created_by=>@owner)->>'agent_id')::uuid END
			 FROM generate_series(1,1000) n) x`},
			expected: `SELECT id FROM entity WHERE entity_type='user' AND (created_at,id)>(@dirAt,@dirID) ORDER BY created_at,id`})

	t.Run("admin actors that refuse a transfer", func(t *testing.T) {
		const document = `query($accept:Boolean,$first:Int){actors(filter:{types:["user"],terms:"xfer",canAcceptTransfer:$accept},first:$first){` + listPage + `}}`
		var refusing []uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg(e.id ORDER BY e.handle) FROM entity e JOIN profile p ON p.entity_id=e.id
		 WHERE e.handle ~ '^xfer-[0-9]{4}$' AND p.display_name LIKE '% no'`).Scan(&refusing))
		var refused chunkPage
		reply := servePage(t, handler, operator, "actors", document, map[string]any{"accept": false, "first": 50})
		require.NoError(t, json.Unmarshal(reply.Data, &refused))
		require.Equal(t, refusing[:50], refused.ids(), "canAcceptTransfer false lists the accounts that refuse")
		// an e-mail term is answered for the rows its address matches
		reply = servePage(t, handler, operator, "actors", `query{actors(filter:{types:["user"],email:"xfer-1@"},first:50){`+listPage+`}}`, nil)
		var matched chunkPage
		require.NoError(t, json.Unmarshal(reply.Data, &matched))
		require.Len(t, matched.Edges, 1)
	})

	// the actor key lists the requests of an actor across spaces: of six, the viewer administers the second, fourth and
	// sixth, so the oldest request is a hidden tail
	t.Run("requests of an actor", func(t *testing.T) {
		invitee, _ := inviteUser(t, f.pool, "Six-space invitee")
		viewer, _ := inviteUser(t, f.pool, "Users admin of three")
		f.grant(t, viewer, entity.PlatformID, "users-admin")
		var spaceAccount uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='account' AND parent_id=$1`, f.admin).Scan(&spaceAccount))
		var readable []uuid.UUID
		for i := range 6 {
			var space uuid.UUID
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Six '||$2::int,$3::jsonb,$4,$5)`,
				"six-"+uuid.NewString(), i, inviteSpaceFacts, spaceAccount, f.admin).Scan(&space))
			answer := f.do(t, f.admin, inviteMutation, map[string]any{"resource": space, "input": map[string]any{"actors": []uuid.UUID{invitee}}})
			require.Empty(t, answer.Errors, "%+v", answer.Errors)
			var data struct{ Invite []inviteOutcome }
			require.NoError(t, json.Unmarshal(answer.Data, &data))
			if i%2 == 1 {
				f.grant(t, viewer, space, "admin")
				readable = append([]uuid.UUID{data.Invite[0].Request.ID}, readable...) // newest first
			}
		}
		const document = `query($actor:UUID,$first:Int,$after:String){requests(actor:$actor,first:$first,after:$after){totalCount ` + listPage + `}}`
		assertServedCursors(t, readable, servedSizes, func(first int, after *string) chunkPage {
			reply := servePage(t, handler, viewer, "requests", document, map[string]any{"actor": invitee, "first": first, "after": after})
			require.Empty(t, reply.Code)
			var page chunkPage
			require.NoError(t, json.Unmarshal(reply.Data, &page))
			require.Equal(t, 3, *page.TotalCount, "the readable three")
			return page
		})
	})
}

// The space-writes family: the member reads the space and the first space, not the closed second space and its task
// board, and no draft; the administrator reads all of them.
func TestSpaceListsKeepThePageRuleOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	store := registeredStore(t, pgscope.New(countedPool(t, f.pool)))
	reader := &app.SubtreeService{Repository: store, Faces: store, Accounts: store}
	boot := &app.BootService{Repository: store, Reader: reader}
	handler := pageServer(&app.Services{Boot: boot, Subtree: reader, SpaceEvents: &app.SpaceEvents{Repo: store, Reader: reader},
		MyTasks: &app.MyTasks{Repo: store, Reader: reader}, FileStorage: &app.FileStorageService{Repository: store},
		Post: &app.PostService{Repository: store, Boot: boot}})
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := f.pool.Exec(ctx, statement, args...)
		require.NoError(t, err)
	}
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, f.member, f.first)
	// 905 subspaces of the third space
	const children = 905
	for from := 1; from <= children; from += 50 { // short statements: one long one grows its deferred checks
		exec(`SELECT create_space_graph($1,'max-'||g||'-'||left(gen_random_uuid()::text,6),'Maximum child '||g,$2::jsonb,NULL,$3,p_creator_roles=>false)
		 FROM generate_series($4::int,least($4::int+49,$5::int)) g`, f.third, spaceWriteFacts, f.admin, from, children)
	}
	// a task board in the space the member reads and one in the closed second space, each with its assignee choice
	board := func(space uuid.UUID) (id, assignee uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,response_kind,published_by)
		 VALUES(create_entity_with_profile('post',$1,NULL,'Page board',NULL,NULL,$2),'task_board','task',$2) RETURNING id`, space, f.admin).Scan(&id))
		require.NoError(t, f.pool.QueryRow(ctx, `WITH s AS (INSERT INTO choice_set(attribute_type_id,owner_entity_id)
		 SELECT id,$1 FROM attribute_type WHERE namespace='core' AND name='assignee' RETURNING id)
		 INSERT INTO choice(choice_set_id,value,created_by) SELECT id,'assigned',$2 FROM s RETURNING id`, id, f.admin).Scan(&assignee))
		return id, assignee
	}
	open, openAssignee := board(f.space)
	closed, closedAssignee := board(f.second)
	// a published post whose responses are listed
	var parent uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,response_kind)
	 SELECT create_entity_with_profile('post',$1,'page-parent','Page parent',p_created_by=>$2),'text','text' RETURNING id`, f.space, f.admin).Scan(&parent))
	exec(`INSERT INTO entity_fact(entity_id,entity_type,fact_id,value) VALUES($1,'post','draft_filter',ROW('string',NULL,NULL,'published')::authz_scalar)
	 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, parent)
	args := pgx.NamedArgs{"space": f.space, "first": f.first, "second": f.second, "third": f.third, "admin": f.admin, "member": f.member, "open": open,
		"closed": closed, "openAssignee": openAssignee, "closedAssignee": closedAssignee, "parent": parent}
	// the administrator lists all 905 children of the third space, in name order: no subspace is hidden from them
	spaces := pageList{name: "spaces", root: "spaces", viewer: f.admin, variables: map[string]any{"root": f.third},
		document: `query($root:UUID!,$first:Int!,$after:String){spaces(filter:{parent:$root},first:$first,after:$after){` + listPage + `}}`,
		expected: `SELECT e.id FROM entity e JOIN profile p ON p.entity_id=e.id WHERE e.parent_id=@third AND e.entity_type='space' ORDER BY p.display_name COLLATE "und-x-icu",e.id`}
	// of 905 events, tasks, files and posts each, every third and the last five are the member's to miss
	assertPageLists(t, f.pool, handler, args, spaces,
		pageList{name: "space events", root: "spaceEvents", viewer: f.member, variables: map[string]any{"space": f.space},
			document: `query($space:UUID!,$first:Int,$after:String){spaceEvents(space:$space,first:$first,after:$after){` + listPage + `}}`,
			seed: []string{`INSERT INTO post(id,content_kind,starts_at,timezone,roll_up,published_by)
			 SELECT create_entity_with_profile('post',CASE WHEN n%3=0 OR n>900 THEN @second::uuid ELSE @space::uuid END,NULL,'Page event '||n,NULL,NULL,@admin),'event',
			  timestamptz '2031-01-01 00:00Z'+n*interval '1 minute','UTC',true,@admin FROM generate_series(1,905) n`},
			expected: `SELECT p.id FROM post p JOIN entity e ON e.id=p.id WHERE e.parent_id=@space AND p.content_kind='event' ORDER BY p.starts_at,p.id`},
		pageList{name: "my tasks", root: "myTasks", viewer: f.member,
			document: `query($first:Int,$after:String){myTasks(first:$first,after:$after){` + listPage + `}}`,
			seed: []string{`WITH t AS MATERIALIZED (SELECT n,n%3=0 OR n>900 AS hidden,create_entity_with_profile('post',CASE WHEN n%3=0 OR n>900 THEN @closed::uuid ELSE @open::uuid END,
			   NULL,'Page task '||n,NULL,NULL,@admin) AS id FROM generate_series(1,905) n),
			 p AS (INSERT INTO post(id,content_kind,due_at,published_by) SELECT id,'task',timestamptz '2031-01-01 00:00Z'+n*interval '1 minute',@admin FROM t RETURNING id)
			 INSERT INTO label(entity_id,value_id,actor_id) SELECT id,CASE WHEN hidden THEN @closedAssignee::uuid ELSE @openAssignee::uuid END,@member FROM t`},
			expected: `SELECT p.id FROM post p JOIN entity e ON e.id=p.id WHERE e.parent_id=@open AND p.content_kind='task' ORDER BY p.due_at,p.id`},
		pageList{name: "files", root: "files", viewer: f.member, total: true, variables: map[string]any{"resource": f.space},
			document: `query($resource:UUID!,$first:Int,$after:String){files(resource:$resource,first:$first,after:$after){` + listPage + `}}`,
			seed: []string{`WITH b AS (INSERT INTO blob(content_hash,name,size,committed) VALUES(sha256(gen_random_uuid()::text::bytea),gen_random_uuid()::text,4,true) RETURNING content_hash)
			 INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,created_at,content_metadata)
			 SELECT entity_bucket(@space),b.content_hash,'image/png',4,'page-'||n||'.png',CASE WHEN n%3=0 OR n>900 THEN @admin::uuid ELSE @member::uuid END,
			  timestamptz '2031-01-01 00:00Z'+n*interval '1 minute','{"format":"png","format_version":1}' FROM b,generate_series(1,905) n`},
			expected: `SELECT id FROM file WHERE bucket_id=entity_bucket(@space) AND created_by=@member ORDER BY created_at,id`},
		pageList{name: "space posts", root: "spacePosts", viewer: f.member, variables: map[string]any{"space": f.first},
			document: `query($space:UUID!,$first:Int!,$after:String){spacePosts(space:$space,first:$first,after:$after){` + listPage + `}}`,
			seed:     publishedPosts(`@first`, `Page post`),
			expected: publishedIDs(`@first`, `Page post`)},
		// the same 905 posts through the generic tree reads: drafts are not served
		pageList{name: "subtree", root: "subtree", viewer: f.member, variables: map[string]any{"root": f.first},
			document: `query($root:UUID!,$first:Int!,$after:String){subtree(root:$root,types:["post"],maxDepth:1,first:$first,after:$after){` + listPage + `}}`,
			expected: publishedIDs(`@first`, `Page post`)},
		pageList{name: "walk", root: "walk", viewer: f.member, variables: map[string]any{"root": f.first},
			document: `query($root:UUID!,$first:Int!,$after:String){walk(root:$root,types:["post"],maxDepth:1,first:$first,after:$after){` + listPage + `}}`,
			expected: publishedIDs(`@first`, `Page post`)},
		// a response is read through its post: none is hidden from a reader of the post
		pageList{name: "post responses", root: "post.responses", viewer: f.member, variables: map[string]any{"parent": parent},
			document: `query($parent:UUID!,$first:Int!,$after:String){post(id:$parent){responses(first:$first,after:$after){` + listPage + `}}}`,
			seed: []string{`INSERT INTO post(id,content_kind,sort_order) SELECT create_entity_with_profile('post',@parent::uuid,'page-'||n||'-'||left(gen_random_uuid()::text,6),
			  'Page response '||n,p_created_by=>@admin),'text',n FROM generate_series(1,905) n`},
			expected: `SELECT id FROM entity WHERE parent_id=@parent AND entity_type='post' ORDER BY id`},
	)

	// a request above the maximum of a plain list is served 500 too, and a size below one is invalid
	t.Run("subspaces", func(t *testing.T) {
		r := f.do(t, f.admin, `query($id:UUID!){node(id:$id){... on Space{wide:subspaces(first:800){id} plain:subspaces{id}}}}`, map[string]any{"id": f.third})
		require.Empty(t, r.Errors, "first above the maximum is not refused")
		var node struct{ Wide, Plain []struct{ ID uuid.UUID } }
		require.NoError(t, json.Unmarshal(r.Data["node"], &node))
		require.Len(t, node.Wide, 500, "first 800 is the list's maximum of 500")
		require.Len(t, node.Plain, 60, "the schema default")
		for _, first := range []int{0, -1} {
			f.refused(t, f.do(t, f.admin, `query($id:UUID!,$first:Int){node(id:$id){... on Space{subspaces(first:$first){id}}}}`,
				map[string]any{"id": f.third, "first": first}), "VALIDATION")
		}
	})
	// a child the reader cannot see never takes a slot of Space.subspaces(first: N), wherever it sorts
	// A reader that holds READ on a space does not always hold a face on every child: a platform spaces-reader reads a closed
	// space and the children of its own policy, but no rule gives it READ or READ_META on a child whose policy is registered
	// (only registered users' audience rule does, and that one needs the platform as the child's source). Such a child
	// never takes a slot of Space.subspaces(first: N), however many sort before the ones it sees.
	t.Run("subspaces skip the children the reader has no face of", func(t *testing.T) {
		registered := strings.Replace(spaceWriteFacts, `"parent_rights_policy":"closed"`, `"parent_rights_policy":"registered"`, 1)
		user := func(name string) (id, account uuid.UUID) {
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM (SELECT create_user_graph(NULL,$1,$2,'Probe',$2) g) x`,
				uuid.NewString()+"@example.test", name).Scan(&id, &account))
			return id, account
		}
		host, account := user("host")
		reader, _ := user("reader")
		exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'spaces-reader')`, reader)
		var top uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'probe-'||left(gen_random_uuid()::text,8),'Closed top',$1::jsonb,$2,$3,p_creator_roles=>false)`,
			spaceWriteFacts, account, host).Scan(&top))
		child := func(name, facts string, order int) (id uuid.UUID) {
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,$2||'-'||left(gen_random_uuid()::text,8),$2,$3::jsonb,NULL,$4,p_creator_roles=>false)`,
				top, name, facts, host).Scan(&id))
			exec(`UPDATE space SET sort_order=$2 WHERE id=$1`, id, order)
			return id
		}
		var hidden []uuid.UUID
		for order := 1; order <= 3; order++ { // three children the reader has no face of sort first
			hidden = append(hidden, child(fmt.Sprintf("registered-%d", order), registered, order))
		}
		shown := []uuid.UUID{child("closed-4", spaceWriteFacts, 4), child("closed-5", spaceWriteFacts, 5)}
		ids := func(first int) []uuid.UUID {
			r := f.do(t, reader, `query($id:UUID!,$first:Int){node(id:$id){... on Space{subspaces(first:$first){id}}}}`, map[string]any{"id": top, "first": first})
			require.Empty(t, r.Errors)
			var node struct{ Subspaces []struct{ ID uuid.UUID } }
			require.NoError(t, json.Unmarshal(r.Data["node"], &node))
			got := make([]uuid.UUID, len(node.Subspaces))
			for i, s := range node.Subspaces {
				got[i] = s.ID
			}
			return got
		}
		require.Equal(t, shown, ids(60), "the reader sees the two closed children and none of the three registered ones")
		require.NotContains(t, ids(60), hidden[0])
		require.Equal(t, shown[:1], ids(1), "first 1: the hidden children before it take no slot")
		require.Equal(t, shown, ids(2))
	})
	// every first serves the first children of the whole list, in order: the rounds of Space.subspaces read a span of first+1
	// children and then twice as many, so a first never changes which children come first
	t.Run("subspaces of every first are the prefix of the list", func(t *testing.T) {
		ids := func(first int) []uuid.UUID {
			r := f.do(t, f.admin, `query($id:UUID!,$first:Int){node(id:$id){... on Space{subspaces(first:$first){id}}}}`, map[string]any{"id": f.third, "first": first})
			require.Empty(t, r.Errors)
			var node struct{ Subspaces []struct{ ID uuid.UUID } }
			require.NoError(t, json.Unmarshal(r.Data["node"], &node))
			got := make([]uuid.UUID, len(node.Subspaces))
			for i, s := range node.Subspaces {
				got[i] = s.ID
			}
			return got
		}
		everything := ids(500)
		require.Len(t, everything, 500)
		for _, first := range []int{1, 2, 7, 60, 499} {
			require.Equal(t, everything[:first], ids(first), "first %d", first)
		}
	})
	// readMeta and recentSpaces take more ids and a larger size than a page without a refusal
	t.Run("readMeta of more ids than a page", func(t *testing.T) {
		// the 905 subspaces and 180 ids that answer nothing
		var named []uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT array_agg(id) || array(SELECT gen_random_uuid() FROM generate_series(1,180))
		 FROM entity WHERE parent_id=$1 AND entity_type='space'`, f.third).Scan(&named))
		require.Len(t, named, children+180)
		r := f.do(t, f.admin, `query($ids:[UUID!]!){readMeta(ids:$ids){id}}`, map[string]any{"ids": named})
		require.Empty(t, r.Errors, "more ids than a page are not refused")
		var entries []struct{ ID uuid.UUID }
		require.NoError(t, json.Unmarshal(r.Data["readMeta"], &entries))
		require.Len(t, entries, children, "every known id answers")
		require.Empty(t, f.do(t, f.member, `{viewer{recentSpaces(first:600){space{id}}}}`, nil).Errors, "first 600 is not refused")
	})
}

// publishedPosts seeds 905 posts under a parent; every third and the last five stay drafts the member may not read.
func publishedPosts(parent, name string) []string {
	return []string{`INSERT INTO post(id,content_kind,sort_order)
	 SELECT create_entity_with_profile('post',` + parent + `::uuid,'page-'||n||'-'||left(gen_random_uuid()::text,6),'` + name + ` '||n,p_created_by=>@admin),'text',n
	 FROM generate_series(1,905) n`,
		`INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
	 SELECT e.id,'post','draft_filter',ROW('string',NULL,NULL,CASE WHEN p.sort_order%3=0 OR p.sort_order>900 THEN 'draft' ELSE 'published' END)::authz_scalar
	 FROM entity e JOIN post p ON p.id=e.id WHERE e.parent_id=` + parent + `::uuid AND e.id<>@parent
	 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`}
}

func publishedIDs(parent, name string) string {
	return `SELECT e.id FROM entity e JOIN profile p ON p.entity_id=e.id WHERE e.parent_id=` + parent + `::uuid AND p.display_name ~ '^` + name + ` [0-9]+$'
	 AND substring(p.display_name FROM '[0-9]+$')::int%3<>0 AND substring(p.display_name FROM '[0-9]+$')::int<=900 ORDER BY e.id`
}

// The templates family: the public library lists the listed packs and their templates; unlisted packs and templates of
// another kind are hidden between them and at the end, older than every row served.
func TestLibraryListsKeepThePageRuleOverHTTP(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	args := pgx.NamedArgs{"account": f.account, "pack": f.listed, "owner": f.owner.Requester}
	assertPageLists(t, f.pool, f.handler, args,
		// 905 packs of which the oldest five and every third are unlisted; four are promoted, one of them unlisted
		pageList{name: "packs", root: "library", viewer: f.stranger.Requester, total: true,
			document: `query($first:Int,$after:String){library(filter:{itemType:INNOVATION_PACK},first:$first,after:$after){` + listPage + `}}`,
			seed: []string{`WITH p AS MATERIALIZED (SELECT n,create_entity_with_profile('innovation_pack',@account::uuid,'page-pack-'||n||'-'||left(gen_random_uuid()::text,8),
			  'Page pack '||n,NULL,NULL,@owner::uuid) AS id FROM generate_series(1,905) n)
			 INSERT INTO innovation_pack(id,listed,discovery_scope) SELECT id,n>5 AND n%3<>0,'public' FROM p`,
				`INSERT INTO entity_fact(entity_id,entity_type,fact_id,value) SELECT e.id,'innovation_pack','promote',ROW('boolean',true,NULL,NULL)::authz_scalar
			 FROM entity e JOIN profile p ON p.entity_id=e.id WHERE p.display_name IN ('Page pack 9','Page pack 100','Page pack 451','Page pack 899')
			 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`,
				`UPDATE entity e SET created_at=timestamptz '2000-01-01 00:00Z'+substring(p.display_name FROM '[0-9]+$')::int*interval '1 minute'
			 FROM profile p WHERE p.entity_id=e.id AND p.display_name ~ '^Page pack [1-5]$'`},
			expected: `SELECT e.id FROM entity e JOIN innovation_pack p ON p.id=e.id LEFT JOIN entity_fact f ON f.entity_id=e.id AND f.fact_id='promote' AND (f.value).boolean_value
			 WHERE p.listed AND p.discovery_scope='public' ORDER BY f.entity_id IS NULL,e.created_at DESC,e.id DESC`},
		// 905 templates of the listed pack; the oldest five and every third are document templates, which the post filter drops
		pageList{name: "templates", root: "library", viewer: f.stranger.Requester, total: true,
			document: `query($first:Int,$after:String){library(filter:{itemType:TEMPLATE,kinds:[POST]},first:$first,after:$after){` + listPage + `}}`,
			seed: []string{`INSERT INTO template(id,kind) SELECT create_entity_with_profile('template',@pack::uuid,'page-tpl-'||n||'-'||left(gen_random_uuid()::text,8),
			  'Page template '||n,NULL,NULL,@owner::uuid),(CASE WHEN n%3=0 OR n<=5 THEN 'document' ELSE 'post' END)::authz_entity_kind FROM generate_series(1,905) n`},
			expected: `SELECT e.id FROM entity e JOIN template t ON t.id=e.id JOIN innovation_pack p ON p.id=e.parent_id
			 WHERE p.listed AND p.discovery_scope='public' AND t.kind='post' ORDER BY e.created_at DESC,e.id DESC`},
	)

	// a scope the caller may not READ lists nothing
	_, err := f.pool.Exec(t.Context(), `INSERT INTO template_default(owner_entity_id,slot,template_id) VALUES($1,'subspace_default',$2)`, f.privateRoot, f.spaceTemplate)
	require.NoError(t, err)
	refused := f.request(t, f.owner, pickerDefaults, map[string]any{"root": f.privateRoot})
	require.Equal(t, "FORBIDDEN", refused.Errors[0].Extensions.Code)
}

// The set-roles family: the candidates of the DIRECT entry are the members of the parent space, in name order, except
// those who hold the role already, who are refused inside the scan: every seventh candidate and the last five.
func TestDirectCandidatesKeepThePageRuleOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSetRolesFixture(t)
	store := registeredStore(t, pgscope.New(countedPool(t, f.pool)))
	handler := pageServer(&app.Services{Boot: &app.BootService{Reader: &app.SubtreeService{Repository: store, Accounts: store}, Repository: store},
		Viewer:          &app.ViewerService{Reader: store},
		MembershipRoles: &app.MembershipRoleService{Tx: store, Candidates: store, Reader: store},
		Membership:      &app.MembershipService{Repository: store, Reader: store}})
	args := pgx.NamedArgs{"space": f.space, "subspace": f.subspace, "admin": f.admin, "member": f.member, "outsider": f.outsider}
	assertPageLists(t, f.pool, handler, args,
		pageList{name: "direct candidates", root: "candidates", viewer: f.admin, variables: map[string]any{"resource": f.subspace, "role": "member"},
			document: `query($resource:UUID!,$role:String!,$first:Int,$after:String){candidates(resource:$resource,role:$role,entry:DIRECT,first:$first,after:$after){` + listPage + `}}`,
			// the witnesses' names are capitalized, so the 600 row candidates end the list
			seed: []string{`INSERT INTO credential(actor_id,role,resource_id,issued_by)
			 SELECT (create_user_graph(NULL,'rows-'||n||'-'||gen_random_uuid()||'@example.test','Rows','Candidate '||n,'Rows candidate '||lpad(n::text,4,'0'))->>'user_id')::uuid,
			  'member',@space::uuid,@admin::uuid FROM generate_series(1,600) n`,
				`UPDATE profile SET display_name=initcap(display_name),updated_at=now() WHERE entity_id IN (@admin,@member,@outsider)`,
				`INSERT INTO credential(actor_id,role,resource_id,issued_by) SELECT p.entity_id,'member',@subspace::uuid,@admin::uuid FROM profile p
			 JOIN entity e ON e.id=p.entity_id AND e.entity_type='user' WHERE p.display_name ~ '^Rows candidate [0-9]{4}$'
			  AND (substr(p.display_name,16)::int%7=0 OR substr(p.display_name,16)::int>595)`},
			expected: `SELECT c.actor_id AS id FROM credential c JOIN profile p ON p.entity_id=c.actor_id WHERE c.resource_id=@space AND c.role::text='member'
			 AND NOT EXISTS(SELECT FROM credential h WHERE h.actor_id=c.actor_id AND h.resource_id=@subspace AND h.role::text='member')
			 ORDER BY p.display_name COLLATE "und-x-icu",c.actor_id`})
}
