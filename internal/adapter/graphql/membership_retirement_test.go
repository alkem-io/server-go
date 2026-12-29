package graphql_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/validator/rules"
	"go.uber.org/zap/zaptest"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

// TestJoinNamesItsActor: joining takes the joining actor explicitly; the subject is never the caller by default.
func TestJoinNamesItsActor(t *testing.T) {
	t.Parallel()
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	for _, operation := range []string{
		`mutation { joinSpace(space:"00000000-0000-0000-0000-000000000001") { node { id } } }`,
		`mutation { joinOrganization(organization:"00000000-0000-0000-0000-000000000001") { node { id } } }`,
	} {
		_, errs := gqlparser.LoadQueryWithRules(schema, operation, rules.NewDefaultRules())
		require.Contains(t, errs.Error(), `argument "actor" of type "UUID!" is required`, operation)
	}
}

func membershipSpaceFacts(t *testing.T, f *inviteFixture, space uuid.UUID, facts string) {
	t.Helper()
	setSpaceFacts(t, f.pool, space, facts)
}

func setSpaceFacts(t *testing.T, pool *pgxpool.Pool, space uuid.UUID, facts string) {
	t.Helper()
	_, err := pool.Exec(t.Context(), setRolesSpaceFacts+` ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=excluded.value`, space, facts)
	require.NoError(t, err)
}

func membershipBudget(t *testing.T, doc string, answer gqlAnswer, start time.Time) {
	t.Helper()
	limit := testkit.Budget(t, doc)
	require.Positive(t, answer.Extensions.SQLQueries)
	require.LessOrEqual(t, answer.Extensions.SQLQueries, limit.MaxSQL)
	t.Logf("sql=%d controls=%d data_bytes=%d wall=%s", answer.Extensions.SQLQueries, answer.Extensions.SQLControls, len(answer.Data), time.Since(start))
}

func TestJoinSpaceOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	sub := f.subspace(t)
	actor, _ := inviteUser(t, f.pool, "W6 direct member")
	const doc = `mutation($actor:UUID!,$space:UUID!){joinSpace(actor:$actor,space:$space){node{id} viewer{actor{id}}}}`
	const preview = `query($space:UUID!){node(id:$space){... on Space{membership{wouldJoin{displayName url}}}}}`
	read := func(actor, space uuid.UUID) gqlAnswer {
		return f.do(t, actor, preview, map[string]any{"space": space})
	}
	args := map[string]any{"actor": actor, "space": sub}
	membershipSpaceFacts(t, f, sub, `{"membership_policy":"open"}`)
	require.NotEmpty(t, f.do(t, actor, doc, args).Errors, "the private parent is missing")
	blocked := read(actor, sub)
	require.Empty(t, blocked.Errors)
	require.JSONEq(t, `{"node":null}`, string(blocked.Data), "the private path is masked before the preview")
	require.Equal(t, "FORBIDDEN", f.do(t, f.admin, doc, args).code(t))
	membershipSpaceFacts(t, f, f.space, `{"parent_rights_policy":"inherit","subspace_invites":true}`)
	f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{actor}})
	args["space"] = f.space
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"open"}`)
	require.Equal(t, "CONFLICT", f.do(t, actor, doc, args).code(t))
	const requestPreview = `query($space:UUID!){node(id:$space){... on Space{membership{
	 wouldJoin{displayName url} request{wouldJoin{displayName url}}}}}}`
	openRequest := f.do(t, actor, requestPreview, map[string]any{"space": f.space})
	require.Empty(t, openRequest.Errors)
	var openData struct {
		Node struct {
			Membership struct {
				WouldJoin json.RawMessage
				Request   struct{ WouldJoin json.RawMessage }
			}
		}
	}
	require.NoError(t, json.Unmarshal(openRequest.Data, &openData))
	open := openData.Node.Membership
	require.Contains(t, string(open.WouldJoin), "Invite space")
	require.JSONEq(t, string(open.Request.WouldJoin), string(open.WouldJoin))
	membershipSpaceFacts(t, f, sub, `{"parent_rights_policy":"inherit","subspace_invites":true}`)
	var bottom uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,$2,'W6 leaf',$3::jsonb,NULL,$4)`,
		sub, "sub-"+uuid.NewString(), inviteSpaceFacts, f.admin).Scan(&bottom))
	membershipSpaceFacts(t, f, bottom, `{"membership_policy":"applications","parent_rights_policy":"inherit"}`)
	actor, _ = inviteUser(t, f.pool, "W6 combined member")
	args["actor"], args["space"] = actor, bottom
	visible := f.do(t, actor, `query($space:UUID!){node(id:$space){id}}`, args)
	require.Empty(t, visible.Errors)
	require.JSONEq(t, fmt.Sprintf(`{"node":{"id":%q}}`, bottom), string(visible.Data))
	denied := read(actor, bottom)
	require.Empty(t, denied.Errors)
	require.JSONEq(t, `{"node":{"membership":{"wouldJoin":[]}}}`, string(denied.Data))
	require.Equal(t, "NOT_FOUND", f.do(t, actor, doc, args).code(t))
	membershipSpaceFacts(t, f, bottom, `{"membership_policy":"open"}`)
	membershipSpaceFacts(t, f, sub, `{"subspace_invites":false}`)
	blockedAncestor := f.do(t, actor, `query($space:UUID!){node(id:$space){... on Space{
	  can{join} membership{wouldJoin{displayName url}}
	}}}`, map[string]any{"space": bottom})
	require.Empty(t, blockedAncestor.Errors)
	require.JSONEq(t, `{"node":{"can":{"join":false},"membership":{"wouldJoin":[]}}}`, string(blockedAncestor.Data))
	require.Equal(t, "NOT_FOUND", f.do(t, actor, doc, args).code(t))
	membershipSpaceFacts(t, f, sub, `{"subspace_invites":true}`)
	proposed := read(actor, bottom)
	require.Empty(t, proposed.Errors)
	t.Logf("no-request preview: %d SQL reads + %d controls", proposed.Extensions.SQLQueries, proposed.Extensions.SQLControls)
	var previewData struct {
		Node struct {
			Membership struct {
				WouldJoin []struct{ DisplayName, URL string }
			}
		}
	}
	require.NoError(t, json.Unmarshal(proposed.Data, &previewData))
	require.Len(t, previewData.Node.Membership.WouldJoin, 3)
	require.Equal(t, "W6 leaf", previewData.Node.Membership.WouldJoin[2].DisplayName)
	require.Contains(t, previewData.Node.Membership.WouldJoin[2].URL, "/opportunities/")
	var changes int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT
	 (SELECT count(*) FROM credential WHERE actor_id=$1 AND role::text='member') +
	 (SELECT count(*) FROM membership_request WHERE actor_id=$1) +
	 (SELECT count(*) FROM outbox WHERE kind='member.joined.v1' AND payload->'attribution'->>'member'=$1::text)`, actor).Scan(&changes))
	require.Zero(t, changes)
	start := time.Now()
	first := f.do(t, actor, doc, args)
	require.Empty(t, first.Errors, "%+v", first.Errors)
	membershipBudget(t, doc, first, start)
	_, err := f.pool.Exec(t.Context(), `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,created_at)
	 VALUES('callout-published',$1,$2,$2,$3,now())`, actor, bottom, f.space)
	require.NoError(t, err)
	const withRecent = `mutation($actor:UUID!,$space:UUID!){joinSpace(actor:$actor,space:$space){
	 node{id} viewer{actor{id} recentSpaces(first:1){space{id}}}}}`
	settled := f.do(t, actor, withRecent, args)
	require.Empty(t, settled.Errors, "%+v", settled.Errors)
	require.JSONEq(t, fmt.Sprintf(`{"joinSpace":{"node":{"id":%q},"viewer":{"actor":{"id":%q},"recentSpaces":[{"space":{"id":%q}}]}}}`,
		bottom, actor, bottom), string(settled.Data))
	var roles, facts int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT
	  (SELECT count(*) FROM credential WHERE actor_id=$1 AND resource_id=ANY($2) AND role::text='member'),
	  (SELECT count(*) FROM outbox WHERE kind='member.joined.v1' AND payload->'attribution'->>'member'=$1::text)`,
		actor, []uuid.UUID{f.space, sub, bottom}).Scan(&roles, &facts))
	require.Equal(t, 3, roles)
	require.Equal(t, 3, facts)
	member := read(actor, bottom)
	require.Empty(t, member.Errors)
	require.JSONEq(t, `{"node":{"membership":{"wouldJoin":[]}}}`, string(member.Data))
}

// A self-join and its preview admit a missing ancestor only by the joiner's JOIN verdict on it: an open subspace does
// not let a registered user into an application-only parent, while an approved application and an open parent still
// join the chain.
func TestSelfJoinNeedsJoinOnEachMissingAncestor(t *testing.T) {
	f := newInviteFixture(t)
	sub := f.subspace(t)
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications","parent_rights_policy":"inherit","subspace_invites":true}`)
	membershipSpaceFacts(t, f, sub, `{"membership_policy":"open"}`)
	const preview = `query($space:UUID!){node(id:$space){... on Space{membership{wouldJoin{displayName}}}}}`
	const join = `mutation($actor:UUID!,$space:UUID!){joinSpace(actor:$actor,space:$space){node{id}}}`
	held := func(actor uuid.UUID) int {
		var n int
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM credential WHERE actor_id=$1 AND resource_id IN ($2,$3)`,
			actor, sub, f.space).Scan(&n))
		return n
	}
	joiner, _ := inviteUser(t, f.pool, "Registered joiner")
	require.Equal(t, "VALIDATION", f.do(t, joiner, preview, map[string]any{"space": sub}).code(t))
	require.Equal(t, "VALIDATION", f.do(t, joiner, join, map[string]any{"actor": joiner, "space": sub}).code(t))
	require.Zero(t, held(joiner))

	request := uuid.Must(uuid.NewV7())
	_, err := f.pool.Exec(t.Context(), `SELECT create_membership_request($1,$2,'membership_application',$3,NULL,ARRAY['member']::public.authz_credential_role[],
	 NULL,'[]'::jsonb,NULL,$3,now(),NULL,NULL)`, request, sub, joiner)
	require.NoError(t, err)
	require.Equal(t, "APPROVED", f.respond(t, f.admin, request, "approve").RespondToRequest.Request.State)
	require.Equal(t, 2, held(joiner))

	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"open"}`)
	opener, _ := inviteUser(t, f.pool, "Open parent joiner")
	offered := f.do(t, opener, preview, map[string]any{"space": sub})
	require.Empty(t, offered.Errors)
	require.JSONEq(t, `{"node":{"membership":{"wouldJoin":[{"displayName":"Invite space"},{"displayName":"Invite subspace"}]}}}`, string(offered.Data))
	require.Empty(t, f.do(t, opener, join, map[string]any{"actor": opener, "space": sub}).Errors)
	require.Equal(t, 2, held(opener))
}

// A self-join needs the joiner's own JOIN on every ancestor space it is not a member of; can.join, the preview and the
// join itself take that one check, so each case below is offered and completed, or refused everywhere with no write.
func TestSelfJoinAncestorCases(t *testing.T) {
	t.Parallel()
	const (
		open     = `{"membership_policy":"open","parent_rights_policy":"inherit","subspace_invites":true}`
		apps     = `{"membership_policy":"applications","parent_rights_policy":"inherit","subspace_invites":true}`
		private  = `{"membership_policy":"applications","parent_rights_policy":"closed","subspace_invites":true}`
		archived = `{"membership_policy":"open","parent_rights_policy":"inherit","subspace_invites":true,"visibility":"archived"}`
		optOut   = `{"membership_policy":"open","parent_rights_policy":"inherit","subspace_invites":false}`
		read     = `query($space:UUID!){node(id:$space){... on Space{can{join} membership{wouldJoin{displayName}}}}}`
		join     = `mutation($actor:UUID!,$space:UUID!){joinSpace(actor:$actor,space:$space){node{id}}}`
	)
	for _, c := range []struct {
		name         string
		facts, roles []string // top first, the target last; "expired" is a lapsed member
		trusted      bool
		offered      int    // spaces a permitted join offers and adds
		refusal      string // the refused join's code; VALIDATION is the ancestor check's refusal
	}{
		{name: "fresh user under an application-only parent", facts: []string{apps, open}, refusal: "VALIDATION"},
		{name: "guest of an application-only top", facts: []string{apps, open}, roles: []string{"guest-contributor"}, refusal: "VALIDATION"},
		{name: "expired membership of a private stop", facts: []string{open, private, open}, roles: []string{"member", "expired"}, refusal: "NOT_FOUND"},
		{name: "trusted organization associate", facts: []string{apps, open}, trusted: true, offered: 2},
		{name: "lapsed above a live parent", facts: []string{apps, apps, open}, roles: []string{"expired", "member"}, refusal: "VALIDATION"},
		{name: "archived top", facts: []string{archived, open}, refusal: "VALIDATION"},
		{name: "opted-out top", facts: []string{optOut, open}, refusal: "NOT_FOUND"},
		{name: "open chain", facts: []string{open, open, open}, offered: 3},
		{name: "lapsed above the stop", facts: []string{private, apps, apps, open, open}, roles: []string{"member", "expired", "member"}, refusal: "VALIDATION"},
		{name: "expired open top above a live parent", facts: []string{open, open, open}, roles: []string{"expired", "member"}, offered: 2},
		{name: "expired open top", facts: []string{open, open}, roles: []string{"expired"}, offered: 2},
		{name: "expired member of the target", facts: []string{open, open}, roles: []string{"member", "expired"}, offered: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newInviteFixture(t)
			_, err := f.pool.Exec(t.Context(), `UPDATE entity_type_allowed_hierarchy SET max_depth=4 WHERE parent_type='space' AND child_type='space'`)
			require.NoError(t, err)
			chain := []uuid.UUID{f.space}
			for len(chain) < len(c.facts) {
				var id uuid.UUID
				require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,$2,'Chain space',$3::jsonb,NULL,$4)`,
					chain[len(chain)-1], "sub-"+uuid.NewString(), inviteSpaceFacts, f.admin).Scan(&id))
				chain = append(chain, id)
			}
			actor, _ := inviteUser(t, f.pool, "Chain joiner")
			for i, space := range chain {
				membershipSpaceFacts(t, f, space, c.facts[i])
				if i < len(c.roles) && c.roles[i] != "" {
					f.grant(t, actor, space, strings.Replace(c.roles[i], "expired", "member", 1))
				}
			}
			for i, role := range c.roles {
				if role == "expired" {
					_, err = f.pool.Exec(t.Context(), `UPDATE credential SET expires_at=now()-interval '1 day' WHERE actor_id=$1 AND resource_id=$2`, actor, chain[i])
					require.NoError(t, err)
				}
			}
			if c.trusted {
				org := inviteOrganization(t, f.pool, uuid.Nil, "Trusted organization")
				f.grant(t, actor, org, "associate")
				_, err = f.pool.Exec(t.Context(), `INSERT INTO entity_reference(owner_entity_id,target_entity_id,role) VALUES($1,$2,'trusted_org')`, chain[0], org)
				require.NoError(t, err)
			}
			target := chain[len(chain)-1]
			credentials := func() (n, live int) {
				require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*),count(*) FILTER (WHERE expires_at IS NULL)
				 FROM credential WHERE actor_id=$1 AND resource_id=ANY($2)`, actor, chain).Scan(&n, &live))
				return n, live
			}
			before, _ := credentials()
			answer := f.do(t, actor, read, map[string]any{"space": target})
			var got struct {
				Node *struct {
					Can        struct{ Join bool }
					Membership *struct {
						WouldJoin []struct{ DisplayName string }
					}
				}
			}
			require.NoError(t, json.Unmarshal(answer.Data, &got))
			offered := 0
			if got.Node != nil && got.Node.Membership != nil {
				offered = len(got.Node.Membership.WouldJoin)
			}
			joined := f.do(t, actor, join, map[string]any{"actor": actor, "space": target})
			if c.refusal == "" {
				require.Empty(t, answer.Errors)
				require.True(t, got.Node.Can.Join)
				require.Equal(t, c.offered, offered)
				require.Empty(t, joined.Errors)
				_, live := credentials()
				require.Equal(t, len(chain), live, "a live membership on every space of the chain")
				return
			}
			require.False(t, got.Node != nil && got.Node.Can.Join, "can.join")
			require.Zero(t, offered, "preview")
			require.Equal(t, c.refusal, joined.code(t), "join") // the reason text stays server-side; the code is public
			after, _ := credentials()
			require.Equal(t, before, after, "nothing is written")
		})
	}
}

// One read answers can.join for each space of a page through one batched ancestor check: the open top and its open
// subspace join, the subspace of an application-only space does not.
func TestSpaceCanJoinPageTakesTheAncestorCheckPerSpace(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	open := `{"membership_policy":"open","parent_rights_policy":"inherit","subspace_invites":true}`
	membershipSpaceFacts(t, f, f.space, open)
	gated, joinable := f.subspace(t), f.subspace(t)
	membershipSpaceFacts(t, f, gated, `{"membership_policy":"applications","parent_rights_policy":"inherit","subspace_invites":true}`)
	membershipSpaceFacts(t, f, joinable, open)
	var below uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,$2,'Below gated',$3::jsonb,NULL,$4)`,
		gated, "sub-"+uuid.NewString(), inviteSpaceFacts, f.admin).Scan(&below))
	membershipSpaceFacts(t, f, below, open)
	actor, _ := inviteUser(t, f.pool, "Page joiner")
	reader := &app.SubtreeService{Repository: f.store, Faces: f.store, Accounts: f.store} // the subtree page, which this fixture leaves out
	f.handler = middleware.RequestID(zaptest.NewLogger(t), graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: &app.Services{Subtree: reader}}, Directives: resolver.Directives()}), true, false))
	page := f.do(t, actor, `query($id:UUID!){subtree(root:$id,maxDepth:2,includeRoot:true,types:["space"]){edges{node{id ... on Space{can{join}}}}}}`,
		map[string]any{"id": f.space})
	require.Empty(t, page.Errors)
	var got struct {
		Subtree struct {
			Edges []struct {
				Node struct {
					ID  uuid.UUID
					Can struct{ Join bool }
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal(page.Data, &got))
	joins := map[uuid.UUID]bool{}
	for _, edge := range got.Subtree.Edges {
		joins[edge.Node.ID] = edge.Node.Can.Join
	}
	require.Equal(t, map[uuid.UUID]bool{f.space: true, joinable: true, gated: false, below: false}, joins)
}

func TestTrustedOrganizationJoinUsesTheTargetVerdict(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	actor, _ := inviteUser(t, f.pool, "W6 trusted associate")
	outsider, _ := inviteUser(t, f.pool, "W6 unrelated actor")
	org := inviteOrganization(t, f.pool, uuid.Nil, "W6 trusted organization")
	f.grant(t, actor, org, "associate")
	child := f.subspace(t)
	_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_reference(owner_entity_id,target_entity_id,role)
	  VALUES($1,$3,'trusted_org'),($2,$3,'trusted_org')`, f.space, child, org)
	require.NoError(t, err)
	const doc = `mutation($actor:UUID!,$space:UUID!){joinSpace(actor:$actor,space:$space){node{id}}}`
	join := func(caller, resource uuid.UUID) gqlAnswer {
		return f.do(t, caller, doc, map[string]any{"actor": caller, "space": resource})
	}
	require.NotEmpty(t, join(outsider, f.space).Errors)
	require.NotEmpty(t, join(actor, child).Errors)
	require.Empty(t, join(actor, f.space).Errors)
}

func TestOrganizationDomainEntries(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	actor, _ := inviteUser(t, f.pool, "W6 direct associate")
	subject, _ := inviteUser(t, f.pool, "W6 registered associate")
	organizations := make([]uuid.UUID, 3)
	for i := range organizations {
		id := inviteOrganization(t, f.pool, uuid.Nil, "W6 organization")
		organizations[i] = id
		_, err := f.pool.Exec(t.Context(), `UPDATE organization SET domain='EXAMPLE.test', verification_state='verification_pending' WHERE id=$1`, id)
		require.NoError(t, err)
		_, err = f.pool.Exec(t.Context(), `UPDATE organization SET verification_state='manually_verified' WHERE id=$1`, id)
		require.NoError(t, err)
		if i == 0 {
			_, err = f.pool.Exec(t.Context(), `UPDATE attribute_type SET value_schema=jsonb_set(value_schema,
 '{properties,allow_domain_join,default}','true') WHERE namespace='core' AND name='org_settings'`)
			require.NoError(t, err)
			continue
		}
		_, err = f.pool.Exec(t.Context(), `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
		  SELECT $1,id,jsonb_build_object('allow_domain_join',$2::boolean),$3 FROM attribute_type
		  WHERE namespace='core' AND name='org_settings'
		  ON CONFLICT(entity_id,attribute_type_id) DO UPDATE SET value=excluded.value`, id, i != 2, f.admin)
		require.NoError(t, err)
	}
	const doc = `mutation($actor:UUID!,$org:UUID!){joinOrganization(actor:$actor,organization:$org){node{id} viewer{actor{id}}}}`
	args := map[string]any{"actor": actor, "org": organizations[0]}
	require.Equal(t, "FORBIDDEN", f.do(t, actor, doc, args).code(t), "unverified email")
	_, err := f.pool.Exec(t.Context(), `UPDATE "user" SET email_verified=true WHERE id=ANY($1)`, []uuid.UUID{actor, subject})
	require.NoError(t, err)
	args["org"] = organizations[2]
	require.Equal(t, "FORBIDDEN", f.do(t, actor, doc, args).code(t), "opt-out")
	args["org"] = organizations[0]
	start := time.Now()
	joined := f.do(t, actor, doc, args)
	require.Empty(t, joined.Errors, "%+v", joined.Errors)
	membershipBudget(t, doc, joined, start)
	consumer := consumers.Core(t.Context(), t, f.store)[app.InvitationClaimHandlerName]
	event := app.OutboxMessage{Kind: "identity.registered.v1", AggregateID: subject}
	require.NoError(t, consumer.Handle(t.Context(), event))
	require.NoError(t, consumer.Handle(t.Context(), event))
	var grants, facts int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT
	  (SELECT count(*) FROM credential WHERE actor_id=$1 AND role::text='associate' AND resource_id=ANY($2)),
	  (SELECT count(*) FROM outbox WHERE kind='member.joined.v1' AND payload->'attribution'->>'member'=$1::text)`,
		subject, organizations).Scan(&grants, &facts))
	require.Equal(t, 2, grants)
	require.Equal(t, 2, facts)

	// An address verified after its registration fact was handled is joined by its own verified fact.
	late, _ := inviteUser(t, f.pool, "W6 late-verified associate")
	require.NoError(t, consumer.Handle(t.Context(), app.OutboxMessage{Kind: "identity.registered.v1", AggregateID: late}))
	associates := func() int {
		var n int
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM credential
		  WHERE actor_id=$1 AND role::text='associate' AND resource_id=ANY($2)`, late, organizations).Scan(&n))
		return n
	}
	require.Zero(t, associates(), "an unverified address joins nothing")
	_, err = f.pool.Exec(t.Context(), `UPDATE "user" SET email_verified=true WHERE id=$1`, late)
	require.NoError(t, err)
	require.NoError(t, consumer.Handle(t.Context(), app.OutboxMessage{Kind: "identity.email_verified.v1", AggregateID: late, Payload: firstVerification}))
	require.Equal(t, 2, associates())
}

func TestApplicationOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	actor, _ := inviteUser(t, f.pool, "W6 applicant")
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications"}`)
	const doc = `mutation($actor:UUID!,$target:UUID!,$answers:JSON!){apply(actor:$actor,target:$target,answers:$answers){
	  node{id} request{id state updatedAt} viewer{actor{id}}}}`
	args := map[string]any{"actor": actor, "target": f.space, "answers": []any{}}
	require.Equal(t, "FORBIDDEN", f.do(t, f.admin, doc, args).code(t))
	trace := &statementCounter{names: map[string]int{}}
	f.tracer.delegate = trace
	start := time.Now()
	application := f.do(t, actor, doc, args)
	f.tracer.delegate = nil
	t.Logf("apply statements: %v", trace.names)
	require.Equal(t, 1, trace.names["ReadSubtreePage"])
	require.Equal(t, 4, application.Extensions.SQLControls)
	require.Contains(t, string(application.Data), `"node":{"id":"`+f.space.String()+`"}`)
	require.Contains(t, string(application.Data), `"viewer":{"actor":{"id":"`+actor.String()+`"}}`)
	require.Empty(t, application.Errors, "%+v", application.Errors)
	membershipBudget(t, doc, application, start)
	require.Equal(t, "CONFLICT", f.do(t, actor, doc, args).code(t))
	var stored int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM membership_request r JOIN entity e USING(id)
	  WHERE e.parent_id=$1 AND r.actor_id=$2 AND e.created_by=$2 AND r.state='new' AND e.updated_at IS NOT NULL`, f.space, actor).Scan(&stored))
	require.Equal(t, 1, stored)

	org := inviteOrganization(t, f.pool, uuid.Nil, "Organization form")
	_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
	  SELECT $1,id,$2::jsonb,$3 FROM attribute_type WHERE namespace='core' AND name='application_form'`,
		org, `{"description":"About you","questions":[{"question":"Goal","explanation":"","required":true,"max_length":4,"sort_order":0}]}`, f.admin)
	require.NoError(t, err)
	args["target"] = org
	require.Equal(t, "FORM_ANSWER_REQUIRED", f.do(t, actor, doc, args).code(t))
	answer := map[string]any{"question": "Goal", "sort_order": 0, "value": "Testing"}
	args["answers"] = []any{answer}
	require.Contains(t, f.do(t, actor, doc, args).Errors[0].Message, "answers[0].value")
	answer["value"] = "Test"
	args["answers"] = []any{answer, answer}
	require.Contains(t, f.do(t, actor, doc, args).Errors[0].Message, "answers[1].question")
	args["answers"] = []any{answer}
	appResult := f.do(t, actor, doc, args)
	require.Empty(t, appResult.Errors, "%+v", appResult.Errors)
	var snapshot string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT r.answers::text FROM membership_request r JOIN entity e USING(id)
	  WHERE e.parent_id=$1 AND r.actor_id=$2`, org, actor).Scan(&snapshot))
	require.JSONEq(t, `[{"question":"Goal","sort_order":0,"value":"Test"}]`, snapshot)
}

func TestOrganizationApplicationMessageOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	actor, _ := inviteUser(t, f.pool, "W6 message applicant")
	emptyForm := inviteOrganization(t, f.pool, uuid.Nil, "W6 organization with an empty form")
	_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
	  SELECT $1,id,'{"description":"","questions":[]}'::jsonb,$2 FROM attribute_type
	  WHERE namespace='core' AND name='application_form'`, emptyForm, f.admin)
	require.NoError(t, err)
	const doc = `mutation($actor:UUID!,$target:UUID!,$answers:JSON!){
	  apply(actor:$actor,target:$target,answers:$answers){request{id state answers message}}}`
	const label = "Bericht"
	submit := func(target uuid.UUID, order int, value string) gqlAnswer {
		answers := []map[string]any{{"question": label, "sort_order": order, "value": value}}
		return f.do(t, actor, doc, map[string]any{"actor": actor, "target": target, "answers": answers})
	}
	tooLong := submit(emptyForm, 0, strings.Repeat("λ", 513))
	require.Len(t, tooLong.Errors, 1)
	require.Contains(t, tooLong.Errors[0].Message, "answers[0].value")
	wrongOrder := submit(emptyForm, 1, "hello")
	require.Len(t, wrongOrder.Errors, 1)
	require.Contains(t, wrongOrder.Errors[0].Message, "answers[0].question")
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications"}`)
	withoutOption := submit(f.space, 0, "λab")
	require.Len(t, withoutOption.Errors, 1)
	require.Contains(t, withoutOption.Errors[0].Message, "answers[0].question")
	_, err = f.pool.Exec(t.Context(), `UPDATE entity_type_config
	  SET options=jsonb_set(options,'{application_message_max_length}','3')
	  WHERE entity_type='space'`)
	require.NoError(t, err)
	aboveLimit := submit(f.space, 0, "λabc")
	require.Len(t, aboveLimit.Errors, 1)
	require.Contains(t, aboveLimit.Errors[0].Message, "answers[0].value")
	for _, target := range []struct {
		id    uuid.UUID
		value string
	}{
		{emptyForm, strings.Repeat("λ", 512)},
		{inviteOrganization(t, f.pool, uuid.Nil, "W6 organization without a form"), ""},
		{f.space, "λab"},
	} {
		trace := &statementCounter{names: map[string]int{}}
		f.tracer.delegate = trace
		result := submit(target.id, 0, target.value)
		f.tracer.delegate = nil
		require.Empty(t, result.Errors)
		require.Equal(t, 1, trace.names["MembershipApplicationForm"])
		var body struct {
			Apply struct {
				Request struct {
					ID      uuid.UUID
					State   string
					Answers json.RawMessage
					Message *string
				}
			}
		}
		require.NoError(t, json.Unmarshal(result.Data, &body))
		request := body.Apply.Request
		require.Equal(t, "NEW", request.State)
		require.Nil(t, request.Message)
		expected, err := json.Marshal([]map[string]any{{"question": label, "sort_order": 0, "value": target.value}})
		require.NoError(t, err)
		require.JSONEq(t, string(expected), string(request.Answers))
		var stored string
		require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT answers::text FROM membership_request WHERE id=$1", request.ID).Scan(&stored))
		require.JSONEq(t, string(expected), stored)
	}
}

func TestGrantAdmissionUsesAllDeclarations(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	org := inviteOrganization(t, f.pool, uuid.Nil, "D19 owner organization")
	sub := f.subspace(t)
	users := make([]uuid.UUID, 7)
	for i := range users {
		users[i], _ = inviteUser(t, f.pool, "D19 user")
	}
	organizations := make([]uuid.UUID, 10)
	for i := range organizations {
		organizations[i] = inviteOrganization(t, f.pool, uuid.Nil, "D19 organization")
	}
	var contributors [2]uuid.UUID
	for i := range contributors {
		require.NoError(t, f.pool.QueryRow(t.Context(), `WITH e AS MATERIALIZED (SELECT create_entity_with_profile('virtual_contributor',
		  (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$2,'D19 contributor',p_created_by=>$1) AS id)
		  INSERT INTO agent(id,kind,status,entity_type) SELECT id,'vc','ready','virtual_contributor' FROM e RETURNING id`,
			f.admin, "contributor-"+uuid.NewString()).Scan(&contributors[i]))
	}
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	for _, tc := range []struct {
		name, role string
		target     uuid.UUID
		actors     []uuid.UUID
		maximum    int
	}{
		{"organization admins", "admin", org, users, 6},
		{"organization owners", "owner", org, users, 3},
		{"top-level organization leads", "lead", f.space, organizations, 2},
		{"subspace organization leads", "lead", sub, organizations, 9},
		{"user leads", "lead", f.space, users, 2},
		{"contributor leads", "lead", f.space, contributors[:], 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var initial int
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM credential c JOIN entity a ON a.id=c.actor_id
			  WHERE c.resource_id=$1 AND c.role::text=$2 AND a.entity_type=(SELECT entity_type FROM entity WHERE id=$3)`,
				tc.target, tc.role, tc.actors[0]).Scan(&initial))
			for i := 0; i < tc.maximum-initial-1; i++ {
				f.grant(t, tc.actors[i], tc.target, tc.role)
			}
			admit := func() error {
				return f.store.WithMembership(ctx, func(ctx context.Context, tx app.MembershipTx) error {
					return app.AdmitMembershipGrants(ctx, tx, tc.actors[tc.maximum], uuid.Nil, tc.role, app.MembershipPlacement{Resource: tc.target})
				})
			}
			require.NoError(t, admit())
			f.grant(t, tc.actors[tc.maximum-1], tc.target, tc.role)
			require.ErrorIs(t, admit(), kind.ErrRoleCapacity)
		})
	}
}

func TestOfferAdmissionUsesTheExactDocument(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	var guest, document uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_guest_graph('Offer guest',$1,now()+interval '1 hour')`,
		uuid.NewString()).Scan(&guest))
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO document(id,doc_type,role)
	  SELECT create_entity_with_profile('document',$1,NULL,'Offer whiteboard',p_created_by=>$2,p_doc_type=>'excalidraw'),
	  'excalidraw','standalone' RETURNING id`, f.space, f.admin).Scan(&document))
	bound := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	require.NoError(t, f.store.WithMembership(bound, func(ctx context.Context, tx app.MembershipTx) error {
		require.NoError(t, app.AdmitMembershipGrants(ctx, tx, guest, uuid.New(), "guest-contributor", app.MembershipPlacement{Resource: document, Mode: "invite"}))
		require.ErrorIs(t, app.AdmitMembershipGrants(ctx, tx, guest, uuid.Nil, "guest-contributor", app.MembershipPlacement{Resource: document, Mode: "join"}), domain.ErrForbidden)
		return nil
	}))
	var written int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM credential WHERE actor_id=$1 AND resource_id=ANY($2)`,
		guest, []uuid.UUID{document, f.space}).Scan(&written))
	require.Zero(t, written, "the exchange owns the credential write")
}

func TestPlatformRolesOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	_, planErr := f.pool.Exec(t.Context(), `INSERT INTO license_plan(name,scope,tier) VALUES('ACCOUNT_LICENSE_PLUS','account','plus')`)
	require.NoError(t, planErr)
	member, _ := inviteUser(t, f.pool, "W6 role recipient")
	outsider, _ := inviteUser(t, f.pool, "W6 role outsider")
	f.grant(t, f.admin, entity.PlatformID, "roles-admin")
	services := &app.Services{
		Boot:            &app.BootService{Reader: &app.SubtreeService{Repository: f.store}, Repository: f.store},
		MembershipRoles: &app.MembershipRoleService{Tx: f.store},
	}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: services}, Directives: resolver.Directives()}), true, false)
	const doc = `mutation($actor:UUID!,$roles:[String!]!){setPlatformRoles(actor:$actor,roles:$roles){id actorType}}`
	set := func(caller, actor uuid.UUID, roles ...string) gqlAnswer {
		return f.do(t, caller, doc, map[string]any{"actor": actor, "roles": roles})
	}
	require.Equal(t, "FORBIDDEN", set(f.admin, f.admin, "roles-admin", "audit-reader").code(t))
	require.Equal(t, "FORBIDDEN", set(f.admin, f.admin, []string{}...).code(t))
	require.Empty(t, set(f.admin, f.admin, "roles-admin").Errors)
	f.grant(t, outsider, entity.PlatformID, "users-admin")
	require.Contains(t, []string{"FORBIDDEN", "NOT_FOUND"}, set(outsider, member, "audit-reader", "feature-beta-tester").code(t))
	start := time.Now()
	added := set(f.admin, member, "audit-reader", "feature-beta-tester")
	require.Empty(t, added.Errors, "%+v", added.Errors)
	membershipBudget(t, doc, added, start)
	require.Equal(t, "VALIDATION", set(f.admin, member, "audit-reader", "feature-beta-tester", "support").code(t))
	require.Equal(t, "VALIDATION", set(f.admin, member, "spaces-reader").code(t))
	require.Empty(t, set(f.admin, member, "feature-beta-tester", "audit-reader").Errors)
	var committed int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_entry WHERE category='platform_role_assignment'
	  AND subject_id=$1 AND effective_actor_id=$2 AND outcome='committed'`, member, f.admin).Scan(&committed))
	require.Equal(t, 1, committed)

	_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
	  SELECT $1,id,'true'::jsonb,$2 FROM attribute_type WHERE namespace='core' AND name='service_profile'`, member, f.admin)
	require.NoError(t, err)
	require.Empty(t, set(f.admin, member, "spaces-reader", "roles-admin").Errors)
	require.Equal(t, "VALIDATION", set(f.admin, member, "spaces-reader", "roles-admin", "audit-reader").code(t))
	// The only production assignment authority is itself an active roles-admin.
	// A two-holder fixture floor reaches the same check with a distinct authorized caller.
	_, err = f.pool.Exec(t.Context(), `UPDATE credential_allowed_role SET min_holders=2
	  WHERE resource_type='platform' AND role::text='roles-admin'`)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,role,resource_id,expires_at)
	  VALUES($1,'roles-admin',$2,now()-interval '1 hour')`, outsider, entity.PlatformID)
	require.NoError(t, err)
	require.Equal(t, "VALIDATION", set(f.admin, member, "spaces-reader").code(t))
	var final []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT array_agg(role::text ORDER BY role::text)
	  FROM credential WHERE actor_id=$1 AND resource_id=$2`, member, entity.PlatformID).Scan(&final))
	require.Equal(t, []string{"roles-admin", "spaces-reader"}, final)

	expired := uuid.Nil
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO credential(actor_id,role,resource_id,expires_at)
	  VALUES($1,'feature-beta-tester',$2,now()-interval '1 hour') RETURNING id`, member, entity.PlatformID).Scan(&expired))
	require.Empty(t, set(f.admin, member, "roles-admin", "spaces-reader").Errors)
	var untouched bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM credential WHERE id=$1 AND expires_at<now())`, expired).Scan(&untouched))
	require.True(t, untouched)
	require.Empty(t, set(f.admin, member, "roles-admin", "spaces-reader", "feature-beta-tester").Errors)
	var renewed uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM credential
	  WHERE actor_id=$1 AND resource_id=$2 AND role::text='feature-beta-tester' AND expires_at IS NULL`, member, entity.PlatformID).Scan(&renewed))
	require.NotEqual(t, expired, renewed)
}

func TestResultSharesTheSameIDNodeAndActor(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"open","parent_rights_policy":"inherit"}`)
	f.grant(t, f.space, f.space, "member")
	const doc = `mutation($id:UUID!){joinSpace(actor:$id,space:$id){
	  node{id ... on Space{url about{displayName}}}
	  viewer{actor{id url about{displayName} can{privileges}}}
	}}`
	trace := &statementCounter{names: map[string]int{}}
	f.tracer.delegate = trace
	answer := f.do(t, f.space, doc, map[string]any{"id": f.space})
	f.tracer.delegate = nil
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var result struct {
		JoinSpace struct {
			Node   map[string]any
			Viewer struct{ Actor map[string]any }
		}
	}
	require.NoError(t, json.Unmarshal(answer.Data, &result))
	require.Equal(t, f.space.String(), result.JoinSpace.Node["id"])
	require.NotNil(t, result.JoinSpace.Node["url"])
	can, ok := result.JoinSpace.Viewer.Actor["can"].(map[string]any)
	require.True(t, ok)
	require.Contains(t, can["privileges"], "CONTRIBUTE")
	delete(result.JoinSpace.Viewer.Actor, "can")
	require.Equal(t, result.JoinSpace.Node, result.JoinSpace.Viewer.Actor)
	require.Equal(t, 1, trace.names["ReadSubtreePage"])
	require.Equal(t, 4, answer.Extensions.SQLControls)
}

func TestRawCapabilitySetsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	actor, _ := inviteUser(t, f.pool, "W6 capability reader")
	org := inviteOrganization(t, f.pool, uuid.Nil, "W6 capability organization")
	membershipSpaceFacts(t, f, f.space, `{"parent_rights_policy":"inherit","membership_policy":"open"}`)
	const doc = `query($id:UUID!){node(id:$id){... on Space{can{privileges}} ... on Organization{can{privileges}}}}`
	privileges := []credential.Privilege{credential.PrivilegeRead(), credential.PrivilegeApply(), credential.PrivilegeAssign(), credential.PrivilegeAssignVcFromAccount()}
	for _, pair := range [][2]uuid.UUID{{f.admin, f.space}, {actor, f.space}, {actor, org}} {
		ctx := app.WithActor(t.Context(), app.ActorContext{Requester: pair[0], Effective: pair[0]})
		verdicts, err := f.store.Credentials().Decide(ctx, pair[0], []uuid.UUID{pair[1]}, privileges)
		require.NoError(t, err)
		trace := &statementCounter{names: map[string]int{}}
		f.tracer.delegate = trace
		answer := f.do(t, pair[0], doc, map[string]any{"id": pair[1]})
		f.tracer.delegate = nil
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		require.Equal(t, 1, trace.names["ReadSubtreePage"])
		require.Equal(t, 2, answer.Extensions.SQLControls)
		var result struct {
			Node struct{ Can struct{ Privileges []string } }
		}
		require.NoError(t, json.Unmarshal(answer.Data, &result))
		require.Contains(t, result.Node.Can.Privileges, "READ")
		for i, privilege := range privileges {
			if verdicts[i] {
				require.Contains(t, result.Node.Can.Privileges, privilege.String())
			} else {
				require.NotContains(t, result.Node.Can.Privileges, privilege.String())
			}
		}
	}
}

// The eligibility and request slice of NativeOrganizationProfile (OrganizationProfile.v2.graphql).
const membershipOrganizationProfile = `query NativeOrganizationProfile($id:UUID!,$signedIn:Boolean!) {
  node(id:$id) { id ... on Organization {
    can { privileges join apply }
    applicationForm @include(if:$signedIn)
    membership @include(if:$signedIn) {
      status request { id direction state message roles createdBy { about { displayName } } }
    }
  } }
}`

func TestOrganizationEligibilityOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	user, _ := inviteUser(t, f.pool, "W6 profile applicant")
	other, _ := inviteUser(t, f.pool, "W6 profile outsider")
	org := inviteOrganization(t, f.pool, f.admin, "W6 profile organization")
	_, err := f.pool.Exec(t.Context(), `UPDATE organization SET domain='EXAMPLE.test',verification_state='verification_pending' WHERE id=$1`, org)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `UPDATE organization SET verification_state='manually_verified' WHERE id=$1`, org)
	require.NoError(t, err)
	const form = `{"description":"One question","questions":[{"question":"Goal","explanation":"","required":true,"max_length":4,"sort_order":0}]}`
	_, err = f.pool.Exec(t.Context(), `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
	  SELECT $1,id,CASE name WHEN 'org_settings' THEN '{"allow_domain_join":true}'::jsonb ELSE $2::jsonb END,$3
	  FROM attribute_type WHERE namespace='core' AND name IN ('org_settings','application_form')
	  ON CONFLICT(entity_id,attribute_type_id) DO UPDATE SET value=excluded.value`, org, form, f.admin)
	require.NoError(t, err)
	warm := f.do(t, user, `query($id:UUID!){node(id:$id){id}}`, map[string]any{"id": org})
	require.Empty(t, warm.Errors)
	read := func(actor, id uuid.UUID, signedIn bool) (gqlAnswer, map[string]int) {
		trace := &statementCounter{names: map[string]int{}}
		f.tracer.delegate = trace
		result := f.do(t, actor, membershipOrganizationProfile, map[string]any{"id": id, "signedIn": signedIn})
		f.tracer.delegate = nil
		require.Empty(t, result.Errors, "%+v", result.Errors)
		require.Equal(t, 1, trace.names["ReadSubtreePage"])
		require.Equal(t, 2, result.Extensions.SQLControls)
		t.Logf("organization eligibility SQL=%d controls=%d statements=%v", result.Extensions.SQLQueries, result.Extensions.SQLControls, trace.names)
		require.LessOrEqual(t, result.Extensions.SQLQueries, testkit.Budget(t, membershipOrganizationProfile).MaxSQL)
		return result, trace.names
	}
	before, _ := read(user, org, true)
	require.Contains(t, string(before.Data), `"join":false`)
	require.Contains(t, string(before.Data), `"apply":true`)
	require.Contains(t, string(before.Data), `"status":"NONE"`)
	var profile struct {
		Node struct{ ApplicationForm json.RawMessage }
	}
	require.NoError(t, json.Unmarshal(before.Data, &profile))
	require.JSONEq(t, form, string(profile.Node.ApplicationForm))
	_, err = f.pool.Exec(t.Context(), `UPDATE "user" SET email_verified=true WHERE id=$1`, user)
	require.NoError(t, err)
	ready, names := read(user, org, true)
	require.Contains(t, string(ready.Data), `"join":true`)
	require.Equal(t, 1, names["MembershipDomainOrganizations"])
	_, err = f.pool.Exec(t.Context(), `UPDATE "user" SET email='w6-outsider@example.invalid',email_verified=true WHERE id=$1`, other)
	require.NoError(t, err)
	wrongDomain, _ := read(other, org, true)
	require.Contains(t, string(wrongDomain.Data), `"join":false`)

	const apply = `mutation($actor:UUID!,$org:UUID!,$answers:JSON!){
	  apply(actor:$actor,target:$org,answers:$answers){request{id}}}`
	application := map[string]any{"actor": user, "org": org, "answers": []any{map[string]any{"question": "Goal", "sort_order": 0, "value": "Test"}}}
	_, err = f.pool.Exec(t.Context(), `UPDATE attribute_type SET value_schema=jsonb_set(value_schema,
 '{properties,allow_applications,default}','false') WHERE namespace='core' AND name='org_settings'`)
	require.NoError(t, err)
	require.NotEmpty(t, f.do(t, user, apply, application).Errors, "the absent application leaf inherits the declaration")
	_, err = f.pool.Exec(t.Context(), `UPDATE attribute_type SET value_schema=jsonb_set(value_schema,
 '{properties,allow_applications,default}','true') WHERE namespace='core' AND name='org_settings'`)
	require.NoError(t, err)
	applied := f.do(t, user, apply, application)
	require.Empty(t, applied.Errors, "%+v", applied.Errors)
	standing, _ := read(user, org, true)
	require.Contains(t, string(standing.Data), `"status":"APPLIED"`)
	require.Contains(t, string(standing.Data), `"state":"NEW"`)
	require.Contains(t, string(standing.Data), `"displayName":"W6 profile applicant"`)
	_, err = f.pool.Exec(t.Context(), `UPDATE entity_attribute a SET value=value||'{"allow_applications":false,"allow_domain_join":false}'::jsonb
	  FROM attribute_type t WHERE t.id=a.attribute_type_id AND t.namespace='core' AND t.name='org_settings' AND a.entity_id=$1`, org)
	require.NoError(t, err)
	closed, _ := read(other, org, true)
	require.Contains(t, string(closed.Data), `"join":false`)
	require.Contains(t, string(closed.Data), `"apply":false`)
	f.grant(t, user, org, "associate")
	member, _ := read(user, org, true)
	require.Contains(t, string(member.Data), `"status":"MEMBER"`)
	require.Contains(t, string(member.Data), `"join":false`)
	noFlags := f.do(t, other, `query($id:UUID!){node(id:$id){... on User{can{join apply}}}}`, map[string]any{"id": user})
	require.Empty(t, noFlags.Errors)
	require.JSONEq(t, `{"node":{"can":{"join":false,"apply":false}}}`, string(noFlags.Data))

	invited := f.do(t, f.admin, inviteMutation, map[string]any{"resource": org, "input": map[string]any{"actors": []uuid.UUID{other}}})
	require.Empty(t, invited.Errors, "%+v", invited.Errors)
	invite, _ := read(other, org, true)
	require.Contains(t, string(invite.Data), `"status":"INVITED"`)
	require.Contains(t, string(invite.Data), `"state":"INVITED"`)

	signedInHandler := f.handler
	f.handler = http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		signedInHandler.ServeHTTP(w, request.WithContext(app.WithActor(request.Context(), app.ActorContext{Anonymous: true})))
	})
	anonymous, anonymousTrace := read(uuid.Nil, org, false)
	require.Zero(t, anonymousTrace["MembershipDomainOrganizations"])
	require.NotContains(t, string(anonymous.Data), `"membership"`)
	require.NotContains(t, string(anonymous.Data), `"applicationForm"`)

	anotherOrganization := inviteOrganization(t, f.pool, f.admin, "W6 second organization")
	services := &app.Services{ActorDirectory: &app.ActorDirectory{Repo: f.store, Reader: f.store}}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: services}, Directives: resolver.Directives()}), true, false)
	const directory = `query($ids:[UUID!]!,$selected:Boolean!) {
	  actors(filter:{ids:$ids}) { edges {node {id ... on Organization {can @include(if:$selected) {join apply}}}} }
	}`
	for _, selected := range []bool{false, true} {
		trace := &statementCounter{names: map[string]int{}}
		f.tracer.delegate = trace
		page := f.do(t, user, directory, map[string]any{"ids": []uuid.UUID{org, anotherOrganization, user}, "selected": selected})
		f.tracer.delegate = nil
		require.Empty(t, page.Errors, "%+v", page.Errors)
		require.Equal(t, 1, trace.names["ReadSubtreePage"])
		require.Equal(t, 2, page.Extensions.SQLControls)
		if selected {
			require.Equal(t, 1, trace.names["MembershipDomainOrganizations"])
		} else {
			require.Zero(t, trace.names["MembershipDomainOrganizations"])
			require.Zero(t, trace.names["ViewerOpenRequests"])
		}
		require.LessOrEqual(t, page.Extensions.SQLQueries, testkit.Budget(t, directory).MaxSQL)
	}
	// a list's membership status takes the page's one read of the viewer's standing, with no operation-level service behind it
	const statuses = `query($ids:[UUID!]!){actors(filter:{ids:$ids}){edges{node{id ... on Organization{membership{status}}}}}}`
	standings := &statementCounter{names: map[string]int{}}
	f.tracer.delegate = standings
	listed := f.do(t, user, statuses, map[string]any{"ids": []uuid.UUID{org, anotherOrganization}})
	f.tracer.delegate = nil
	require.Empty(t, listed.Errors, "%+v", listed.Errors)
	require.Equal(t, 1, standings.names["ViewerOpenRequests"])
	var directoryStatuses struct {
		Actors struct {
			Edges []struct {
				Node struct {
					ID         uuid.UUID
					Membership struct{ Status string }
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal(listed.Data, &directoryStatuses))
	byID := map[uuid.UUID]string{}
	for _, edge := range directoryStatuses.Actors.Edges {
		byID[edge.Node.ID] = edge.Node.Membership.Status
	}
	require.Equal(t, map[uuid.UUID]string{org: "MEMBER", anotherOrganization: "NONE"}, byID)

	// The seed grants a public organization face. Remove the audience grants in this clone to exercise refusal.
	_, err = f.pool.Exec(t.Context(), `DELETE FROM grant_rule g USING criterion c
		WHERE c.id=g.criterion AND c.subject_match='audience' AND g.target_type='organization'
		AND g.target_id IS NULL AND g.privilege IN ('READ', 'READ_META')`)
	require.NoError(t, err)
	f.pool.Reset() // type-level rules are built once per backend: ask on fresh ones
	f.serving.Reset()
	f.handler = signedInHandler
	hidden, hiddenTrace := read(user, anotherOrganization, true)
	require.JSONEq(t, `{"node":null}`, string(hidden.Data))
	require.Zero(t, hiddenTrace["MembershipDomainOrganizations"])
}
