package graphql_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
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
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

type inviteFixture struct {
	pool    *pgxpool.Pool
	serving *pgxpool.Pool
	store   *postgres.Store
	handler http.Handler
	space   uuid.UUID
	room    uuid.UUID
	admin   uuid.UUID
	tracer  *delegatingTracer
}

// delegatingTracer keeps the server's SQL counting and lets a witness observe statement names.
type delegatingTracer struct {
	postgres.SQLTracer
	delegate pgx.QueryTracer
}

func (d *delegatingTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if d.delegate != nil {
		d.delegate.TraceQueryStart(ctx, conn, data)
	}
	return d.SQLTracer.TraceQueryStart(ctx, conn, data)
}

const inviteSpaceFacts = `{"allow_subspaces":false,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}`

func newInviteFixture(t *testing.T) *inviteFixture {
	t.Helper()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	configuration := pool.Config().Copy()
	tracer := &delegatingTracer{}
	configuration.ConnConfig.Tracer = tracer
	serving, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	t.Cleanup(serving.Close)
	source := pgscope.New(serving)
	store := postgres.NewStore(source, deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	f := &inviteFixture{pool: pool, serving: serving, store: store, tracer: tracer}
	var account uuid.UUID
	f.admin, account = inviteUser(t, pool, "Ada Admin")
	require.NoError(t, pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Invite space',$2::jsonb,$3,$4)`,
		"invite-"+uuid.NewString(), inviteSpaceFacts, account, f.admin).Scan(&f.space))
	require.NoError(t, pool.QueryRow(ctx, `WITH e AS MATERIALIZED (SELECT create_entity_with_profile('room',$1,NULL,'Updates',p_created_by=>$2) AS id)
	 INSERT INTO room(id,kind) SELECT id,'updates' FROM e RETURNING id`, f.space, f.admin).Scan(&f.room))
	boot := &app.BootService{Reader: &app.SubtreeService{Repository: store, Accounts: store}, Repository: store, Domain: "platform.test"}
	guard := &app.AuthzGuard{Access: store.Credentials(), Logger: zaptest.NewLogger(t)}
	reader := &app.SubtreeService{Repository: store, Faces: store}
	svc := &app.Services{Boot: boot, Subtree: reader, Guard: guard, Viewer: &app.ViewerService{Reader: store, Subtree: reader},
		Membership:      &app.MembershipService{Repository: store, Boot: boot, Repo: store, Guard: guard, Reader: store},
		MembershipRoles: &app.MembershipRoleService{Tx: store, Candidates: store, Reader: store},
		DeletePreflight: &app.DeletePreflightService{Repo: store, Reader: store}}
	executable := generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: svc}, Directives: resolver.Directives()})
	f.handler = middleware.RequestID(zaptest.NewLogger(t), graphadapter.NewServer(executable, true, false))
	return f
}

// inviteUser creates a user through the real user-creation path (Creation.CreateUser) as the core service actor, and
// states the precondition accepting an invitation reads: the user administers its own account, as the
// legacy import mapped legacy ACCOUNT_ADMIN.
func inviteUser(t *testing.T, pool *pgxpool.Pool, name string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx, creation, core := coreCreation(t, pool)
	user, err := creation.CreateUser(ctx, entity.PlatformID, core, app.NewUser{Email: uuid.NewString() + "@example.test",
		FirstName: "First", LastName: "Last", Profile: app.CreationProfile{Name: name}})
	require.NoError(t, err)
	var account uuid.UUID
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT id FROM entity WHERE entity_type='account' AND parent_id=$1`, user).Scan(&account))
	_, err = pool.Exec(t.Context(), `INSERT INTO credential(actor_id,role,resource_id) SELECT $1,'admin',$2
	 WHERE NOT EXISTS(SELECT FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='admin')`, user, account)
	require.NoError(t, err)
	return user, account
}

// inviteOrganization creates an organization through Creation.CreateOrganization and makes admin its associate and
// admin through Creation.AssignRole, which also gives it admin on the organization's account.
func inviteOrganization(t *testing.T, pool *pgxpool.Pool, admin uuid.UUID, name string) uuid.UUID {
	t.Helper()
	ctx, creation, core := coreCreation(t, pool)
	handle := "org-" + uuid.NewString()
	org, _, err := creation.CreateOrganization(ctx, entity.PlatformID, core, &handle, app.CreationProfile{Name: name})
	require.NoError(t, err)
	if admin != uuid.Nil {
		require.NoError(t, creation.AssignRole(ctx, core, admin, org, "associate"))
		require.NoError(t, creation.AssignRole(ctx, core, admin, org, "admin"))
	}
	return org
}

func coreCreation(t *testing.T, pool *pgxpool.Pool) (context.Context, app.Creation, uuid.UUID) {
	t.Helper()
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	core, err := store.ServiceActor(t.Context(), "core")
	require.NoError(t, err)
	return app.WithActor(t.Context(), app.ActorContext{Requester: core, Effective: core}), app.Creation{Repo: store}, core
}

type gqlAnswer struct {
	Data       json.RawMessage
	Extensions struct{ SQLQueries, SQLControls int }
	Errors     []struct {
		Message    string
		Extensions map[string]any
	}
}

func (f *inviteFixture) do(t *testing.T, actor uuid.UUID, query string, variables map[string]any) gqlAnswer {
	t.Helper()
	return f.doAs(t, app.ActorContext{Requester: actor, Effective: actor}, query, variables)
}

func (f *inviteFixture) doAs(t *testing.T, actor app.ActorContext, query string, variables map[string]any) gqlAnswer {
	t.Helper()
	return f.doWithContext(t, app.WithActor(t.Context(), actor), query, variables)
}

func (f *inviteFixture) doWithContext(t *testing.T, ctx context.Context, query string, variables map[string]any) gqlAnswer {
	t.Helper()
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(response, request)
	var answer gqlAnswer
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer), response.Body.String())
	return answer
}

func (a gqlAnswer) code(t *testing.T) string {
	t.Helper()
	require.Len(t, a.Errors, 1, "%+v", a)
	return a.Errors[0].Extensions["code"].(string)
}

const inviteMutation = `mutation Invite($resource: UUID!, $input: InviteInput!) {
  invite(resource: $resource, input: $input) {
    actor email outcome noOrganizationAdmin
    request { id state roles direction message language availableEvents resource { id } actor { id } createdBy { id } }
  }
}`

const respondMutation = `mutation Respond($id: UUID!, $event: String!) {
  respondToRequest(id: $id, event: $event) {
    node { id }
    request { id state roles availableEvents withheldRoles { role reason } decidedBy { id } }
  }
}`

type inviteOutcome struct {
	Actor               *uuid.UUID
	Email               *string
	Outcome             string
	NoOrganizationAdmin bool
	Request             *struct {
		ID              uuid.UUID
		State           string
		Roles           []string
		Direction       string
		AvailableEvents []string
		Resource        struct{ ID uuid.UUID }
		Actor           *struct{ ID uuid.UUID }
	}
}

func (f *inviteFixture) invite(t *testing.T, actor uuid.UUID, input map[string]any) []inviteOutcome {
	t.Helper()
	answer := f.do(t, actor, inviteMutation, map[string]any{"resource": f.space, "input": input})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var data struct{ Invite []inviteOutcome }
	require.NoError(t, json.Unmarshal(answer.Data, &data))
	return data.Invite
}

type respondAnswer struct {
	RespondToRequest struct {
		Node    *struct{ ID uuid.UUID }
		Request *struct {
			ID              uuid.UUID
			State           string
			Roles           []string
			AvailableEvents []string
			WithheldRoles   []struct{ Role, Reason string }
		}
	}
}

func (f *inviteFixture) respond(t *testing.T, actor, request uuid.UUID, event string) respondAnswer {
	t.Helper()
	answer := f.do(t, actor, respondMutation, map[string]any{"id": request, "event": event})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var data respondAnswer
	require.NoError(t, json.Unmarshal(answer.Data, &data))
	return data
}

func (f *inviteFixture) roles(t *testing.T, actor uuid.UUID) []string {
	t.Helper()
	var roles []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT COALESCE(array_agg(role::text ORDER BY role::text),'{}') FROM credential WHERE actor_id=$1 AND resource_id=$2`,
		actor, f.space).Scan(&roles))
	return roles
}

func (f *inviteFixture) canRead(t *testing.T, actor, target uuid.UUID) bool {
	t.Helper()
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor})
	allowed, err := f.store.Credentials().HasPrivilege(ctx, actor, target, "READ")
	require.NoError(t, err)
	return allowed
}

type outboxFact struct {
	Kind    string
	Payload map[string]any
}

func (f *inviteFixture) facts(t *testing.T) []outboxFact {
	t.Helper()
	rows, err := f.pool.Query(t.Context(), `SELECT kind,payload FROM outbox WHERE aggregate_id=$1 AND kind<>'access.changed.v1' ORDER BY id`, f.space)
	require.NoError(t, err)
	defer rows.Close()
	facts := []outboxFact{}
	for rows.Next() {
		var fact outboxFact
		require.NoError(t, rows.Scan(&fact.Kind, &fact.Payload))
		facts = append(facts, fact)
	}
	require.NoError(t, rows.Err())
	return facts
}

// An admin invites a user as member and lead; the user accepts and holds both roles and the space's room.
func TestInviteThenAcceptGrantsMembershipAndRoom(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	invitee, _ := inviteUser(t, f.pool, "Ivy Invitee")
	require.False(t, f.canRead(t, invitee, f.room))

	outcomes := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{invitee}, "roles": []string{"lead"}, "message": "Welcome", "language": "en"})
	require.Len(t, outcomes, 1)
	require.Equal(t, "SENT", outcomes[0].Outcome)
	require.Equal(t, invitee, *outcomes[0].Actor)
	request := outcomes[0].Request
	require.NotNil(t, request)
	require.Equal(t, "INVITED", request.State)
	require.Equal(t, []string{"member", "lead"}, request.Roles)
	require.Equal(t, "OUTBOUND", request.Direction)
	require.Equal(t, f.space, request.Resource.ID)
	require.Contains(t, request.AvailableEvents, "cancel")

	var kindName, state, fact string
	var addressed, grantedVia uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT r.kind::text,r.state,(f.value).string_value,ref.target_entity_id,c.granted_via
	 FROM membership_request r JOIN entity_fact f ON f.entity_id=r.id AND f.fact_id='lifecycle_state'
	 JOIN entity_reference ref ON ref.owner_entity_id=r.id AND ref.role='addressee'
	 JOIN credential c ON c.actor_id=r.actor_id AND c.role::text='invitee' WHERE r.id=$1`, request.ID).Scan(&kindName, &state, &fact, &addressed, &grantedVia))
	require.Equal(t, []any{"membership_invitation", "invited", "invited", invitee, request.ID}, []any{kindName, state, fact, addressed, grantedVia})
	require.Equal(t, []string{"invitee"}, f.roles(t, invitee))
	facts := f.facts(t)
	require.Len(t, facts, 1)
	require.Equal(t, "membership.requested.v1", facts[0].Kind)
	require.Equal(t, "outbound", facts[0].Payload["direction"])
	require.Equal(t, request.ID.String(), facts[0].Payload["request_id"])
	require.Equal(t, map[string]any{"effective": f.admin.String(), "invitee": invitee.String()}, facts[0].Payload["attribution"])

	accepted := f.respond(t, invitee, request.ID, "accept")
	require.Equal(t, "ACCEPTED", accepted.RespondToRequest.Request.State)
	require.Empty(t, accepted.RespondToRequest.Request.WithheldRoles)
	require.Empty(t, accepted.RespondToRequest.Request.AvailableEvents)
	require.NotNil(t, accepted.RespondToRequest.Node)
	require.Equal(t, f.space, accepted.RespondToRequest.Node.ID)
	require.Equal(t, []string{"lead", "member"}, f.roles(t, invitee))
	require.True(t, f.canRead(t, invitee, f.room))
	facts = f.facts(t)
	require.Len(t, facts, 3)
	decision, joined := facts[1], facts[2]
	require.Equal(t, "membership.decided.v1", decision.Kind)
	require.Equal(t, "accepted", decision.Payload["state"])
	require.Equal(t, "membership_invitation", decision.Payload["request_kind"])
	require.Equal(t, request.ID.String(), decision.Payload["request_id"])
	require.Equal(t, "member.joined.v1", joined.Kind)
	require.Equal(t, "invitation", joined.Payload["origin"])
	require.Equal(t, request.ID.String(), joined.Payload["request_id"])
	require.Equal(t, []any{"member", "lead"}, joined.Payload["roles"])
	attribution := map[string]any{"effective": invitee.String(), "member": invitee.String()}
	require.Equal(t, attribution, decision.Payload["attribution"])
	require.Equal(t, attribution, joined.Payload["attribution"])

	again := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{invitee}})
	require.Equal(t, "ALREADY_MEMBER", again[0].Outcome)
	require.Nil(t, again[0].Request)
}

// A refusal and a cancellation both retire the invitee credential and grant nothing.
func TestInviteRejectAndCancelRetireTheInvitation(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	rejecting, _ := inviteUser(t, f.pool, "Rex Rejecting")
	cancelled, _ := inviteUser(t, f.pool, "Cal Cancelled")
	outcomes := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{rejecting, cancelled, cancelled}})
	require.Len(t, outcomes, 3)
	for _, outcome := range outcomes {
		require.Equal(t, "SENT", outcome.Outcome)
	}
	require.Equal(t, outcomes[1].Request.ID, outcomes[2].Request.ID)
	twice := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{cancelled}})
	require.Equal(t, "ALREADY_INVITED", twice[0].Outcome)

	answer := f.do(t, f.admin, respondMutation, map[string]any{"id": outcomes[0].Request.ID, "event": "reject"})
	require.Equal(t, "FORBIDDEN", answer.code(t))
	rejected := f.respond(t, rejecting, outcomes[0].Request.ID, "reject")
	require.Equal(t, "REJECTED", rejected.RespondToRequest.Request.State)
	require.Empty(t, f.roles(t, rejecting))
	require.False(t, f.canRead(t, rejecting, f.room))

	answer = f.do(t, cancelled, respondMutation, map[string]any{"id": outcomes[1].Request.ID, "event": "cancel"})
	require.Contains(t, []string{"FORBIDDEN", "NOT_FOUND"}, answer.code(t))
	revoked := f.respond(t, f.admin, outcomes[1].Request.ID, "cancel")
	require.Equal(t, "CANCELLED", revoked.RespondToRequest.Request.State)
	require.Empty(t, f.roles(t, cancelled))
	answer = f.do(t, cancelled, respondMutation, map[string]any{"id": outcomes[1].Request.ID, "event": "accept"})
	require.Contains(t, []string{"VALIDATION", "NOT_FOUND"}, answer.code(t))
	require.Empty(t, f.roles(t, cancelled))

	answer = f.do(t, rejecting, respondMutation, map[string]any{"id": outcomes[0].Request.ID, "event": "decline"})
	require.Contains(t, []string{"VALIDATION", "NOT_FOUND"}, answer.code(t))
}

// RequestState is derived from the request machines (lifecycle rows are the
// only request vocabulary): every state of every machine requests and the Viewer lists serve, through its lifecycle
// binding, is a RequestState value, so they never answer a state the API cannot name nor filter. Offers are not served
// (TestRequestsNeverListAnOffer), so their machine is not.
func TestRequestStatesAreRequestStateValues(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	rows, err := pool.Query(t.Context(), `SELECT (b).entity_kind::text,s.state FROM entity_type_config c
	 CROSS JOIN unnest(c.lifecycle_bindings) b JOIN lifecycle_state s ON s.kind=(b).machine_kind
	 WHERE c.entity_type='membership_request' AND (b).state_column='state' AND (b).entity_kind<>'membership_offer'
	 ORDER BY 1,2`)
	require.NoError(t, err)
	states, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) ([2]string, error) {
		var kindState [2]string
		return kindState, row.Scan(&kindState[0], &kindState[1])
	})
	require.NoError(t, err)
	require.NotEmpty(t, states)
	unnamed := []string{}
	for _, kindState := range states {
		if !model.RequestState(strings.ToUpper(kindState[1])).IsValid() {
			unnamed = append(unnamed, kindState[0]+" "+kindState[1])
		}
	}
	require.Empty(t, unnamed, "machine states that are no RequestState value")
}

// requests never lists an offer, a role-carrying one on the space included: no screen lists offers, as legacy,
// while the space's invitation beside it is listed.
func TestRequestsNeverListAnOffer(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	invitee, _ := inviteUser(t, f.pool, "Ian Invitee")
	sent := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{invitee}})
	require.Equal(t, "SENT", sent[0].Outcome)
	offer := uuid.Must(uuid.NewV7())
	_, err := f.pool.Exec(t.Context(), `WITH e AS (INSERT INTO entity(id,entity_type,parent_id,created_by,created_at,updated_at)
	 VALUES ($1,'membership_request',$2,$3,now(),now()) RETURNING id), r AS (
	 INSERT INTO membership_request(id,kind,state,machine,roles,token_hash,expires_at)
	 SELECT id,'membership_offer','open',(public.authz_lifecycle_binding('membership_request','membership_offer','state')).machine_kind,
	  ARRAY['member']::public.authz_credential_role[],sha256(gen_random_bytes(32)),
	  now()+interval '30 days' FROM e RETURNING id)
	 INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
	 SELECT id,'membership_request','lifecycle_state',ROW('string',NULL,NULL,'open')::public.authz_scalar FROM r`, offer, f.space, f.admin)
	require.NoError(t, err)
	answer := f.do(t, f.admin, `query Requests($resource: UUID!) { requests(resource: $resource, first: 50) {
	  totalCount edges { node { id state } } } }`, map[string]any{"resource": f.space})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var listed struct {
		Requests struct {
			TotalCount int
			Edges      []struct{ Node struct{ ID uuid.UUID } }
		}
	}
	require.NoError(t, json.Unmarshal(answer.Data, &listed))
	ids := make([]uuid.UUID, 0, len(listed.Requests.Edges))
	for _, edge := range listed.Requests.Edges {
		ids = append(ids, edge.Node.ID)
	}
	require.Equal(t, []uuid.UUID{sent[0].Request.ID}, ids)
	require.Equal(t, 1, listed.Requests.TotalCount)
}

// An id named both as a resource and as an actor keeps both faces (one BootDocument, the page node carrying its actor
// face): an invitation a space or an organization creates acting as itself, to itself, answers resource as its node and
// createdBy as its actor face, with no UNAVAILABLE, in exactly two page statements (the second reads only the ids named
// both ways), in one page statement for every invitation.
func TestRequestNamingOneIDAsResourceAndActorAnswersBothFaces(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	invitee, _ := inviteUser(t, f.pool, "Ike Invitee")
	orgAdmin, _ := inviteUser(t, f.pool, "Orla Orgadmin")
	org := inviteOrganization(t, f.pool, orgAdmin, "Self-acting org")
	const requests = `query Requests($resource: UUID!) { requests(resource: $resource, first: 10) {
	  edges { node { id resource { id } createdBy { id } actor { id } } } } }`
	for _, test := range []struct {
		name                     string
		resource, admin, creator uuid.UUID
	}{
		{"space acting as itself", f.space, f.admin, f.space},
		{"organization acting as itself", org, orgAdmin, org},
		{"space, created by a user", f.space, f.admin, f.admin},
		{"organization, created by a user", org, orgAdmin, orgAdmin},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := f.pool.Exec(t.Context(), `DELETE FROM membership_request r USING entity e WHERE e.id=r.id AND e.parent_id=$1`, test.resource)
			require.NoError(t, err)
			var request uuid.UUID
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_membership_request(uuidv7(),$1,'membership_invitation',$2,NULL,
			 ARRAY['member']::public.authz_credential_role[],NULL,'[]'::jsonb,NULL,$3,now(),NULL,false)`, test.resource, invitee, test.creator).Scan(&request))
			counter := &statementCounter{names: map[string]int{}}
			f.tracer.delegate = counter
			answer := f.do(t, test.admin, requests, map[string]any{"resource": test.resource})
			f.tracer.delegate = nil
			require.Empty(t, answer.Errors, "%+v", answer.Errors)
			require.Equal(t, 1, counter.names["ReadSubtreePage"], "%v", counter.names)
			var listed struct {
				Requests struct {
					Edges []struct {
						Node struct {
							ID        uuid.UUID
							Resource  struct{ ID uuid.UUID }
							CreatedBy *struct{ ID uuid.UUID }
							Actor     *struct{ ID uuid.UUID }
						}
					}
				}
			}
			require.NoError(t, json.Unmarshal(answer.Data, &listed))
			require.Len(t, listed.Requests.Edges, 1)
			node := listed.Requests.Edges[0].Node
			require.Equal(t, request, node.ID)
			require.Equal(t, test.resource, node.Resource.ID)
			require.NotNil(t, node.CreatedBy, "the actor face survives beside the node")
			require.Equal(t, test.creator, node.CreatedBy.ID)
			require.Equal(t, invitee, node.Actor.ID)
		})
	}
}

// An edge with no privilege (platform_invitation's CLAIM, the registration-fact consumer's alone)
// is no client event: an invitation whose machine declares one is still answered,
// lists only its privileged events, and refuses the system edge as an event.
func TestSystemEdgeIsNoClientEvent(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	invitee, _ := inviteUser(t, f.pool, "Sid System")
	_, err := f.pool.Exec(t.Context(), `INSERT INTO lifecycle_transition(kind,from_state,event,to_state,privilege,control)
	 VALUES ('membership_request:invitation','invited','PROBE','rejected',NULL,'read')`)
	require.NoError(t, err)
	sent := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{invitee}})
	require.Equal(t, "SENT", sent[0].Outcome)
	answer := f.do(t, invitee, `{ viewer { pendingInvitations { id availableEvents } } }`, nil)
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var pending struct {
		Viewer struct {
			PendingInvitations []struct {
				ID              uuid.UUID
				AvailableEvents []string
			}
		}
	}
	require.NoError(t, json.Unmarshal(answer.Data, &pending))
	require.Len(t, pending.Viewer.PendingInvitations, 1)
	require.ElementsMatch(t, []string{"accept", "reject"}, pending.Viewer.PendingInvitations[0].AvailableEvents)
	require.Equal(t, "VALIDATION", f.do(t, invitee, respondMutation, map[string]any{"id": sent[0].Request.ID, "event": "probe"}).code(t))
	require.Equal(t, "VALIDATION", f.do(t, f.admin, respondMutation, map[string]any{"id": sent[0].Request.ID, "event": "probe"}).code(t))
	accepted := f.respond(t, invitee, sent[0].Request.ID, "accept")
	require.Equal(t, "ACCEPTED", accepted.RespondToRequest.Request.State)
}

// Without INVITE nothing is written; an undeclared role and a malformed e-mail are refused; another actor
// cannot answer an invitation addressed to someone else.
func TestInviteRefusals(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	outsider, _ := inviteUser(t, f.pool, "Otto Outsider")
	invitee, _ := inviteUser(t, f.pool, "Ivy Invitee")
	answer := f.do(t, outsider, inviteMutation, map[string]any{"resource": f.space, "input": map[string]any{"actors": []uuid.UUID{invitee}}})
	require.Equal(t, "NOT_FOUND", answer.code(t))
	answer = f.do(t, f.admin, inviteMutation, map[string]any{"resource": f.space, "input": map[string]any{"actors": []uuid.UUID{invitee}, "roles": []string{"superhero"}}})
	require.Equal(t, "VALIDATION", answer.code(t))
	answer = f.do(t, f.admin, inviteMutation, map[string]any{"resource": f.space, "input": map[string]any{"emails": []string{"not an address"}}})
	require.Equal(t, "VALIDATION", answer.code(t))
	answer = f.do(t, f.admin, inviteMutation, map[string]any{"resource": f.space, "input": map[string]any{}})
	require.Equal(t, "VALIDATION", answer.code(t))
	require.Empty(t, f.facts(t))
	var requests int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM membership_request r JOIN entity e ON e.id=r.id WHERE e.parent_id=$1`, f.space).Scan(&requests))
	require.Zero(t, requests)

	sent := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{invitee}})
	answer = f.do(t, outsider, respondMutation, map[string]any{"id": sent[0].Request.ID, "event": "accept"})
	require.Contains(t, []string{"FORBIDDEN", "NOT_FOUND"}, answer.code(t))
	require.Equal(t, []string{"invitee"}, f.roles(t, invitee))
}

// E-mail targets: a registered user's address becomes an actor invitation, an unknown one a platform invitation
// charged to both hourly invitation budgets.
func TestInviteByEmail(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	known, _ := inviteUser(t, f.pool, "Kim Known")
	var address string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT email FROM "user" WHERE id=$1`, known).Scan(&address))
	outcomes := f.invite(t, f.admin, map[string]any{"emails": []string{" NEW.Person@Example.test ", address}})
	require.Len(t, outcomes, 2)
	require.Equal(t, "new.person@example.test", *outcomes[0].Email)
	require.Nil(t, outcomes[0].Actor)
	require.Equal(t, "SENT", outcomes[0].Outcome)
	require.Equal(t, "SENT", outcomes[1].Outcome)
	require.Equal(t, known, outcomes[1].Request.Actor.ID)
	var platformKind string
	var email string
	var profileCreated bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT kind::text,email,profile_created FROM membership_request WHERE id=$1`, outcomes[0].Request.ID).Scan(&platformKind, &email, &profileCreated))
	require.Equal(t, []any{"platform_invitation", "new.person@example.test", false}, []any{platformKind, email, profileCreated})
	var budgets []string
	var used []int64
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT array_agg(budget_id ORDER BY budget_id),array_agg(used ORDER BY budget_id) FROM message_budget_usage`).Scan(&budgets, &used))
	require.Equal(t, []string{"invitation-email-actor", "invitation-email-resource"}, budgets)
	require.Equal(t, []int64{1, 1}, used)
	again := f.invite(t, f.admin, map[string]any{"emails": []string{"new.person@example.test"}})
	require.Equal(t, "ALREADY_INVITED", again[0].Outcome)

	_, err := f.pool.Exec(t.Context(), `UPDATE message_budget_usage SET used=300 WHERE budget_id='invitation-email-resource'`)
	require.NoError(t, err)
	answer := f.do(t, f.admin, inviteMutation, map[string]any{"resource": f.space, "input": map[string]any{"emails": []string{"other@example.test"}}})
	require.Equal(t, "MESSAGE_BUDGET_EXCEEDED", answer.code(t))
	var requests int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM membership_request WHERE email='other@example.test'`).Scan(&requests))
	require.Zero(t, requests)
}

// Platform support answers an organization's requests as its admin does: it cancels e-mail and registered-user
// invitations and approves or rejects applications. A space's requests and other users stay refused.
func TestSupportAnswersOnlyOrganizationRequests(t *testing.T) {
	f := newInviteFixture(t)
	support, _ := inviteUser(t, f.pool, "Support User")
	stranger, _ := inviteUser(t, f.pool, "Ordinary User")
	orgAdmin, _ := inviteUser(t, f.pool, "Org Admin")
	org := inviteOrganization(t, f.pool, orgAdmin, "Email invitations")
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,role,resource_id) VALUES($1,'support',$2)`, support, entity.PlatformID)
	require.NoError(t, err)

	answer := f.do(t, orgAdmin, inviteMutation, map[string]any{"resource": org, "input": map[string]any{"emails": []string{"associate@example.test"}}})
	require.Empty(t, answer.Errors)
	var sent struct{ Invite []inviteOutcome }
	require.NoError(t, json.Unmarshal(answer.Data, &sent))
	require.Equal(t, "SENT", sent.Invite[0].Outcome)
	organizationRequest := sent.Invite[0].Request.ID
	invitee, _ := inviteUser(t, f.pool, "Registered Invitee")
	answer = f.do(t, orgAdmin, inviteMutation, map[string]any{"resource": org, "input": map[string]any{"actors": []uuid.UUID{invitee}}})
	require.Empty(t, answer.Errors)
	require.NoError(t, json.Unmarshal(answer.Data, &sent))
	require.Equal(t, "SENT", sent.Invite[0].Outcome)
	organizationInvitation := sent.Invite[0].Request.ID
	spaceRequest := f.invite(t, f.admin, map[string]any{"emails": []string{"member@example.test"}})[0].Request.ID
	spaceInvitation := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{stranger}})[0].Request.ID
	application := func(resource uuid.UUID, role string) uuid.UUID {
		applicant, _ := inviteUser(t, f.pool, "Applicant "+role)
		id := uuid.Must(uuid.NewV7())
		_, err := f.pool.Exec(t.Context(), `SELECT create_membership_request($1,$2,'membership_application',$3,NULL,ARRAY[$4]::public.authz_credential_role[],
		 NULL,'[]'::jsonb,NULL,$3,now(),NULL,NULL)`, id, resource, applicant, role)
		require.NoError(t, err)
		return id
	}
	approved, rejected, spaceApplication := application(org, "associate"), application(org, "associate"), application(f.space, "member")

	// Requests are read as legacy listed them: applications by GRANT, invitations by whoever may invite, an organization's
	// by platform support too; Content Full Access's UPDATE reads neither (#209, legacy role.set.resolver.fields.ts:476-540).
	contentAdmin, _ := inviteUser(t, f.pool, "Content Full Access")
	inviter, _ := inviteUser(t, f.pool, "Subspace Inviter")
	f.grant(t, inviter, f.space, "member", "inviter")
	_, err = f.pool.Exec(t.Context(), `UPDATE entity_fact SET value=ROW('boolean',true,NULL,NULL)::authz_scalar
	 WHERE entity_id=$1 AND fact_id='subspace_invites'`, f.space)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,role,resource_id) VALUES($1,'content-full-access',$2)`, contentAdmin, entity.PlatformID)
	require.NoError(t, err)
	listed := func(actor, resource uuid.UUID) int {
		answer := f.do(t, actor, `query($r:UUID){requests(resource:$r){totalCount}}`, map[string]any{"r": resource})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		var page struct{ Requests struct{ TotalCount int } }
		require.NoError(t, json.Unmarshal(answer.Data, &page))
		return page.Requests.TotalCount
	}
	require.Equal(t, 4, listed(orgAdmin, org))
	require.Equal(t, 4, listed(support, org))
	require.Zero(t, listed(contentAdmin, org))
	require.Equal(t, 3, listed(f.admin, f.space))
	require.Equal(t, 2, listed(inviter, f.space), "the space's e-mail and registered-user invitations, not its application")
	require.Zero(t, listed(contentAdmin, f.space))
	// Support reads a space's requests only where the space lets it act as admin; this private space does not.
	require.Equal(t, "NOT_FOUND", f.do(t, support, `query($r:UUID){requests(resource:$r){totalCount}}`, map[string]any{"r": f.space}).code(t))

	// Its UPDATE still rejects an organization's or a space's application it cannot read, as legacy did
	// (application.service.lifecycle.ts:62-69), with no request in the result; a stranger still finds nothing, and a
	// reader without the event's privilege (support accepting another's invitation) is forbidden.
	require.Equal(t, "FORBIDDEN", f.do(t, support, respondMutation, map[string]any{"id": organizationInvitation, "event": "accept"}).code(t))
	for resource, role := range map[uuid.UUID]string{org: "associate", f.space: "member"} {
		unread := application(resource, role)
		require.Equal(t, "NOT_FOUND", f.do(t, stranger, respondMutation, map[string]any{"id": unread, "event": "reject"}).code(t))
		require.Nil(t, f.respond(t, contentAdmin, unread, "reject").RespondToRequest.Request)
		var state string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT state FROM membership_request WHERE id=$1`, unread).Scan(&state))
		require.Equal(t, "rejected", state)
		require.Zero(t, listed(contentAdmin, resource))
	}

	for _, denied := range []struct {
		actor, request uuid.UUID
		event, state   string
	}{
		{stranger, organizationRequest, "cancel", "invited"},
		{stranger, approved, "approve", "new"},
		{support, spaceRequest, "cancel", "invited"},
		{support, spaceInvitation, "cancel", "invited"},
		{support, spaceApplication, "approve", "new"},
		{support, spaceApplication, "reject", "new"},
	} {
		answer := f.do(t, denied.actor, respondMutation, map[string]any{"id": denied.request, "event": denied.event})
		require.Contains(t, []string{"FORBIDDEN", "NOT_FOUND"}, answer.code(t))
		var state string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT state FROM membership_request WHERE id=$1`, denied.request).Scan(&state))
		require.Equal(t, denied.state, state)
	}
	require.Equal(t, "CANCELLED", f.respond(t, support, organizationRequest, "cancel").RespondToRequest.Request.State)
	require.Equal(t, "CANCELLED", f.respond(t, support, organizationInvitation, "cancel").RespondToRequest.Request.State)
	require.Equal(t, "APPROVED", f.respond(t, support, approved, "approve").RespondToRequest.Request.State)
	require.Equal(t, "REJECTED", f.respond(t, support, rejected, "reject").RespondToRequest.Request.State)
	var associates int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM credential c JOIN membership_request r ON r.actor_id=c.actor_id
	 WHERE c.resource_id=$1 AND c.role::text='associate' AND r.id=ANY($2::uuid[])`, org, []uuid.UUID{approved, rejected}).Scan(&associates))
	require.Equal(t, 1, associates, "only the approved applicant joins the organization")
}

// A Space's invitations are read by whoever may invite there and its applications by GRANT: on an archived Space that lets
// Platform Support act as admin, Support may invite but holds no GRANT, so with Content Full Access it reads the two
// invitations and not the application (#209, legacy role.set.resolver.fields.ts:476-540).
func TestSpaceInvitationsReadByInviteHolders(t *testing.T) {
	f := newInviteFixture(t)
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications"}`)
	invitee, _ := inviteUser(t, f.pool, "Archived invitee")
	applicant, _ := inviteUser(t, f.pool, "Archived applicant")
	f.invite(t, f.admin, map[string]any{"emails": []string{"archived@example.test"}})
	f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{invitee}})
	submitMembershipApplication(t, f, applicant, f.space)
	holder, _ := inviteUser(t, f.pool, "Support and content")
	f.grant(t, holder, entity.PlatformID, "support", "content-full-access")
	membershipSpaceFacts(t, f, f.space, `{"allow_platform_support_as_admin":true,"visibility":"archived"}`)

	answer := f.do(t, holder, `query($r:UUID){requests(resource:$r){totalCount}}`, map[string]any{"r": f.space})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	require.JSONEq(t, `{"requests":{"totalCount":2}}`, string(answer.Data))
}

func (f *inviteFixture) subspace(t *testing.T) uuid.UUID { return f.subspaceOf(t, f.space) }

func (f *inviteFixture) subspaceOf(t *testing.T, parent uuid.UUID) uuid.UUID {
	t.Helper()
	var sub uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,$2,'Invite subspace',$3::jsonb,NULL,$4)`,
		parent, "sub-"+uuid.NewString(), inviteSpaceFacts, f.admin).Scan(&sub))
	return sub
}

func (f *inviteFixture) grant(t *testing.T, actor, resource uuid.UUID, roles ...string) {
	t.Helper()
	for _, role := range roles {
		_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,role,resource_id) SELECT $1,$3::text::public.authz_credential_role,$2`, actor, resource, role)
		require.NoError(t, err)
	}
}

// A subspace invitation by an admin of the parent joins the missing parent on acceptance (invited_to_parent,
// f155 role.set.service.ts:2352-2422); an admin of the subspace alone cannot invite a non-member of the parent.
func TestInviteToSubspaceJoinsTheParentChain(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	sub := f.subspace(t)
	invitee, _ := inviteUser(t, f.pool, "Sue Subspace")
	subAdmin, _ := inviteUser(t, f.pool, "Sam Subadmin")
	f.grant(t, subAdmin, f.space, "member")
	f.grant(t, subAdmin, sub, "member", "admin")

	answer := f.do(t, subAdmin, inviteMutation, map[string]any{"resource": sub, "input": map[string]any{"actors": []uuid.UUID{invitee}}})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var refused struct{ Invite []inviteOutcome }
	require.NoError(t, json.Unmarshal(answer.Data, &refused))
	require.Equal(t, "PARENT_NOT_AUTHORIZED", refused.Invite[0].Outcome)

	answer = f.do(t, f.admin, inviteMutation, map[string]any{"resource": sub, "input": map[string]any{"actors": []uuid.UUID{invitee}}})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var sent struct{ Invite []inviteOutcome }
	require.NoError(t, json.Unmarshal(answer.Data, &sent))
	require.Equal(t, "SENT", sent.Invite[0].Outcome)
	var toParent bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT invited_to_parent FROM membership_request WHERE id=$1`, sent.Invite[0].Request.ID).Scan(&toParent))
	require.True(t, toParent)

	accepted := f.respond(t, invitee, sent.Invite[0].Request.ID, "accept")
	require.Equal(t, "ACCEPTED", accepted.RespondToRequest.Request.State)
	require.Equal(t, []string{"member"}, f.roles(t, invitee))
	var subRoles []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT array_agg(role::text) FROM credential WHERE actor_id=$1 AND resource_id=$2`, invitee, sub).Scan(&subRoles))
	require.Equal(t, []string{"member"}, subRoles)
	var joined []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT array_agg(aggregate_id::text ORDER BY id) FROM outbox WHERE kind='member.joined.v1' AND payload->'attribution'->>'member'=$1`, invitee.String()).Scan(&joined))
	require.Equal(t, []string{f.space.String(), sub.String()}, joined)
}

// Organization outcomes: an organization that refuses space invitations, the lead-organization maximum and the
// no-administrator advisory; an organization's invitation is answered by its administrator acting for it.
func TestInviteOrganizations(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	orgAdmin, _ := inviteUser(t, f.pool, "Olga Orgadmin")
	organization := func(name string) uuid.UUID { return inviteOrganization(t, f.pool, orgAdmin, name) }
	open := organization("Open org")
	closed := organization("Closed org")
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), `SET LOCAL lock_timeout='3s'`)
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `SELECT set_write_actor($1)`, orgAdmin)
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
	 SELECT $1,id,'{"membership":{"allow_space_invitations":false}}',$2 FROM attribute_type WHERE namespace='core' AND name='org_settings'`, closed, orgAdmin)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(t.Context()))
	orphan := inviteOrganization(t, f.pool, uuid.Nil, "Orphan org")

	outcomes := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{open, closed, orphan}, "roles": []string{"lead"}})
	require.Equal(t, "SENT", outcomes[0].Outcome)
	require.False(t, outcomes[0].NoOrganizationAdmin)
	require.Equal(t, "ORGANIZATION_NOT_ACCEPTING_INVITATIONS", outcomes[1].Outcome)
	require.Equal(t, "SENT", outcomes[2].Outcome)
	require.True(t, outcomes[2].NoOrganizationAdmin)
	third := organization("Third org")
	_, err = f.pool.Exec(t.Context(), `UPDATE attribute_type SET value_schema=jsonb_set(value_schema,
 '{properties,membership,properties,allow_space_invitations,default}','false') WHERE namespace='core' AND name='org_settings'`)
	require.NoError(t, err)
	policyRefusal := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{third}, "roles": []string{"lead"}})
	require.Equal(t, "ORGANIZATION_NOT_ACCEPTING_INVITATIONS", policyRefusal[0].Outcome)
	_, err = f.pool.Exec(t.Context(), `UPDATE attribute_type SET value_schema=jsonb_set(value_schema,
 '{properties,membership,properties,allow_space_invitations,default}','true') WHERE namespace='core' AND name='org_settings'`)
	require.NoError(t, err)
	limited := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{third}, "roles": []string{"lead"}})
	require.Equal(t, "ORGANIZATION_LEAD_ROLE_LIMIT_REACHED", limited[0].Outcome)

	accepted := f.respond(t, orgAdmin, outcomes[0].Request.ID, "accept")
	require.Equal(t, "ACCEPTED", accepted.RespondToRequest.Request.State)
	require.Equal(t, []string{"lead", "member"}, f.roles(t, open))
	var attribution map[string]any
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT payload->'attribution' FROM outbox WHERE kind='member.joined.v1' AND aggregate_id=$1`, f.space).Scan(&attribution))
	require.Equal(t, map[string]any{"effective": orgAdmin.String(), "member": open.String()}, attribution)
}

// The lead maximum (two users, the creating admin holding one) refuses an invitation beyond it, pending ones counted;
// an extra role whose maximum filled while the invitation waited is withheld on acceptance with role_limits.
func TestInviteRoleLimits(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	first, _ := inviteUser(t, f.pool, "First Lead")
	second, _ := inviteUser(t, f.pool, "Second Lead")
	var leads int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM credential WHERE resource_id=$1 AND role::text='lead'`, f.space).Scan(&leads))
	require.Equal(t, 1, leads)
	outcomes := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{first, second}, "roles": []string{"lead"}})
	require.Equal(t, []string{"SENT", "ROLE_LIMIT_REACHED"}, []string{outcomes[0].Outcome, outcomes[1].Outcome})
	holder, _ := inviteUser(t, f.pool, "Holder Lead")
	f.grant(t, holder, f.space, "member", "lead")
	accepted := f.respond(t, first, outcomes[0].Request.ID, "accept")
	require.Equal(t, "ACCEPTED", accepted.RespondToRequest.Request.State)
	require.Equal(t, []struct{ Role, Reason string }{{"lead", "ROLE_LIMITS"}}, accepted.RespondToRequest.Request.WithheldRoles)
	require.Equal(t, []string{"member"}, f.roles(t, first))
}

// An application answered through the same runner: an open one blocks an invitation (OPEN_APPLICATION); approve
// grants the entry role with member.joined.v1 origin direct; reject, reopen (membership.requested.v1 inbound) and
// archive follow the declared machine; the applicant cannot approve itself.
func TestApplicantCanWithdrawAndReapply(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications","parent_rights_policy":"inherit"}`)
	applicant, _ := inviteUser(t, f.pool, "Applicant")
	other, _ := inviteUser(t, f.pool, "Other applicant")
	const apply = `mutation($actor:UUID!,$space:UUID!){apply(actor:$actor,target:$space,answers:[]){request{id availableEvents}}}`
	input := map[string]any{"actor": applicant, "space": f.space}
	first := f.do(t, applicant, apply, input)
	require.Empty(t, first.Errors)
	require.Contains(t, string(first.Data), `"cancel"`)
	request := pendingOutcomeRequest(t, f, applicant, f.space)
	cancel := map[string]any{"id": request, "event": "cancel"}
	require.Contains(t, []string{"FORBIDDEN", "NOT_FOUND"}, f.do(t, other, respondMutation, cancel).code(t))
	require.Equal(t, "CANCELLED", f.respond(t, applicant, request, "cancel").RespondToRequest.Request.State)
	require.Equal(t, "VALIDATION", f.do(t, applicant, respondMutation, cancel).code(t))
	answer := f.do(t, applicant, `{viewer{pendingApplications{id}}}`, nil)
	require.Empty(t, answer.Errors)
	require.JSONEq(t, `{"viewer":{"pendingApplications":[]}}`, string(answer.Data))
	require.Empty(t, f.do(t, applicant, apply, input).Errors)
	require.NotEqual(t, request, pendingOutcomeRequest(t, f, applicant, f.space))
}

func TestApplicationEvents(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	application := func(applicant uuid.UUID) uuid.UUID {
		id := uuid.Must(uuid.NewV7())
		_, err := f.pool.Exec(t.Context(), `SELECT create_membership_request($1,$2,'membership_application',$3,NULL,ARRAY['member']::public.authz_credential_role[],
		 NULL,'[]'::jsonb,NULL,$3,now(),NULL,NULL)`, id, f.space, applicant)
		require.NoError(t, err)
		return id
	}
	approved, _ := inviteUser(t, f.pool, "Ann Applicant")
	request := application(approved)
	blocked := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{approved}})
	require.Equal(t, "OPEN_APPLICATION", blocked[0].Outcome)
	answer := f.do(t, approved, respondMutation, map[string]any{"id": request, "event": "approve"})
	require.Contains(t, []string{"FORBIDDEN", "NOT_FOUND"}, answer.code(t))
	result := f.respond(t, f.admin, request, "approve")
	require.Equal(t, "APPROVED", result.RespondToRequest.Request.State)
	require.Equal(t, []string{"member"}, f.roles(t, approved))
	var origin string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT payload->>'origin' FROM outbox WHERE kind='member.joined.v1' AND payload->'attribution'->>'member'=$1`, approved.String()).Scan(&origin))
	require.Equal(t, "direct", origin)

	rejected, _ := inviteUser(t, f.pool, "Rob Rejected")
	request = application(rejected)
	require.Equal(t, "REJECTED", f.respond(t, f.admin, request, "reject").RespondToRequest.Request.State)
	reopened := f.respond(t, f.admin, request, "reopen")
	require.Equal(t, "NEW", reopened.RespondToRequest.Request.State)
	var direction, requester string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT payload->>'direction',payload->'attribution'->>'requester' FROM outbox
	 WHERE kind='membership.requested.v1' AND payload->>'request_id'=$1`, request.String()).Scan(&direction, &requester))
	require.Equal(t, []string{"inbound", rejected.String()}, []string{direction, requester})
	f.respond(t, f.admin, request, "reject")
	require.Equal(t, "ARCHIVED", f.respond(t, f.admin, request, "archive").RespondToRequest.Request.State)
	require.Empty(t, f.roles(t, rejected))
}

// The invitee finds its invitation (and the joining preview) on the viewer, the admin sees the resource's requests;
// an outsider sees neither.
func TestPendingInvitationsAndRequests(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	sub := f.subspace(t)
	invitee, _ := inviteUser(t, f.pool, "Pia Pending")
	outsider, _ := inviteUser(t, f.pool, "Otto Outsider")
	answer := f.do(t, f.admin, inviteMutation, map[string]any{"resource": sub, "input": map[string]any{"actors": []uuid.UUID{invitee}, "message": "Join us"}})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var handle, subHandle string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (SELECT handle FROM entity WHERE id=$1),(SELECT handle FROM entity WHERE id=$2)`, f.space, sub).Scan(&handle, &subHandle))
	applicant, _ := inviteUser(t, f.pool, "Al Applicant")
	_, err := f.pool.Exec(t.Context(), `SELECT create_membership_request(uuidv7(),$1,'membership_application',$2,NULL,ARRAY['member']::public.authz_credential_role[],
	 NULL,'[]'::jsonb,NULL,$2,now(),NULL,NULL)`, f.space, applicant)
	require.NoError(t, err)

	const pending = `{ viewer { pendingInvitations { id state message availableEvents wouldJoin { displayName url } space { id } createdBy { id } }
	  pendingApplications { id state direction } } }`
	type viewerAnswer struct {
		Viewer struct {
			PendingInvitations []struct {
				ID              uuid.UUID
				State, Message  string
				AvailableEvents []string
				WouldJoin       []struct{ DisplayName, URL string }
				Space           struct{ ID uuid.UUID }
			}
			PendingApplications []struct {
				ID               uuid.UUID
				State, Direction string
			}
		}
	}
	read := func(actor uuid.UUID) viewerAnswer {
		answer := f.do(t, actor, pending, nil)
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		var data viewerAnswer
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		return data
	}
	mine := read(invitee).Viewer
	require.Len(t, mine.PendingInvitations, 1)
	require.Equal(t, "INVITED", mine.PendingInvitations[0].State)
	require.Equal(t, "Join us", mine.PendingInvitations[0].Message)
	require.Equal(t, sub, mine.PendingInvitations[0].Space.ID)
	require.ElementsMatch(t, []string{"accept", "reject"}, mine.PendingInvitations[0].AvailableEvents)
	require.Equal(t, []struct{ DisplayName, URL string }{{"Invite space", "/" + handle}, {"Invite subspace", "/" + handle + "/challenges/" + subHandle}},
		mine.PendingInvitations[0].WouldJoin)
	require.Empty(t, mine.PendingApplications)
	require.Empty(t, read(outsider).Viewer.PendingInvitations)
	applications := read(applicant).Viewer.PendingApplications
	require.Len(t, applications, 1)
	require.Equal(t, []string{"NEW", "INBOUND"}, []string{applications[0].State, applications[0].Direction})

	const requests = `query Requests($resource: UUID!, $state: RequestState) { requests(resource: $resource, state: $state, first: 5) {
	  totalCount edges { cursor node { id state direction availableEvents wouldJoin { url } actor { id } } } } }`
	answer = f.do(t, f.admin, requests, map[string]any{"resource": f.space})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var listed struct {
		Requests struct {
			TotalCount int
			Edges      []struct {
				Node struct {
					ID              uuid.UUID
					State           string
					AvailableEvents []string
					WouldJoin       []struct{ URL string }
					Actor           *struct{ ID uuid.UUID }
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal(answer.Data, &listed))
	require.Equal(t, 1, listed.Requests.TotalCount)
	require.Equal(t, "NEW", listed.Requests.Edges[0].Node.State)
	require.ElementsMatch(t, []string{"approve", "cancel", "reject"}, listed.Requests.Edges[0].Node.AvailableEvents)
	require.Nil(t, listed.Requests.Edges[0].Node.WouldJoin)
	require.Equal(t, applicant, listed.Requests.Edges[0].Node.Actor.ID)
	answer = f.do(t, f.admin, requests, map[string]any{"resource": sub, "state": "INVITED"})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	require.NoError(t, json.Unmarshal(answer.Data, &listed))
	require.Equal(t, 1, listed.Requests.TotalCount)
	require.Equal(t, "INVITED", listed.Requests.Edges[0].Node.State)
	require.Equal(t, "NOT_FOUND", f.do(t, outsider, requests, map[string]any{"resource": f.space}).code(t))

	orgAdmin, _ := inviteUser(t, f.pool, "Olga Orgadmin")
	vcAdmin, account := inviteUser(t, f.pool, "Pending VC admin")
	org := inviteOrganization(t, f.pool, orgAdmin, "Pending org")
	vc := p248VirtualContributor(t, f.pool, account, vcAdmin, "Pending VC")
	sent := f.do(t, f.admin, inviteMutation, map[string]any{"resource": sub, "input": map[string]any{"actors": []uuid.UUID{org}}})
	require.Empty(t, sent.Errors)
	var outcomes struct{ Invite []inviteOutcome }
	require.NoError(t, json.Unmarshal(sent.Data, &outcomes))
	require.Len(t, outcomes.Invite, 1)
	require.Equal(t, "SENT", outcomes.Invite[0].Outcome)
	require.NotNil(t, outcomes.Invite[0].Request)
	// This receipt stands in for a VC invitation already issued by the native path.
	vcRequest := uuid.Must(uuid.NewV7())
	_, err = f.pool.Exec(t.Context(), `SELECT create_membership_request($1,$2,'membership_invitation',$3,NULL,
	 ARRAY['member']::public.authz_credential_role[],NULL,'[]'::jsonb,NULL,$4,now(),NULL,true)`, vcRequest, sub, vc, f.admin)
	require.NoError(t, err)
	f.grant(t, vc, sub, "invitee")
	for _, addressed := range []struct{ actor, admin, request uuid.UUID }{{org, orgAdmin, outcomes.Invite[0].Request.ID}, {vc, vcAdmin, vcRequest}} {
		administered := read(addressed.admin).Viewer.PendingInvitations
		require.Len(t, administered, 1)
		require.Equal(t, addressed.request, administered[0].ID)
		require.ElementsMatch(t, []string{"accept", "reject"}, administered[0].AvailableEvents)
		require.Equal(t, mine.PendingInvitations[0].WouldJoin, administered[0].WouldJoin)
		require.Empty(t, read(outsider).Viewer.PendingInvitations)
		f.respond(t, addressed.admin, addressed.request, "accept")
		var state string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT state FROM membership_request WHERE id=$1`, addressed.request).Scan(&state))
		require.Equal(t, "accepted", state)
		require.Equal(t, []string{"member"}, f.roles(t, addressed.actor))
	}
}

// requests reads one gate, one listing, one view batch (records, the machine, the decisions) and one face batch,
// whatever the page size.
func TestRequestsBudget(t *testing.T) {
	// Serial: it measures a latency budget; wall time is gated outside -race runs.
	f := newInviteFixture(t)
	actors := make([]uuid.UUID, 0, 12)
	for i := range 12 {
		actor, _ := inviteUser(t, f.pool, fmt.Sprintf("Budget %d", i))
		actors = append(actors, actor)
	}
	f.invite(t, f.admin, map[string]any{"actors": actors})
	const query = `query Requests($resource: UUID!) { requests(resource: $resource, first: 10) {
	  totalCount edges { cursor node { id state roles direction availableEvents createdAt actor { id about { displayName } } createdBy { id } } } } }`
	limit := testkit.Budget(t, query)
	testkit.AnalyzeBeforeBudget(t, f.pool)
	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for range testkit.BudgetWarmups + testkit.BudgetMeasurements {
		start := time.Now()
		answer := f.do(t, f.admin, query, map[string]any{"resource": f.space})
		elapsed := time.Since(start)
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		require.LessOrEqual(t, answer.Extensions.SQLQueries, limit.MaxSQL)
		t.Logf("requests sql=%d controls=%d elapsed=%s", answer.Extensions.SQLQueries, answer.Extensions.SQLControls, elapsed)
		samples = append(samples, testkit.BudgetSample{SQLQueries: answer.Extensions.SQLQueries, SQLControls: answer.Extensions.SQLControls, Elapsed: elapsed})
	}
	testkit.AssertBudget(t, query, "requests 12 invitations, page 10", samples)
}

// The invite dialog's picker lists, by name, exactly the actors an invitation would be sent to: not members, not
// already invited, faces visible; an actor without INVITE gets no picker.
func TestInviteCandidates(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	invited, _ := inviteUser(t, f.pool, "Candidate Invited")
	open, _ := inviteUser(t, f.pool, "Candidate Open")
	f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{invited}})
	const picker = `query Picker($resource: UUID!, $terms: String) { candidates(resource: $resource, role: "member", entry: INVITE, terms: $terms, first: 10) {
	  edges { cursor node { id actorType about { displayName } } } pageInfo { hasNextPage } } }`
	answer := f.do(t, f.admin, picker, map[string]any{"resource": f.space, "terms": "Candidate"})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var listed struct {
		Candidates struct {
			Edges []struct {
				Node struct {
					ID        uuid.UUID
					ActorType string
					About     struct{ DisplayName string }
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal(answer.Data, &listed))
	require.Len(t, listed.Candidates.Edges, 1)
	require.Equal(t, open, listed.Candidates.Edges[0].Node.ID)
	require.Equal(t, "Candidate Open", listed.Candidates.Edges[0].Node.About.DisplayName)
	require.LessOrEqual(t, answer.Extensions.SQLQueries, testkit.Budget(t, picker).MaxSQL)
	t.Logf("candidates sql=%d", answer.Extensions.SQLQueries)
	require.Equal(t, "NOT_FOUND", f.do(t, invited, picker, map[string]any{"resource": f.space}).code(t))

	// the walk by name over 40 candidates: an open invitation refuses every fifth one and the last four, so refusals sit
	// inside the pages and a refused tail ends the list
	tag := uuid.NewString()[:8]
	var visible, refused []uuid.UUID
	for i := range 40 {
		id, _ := inviteUser(t, f.pool, fmt.Sprintf("Walk %s %02d", tag, i))
		if i%5 == 2 || i >= 36 {
			refused = append(refused, id)
		} else {
			visible = append(visible, id)
		}
	}
	f.invite(t, f.admin, map[string]any{"actors": refused})
	assertServedCursors(t, visible, servedSizes, func(first int, after *string) chunkPage {
		answer := f.do(t, f.admin, `query($resource:UUID!,$terms:String,$first:Int,$after:String){candidates(resource:$resource,role:"member",
		 entry:INVITE,terms:$terms,first:$first,after:$after){edges{cursor node{id}} pageInfo{hasNextPage endCursor}}}`,
			map[string]any{"resource": f.space, "terms": tag, "first": first, "after": after})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		var page struct{ Candidates chunkPage }
		require.NoError(t, json.Unmarshal(answer.Data, &page))
		return page.Candidates
	})
}

// Promoted virtual contributors are listed first, then every candidate by name as before (legacy
// library.service.ts:65-72 at 77fb57b60); a page of one crosses from the promoted to the unpromoted group exactly.
func TestInviteCandidatesListPromotedFirst(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	_, account := inviteUser(t, f.pool, "P248 Mia")
	amy, bob, zed := p248VirtualContributor(t, f.pool, account, f.admin, "P248 Amy"), p248VirtualContributor(t, f.pool, account, f.admin, "P248 Bob"),
		p248VirtualContributor(t, f.pool, account, f.admin, "P248 Zed")
	const picker = `query Picker($resource: UUID!, $after: String) { candidates(resource: $resource, role: "member", entry: INVITE, terms: "P248", first: 1, after: $after) {
	  edges { cursor node { id } } pageInfo { hasNextPage endCursor } } }`
	listed := func() []uuid.UUID {
		ids := []uuid.UUID{}
		for after := (*string)(nil); ; {
			answer := f.do(t, f.admin, picker, map[string]any{"resource": f.space, "after": after})
			require.Empty(t, answer.Errors, "%+v", answer.Errors)
			var page struct {
				Candidates struct {
					Edges    []struct{ Node struct{ ID uuid.UUID } }
					PageInfo struct {
						HasNextPage bool
						EndCursor   *string
					}
				}
			}
			require.NoError(t, json.Unmarshal(answer.Data, &page))
			for _, edge := range page.Candidates.Edges {
				ids = append(ids, edge.Node.ID)
			}
			if !page.Candidates.PageInfo.HasNextPage {
				return ids
			}
			after = page.Candidates.PageInfo.EndCursor
		}
	}
	before := listed()
	require.Equal(t, []uuid.UUID{amy, bob}, before[:2])
	require.Equal(t, zed, before[len(before)-1])
	p248Promote(t, f.pool, amy, false)
	p248Promote(t, f.pool, zed, true)
	require.Equal(t, append([]uuid.UUID{zed}, before[:len(before)-1]...), listed())
}

// p248VirtualContributor creates a virtual contributor hosted by the account, with no promote fact.
func p248VirtualContributor(t *testing.T, pool *pgxpool.Pool, account, creator uuid.UUID, name string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, pool.QueryRow(t.Context(), `WITH e AS MATERIALIZED (SELECT create_entity_with_profile('virtual_contributor',$1,$2,$3,p_created_by=>$4) AS id)
	 INSERT INTO agent(id,kind,status,entity_type) SELECT id,'vc','ready','virtual_contributor' FROM e RETURNING id`,
		account, "p248-"+uuid.NewString()[:12], name, creator).Scan(&id))
	return id
}

// p248Promote sets the virtual contributor's promote fact, as the admin write stores it.
func p248Promote(t *testing.T, pool *pgxpool.Pool, id uuid.UUID, promote bool) {
	t.Helper()
	_, err := pool.Exec(t.Context(), `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
	 VALUES($1,'virtual_contributor','promote',ROW('boolean',$2::boolean,NULL,NULL)::authz_scalar)
	 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, id, promote)
	require.NoError(t, err)
}

// An acceptance that fails before commit (here the cumulative membership guard, the parent not joined)
// leaves the request, its invitee credential and the outbox exactly as they were.
func TestFailedAcceptanceLeavesNoPartialChange(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	sub := f.subspace(t)
	invitee, _ := inviteUser(t, f.pool, "Fay Failed")
	answer := f.do(t, f.admin, inviteMutation, map[string]any{"resource": sub, "input": map[string]any{"actors": []uuid.UUID{invitee}}})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var sent struct{ Invite []inviteOutcome }
	require.NoError(t, json.Unmarshal(answer.Data, &sent))
	request := sent.Invite[0].Request.ID
	_, err := f.pool.Exec(t.Context(), `UPDATE membership_request SET invited_to_parent=false WHERE id=$1`, request)
	require.NoError(t, err)
	before := len(f.facts(t))

	started := time.Now()
	answer = f.do(t, invitee, respondMutation, map[string]any{"id": request, "event": "accept"})
	t.Logf("refused in %s: %+v", time.Since(started), answer.Errors)
	require.NotEmpty(t, answer.Errors)
	var state string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT state FROM membership_request WHERE id=$1`, request).Scan(&state))
	require.Equal(t, "invited", state)
	require.Empty(t, f.roles(t, invitee))
	var subRoles []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT COALESCE(array_agg(role::text),'{}') FROM credential WHERE actor_id=$1 AND resource_id=$2`, invitee, sub).Scan(&subRoles))
	require.Equal(t, []string{"invitee"}, subRoles)
	require.Len(t, f.facts(t), before)
	var joined int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM outbox WHERE kind='member.joined.v1'`).Scan(&joined))
	require.Zero(t, joined)
}

// An existing holder is refused on a space and as an organization associate. An organization admin can
// invite a new user as an associate or offer admin or owner alongside the entry role.
func TestInviteExistingHolderAndOrganizationExtraRole(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	self := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{f.admin}, "roles": []string{"lead"}})
	require.Equal(t, "ALREADY_MEMBER", self[0].Outcome)
	orgAdmin, _ := inviteUser(t, f.pool, "Oona Orgadmin")
	org := inviteOrganization(t, f.pool, orgAdmin, "Associates org")
	inviteOrg := func(input map[string]any) inviteOutcome {
		t.Helper()
		answer := f.do(t, orgAdmin, inviteMutation, map[string]any{"resource": org, "input": input})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		var data struct{ Invite []inviteOutcome }
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		require.Len(t, data.Invite, 1)
		return data.Invite[0]
	}
	require.Equal(t, "ALREADY_MEMBER", inviteOrg(map[string]any{"actors": []uuid.UUID{orgAdmin}}).Outcome)
	for _, roles := range [][]string{{"associate"}, {"associate", "admin"}, {"associate", "owner"}} {
		invitee, _ := inviteUser(t, f.pool, "Asa Invitee")
		sent := inviteOrg(map[string]any{"actors": []uuid.UUID{invitee}, "roles": roles[1:]})
		require.Equal(t, "SENT", sent.Outcome)
		require.NotNil(t, sent.Request)
		require.Equal(t, roles, sent.Request.Roles)
	}
}

// A lapsed entry credential is no membership: its holder is listed and invited again and the acceptance renews it, and a
// lapsed parent membership does not stand for the parent of a subspace invitation, which accepting re-joins.
func TestInviteTreatsALapsedEntryCredentialAsNone(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	sub := f.subspace(t)
	lapse := func(actor, resource uuid.UUID) {
		t.Helper()
		f.grant(t, actor, resource, "member")
		_, err := f.pool.Exec(t.Context(), `UPDATE credential SET expires_at=now()-interval '1 day' WHERE actor_id=$1 AND resource_id=$2`, actor, resource)
		require.NoError(t, err)
	}
	const picker = `query Picker($resource: UUID!, $terms: String) { candidates(resource: $resource, role: "member", entry: INVITE, terms: $terms, first: 10) {
	  edges { node { id } } } }`
	listed := func(actor, resource uuid.UUID, terms string, want uuid.UUID) bool {
		t.Helper()
		answer := f.do(t, actor, picker, map[string]any{"resource": resource, "terms": terms})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		var data struct {
			Candidates struct {
				Edges []struct{ Node struct{ ID uuid.UUID } }
			}
		}
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		return slices.ContainsFunc(data.Candidates.Edges, func(edge struct{ Node struct{ ID uuid.UUID } }) bool { return edge.Node.ID == want })
	}
	live := func(actor, resource uuid.UUID) (n int) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='member'
		 AND (expires_at IS NULL OR expires_at>now())`, actor, resource).Scan(&n))
		return n
	}
	associate, _ := inviteUser(t, f.pool, "Lena Lapsed")
	lapse(associate, f.space)
	require.True(t, listed(f.admin, f.space, "Lena", associate), "a lapsed holder is a candidate")
	sent := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{associate}})
	require.Equal(t, "SENT", sent[0].Outcome)
	require.Equal(t, "ACCEPTED", f.respond(t, associate, sent[0].Request.ID, "accept").RespondToRequest.Request.State)
	require.Equal(t, 1, live(associate, f.space), "accepting renews the lapsed credential")

	subAdmin, _ := inviteUser(t, f.pool, "Sam Subadmin")
	f.grant(t, subAdmin, f.space, "member")
	f.grant(t, subAdmin, sub, "member", "admin")
	outsider, _ := inviteUser(t, f.pool, "Pia Parentlapsed")
	lapse(outsider, f.space)
	holder, _ := inviteUser(t, f.pool, "Quinn Parentlive")
	f.grant(t, holder, f.space, "member")
	require.False(t, listed(f.admin, sub, "Quinn", holder), "a live parent member is granted directly, not invited")
	require.True(t, listed(f.admin, sub, "Pia", outsider), "a lapsed parent member is invited, and joins the parent again")
	answer := f.do(t, subAdmin, inviteMutation, map[string]any{"resource": sub, "input": map[string]any{"actors": []uuid.UUID{outsider}}})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var refused struct{ Invite []inviteOutcome }
	require.NoError(t, json.Unmarshal(answer.Data, &refused))
	require.Equal(t, "PARENT_NOT_AUTHORIZED", refused.Invite[0].Outcome)

	answer = f.do(t, f.admin, inviteMutation, map[string]any{"resource": sub, "input": map[string]any{"actors": []uuid.UUID{outsider}}})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var invited struct{ Invite []inviteOutcome }
	require.NoError(t, json.Unmarshal(answer.Data, &invited))
	require.Equal(t, "SENT", invited.Invite[0].Outcome)
	const preview = `query($space:UUID!){node(id:$space){... on Space{membership{request{wouldJoin{displayName}}}}}}`
	shown := f.do(t, outsider, preview, map[string]any{"space": sub})
	require.Empty(t, shown.Errors, "%+v", shown.Errors)
	require.Contains(t, string(shown.Data), `"Invite space"`, "the lapsed parent is among the spaces accepting joins")
	require.Equal(t, "ACCEPTED", f.respond(t, outsider, invited.Invite[0].Request.ID, "accept").RespondToRequest.Request.State)
	require.Equal(t, 1, live(outsider, f.space), "the parent is joined again")
	require.Equal(t, 1, live(outsider, sub))
}

// A lapsed admin credential is no administrator: an organization whose only admin lapsed has none, in the invite outcome
// and in the candidate directory, and a viewer whose account-admin credential lapsed is no longer addressed through the
// account's virtual contributors.
func TestLapsedAdminCredentialsAreNoAdministrator(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	lapse := func(actor, resource uuid.UUID) {
		t.Helper()
		_, err := f.pool.Exec(t.Context(), `UPDATE credential SET expires_at=now()-interval '1 day' WHERE actor_id=$1 AND resource_id=$2 AND role::text='admin'`, actor, resource)
		require.NoError(t, err)
	}
	firstAdmin, _ := inviteUser(t, f.pool, "Dora Directoryadmin")
	secondAdmin, _ := inviteUser(t, f.pool, "Lars Lapsedadmin")
	liveAdmin := inviteOrganization(t, f.pool, firstAdmin, "Directory live org")
	lapsedAdmin := inviteOrganization(t, f.pool, secondAdmin, "Directory lapsed org")
	lapse(secondAdmin, lapsedAdmin)
	outcomes := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{liveAdmin, lapsedAdmin}})
	require.False(t, outcomes[0].NoOrganizationAdmin)
	require.True(t, outcomes[1].NoOrganizationAdmin, "the lapsed admin is no administrator")

	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	res, err := f.store.MembershipResourceRead(ctx, f.space)
	require.NoError(t, err)
	terms := "Directory"
	chunk, err := f.store.InviteCandidates(ctx, res, "member", app.MembershipListInput{Terms: &terms, First: 10}, 10)
	require.NoError(t, err)
	hasAdmin := map[uuid.UUID]bool{}
	for i, member := range chunk.Members {
		hasAdmin[member.ActorID] = chunk.Targets[i].HasAdmin
	}
	require.Contains(t, hasAdmin, lapsedAdmin)
	require.True(t, hasAdmin[liveAdmin])
	require.False(t, hasAdmin[lapsedAdmin], "the directory reads the same")

	vcAdmin, account := inviteUser(t, f.pool, "Lapsing VC admin")
	vc := p248VirtualContributor(t, f.pool, account, vcAdmin, "Lapsing VC")
	_, err = f.pool.Exec(t.Context(), `SELECT create_membership_request(uuidv7(),$1,'membership_invitation',$2,NULL,
	 ARRAY['member']::public.authz_credential_role[],NULL,'[]'::jsonb,NULL,$3,now(),NULL,true)`, f.space, vc, f.admin)
	require.NoError(t, err)
	f.grant(t, vc, f.space, "invitee")
	// The records the viewer's listing starts from, before the verdicts filter them.
	pendingFor := func(actor uuid.UUID) int {
		t.Helper()
		records, err := f.store.ViewerPendingRequests(app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor}), actor, nil)
		require.NoError(t, err)
		return len(records)
	}
	require.Equal(t, 1, pendingFor(vcAdmin), "the account's admin is addressed through its virtual contributor")
	lapse(vcAdmin, account)
	require.Zero(t, pendingFor(vcAdmin), "a lapsed account admin is not")
}

// An application to a subspace whose applicant lacks the parent membership is refused at commit (AKR04) until seed
// lands combined_application_grant_allowed; nothing is applied.
func TestSubspaceApplicationWithoutParentIsRefusedAtomically(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	sub := f.subspace(t)
	applicant, _ := inviteUser(t, f.pool, "Pat Parentless")
	request := uuid.Must(uuid.NewV7())
	_, err := f.pool.Exec(t.Context(), `SELECT create_membership_request($1,$2,'membership_application',$3,NULL,ARRAY['member']::public.authz_credential_role[],
	 NULL,'[]'::jsonb,NULL,$3,now(),NULL,NULL)`, request, sub, applicant)
	require.NoError(t, err)
	before := len(f.facts(t))
	answer := f.do(t, f.admin, respondMutation, map[string]any{"id": request, "event": "approve"})
	require.Equal(t, "VALIDATION", answer.code(t))
	var state string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT state FROM membership_request WHERE id=$1`, request).Scan(&state))
	require.Equal(t, "new", state)
	var held int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM credential WHERE actor_id=$1 AND resource_id IN ($2,$3)`, applicant, sub, f.space).Scan(&held))
	require.Zero(t, held)
	require.Len(t, f.facts(t), before)
}

// Space.membership answers the viewer's standing from one read per operation: INVITED with the invitation and its
// joining preview, MEMBER after accepting, APPLIED for an open application, NONE otherwise.
func TestSpaceMembershipStatus(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	invitee, _ := inviteUser(t, f.pool, "Sid Status")
	applicant, _ := inviteUser(t, f.pool, "Abe Applicant")
	outsider, _ := inviteUser(t, f.pool, "Otto Outsider")
	_, err := f.pool.Exec(t.Context(), `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'inherit')::authz_scalar WHERE entity_id=$1 AND fact_id='parent_rights_policy'`, f.space)
	require.NoError(t, err)
	sent := f.invite(t, f.admin, map[string]any{"actors": []uuid.UUID{invitee}})
	_, err = f.pool.Exec(t.Context(), `SELECT create_membership_request(uuidv7(),$1,'membership_application',$2,NULL,ARRAY['member']::public.authz_credential_role[],
	 NULL,'[]'::jsonb,NULL,$2,now(),NULL,NULL)`, f.space, applicant)
	require.NoError(t, err)
	const query = `query Status($id: UUID!) { node(id: $id) { id ... on Space { membership { roles status request { id state } } } } }`
	status := func(actor uuid.UUID) (string, *uuid.UUID, int) {
		answer := f.do(t, actor, query, map[string]any{"id": f.space})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		var data struct {
			Node struct {
				Membership struct {
					Status  string
					Request *struct{ ID uuid.UUID }
				}
			}
		}
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		var request *uuid.UUID
		if data.Node.Membership.Request != nil {
			request = &data.Node.Membership.Request.ID
		}
		return data.Node.Membership.Status, request, answer.Extensions.SQLQueries
	}
	got, request, _ := status(invitee)
	require.Equal(t, "INVITED", got)
	require.Equal(t, sent[0].Request.ID, *request)
	got, _, _ = status(applicant)
	require.Equal(t, "APPLIED", got)
	got, request, _ = status(outsider)
	require.Equal(t, "NONE", got)
	require.Nil(t, request)
	f.respond(t, invitee, sent[0].Request.ID, "accept")
	got, request, sql := status(invitee)
	require.Equal(t, "MEMBER", got)
	require.Nil(t, request)
	t.Logf("node with membership status sql=%d", sql)
}

// An e-mail invitation resends immediately, a second resend inside 300 s is refused and charges nothing,
// an actor invitation is no resend target, and an actor without INVITE cannot resend.
func TestResendInvitation(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	outsider, _ := inviteUser(t, f.pool, "Otto Outsider")
	invitee, _ := inviteUser(t, f.pool, "Ivy Invitee")
	sent := f.invite(t, f.admin, map[string]any{"emails": []string{"late@example.test"}, "actors": []uuid.UUID{invitee}})
	email, actor := sent[1].Request.ID, sent[0].Request.ID
	const resend = `mutation Resend($id: UUID!) { resendInvitation(id: $id) { id state email } }`
	usage := func() map[string]int64 {
		rows, err := f.pool.Query(t.Context(), `SELECT budget_id,used FROM message_budget_usage WHERE budget_id<>'invitation-resend-interval'`)
		require.NoError(t, err)
		defer rows.Close()
		used := map[string]int64{}
		for rows.Next() {
			var id string
			var n int64
			require.NoError(t, rows.Scan(&id, &n))
			used[id] += n
		}
		return used
	}
	require.Equal(t, map[string]int64{"invitation-email-actor": 1, "invitation-email-resource": 1}, usage())
	facts := len(f.facts(t))

	answer := f.do(t, f.admin, resend, map[string]any{"id": email})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	require.Equal(t, map[string]int64{"invitation-email-actor": 2, "invitation-email-resource": 2}, usage())
	require.Len(t, f.facts(t), facts+1)
	require.Equal(t, "INVITATION_RESEND_TOO_SOON", f.do(t, f.admin, resend, map[string]any{"id": email}).code(t))
	require.Equal(t, map[string]int64{"invitation-email-actor": 2, "invitation-email-resource": 2}, usage())
	require.Len(t, f.facts(t), facts+1)
	require.Equal(t, "VALIDATION", f.do(t, f.admin, resend, map[string]any{"id": actor}).code(t))
	require.Equal(t, "NOT_FOUND", f.do(t, outsider, resend, map[string]any{"id": email}).code(t))

	_, err := f.pool.Exec(t.Context(), `UPDATE membership_request SET expires_at=now()-interval '1 second' WHERE id=$1`, email)
	require.NoError(t, err)
	require.Equal(t, "VALIDATION", f.do(t, f.admin, resend, map[string]any{"id": email}).code(t))
	require.Equal(t, map[string]int64{"invitation-email-actor": 2, "invitation-email-resource": 2}, usage())
	require.Len(t, f.facts(t), facts+1)
	newInvitation := f.invite(t, f.admin, map[string]any{"emails": []string{"late@example.test"}})
	require.Len(t, newInvitation, 1)
	require.Equal(t, "SENT", newInvitation[0].Outcome)
	require.NotEqual(t, email, newInvitation[0].Request.ID)
	require.Len(t, f.facts(t), facts+2)
}
