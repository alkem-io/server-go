package graphql_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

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
	"github.com/alkem-io/server-go/internal/secretbox"
	"github.com/alkem-io/server-go/internal/testkit"
)

// notificationPageStore is a registered store on its own pool of the database whose inbox keeps inboxCap rows, counting
// the rows its named statements return, with each session's function calls tracked.
func notificationPageStore(t *testing.T, pool *pgxpool.Pool, inboxCap int32, names ...string) (*postgres.Store, *pgscope.Source, *statementRowTrace) {
	t.Helper()
	trace := &statementRowTrace{names: names}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = trace
	cfg.ConnConfig.RuntimeParams["track_functions"] = "all"
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	source := pgscope.New(traced)
	policy := deploymentconfig.DefaultCorePolicy()
	policy.Inbox.Cap = inboxCap
	store := postgres.NewStore(source, policy)
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	return store, source, trace
}

// notifications(first: N) source-checks the rows its page needs, not the whole inbox: of 600 kept rows the first 50 read
// one span of 51, rows the reader may not read never take a slot, a request above the page maximum gets 500 and a next
// page, and paging by 500 serves every row once. The retention cap still bounds what any page reaches (#237).
func TestNotificationsReadOnlyTheirPageOverHTTP(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	f := notificationHTTPFixture{pool: pool}
	owner := f.user(t)
	var creator, account uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM
 (SELECT create_user_graph(NULL,$1,'Notification','Creator','Notification Creator') g) x`, uuid.NewString()+"@example.test").Scan(&creator, &account))
	const facts = `{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}`
	var readable, hidden uuid.UUID
	for _, space := range []*uuid.UUID{&readable, &hidden} {
		require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Private',$1::jsonb,$2,$3)`, facts, account, creator).Scan(space))
	}
	_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, owner, readable)
	require.NoError(t, err)
	// n=1 is the newest; rows 601-800 name the readable and the hidden space in turn, the oldest 100 only the hidden one
	var ids, served []uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `WITH rows AS (
	 INSERT INTO notification(id,recipient_id,outbox_id,type_id,payload,created_at)
	 SELECT gen_random_uuid(),$1,n,t.id,jsonb_build_object('refs',jsonb_build_object('spaces',
	   ARRAY[CASE WHEN n>800 OR n>600 AND n%2=0 THEN $3 ELSE $2 END])),now()-n*interval '1 second'
	 FROM generate_series(1,900) n JOIN attribute_type t ON t.namespace='core' AND t.kind='notification' AND t.name='mention'
	 RETURNING id,outbox_id)
	 SELECT array_agg(id ORDER BY outbox_id),array_agg(id ORDER BY outbox_id) FILTER (WHERE outbox_id<=600 OR outbox_id<=800 AND outbox_id%2=1)
	 FROM rows`, owner, readable, hidden).Scan(&ids, &served))

	store, _, trace := notificationPageStore(t, pool, 1000, "NotificationInbox")
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Notifications: &app.NotificationService{Repo: store.Notifications()}}}}), false, false)
	type page struct {
		Edges    []struct{ Node struct{ ID uuid.UUID } }
		PageInfo struct {
			HasNextPage bool
			EndCursor   *string
		}
	}
	const query = `query($first:Int,$after:String){notifications(first:$first,after:$after){edges{cursor node{id}} pageInfo{hasNextPage endCursor}}}`
	list := func(first int, after *string) ([]uuid.UUID, page) {
		var p page
		f.request(t, owner, query, map[string]any{"first": first, "after": after}).read(t, "notifications", &p)
		listed := make([]uuid.UUID, len(p.Edges))
		for i, edge := range p.Edges {
			listed[i] = edge.Node.ID
		}
		return listed, p
	}

	trace.take()
	listed, p := list(50, nil)
	require.Equal(t, ids[:50], listed)
	require.True(t, p.PageInfo.HasNextPage)
	require.Equal(t, []int64{51}, trace.take(), "the first 50 source-check one span of 51 rows, not the 900")
	listed, p = list(1000, nil)
	require.Equal(t, ids[:500], listed)
	require.True(t, p.PageInfo.HasNextPage)
	require.Equal(t, []int64{501}, trace.take())

	listed, p = list(50, p.PageInfo.EndCursor)
	require.Equal(t, ids[500:550], listed)
	listed, p = list(50, p.PageInfo.EndCursor)
	require.Equal(t, ids[550:600], listed)
	require.True(t, p.PageInfo.HasNextPage)
	require.Equal(t, []int64{51, 51}, trace.take())
	// past row 600 every other row names the hidden space: the page skips them and stays full, reading a second span
	listed, p = list(50, p.PageInfo.EndCursor)
	want := make([]uuid.UUID, 0, 50)
	for n := 601; len(want) < 50; n += 2 {
		want = append(want, ids[n-1])
	}
	require.Equal(t, want, listed, "the readable rows in order, as the whole-inbox read listed them")
	require.True(t, p.PageInfo.HasNextPage)
	spans := trace.take()
	require.Equal(t, []int64{51, 102}, spans, "two spans: 26 listed in the first, the rest in the second")
	require.LessOrEqual(t, spans[0]+spans[1], int64(4*51))

	seen := map[uuid.UUID]bool{}
	var after *string
	for pages := 0; ; pages++ {
		require.Less(t, pages, 3, "paging by the page maximum ends")
		listed, p := list(500, after)
		for _, id := range listed {
			require.False(t, seen[id], "a notification is served once")
			seen[id] = true
		}
		if !p.PageInfo.HasNextPage {
			break
		}
		after = p.PageInfo.EndCursor
	}
	require.Len(t, seen, 700, "the 600 rows and the 100 readable of the next 200")
	// hidden rows between the readable ones and a hidden-only tail: every page anchors at a served row
	assertServedCursors(t, served, []int{7, 50, 333}, func(first int, after *string) chunkPage {
		var p chunkPage
		f.request(t, owner, query, map[string]any{"first": first, "after": after}).read(t, "notifications", &p)
		return p
	})

	// the default cap keeps the newest 100: no page reaches past them
	capped, _, _ := notificationPageStore(t, pool, deploymentconfig.DefaultInbox().Cap)
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Notifications: &app.NotificationService{Repo: capped.Notifications()}}}}), false, false)
	listed, p = list(1000, nil)
	require.Equal(t, ids[:100], listed)
	require.False(t, p.PageInfo.HasNextPage)
}

// notificationRecipients(first: N) decides the recipients its page needs, not the event's whole audience: of 600 members
// the first 50 decide about a page's worth, recipients who cannot read the source never take a slot and leave the page
// as it was, a request above the page maximum gets 500 and a next page, and paging lists every recipient once, past gaps
// and tails that cannot read the room or turned the updates off (#237).
func TestNotificationRecipientsDecideOnlyTheirPageOverHTTP(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	admin, account := inviteUser(t, pool, "Preview admin")
	var space, room, organization, message uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Preview space',$2::jsonb,$3,$4)`,
		"preview-"+uuid.NewString(), inviteSpaceFacts, account, admin).Scan(&space))
	require.NoError(t, pool.QueryRow(ctx, `WITH e AS MATERIALIZED (SELECT create_entity_with_profile('room',$1,NULL,'Updates',p_created_by=>$2) AS id)
	 INSERT INTO room(id,kind) SELECT id,'updates' FROM e RETURNING id`, space, admin).Scan(&room))
	_, err := pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'settings-admin')`, admin)
	require.NoError(t, err)
	// every third user is one of the organization's 300 admins, in a mention's audience and not reading the room; user ids
	// follow creation, so they sit between the 600 members
	require.NoError(t, pool.QueryRow(ctx, `SELECT (create_organization($1,'Preview org',p_created_by=>$2,p_creator_roles=>false)->>'organization_id')::uuid`,
		"preview-org-"+uuid.NewString()[:8], admin).Scan(&organization))
	var members []uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `WITH m AS (
	 INSERT INTO credential(actor_id,role,resource_id)
	 SELECT (create_user_graph(NULL,'preview-'||n||'-'||gen_random_uuid()||'@example.test','Preview','User '||n,'Preview user '||n)->>'user_id')::uuid,
	  (CASE WHEN n%3=0 THEN 'admin' ELSE 'member' END)::authz_credential_role,CASE WHEN n%3=0 THEN $2::uuid ELSE $1::uuid END
	 FROM generate_series(1,900) n RETURNING actor_id,resource_id)
	 SELECT array_agg(actor_id ORDER BY actor_id) FILTER (WHERE resource_id=$1) FROM m`, space, organization).Scan(&members))
	require.Len(t, members, 600)
	// 50 more admins come last, a tail that cannot read the room; members 100-109 and the last 40 turned the updates off,
	// a gap and a tail that the channel choice leaves out
	_, err = pool.Exec(ctx, `INSERT INTO credential(actor_id,role,resource_id)
	 SELECT (create_user_graph(NULL,'preview-tail-'||n||'-'||gen_random_uuid()||'@example.test','Preview','Tail '||n,'Preview tail '||n)->>'user_id')::uuid,
	  'admin',$1 FROM generate_series(1,50) n`, organization)
	require.NoError(t, err)
	silent := slices.Concat(members[100:110], members[560:])
	_, err = pool.Exec(ctx, `INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
	 SELECT u,t.id,false,false,false FROM unnest($1::uuid[]) u JOIN attribute_type t ON t.kind='notification' AND t.name='space_communication_updates'`, silent)
	require.NoError(t, err)
	expected := slices.Concat(members[:100], members[110:560])
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO message(scope_id,kind_id,sender_id,origin_server_ts,payload)
	 SELECT $1,id,$2,1,'{"body":"Update","refs":{}}' FROM attribute_type WHERE namespace='native' AND kind='message' AND name='text'
	 RETURNING id`, room, admin).Scan(&message))
	fact := map[string]any{"room_id": room, "message_id": message, "operation": "sent", "authoring": true,
		"refs": map[string]any{"actors": []uuid.UUID{}, "subjects": []uuid.UUID{}}, "attribution": map[string]any{"effective": admin}}

	key, err := secretbox.NewKey(app.MCPCursorKeyVersion, make([]byte, 32))
	require.NoError(t, err)
	store, source, _ := notificationPageStore(t, pool, deploymentconfig.DefaultInbox().Cap)
	const query = `query($event:NotificationRecipientsInput!,$first:Int,$after:String){notificationRecipients(eventData:$event,first:$first,after:$after){
 emailRecipients{id} inAppRecipients{id} pushRecipients{id} endCursor hasNextPage}}`
	const decisions = `SELECT COALESCE(sum(s.calls),0)::bigint FROM pg_stat_xact_user_functions s JOIN pg_proc p ON p.oid=s.funcid
 WHERE p.prosrc='authz_native_check' AND p.probin='$libdir/algebra_native_v01'`
	// preview answers one page in one read transaction and counts the authorization decisions it made there
	preview := func(first int, after *string) ([]uuid.UUID, *string, int64) {
		var listed []uuid.UUID
		var next *string
		var calls int64
		actor := app.ActorContext{Requester: admin, Effective: admin}
		require.NoError(t, source.Read(app.WithActor(ctx, actor), 0, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(ctx context.Context, view *pgscope.View) error {
			bound := store.BindView(view)
			handler := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
				Resolvers: &resolver.Resolver{Svc: &app.Services{Subtree: &app.SubtreeService{Repository: bound, Faces: bound},
					Notifications: &app.NotificationService{Repo: bound.Notifications(), PreviewCursorKey: key}}}}), false, false)
			var before int64
			require.NoError(t, view.QueryRow(ctx, decisions).Scan(&before))
			body, err := json.Marshal(map[string]any{"query": query, "variables": map[string]any{"first": first, "after": after,
				"event": map[string]any{"sourceKind": kind.ChatNotificationSourceKind, "entityId": room, "context": fact}}})
			require.NoError(t, err)
			request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			var answer notificationGraphResponse
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer), response.Body.String())
			var result struct {
				EmailRecipients, InAppRecipients, PushRecipients []struct{ ID uuid.UUID }
				EndCursor                                        *string
			}
			answer.read(t, "notificationRecipients", &result)
			for _, face := range slices.Concat(result.EmailRecipients, result.InAppRecipients, result.PushRecipients) {
				if !slices.Contains(listed, face.ID) {
					listed = append(listed, face.ID)
				}
			}
			next = result.EndCursor
			require.NoError(t, view.QueryRow(ctx, decisions).Scan(&calls))
			calls -= before
			return nil
		}))
		slices.SortFunc(listed, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
		return listed, next, calls
	}

	listed, next, calls := preview(50, nil)
	require.Equal(t, members[:50], listed)
	require.NotNil(t, next)
	t.Logf("first 50 of 600 members: %d authorization decisions", calls)
	require.LessOrEqual(t, calls, int64(4*51), "the first 50 decide about a page's worth of recipients, not the 600")

	fact["mentioned_actor_ids"] = []uuid.UUID{organization}
	readable := calls
	listed, next, calls = preview(50, nil)
	require.Equal(t, members[:50], listed, "the organization's admins, who cannot read the room, take no slot")
	require.NotNil(t, next)
	t.Logf("first 50 of 600 members among 300 who cannot read: %d authorization decisions", calls)
	require.Greater(t, calls, readable, "the admins between the first members are decided, and refused")
	require.LessOrEqual(t, calls, int64(4*51))

	listed, next, _ = preview(1000, nil)
	require.Equal(t, expected[:500], listed)
	require.NotNil(t, next, "a request above the page maximum gets 500 and a next page")
	// assertServedCursors' rule, mirrored because a preview has no edges and its last page carries no end cursor (endCursor
	// comes only with a next page): every recipient once and in order, every page with a next page full, and no next page
	// after the last one served
	for _, size := range []int{7, 50, 333, 500} {
		var walked []uuid.UUID
		var after *string
		for pages := 0; ; pages++ {
			require.LessOrEqual(t, pages, len(expected)+1, "paging by %d ends", size)
			listed, next, _ := preview(size, after)
			require.LessOrEqual(t, len(listed), size)
			walked = append(walked, listed...)
			if next == nil {
				break
			}
			require.Len(t, listed, size, "a page that has a next page is full (size %d)", size)
			require.Less(t, len(walked), len(expected), "a next page after the last recipient is a phantom (size %d)", size)
			after = next
		}
		require.Equal(t, expected, walked, "paging by %d lists every recipient once, in order", size)
	}
	// The cursor is sealed, so its anchor is checked by making hidden rows visible between pages: the page ends at
	// members[99], its lookahead read past the gap of members 100-109, who then turn the updates back on. The next page
	// starts with them only if the cursor is the last recipient served; a cursor on the scan position skips them.
	listed, next, _ = preview(100, nil)
	require.Equal(t, members[:100], listed)
	require.NotNil(t, next)
	_, err = pool.Exec(ctx, `DELETE FROM notification_preference WHERE user_id = ANY($1)`, members[100:110])
	require.NoError(t, err)
	listed, _, _ = preview(10, next)
	require.Equal(t, members[100:110], listed, "the next page starts after the last recipient served, not after the rows its page read past")
}
