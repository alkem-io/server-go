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

// notifications(first: N) lists the inbox rows the reader may read, up to the page maximum of 500, whatever the pages
// before it dropped: of 900 kept rows, every second one past the 600th and the oldest 100 name a space the reader may
// not read (#237). The retention cap still bounds what any page reaches.
func TestNotificationsKeepThePageRuleOverHTTP(t *testing.T) {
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

	policy := deploymentconfig.DefaultCorePolicy()
	policy.Inbox.Cap = 1000
	source := pgscope.New(countedPool(t, pool))
	store := postgres.NewStore(source, policy)
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	handler := pageServer(&app.Services{Notifications: &app.NotificationService{Repo: store.Notifications()}})
	// n=1 is the newest; rows 601-800 name the readable and the hidden space in turn, the oldest 100 only the hidden one
	assertPageLists(t, pool, handler, pgx.NamedArgs{"owner": owner, "readable": readable, "hidden": hidden},
		pageList{name: "notifications", root: "notifications", viewer: owner,
			document: `query($first:Int,$after:String){notifications(first:$first,after:$after){` + listPage + `}}`,
			seed: []string{`INSERT INTO notification(id,recipient_id,outbox_id,type_id,payload,created_at)
			 SELECT gen_random_uuid(),@owner::uuid,n,t.id,jsonb_build_object('refs',jsonb_build_object('spaces',
			  ARRAY[CASE WHEN n>800 OR n>600 AND n%2=0 THEN @hidden::uuid ELSE @readable::uuid END])),now()-n*interval '1 second'
			 FROM generate_series(1,900) n JOIN attribute_type t ON t.namespace='core' AND t.kind='notification' AND t.name='mention'`},
			expected: `SELECT id FROM notification WHERE recipient_id=@owner AND (outbox_id<=600 OR outbox_id<=800 AND outbox_id%2=1) ORDER BY created_at DESC,id DESC`})

	// the default cap keeps the newest 100: no page reaches past them
	capped := pageServer(&app.Services{Notifications: &app.NotificationService{Repo: registeredStore(t, source).Notifications()}})
	var kept chunkPage
	reply := servePage(t, capped, owner, "notifications", `query{notifications(first:1000){`+listPage+`}}`, nil)
	require.NoError(t, json.Unmarshal(reply.Data, &kept))
	require.Len(t, kept.Edges, int(deploymentconfig.DefaultInbox().Cap))
	require.False(t, kept.PageInfo.HasNextPage)
}

// notificationRecipients(first: N) follows the page rule without edges: its cursor is sealed and comes only with a next
// page. Recipients who cannot read the source never take a slot, a request above the page maximum gets 500 and a next
// page, paging lists every recipient once past gaps and tails that cannot read the room or turned the updates off, and
// the cursor is the last recipient served (#237).
func TestNotificationRecipientsKeepThePageRuleOverHTTP(t *testing.T) {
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
	source := pgscope.New(pool)
	store := registeredStore(t, source)
	const query = `query($event:NotificationRecipientsInput!,$first:Int,$after:String){notificationRecipients(eventData:$event,first:$first,after:$after){
 emailRecipients{id} inAppRecipients{id} pushRecipients{id} endCursor hasNextPage}}`
	// preview answers one page in one read transaction
	preview := func(first int, after *string) ([]uuid.UUID, *string) {
		var listed []uuid.UUID
		var next *string
		actor := app.ActorContext{Requester: admin, Effective: admin}
		require.NoError(t, source.Read(app.WithActor(ctx, actor), 0, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(ctx context.Context, view *pgscope.View) error {
			bound := store.BindView(view)
			handler := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
				Resolvers: &resolver.Resolver{Svc: &app.Services{Subtree: &app.SubtreeService{Repository: bound, Faces: bound},
					Notifications: &app.NotificationService{Repo: bound.Notifications(), PreviewCursorKey: key}}}}), false, false)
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
			return nil
		}))
		slices.SortFunc(listed, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
		return listed, next
	}

	// the organization's admins, who cannot read the room, take no slot
	fact["mentioned_actor_ids"] = []uuid.UUID{organization}
	listed, next := preview(50, nil)
	require.Equal(t, members[:50], listed)
	require.NotNil(t, next)

	listed, next = preview(1000, nil)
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
			listed, next := preview(size, after)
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
	listed, next = preview(100, nil)
	require.Equal(t, members[:100], listed)
	require.NotNil(t, next)
	_, err = pool.Exec(ctx, `DELETE FROM notification_preference WHERE user_id = ANY($1)`, members[100:110])
	require.NoError(t, err)
	listed, _ = preview(10, next)
	require.Equal(t, members[100:110], listed, "the next page starts after the last recipient served, not after the rows its page read past")
}
