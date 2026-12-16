package graphql_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The client's documents (client-web rf2-create-dialogs, verbatim): /home's pending memberships and accept/decline,
// the community tab's requests, respond and resend, the invite dialog's invite (its picker's actor faces are
// candidates' rows, spaces-setroles-builder), and the shell's
// membership status, each admitted by the preflight and answered without error.
const clientPendingMemberships = `fragment V2PendingMembershipRequest on MembershipRequest {
  id state createdAt message roles availableEvents
  wouldJoin { displayName url }
  resource { id entityType ... on Organization { url about { displayName facets(namespace: "profile", names: ["avatar"]) { namespace name value } } } }
  space { id url depth tags about { displayName tagline facets(namespace: "profile", names: ["avatar", "card"]) { namespace name value } } }
  actor { id actorType about { displayName } }
  createdBy { id about { displayName } }
}
query V2PendingMemberships {
  viewer { id pendingInvitations { ...V2PendingMembershipRequest language } pendingApplications { ...V2PendingMembershipRequest } }
}
`

const clientRespond = `mutation V2RespondToRequest($id: UUID!, $event: String!) {
  respondToRequest(id: $id, event: $event) { request { id state availableEvents withheldRoles { role reason } } }
}`

const clientRequests = `fragment MembershipRequestRow on MembershipRequest {
  id direction state roles email message answers createdAt decidedAt availableEvents
  actor { id actorType url about { displayName location facets(namespace: "profile", names: ["avatar"]) { namespace name value } } }
}
query MembershipRequests($resource: UUID!, $first: Int!, $after: String) {
  requests(resource: $resource, first: $first, after: $after) { edges { node { ...MembershipRequestRow } } pageInfo { hasNextPage endCursor } }
}`

const clientAdminRespond = `mutation RespondToMembershipRequest($id: UUID!, $event: String!) {
  respondToRequest(id: $id, event: $event) { request { id state availableEvents } }
}`

const clientResend = `mutation ResendMembershipInvitation($id: UUID!) { resendInvitation(id: $id) { id } }`

const clientInvite = `mutation InviteToSpaceCommunity($space: UUID!, $input: InviteInput!) {
  invite(resource: $space, input: $input) { actor email outcome noOrganizationAdmin request { id } }
}`

const clientShellStatus = `query SpacePageShellMembership($id: UUID!) { node(id: $id) { id entityType ... on Space { membership { status } } } }`

func TestClientMembershipDocuments(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	invitee, _ := inviteUser(t, f.pool, "Client Invitee")
	revoked, _ := inviteUser(t, f.pool, "Client Revoked")
	ok := func(actor uuid.UUID, query string, variables map[string]any) {
		t.Helper()
		answer := f.do(t, actor, query, variables)
		require.Empty(t, answer.Errors, "%s: %+v", query[:40], answer.Errors)
	}
	ok(f.admin, clientInvite, map[string]any{"space": f.space, "input": map[string]any{"actors": []uuid.UUID{invitee, revoked}, "emails": []string{"client@example.test"}, "roles": []string{"member"}, "language": "de"}})
	answer := f.do(t, invitee, clientPendingMemberships, nil)
	require.Empty(t, answer.Errors)
	var data struct {
		Viewer struct {
			PendingInvitations []struct {
				ID        uuid.UUID
				CreatedAt time.Time
				Language  string
			}
		}
	}
	require.NoError(t, json.Unmarshal(answer.Data, &data))
	require.Len(t, data.Viewer.PendingInvitations, 1)
	require.NotEqual(t, uuid.Nil, data.Viewer.PendingInvitations[0].ID)
	require.False(t, data.Viewer.PendingInvitations[0].CreatedAt.IsZero())
	require.Equal(t, "de", data.Viewer.PendingInvitations[0].Language)
	ok(f.admin, clientRequests, map[string]any{"resource": f.space, "first": 50})
	var email uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM membership_request WHERE email='client@example.test'`).Scan(&email))
	ok(f.admin, clientResend, map[string]any{"id": email})
	var pending uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM membership_request WHERE actor_id=$1`, revoked).Scan(&pending))
	ok(f.admin, clientAdminRespond, map[string]any{"id": pending, "event": "cancel"})
	ok(invitee, clientShellStatus, map[string]any{"id": f.space})
	var invitation uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM membership_request WHERE actor_id=$1`, invitee).Scan(&invitation))
	ok(invitee, clientRespond, map[string]any{"id": invitation, "event": "accept"})
}

func TestSpacePageMembershipSummaryUsesItsReadScope(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	child := f.subspace(t)
	invitee, _ := inviteUser(t, f.pool, "Page Invitee")
	f.grant(t, invitee, f.space, "member")
	_, err := f.pool.Exec(t.Context(), `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'inherit')::authz_scalar
	 WHERE entity_id=$1 AND fact_id='parent_rights_policy'`, child)
	require.NoError(t, err)
	invited := f.do(t, f.admin, inviteMutation, map[string]any{"resource": child, "input": map[string]any{
		"actors": []uuid.UUID{invitee}, "roles": []string{"member"}, "message": "Join us",
	}})
	require.Empty(t, invited.Errors)
	var requestID uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM membership_request WHERE actor_id=$1`, invitee).Scan(&requestID))

	const query = `query($id: UUID!) { node(id: $id) {
	  ... on Space {
	    parent { membership { status __typename } }
	    membership { roles status request { id state direction message createdAt createdBy { id __typename } __typename } }
	  }
	} }`
	variables := map[string]any{"id": child}
	warm := f.do(t, invitee, query, variables)
	require.Empty(t, warm.Errors)
	counter := &statementCounter{names: map[string]int{}}
	f.tracer.delegate = counter
	answer := f.do(t, invitee, query, variables)
	f.tracer.delegate = nil
	require.Empty(t, answer.Errors, "%+v", answer)
	var data struct {
		Node struct {
			Parent     struct{ Membership *struct{ Status string } }
			Membership struct {
				Status  string
				Request *struct {
					ID                        uuid.UUID
					State, Direction, Message string
					CreatedAt                 time.Time
					CreatedBy                 *struct{ ID uuid.UUID }
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal(answer.Data, &data))
	require.NotNil(t, data.Node.Parent.Membership)
	require.Equal(t, "MEMBER", data.Node.Parent.Membership.Status)
	require.Equal(t, "INVITED", data.Node.Membership.Status, string(answer.Data))
	request := data.Node.Membership.Request
	require.NotNil(t, request)
	require.Equal(t, requestID, request.ID)
	require.Equal(t, "INVITED", request.State)
	require.Equal(t, "OUTBOUND", request.Direction)
	require.Equal(t, "Join us", request.Message)
	require.False(t, request.CreatedAt.IsZero())
	require.NotNil(t, request.CreatedBy)
	require.Equal(t, f.admin, request.CreatedBy.ID)
	require.Equal(t, 1, counter.names["ReadSubtreePage"], "%v", counter.names)
	require.Equal(t, 1, counter.names["ViewerOpenRequests"], "%v", counter.names)
	require.Equal(t, 3, answer.Extensions.SQLQueries, "%v", counter.names)
	require.Equal(t, 2, answer.Extensions.SQLControls)

	const full = `query($id: UUID!) { node(id:$id) {
	  ... on Space { membership { status request { id } wouldJoin { displayName } } }
	} }`
	counter = &statementCounter{names: map[string]int{}}
	f.tracer.delegate = counter
	answer = f.do(t, invitee, full, variables)
	f.tracer.delegate = nil
	require.Empty(t, answer.Errors)
	require.Equal(t, 1, counter.names["ViewerOpenRequests"], "%v", counter.names)
}

type statementCounter struct {
	mu    sync.Mutex
	names map[string]int
}

func (c *statementCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	c.mu.Lock()
	c.names[pgscope.StatementName(data.SQL)]++
	c.mu.Unlock()
	return ctx
}

func (c *statementCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// /home's pending memberships (the client's V2PendingMemberships, 6 invitations and 3 applications on 9 spaces) read
// every request face in ONE page statement per operation, however many requests and spaces, all its reads in one read
// scope, within the viewer budget.
func TestPendingMembershipsOnePageRead(t *testing.T) {
	// Serial: it measures a latency budget; wall time is gated outside -race runs.
	f := newInviteFixture(t)
	viewer, _ := inviteUser(t, f.pool, "Paula Pending")
	for i := range 9 {
		var space uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),$1,$2,$3::jsonb,(SELECT account_id FROM space WHERE id=$4),$5)`,
			fmt.Sprintf("pending-%d-%s", i, uuid.NewString()), fmt.Sprintf("Pending space %d", i), inviteSpaceFacts, f.space, f.admin).Scan(&space))
		if i < 6 {
			answer := f.do(t, f.admin, inviteMutation, map[string]any{"resource": space, "input": map[string]any{"actors": []uuid.UUID{viewer}}})
			require.Empty(t, answer.Errors, "%+v", answer.Errors)
			continue
		}
		_, err := f.pool.Exec(t.Context(), `SELECT create_membership_request(uuidv7(),$1,'membership_application',$2,NULL,ARRAY['member']::public.authz_credential_role[],
		 NULL,'[]'::jsonb,NULL,$2,now(),NULL,NULL)`, space, viewer)
		require.NoError(t, err)
	}
	counter := &statementCounter{names: map[string]int{}}
	f.tracer.delegate = counter
	answer := f.do(t, viewer, clientPendingMemberships, nil)
	f.tracer.delegate = nil
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var data struct {
		Viewer struct {
			PendingInvitations  []struct{ ID uuid.UUID }
			PendingApplications []struct{ ID uuid.UUID }
		}
	}
	require.NoError(t, json.Unmarshal(answer.Data, &data))
	require.Len(t, data.Viewer.PendingInvitations, 6)
	require.Len(t, data.Viewer.PendingApplications, 3)
	t.Logf("V2PendingMemberships sql=%d statements=%v", answer.Extensions.SQLQueries, counter.names)
	require.Equal(t, 1, counter.names["ReadSubtreePage"], "%v", counter.names)
	require.Equal(t, 1, counter.names["MembershipRequestRows"], "%v", counter.names)
	require.Equal(t, 6, answer.Extensions.SQLQueries)
	require.Equal(t, 2, answer.Extensions.SQLControls)
	testkit.AnalyzeBeforeBudget(t, f.pool)
	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for range testkit.BudgetWarmups + testkit.BudgetMeasurements {
		start := time.Now()
		answer := f.do(t, viewer, clientPendingMemberships, nil)
		elapsed := time.Since(start)
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		samples = append(samples, testkit.BudgetSample{SQLQueries: answer.Extensions.SQLQueries, SQLControls: answer.Extensions.SQLControls, Elapsed: elapsed})
	}
	testkit.AssertBudget(t, clientPendingMemberships, "V2PendingMemberships, 6 invitations and 3 applications", samples)
}
