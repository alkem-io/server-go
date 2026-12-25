package graphql_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

// firstVerification is the payload of the identity.email_verified.v1 fact of an address the person had not verified before.
var firstVerification = json.RawMessage(`{"became_verified":true}`)

// The standing and the flags a viewer reads on a space or an organization.
type eligibilityFlags struct {
	Node struct {
		Can        struct{ Join, Apply bool }
		Membership struct{ Status string }
	}
}

const spaceEligibility = `query($id:UUID!){node(id:$id){... on Space{can{join apply} membership{status}}}}`

// spaceFlagsOnly selects no membership status, so the flags read the standing themselves.
const spaceFlagsOnly = `query($id:UUID!){node(id:$id){... on Space{can{join apply}}}}`
const organizationEligibility = `query($id:UUID!){node(id:$id){... on Organization{can{join apply} membership{status}}}}`

func (f *inviteFixture) eligibility(t *testing.T, viewer, target uuid.UUID, document string) (flags eligibilityFlags, names map[string]int, sql int) {
	t.Helper()
	trace := &statementCounter{names: map[string]int{}}
	f.tracer.delegate = trace
	answer := f.do(t, viewer, document, map[string]any{"id": target})
	f.tracer.delegate = nil
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	require.NoError(t, json.Unmarshal(answer.Data, &flags))
	return flags, trace.names, answer.Extensions.SQLQueries
}

// A viewer who is a member of a space, or has an open application or a pending invitation on it, is offered neither
// join nor apply: the calls behind them refuse (server-go#285, the Quality Lead's ruling of 16 December 2026). A viewer with
// no standing keeps the flags its space's membership policy gives, on a subspace as on a top-level space.
func TestSpaceJoinAndApplyFollowTheViewersStandingOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	const apply = `mutation($actor:UUID!,$target:UUID!){apply(actor:$actor,target:$target,answers:[]){request{id}}}`
	invite := func(resource uuid.UUID, actor uuid.UUID) {
		answer := f.do(t, f.admin, inviteMutation, map[string]any{"resource": resource, "input": map[string]any{"actors": []uuid.UUID{actor}}})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
	}
	viewers := map[string]uuid.UUID{}
	for _, name := range []string{"member", "applicant", "invitee", "stranger"} {
		viewers[name], _ = inviteUser(t, f.pool, "Eligibility "+name)
	}
	sub := f.subspace(t)
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications","subspace_invites":true,"parent_rights_policy":"inherit"}`)
	membershipSpaceFacts(t, f, sub, `{"membership_policy":"applications","parent_rights_policy":"inherit"}`)

	f.grant(t, viewers["member"], f.space, "member")
	applied := f.do(t, viewers["applicant"], apply, map[string]any{"actor": viewers["applicant"], "target": f.space})
	require.Empty(t, applied.Errors, "%+v", applied.Errors)
	invite(f.space, viewers["invitee"])

	// the Space settings "applications": MEMBER, APPLIED and INVITED are offered neither action
	for name, want := range map[string]struct {
		status      string
		join, apply bool
	}{
		"member": {"MEMBER", false, false}, "applicant": {"APPLIED", false, false},
		"invitee": {"INVITED", false, false}, "stranger": {"NONE", false, true},
	} {
		flags, names, _ := f.eligibility(t, viewers[name], f.space, spaceEligibility)
		require.Equal(t, want.status, flags.Node.Membership.Status, name)
		require.Equal(t, want.join, flags.Node.Can.Join, "%s join", name)
		require.Equal(t, want.apply, flags.Node.Can.Apply, "%s apply", name)
		require.Equal(t, 1, names["ViewerOpenRequests"], "%s: the standing is the one read of the viewer's open requests", name)
		only, _, _ := f.eligibility(t, viewers[name], f.space, spaceFlagsOnly)
		require.Equal(t, want.join, only.Node.Can.Join, "%s join, flags only", name)
		require.Equal(t, want.apply, only.Node.Can.Apply, "%s apply, flags only", name)
	}

	// the Space settings "open"
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"open"}`)
	for name, want := range map[string]struct {
		status      string
		join, apply bool
	}{
		"member": {"MEMBER", false, false}, "invitee": {"INVITED", false, false}, "stranger": {"NONE", true, false},
	} {
		flags, _, _ := f.eligibility(t, viewers[name], f.space, spaceEligibility)
		require.Equal(t, want.status, flags.Node.Membership.Status, name)
		require.Equal(t, want.join, flags.Node.Can.Join, "%s join", name)
		require.Equal(t, want.apply, flags.Node.Can.Apply, "%s apply", name)
	}

	// the Space settings "invitations": nothing is offered to anyone
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"invitations"}`)
	flags, _, _ := f.eligibility(t, viewers["stranger"], f.space, spaceEligibility)
	require.False(t, flags.Node.Can.Join)
	require.False(t, flags.Node.Can.Apply)

	// the same on a subspace: a member of the parent is offered apply on it, once it has joined, applied or been invited it is not
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications","subspace_invites":true,"parent_rights_policy":"inherit"}`)
	for _, name := range []string{"applicant", "invitee", "stranger"} {
		f.grant(t, viewers[name], f.space, "member")
	}
	f.grant(t, viewers["member"], sub, "member")
	applied = f.do(t, viewers["applicant"], apply, map[string]any{"actor": viewers["applicant"], "target": sub})
	require.Empty(t, applied.Errors, "%+v", applied.Errors)
	invite(sub, viewers["invitee"])
	for name, want := range map[string]struct {
		status string
		apply  bool
	}{"member": {"MEMBER", false}, "applicant": {"APPLIED", false}, "invitee": {"INVITED", false}, "stranger": {"NONE", true}} {
		flags, names, _ := f.eligibility(t, viewers[name], sub, spaceEligibility)
		require.Equal(t, want.status, flags.Node.Membership.Status, "subspace %s", name)
		require.False(t, flags.Node.Can.Join, "subspace %s join", name)
		require.Equal(t, want.apply, flags.Node.Can.Apply, "subspace %s apply", name)
		require.Equal(t, 1, names["ViewerOpenRequests"], "subspace %s: the standing is the one read of the viewer's open requests", name)
		only, _, _ := f.eligibility(t, viewers[name], sub, spaceFlagsOnly)
		require.False(t, only.Node.Can.Join, "subspace %s join, flags only", name)
		require.Equal(t, want.apply, only.Node.Can.Apply, "subspace %s apply, flags only", name)
	}
}

// A face the viewer already stands on, which the point page read before its statement for the request it selects, is offered no
// join: its parent is not asked for the ancestor check, so the page costs the one early read. A viewer with no standing on the
// face asks the parent once, with the standing of the faces the early read did not cover.
func TestPointPageOfAMemberAsksNoAncestorCheckOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	sub := f.subspace(t)
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"open","parent_rights_policy":"inherit","subspace_invites":true}`)
	membershipSpaceFacts(t, f, sub, `{"membership_policy":"open","parent_rights_policy":"inherit"}`)
	member, _ := inviteUser(t, f.pool, "Point member")
	stranger, _ := inviteUser(t, f.pool, "Point stranger")
	f.grant(t, member, f.space, "member")
	f.grant(t, member, sub, "member")
	const document = `query($id:UUID!){node(id:$id){... on Space{id can{join apply} membership{status request{id state}}}}}`
	read := func(viewer uuid.UUID) (reads int, joinParents []uuid.UUID) {
		trace := &argTrace{name: "ViewerOpenRequests"}
		f.tracer.delegate = trace
		answer := f.do(t, viewer, document, map[string]any{"id": sub})
		f.tracer.delegate = nil
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		for _, args := range trace.args {
			joinParents = append(joinParents, args[7].([]uuid.UUID)...)
		}
		return len(trace.args), joinParents
	}
	read(member) // warm the handler
	reads, passed := read(member)
	require.Equal(t, 1, reads, "the early read is the only read of the standing")
	require.Empty(t, passed, "a member's parent is not asked for the ancestor check")
	reads, passed = read(stranger)
	require.Equal(t, 2, reads, "the early read, then the parent's check")
	require.Equal(t, []uuid.UUID{f.space}, passed)
}

// The subspace join check is one statement, with its evaluator call, wherever the flag is read (server-go#355): the
// ancestor check reads the missing ancestors and their JOIN verdicts together, for the join flag on a subspace page, the
// join preview and joinSpace alike. A page that already read the viewer's standing for membership { status } takes it
// from there, so the flags add no read of it.
func TestSubspaceJoinCheckIsOneStatementOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	sub := f.subspace(t)
	actor, _ := inviteUser(t, f.pool, "Eligibility joiner")
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"open","parent_rights_policy":"inherit","subspace_invites":true}`)
	membershipSpaceFacts(t, f, sub, `{"membership_policy":"open","parent_rights_policy":"inherit"}`)
	const without = `query($id:UUID!){node(id:$id){... on Space{id about{displayName}}}}`
	const with = `query($id:UUID!){node(id:$id){... on Space{id about{displayName} can{join apply}}}}`
	const withStatus = `query($id:UUID!){node(id:$id){... on Space{id about{displayName} can{join apply} membership{status}}}}`
	f.eligibility(t, actor, sub, without) // warm the handler
	_, _, plain := f.eligibility(t, actor, sub, without)
	flags, names, flagged := f.eligibility(t, actor, sub, with)
	require.True(t, flags.Node.Can.Join, "the actor holds no role on the parent and may join through it")
	require.Zero(t, names["MembershipJoinAncestors"], "the ancestor check rides in the standing statement")
	require.Equal(t, 1, names["ViewerOpenRequests"], "the standing and the ancestor check with its JOIN verdicts are one statement")
	require.Equal(t, plain+1, flagged, "the flags add that one statement")
	_, shared, _ := f.eligibility(t, actor, sub, withStatus)
	require.Equal(t, 1, shared["ViewerOpenRequests"], "the page's standing serves membership { status } and the flags")
	// the two shapes of the one statement: a document that asks the join flags passes the parents of its subspaces, so the ancestor check
	// rides with the standing; one that asks only the status or the request passes none, and the statement is the standing read alone
	parents := func(document string) (statements int, passed []uuid.UUID) {
		trace := &argTrace{name: "ViewerOpenRequests"}
		f.tracer.delegate = trace
		answer := f.do(t, actor, document, map[string]any{"id": sub})
		f.tracer.delegate = nil
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		for _, args := range trace.args {
			passed = append(passed, args[7].([]uuid.UUID)...)
		}
		return len(trace.args), passed
	}
	const statusOnly = `query($id:UUID!){node(id:$id){... on Space{id membership{status request{id}}}}}`
	statements, passed := parents(statusOnly)
	require.Equal(t, 1, statements, "a status or request alone is the standing read")
	require.Empty(t, passed, "and passes no parent: the statement returns no ancestor rows")
	statements, passed = parents(with)
	require.Equal(t, 1, statements)
	require.Equal(t, []uuid.UUID{f.space}, passed, "the flags pass the subspace's parent to the same statement")
	const withParent = `query($id:UUID!){node(id:$id){... on Space{id can{join apply} membership{status} parent{id can{join apply} membership{status}}}}}`
	_, shared, _ = f.eligibility(t, actor, sub, withParent)
	require.Equal(t, 1, shared["ViewerOpenRequests"], "the page's standing serves the space, its parent and the flags of both")

	const join = `mutation($actor:UUID!,$space:UUID!){joinSpace(actor:$actor,space:$space){node{id}}}`
	trace := &statementCounter{names: map[string]int{}}
	f.tracer.delegate = trace
	joined := f.do(t, actor, join, map[string]any{"actor": actor, "space": sub})
	f.tracer.delegate = nil
	require.Empty(t, joined.Errors, "%+v", joined.Errors)
	require.Equal(t, 1, trace.names["ViewerOpenRequests"], "joinSpace runs the ancestor check once, the one statement the page flags read it with")
	require.Zero(t, trace.names["MembershipJoinAncestors"], "the statement exists once")
	require.Equal(t, []string{"member"}, f.roles(t, actor)[:1], "the join also placed the actor on the parent")
}

// The client's join-preview document selects the status, the request and the preview next to the flags. The page reads the
// viewer's standing once for the flags, and the status, the request and the preview take it from there: they agree with the
// flags for a member, an applicant, an invitee and a viewer with no standing, each with one read. A page that selects
// neither the flags nor the membership reads none.
func TestJoinPreviewDocumentReadsTheStandingOnceOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications"}`)
	const apply = `mutation($actor:UUID!,$target:UUID!){apply(actor:$actor,target:$target,answers:[]){request{id}}}`
	// with and without the flags: a face's status and request take the same one read of the standing either way
	documents := map[string]string{
		"with the flags":          `query($id:UUID!){node(id:$id){... on Space{can{read apply join} membership{status request{id} wouldJoin{displayName}}}}}`,
		"status and preview only": `query($id:UUID!){node(id:$id){... on Space{membership{status request{id} wouldJoin{displayName}}}}}`,
	}
	viewers := map[string]uuid.UUID{}
	for _, name := range []string{"member", "applicant", "invitee", "stranger"} {
		viewers[name], _ = inviteUser(t, f.pool, "Preview "+name)
	}
	f.grant(t, viewers["member"], f.space, "member")
	applied := f.do(t, viewers["applicant"], apply, map[string]any{"actor": viewers["applicant"], "target": f.space})
	require.Empty(t, applied.Errors, "%+v", applied.Errors)
	invited := f.do(t, f.admin, inviteMutation, map[string]any{"resource": f.space, "input": map[string]any{"actors": []uuid.UUID{viewers["invitee"]}}})
	require.Empty(t, invited.Errors, "%+v", invited.Errors)
	f.do(t, viewers["stranger"], documents["with the flags"], map[string]any{"id": f.space}) // warm the handler
	_, untouched, _ := f.eligibility(t, viewers["member"], f.space, `query($id:UUID!){node(id:$id){... on Space{id about{displayName}}}}`)
	require.Zero(t, untouched["ViewerOpenRequests"], "a page that selects neither the flags nor the membership reads no standing")
	for label, document := range documents {
		for name, want := range map[string]struct {
			status       string
			apply        bool
			hasRequestID bool
		}{
			"member": {"MEMBER", false, false}, "applicant": {"APPLIED", false, true},
			"invitee": {"INVITED", false, true}, "stranger": {"NONE", true, false},
		} {
			trace := &statementCounter{names: map[string]int{}}
			f.tracer.delegate = trace
			answer := f.do(t, viewers[name], document, map[string]any{"id": f.space})
			f.tracer.delegate = nil
			require.Empty(t, answer.Errors, "%s, %s: %+v", label, name, answer.Errors)
			var result struct {
				Node struct {
					Can        *struct{ Read, Apply, Join bool }
					Membership struct {
						Status  string
						Request *struct{ ID uuid.UUID }
					}
				}
			}
			require.NoError(t, json.Unmarshal(answer.Data, &result))
			require.Equal(t, want.status, result.Node.Membership.Status, "%s, %s", label, name)
			if strings.Contains(document, "can{") {
				require.NotNil(t, result.Node.Can, "%s, %s: the selected flags are served", label, name)
				require.Equal(t, want.apply, result.Node.Can.Apply, "%s, %s apply", label, name)
				require.False(t, result.Node.Can.Join, "%s, %s join", label, name)
			}
			require.Equal(t, want.hasRequestID, result.Node.Membership.Request != nil, "%s, %s request", label, name)
			require.Equal(t, 1, trace.names["ViewerOpenRequests"], "%s, %s: %v", label, name, trace.names)
		}
	}
}

// An associate of an organization is offered neither join nor apply on it, and neither is an applicant or an invitee
// (server-go#240, feature 062 US4-AS6); a viewer with no standing is offered both, as before.
func TestOrganizationJoinAndApplyFollowTheViewersStandingOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	org := f.domainOrganization(t, "Eligibility organization")
	var err error
	viewers := map[string]uuid.UUID{}
	for _, name := range []string{"joiner", "associate", "applicant", "invitee"} {
		viewers[name], _ = inviteUser(t, f.pool, "Eligibility "+name)
		_, err = f.pool.Exec(t.Context(), `UPDATE "user" SET email=$2,email_verified=true WHERE id=$1`, viewers[name], name+"@example.test")
		require.NoError(t, err)
	}
	read := func(name string) eligibilityFlags {
		flags, _, _ := f.eligibility(t, viewers[name], org, organizationEligibility)
		return flags
	}
	before := read("joiner")
	require.True(t, before.Node.Can.Join)
	require.True(t, before.Node.Can.Apply)
	require.Equal(t, "NONE", before.Node.Membership.Status)

	const join = `mutation($actor:UUID!,$org:UUID!){joinOrganization(actor:$actor,organization:$org){node{id}}}`
	joined := f.do(t, viewers["joiner"], join, map[string]any{"actor": viewers["joiner"], "org": org})
	require.Empty(t, joined.Errors, "%+v", joined.Errors)
	f.grant(t, viewers["associate"], org, "associate")
	const apply = `mutation($actor:UUID!,$org:UUID!){apply(actor:$actor,target:$org,answers:[]){request{id}}}`
	applied := f.do(t, viewers["applicant"], apply, map[string]any{"actor": viewers["applicant"], "org": org, "target": org})
	require.Empty(t, applied.Errors, "%+v", applied.Errors)
	invited := f.do(t, f.admin, inviteMutation, map[string]any{"resource": org, "input": map[string]any{"actors": []uuid.UUID{viewers["invitee"]}}})
	require.Empty(t, invited.Errors, "%+v", invited.Errors)

	for name, status := range map[string]string{"joiner": "MEMBER", "associate": "MEMBER", "applicant": "APPLIED", "invitee": "INVITED"} {
		flags := read(name)
		require.Equal(t, status, flags.Node.Membership.Status, name)
		require.False(t, flags.Node.Can.Join, "%s join", name)
		require.False(t, flags.Node.Can.Apply, "%s apply", name)
	}
}

// A list of organizations whose flags and status are both selected reads the viewer's standing once, and each face's
// status and flags agree: an associate is MEMBER, an applicant APPLIED and an invitee INVITED, none offered either action,
// and a viewer with no standing NONE and offered apply.
func TestOrganizationListReadsTheStandingOnceOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	org := f.domainOrganization(t, "Listed organization")
	another := inviteOrganization(t, f.pool, f.admin, "Another listed organization")
	viewers := map[string]uuid.UUID{}
	for _, name := range []string{"associate", "applicant", "invitee", "stranger"} {
		viewers[name], _ = inviteUser(t, f.pool, "Listed organization "+name)
	}
	f.grant(t, viewers["associate"], org, "associate")
	const apply = `mutation($actor:UUID!,$org:UUID!){apply(actor:$actor,target:$org,answers:[]){request{id}}}`
	applied := f.do(t, viewers["applicant"], apply, map[string]any{"actor": viewers["applicant"], "org": org})
	require.Empty(t, applied.Errors, "%+v", applied.Errors)
	invited := f.do(t, f.admin, inviteMutation, map[string]any{"resource": org, "input": map[string]any{"actors": []uuid.UUID{viewers["invitee"]}}})
	require.Empty(t, invited.Errors, "%+v", invited.Errors)
	services := &app.Services{ActorDirectory: &app.ActorDirectory{Repo: f.store, Reader: f.store}}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: services}, Directives: resolver.Directives()}), true, false)
	const list = `query($ids:[UUID!]!){actors(filter:{ids:$ids}){edges{node{id ... on Organization{can{join apply} membership{status}}}}}}`
	ids := map[string]any{"ids": []uuid.UUID{org, another}}
	f.do(t, viewers["stranger"], list, ids) // warm the handler
	for name, want := range map[string]struct {
		status string
		apply  bool
	}{"associate": {"MEMBER", false}, "applicant": {"APPLIED", false}, "invitee": {"INVITED", false}, "stranger": {"NONE", true}} {
		trace := &statementCounter{names: map[string]int{}}
		f.tracer.delegate = trace
		answer := f.do(t, viewers[name], list, ids)
		f.tracer.delegate = nil
		require.Empty(t, answer.Errors, "%s: %+v", name, answer.Errors)
		require.Equal(t, 1, trace.names["ViewerOpenRequests"], "%s: %v", name, trace.names)
		var faces struct {
			Actors struct {
				Edges []struct {
					Node struct {
						ID         uuid.UUID
						Can        struct{ Join, Apply bool }
						Membership struct{ Status string }
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal(answer.Data, &faces))
		var found bool
		for _, edge := range faces.Actors.Edges {
			if edge.Node.ID != org {
				continue
			}
			found = true
			require.Equal(t, want.status, edge.Node.Membership.Status, name)
			require.False(t, edge.Node.Can.Join, "%s join", name) // no verified address on the domain
			require.Equal(t, want.apply, edge.Node.Can.Apply, "%s apply", name)
		}
		require.True(t, found, name)
	}
}

// A URL that resolves to an organization serves the flags as node(id) does: an associate, an applicant and an invitee are
// offered neither action, and a viewer with a verified address on its domain is offered join, whether or not membership is
// selected beside the flags.
func TestResolvedOrganizationFlagsFollowTheViewersStandingOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	org := f.domainOrganization(t, "Resolved organization")
	viewers := map[string]uuid.UUID{}
	for _, name := range []string{"associate", "applicant", "invitee", "stranger"} {
		viewers[name], _ = inviteUser(t, f.pool, "Resolved organization "+name)
		f.setAddress(t, viewers[name], name+"@example.test", true)
	}
	f.grant(t, viewers["associate"], org, "associate")
	applied := f.do(t, viewers["applicant"], `mutation($actor:UUID!,$org:UUID!){apply(actor:$actor,target:$org,answers:[]){request{id}}}`, map[string]any{"actor": viewers["applicant"], "org": org})
	require.Empty(t, applied.Errors, "%+v", applied.Errors)
	invited := f.do(t, f.admin, inviteMutation, map[string]any{"resource": org, "input": map[string]any{"actors": []uuid.UUID{viewers["invitee"]}}})
	require.Empty(t, invited.Errors, "%+v", invited.Errors)
	var located struct{ Node struct{ URL string } }
	require.NoError(t, json.Unmarshal(f.do(t, f.admin, `query($id:UUID!){node(id:$id){... on Organization{url}}}`, map[string]any{"id": org}).Data, &located))
	require.NotEmpty(t, located.Node.URL)
	type flags struct{ Join, Apply bool }
	for name, viewer := range viewers {
		var own struct {
			Node struct{ Can *flags }
		}
		require.NoError(t, json.Unmarshal(f.do(t, viewer, `query($id:UUID!){node(id:$id){... on Organization{can{join apply}}}}`, map[string]any{"id": org}).Data, &own))
		require.NotNil(t, own.Node.Can, name)
		for label, document := range map[string]string{
			"flags alone":          `query($url:String!){resolve(url:$url){node{... on Organization{can{join apply}}}}}`,
			"flags and membership": `query($url:String!){resolve(url:$url){node{... on Organization{can{join apply} membership{status}}}}}`,
		} {
			answer := f.do(t, viewer, document, map[string]any{"url": located.Node.URL})
			require.Empty(t, answer.Errors, "%s %s: %+v", name, label, answer.Errors)
			var resolved struct {
				Resolve struct{ Node *struct{ Can *flags } }
			}
			require.NoError(t, json.Unmarshal(answer.Data, &resolved))
			require.NotNil(t, resolved.Resolve.Node, "%s %s: the URL resolves to the organization", name, label)
			require.NotNil(t, resolved.Resolve.Node.Can, "%s %s: the selected flags are served", name, label)
			require.Equal(t, *own.Node.Can, *resolved.Resolve.Node.Can, "%s %s: flags follow node(id)", name, label)
		}
		if name == "stranger" {
			require.True(t, own.Node.Can.Join, "a viewer with a verified address on the domain may join")
		} else {
			require.Equal(t, flags{}, *own.Node.Can, "%s is offered neither action", name)
		}
	}
}

// The requests that the faces of a list carry are loaded as one batch, however many faces select their request and their
// joining preview, and for each of the two resolvers: a list of invited spaces reads the request rows and the previews once.
func TestRequestViewsOfAListAreOneBatchOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	viewer, _ := inviteUser(t, f.pool, "Views viewer")
	for range 3 {
		sub := f.subspace(t)
		membershipSpaceFacts(t, f, sub, `{"membership_policy":"open","parent_rights_policy":"inherit"}`)
		invited := f.do(t, f.admin, inviteMutation, map[string]any{"resource": sub, "input": map[string]any{"actors": []uuid.UUID{viewer}}})
		require.Empty(t, invited.Errors, "%+v", invited.Errors)
	}
	const list = `query($id:UUID!){subtree(root:$id,maxDepth:1,types:["space"],first:50){edges{node{id ... on Space{membership{status request{id state} wouldJoin{displayName}}}}}}}`
	f.do(t, viewer, list, map[string]any{"id": f.space}) // warm the handler
	trace := &statementCounter{names: map[string]int{}}
	f.tracer.delegate = trace
	answer := f.do(t, viewer, list, map[string]any{"id": f.space})
	f.tracer.delegate = nil
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var result struct {
		Subtree struct {
			Edges []struct {
				Node struct {
					Membership *struct {
						Status    string
						Request   *struct{ ID uuid.UUID }
						WouldJoin []struct{ DisplayName string }
					}
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal(answer.Data, &result))
	require.Len(t, result.Subtree.Edges, 3)
	for _, edge := range result.Subtree.Edges {
		require.NotNil(t, edge.Node.Membership)
		require.Equal(t, "INVITED", edge.Node.Membership.Status)
		require.NotNil(t, edge.Node.Membership.Request, "each invited space names its request")
		require.NotEmpty(t, edge.Node.Membership.WouldJoin, "and previews what accepting it joins")
	}
	require.Equal(t, 1, trace.names["ViewerOpenRequests"], "%v", trace.names)
	require.Equal(t, 1, trace.names["MembershipRequestRows"], "the faces' requests are one batch: %v", trace.names)
	require.Equal(t, 1, trace.names["MembershipJoiningSpaces"], "and so are their previews: %v", trace.names)
}

// argTrace records the arguments of the statements it names.
type argTrace struct {
	mu   sync.Mutex
	name string
	args [][]any
}

func (a *argTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if pgscope.StatementName(data.SQL) == a.name {
		a.mu.Lock()
		a.args = append(a.args, append([]any(nil), data.Args...))
		a.mu.Unlock()
	}
	return ctx
}

func (a *argTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// The views of the requests that a page's faces carry are one batch, read when a request or a joining preview is asked, and keyed by
// the requests the space faces the page resolved carry: a parent that asks only its status is keyed beside a space that asks the
// preview, and a document that asks no request or preview reads no view.
func TestRequestViewsAreOneBatchOfTheRequestsTheFacesCarryOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	sub := f.subspace(t)
	viewer, _ := inviteUser(t, f.pool, "Keyed viewer")
	for _, resource := range []uuid.UUID{f.space, sub} {
		invited := f.do(t, f.admin, inviteMutation, map[string]any{"resource": resource, "input": map[string]any{"actors": []uuid.UUID{viewer}}})
		require.Empty(t, invited.Errors, "%+v", invited.Errors)
	}
	keyed := func(document string) int {
		trace := &argTrace{name: "MembershipRequestRows"}
		f.tracer.delegate = trace
		answer := f.do(t, viewer, document, map[string]any{"id": sub})
		f.tracer.delegate = nil
		require.Empty(t, answer.Errors, "%s: %+v", document, answer.Errors)
		var ids int
		for _, args := range trace.args {
			for _, arg := range args {
				if list, ok := arg.([]uuid.UUID); ok {
					ids += len(list)
				}
			}
		}
		return ids
	}
	const preview = `query($id:UUID!){node(id:$id){... on Space{membership{wouldJoin{displayName}}`
	f.do(t, viewer, preview+`}}}`, map[string]any{"id": sub}) // warm the handler
	require.Equal(t, 1, keyed(preview+`}}}`), "the space asks its preview")
	require.Equal(t, 2, keyed(preview+` parent{membership{status}}}}}`), "the parent carries its standing, so its request is in the batch")
	require.Equal(t, 2, keyed(preview+` parent{membership{status request{id}}}}}}`), "a parent that asks its request is in the same batch")
	require.Zero(t, keyed(`query($id:UUID!){node(id:$id){... on Space{membership{status} parent{membership{status}}}}}`), "a status asks no request")
}

// domainOrganization is an organization administered by f.admin that lets people on EXAMPLE.test join by domain and
// accepts applications.
func (f *inviteFixture) domainOrganization(t *testing.T, name string) uuid.UUID {
	t.Helper()
	org := inviteOrganization(t, f.pool, f.admin, name)
	_, err := f.pool.Exec(t.Context(), `UPDATE organization SET domain='EXAMPLE.test',verification_state='verification_pending' WHERE id=$1`, org)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `UPDATE organization SET verification_state='manually_verified' WHERE id=$1`, org)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
	  SELECT $1,id,'{"allow_domain_join":true,"allow_applications":true}'::jsonb,$2 FROM attribute_type
	  WHERE namespace='core' AND name='org_settings' ON CONFLICT(entity_id,attribute_type_id) DO UPDATE SET value=excluded.value`, org, f.admin)
	require.NoError(t, err)
	return org
}

func (f *inviteFixture) setAddress(t *testing.T, actor uuid.UUID, email string, verified bool) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), `UPDATE "user" SET email=$2,email_verified=$3 WHERE id=$1`, actor, email, verified)
	require.NoError(t, err)
}

func (f *inviteFixture) associate(t *testing.T, actor, org uuid.UUID) bool {
	t.Helper()
	var held bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='associate')`, actor, org).Scan(&held))
	return held
}

func (f *inviteFixture) rolesOn(t *testing.T, actor, resource uuid.UUID) []string {
	t.Helper()
	var roles []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT COALESCE(array_agg(role::text ORDER BY role::text),'{}') FROM credential WHERE actor_id=$1 AND resource_id=$2`,
		actor, resource).Scan(&roles))
	return roles
}

func (f *inviteFixture) openInvitations(t *testing.T, actor, resource uuid.UUID) (n int) {
	t.Helper()
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM membership_request r JOIN entity e USING(id)
	 WHERE e.parent_id=$1 AND r.actor_id=$2 AND r.kind='membership_invitation' AND r.state IN ('invited','accepting')`, resource, actor).Scan(&n))
	return n
}

// Domain auto-join runs once for a person: at registration and when the address first becomes verified. Verifying
// another address on the domain later does not add back a person who left the organization or was removed from it
// (server-go#352; legacy ran the rule at registration only, registration.service.ts:96-113 and :178-240).
func TestDomainAutoJoinDoesNotReAddAPersonWhoLeftOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	org := f.domainOrganization(t, "Auto-join organization")
	consumer := consumers.Core(t.Context(), t, f.store)[app.InvitationClaimHandlerName]
	verified := func(actor uuid.UUID, becameVerified bool) {
		t.Helper()
		payload := json.RawMessage(`{"became_verified":false}`)
		if becameVerified {
			payload = firstVerification
		}
		require.NoError(t, consumer.Handle(t.Context(), app.OutboxMessage{Kind: "identity.email_verified.v1", AggregateID: actor, Payload: payload}))
	}
	const leave = `mutation($resource:UUID!){leave(resource:$resource){node{id}}}`
	const remove = `mutation($resource:UUID!,$actor:UUID!){setRoles(resource:$resource,actor:$actor,roles:[]){node{id}}}`

	for _, how := range []string{"left", "removed"} {
		person, _ := inviteUser(t, f.pool, "Auto-join "+how)
		f.setAddress(t, person, how+"@example.test", false)
		require.NoError(t, consumer.Handle(t.Context(), app.OutboxMessage{Kind: "identity.registered.v1", AggregateID: person}))
		require.False(t, f.associate(t, person, org), "an unverified address joins nothing")

		f.setAddress(t, person, how+"@example.test", true)
		verified(person, true)
		require.True(t, f.associate(t, person, org), "the first verification joins the organization")

		if how == "left" {
			answer := f.do(t, person, leave, map[string]any{"resource": org})
			require.Empty(t, answer.Errors, "%+v", answer.Errors)
		} else {
			answer := f.do(t, f.admin, remove, map[string]any{"resource": org, "actor": person})
			require.Empty(t, answer.Errors, "%+v", answer.Errors)
		}
		require.False(t, f.associate(t, person, org), how)

		f.setAddress(t, person, how+".smith@example.test", true)
		verified(person, false)
		require.False(t, f.associate(t, person, org), "a person who %s is not added back by another verified address", how)
	}
}

// An address on the organization's own domain that was invited, registers: the domain rule joins the person whatever the
// invitation (the product ruling of 17 December 2026: the invitation decides the role, not whether the rule joins), which
// leaves an invitation to the entry role nothing to decide, as for any invitation to a member (server-go#396; legacy
// refused one, role.set.service.ts:1948-1954), so none stays open. An invitation that also names a role beyond the entry
// role still waits for the person's answer, and declining it leaves the person where the rule put them. An organization
// without the domain rule still converts the invitation and waits for the answer.
func TestInvitedAddressOnTheOrganizationsDomainIsJoinedWithoutAnOpenInvitationOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	domainOrg := f.domainOrganization(t, "Invited domain organization")
	plainOrg := inviteOrganization(t, f.pool, f.admin, "Invited plain organization")
	consumer := consumers.Core(t.Context(), t, f.store)[app.InvitationClaimHandlerName]
	email := uuid.NewString() + "@example.test"
	const invite = `mutation($resource:UUID!,$input:InviteInput!){invite(resource:$resource,input:$input){outcome request{id}}}`
	sources := map[uuid.UUID]uuid.UUID{}
	for _, org := range []uuid.UUID{domainOrg, plainOrg} {
		answer := f.do(t, f.admin, invite, map[string]any{"resource": org, "input": map[string]any{"emails": []string{email}}})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		var sent struct{ Invite []inviteOutcome }
		require.NoError(t, json.Unmarshal(answer.Data, &sent))
		require.Equal(t, "SENT", sent.Invite[0].Outcome)
		sources[org] = sent.Invite[0].Request.ID
	}

	person, _ := inviteUser(t, f.pool, "Invited on the domain")
	f.setAddress(t, person, email, true)
	require.NoError(t, consumer.Handle(t.Context(), app.OutboxMessage{Kind: "identity.registered.v1", AggregateID: person}))

	require.True(t, f.associate(t, person, domainOrg), "the domain rule joined the invited address")
	require.Zero(t, f.openInvitations(t, person, domainOrg), "nothing is left to answer, so declining cannot leave the person inside")
	require.False(t, f.associate(t, person, plainOrg))
	require.Equal(t, 1, f.openInvitations(t, person, plainOrg), "an organization without the domain rule still waits for the answer")
	for org, source := range sources {
		var state string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT state FROM membership_request WHERE id=$1`, source).Scan(&state))
		require.Equal(t, "archived", state, "the e-mail invitation to %s is claimed", org)
	}

	// invited as an admin: joined by the rule, and the role is the invitation's to give or to leave
	const accepted, declined = "accepted", "declined"
	for answer, want := range map[string][]string{accepted: {"admin", "associate"}, declined: {"associate"}} {
		elevated := uuid.NewString() + "@example.test"
		invited := f.do(t, f.admin, invite, map[string]any{"resource": domainOrg, "input": map[string]any{"emails": []string{elevated}, "roles": []string{"admin"}}})
		require.Empty(t, invited.Errors, "%+v", invited.Errors)
		promoted, _ := inviteUser(t, f.pool, "Invited as admin on the domain, "+answer)
		f.setAddress(t, promoted, elevated, true)
		require.NoError(t, consumer.Handle(t.Context(), app.OutboxMessage{Kind: "identity.registered.v1", AggregateID: promoted}))
		require.Equal(t, []string{"associate"}, f.rolesOn(t, promoted, domainOrg), "the rule joined the person; the role waits for the answer")
		var request uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT r.id FROM membership_request r JOIN entity e USING(id)
		 WHERE e.parent_id=$1 AND r.actor_id=$2 AND r.kind='membership_invitation' AND r.state='invited'`, domainOrg, promoted).Scan(&request))
		event, state := "ACCEPT", "ACCEPTED"
		if answer == declined {
			event, state = "REJECT", "REJECTED"
		}
		require.Equal(t, state, f.respond(t, promoted, request, event).RespondToRequest.Request.State)
		require.Equal(t, want, f.rolesOn(t, promoted, domainOrg), answer)
		standing, _, _ := f.eligibility(t, promoted, domainOrg, organizationEligibility)
		require.Equal(t, "MEMBER", standing.Node.Membership.Status, answer)
		require.False(t, standing.Node.Can.Join, answer)
		require.False(t, standing.Node.Can.Apply, answer)
	}
}

// deletePreflight answers allowed for a membership request only where an operation exists that removes it in its
// current state: its lifecycle's CANCEL edge, judged by the privilege that edge declares (server-go#217). An invitation
// that was accepted, rejected or archived, which respondToRequest(CANCEL) refuses, is not allowed even to the organization
// admin who holds the raw DELETE privilege on it.
func TestDeletePreflightFollowsTheRequestsCancelTransitionOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	org := f.domainOrganization(t, "Preflight organization")
	const preflight = `query($id:UUID!){deletePreflight(id:$id){allowed}}`
	const apply = `mutation($actor:UUID!,$target:UUID!){apply(actor:$actor,target:$target,answers:[]){request{id}}}`
	invitation := func(name string) (actor, request uuid.UUID) {
		actor, _ = inviteUser(t, f.pool, "Preflight "+name)
		answer := f.do(t, f.admin, inviteMutation, map[string]any{"resource": org, "input": map[string]any{"actors": []uuid.UUID{actor}}})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		var sent struct{ Invite []inviteOutcome }
		require.NoError(t, json.Unmarshal(answer.Data, &sent))
		require.Equal(t, "SENT", sent.Invite[0].Outcome)
		return actor, sent.Invite[0].Request.ID
	}
	allowed := func(viewer, request uuid.UUID) bool {
		t.Helper()
		answer := f.do(t, viewer, preflight, map[string]any{"id": request})
		require.Empty(t, answer.Errors, "%+v", answer.Errors)
		var result struct{ DeletePreflight struct{ Allowed bool } }
		require.NoError(t, json.Unmarshal(answer.Data, &result))
		return result.DeletePreflight.Allowed
	}
	// the preflight and the operation it names agree: cancel succeeds exactly where the preflight allowed it
	agrees := func(request uuid.UUID, want bool, state string) {
		t.Helper()
		require.Equal(t, want, allowed(f.admin, request), state)
		answer := f.do(t, f.admin, respondMutation, map[string]any{"id": request, "event": "CANCEL"})
		if want {
			require.Empty(t, answer.Errors, "%s: %+v", state, answer.Errors)
		} else {
			require.NotEmpty(t, answer.Errors, state)
		}
	}

	_, invited := invitation("invited")
	agrees(invited, true, "invited")
	acceptor, request := invitation("acceptor")
	f.respond(t, acceptor, request, "ACCEPT")
	agrees(request, false, "accepted")
	rejector, request := invitation("rejector")
	f.respond(t, rejector, request, "REJECT")
	agrees(request, false, "rejected")
	f.respond(t, f.admin, request, "ARCHIVE")
	agrees(request, false, "archived")
	applicant, _ := inviteUser(t, f.pool, "Preflight applicant")
	f.setAddress(t, applicant, "applicant@example.invalid", true)
	application := f.do(t, applicant, apply, map[string]any{"actor": applicant, "target": org})
	require.Empty(t, application.Errors, "%+v", application.Errors)
	var applied struct {
		Apply struct{ Request struct{ ID uuid.UUID } }
	}
	require.NoError(t, json.Unmarshal(application.Data, &applied))
	agrees(applied.Apply.Request.ID, true, "application")

	// a viewer who cannot read the request is told nothing about it
	stranger, _ := inviteUser(t, f.pool, "Preflight stranger")
	_, open := invitation("stranger's target")
	denied := f.do(t, stranger, preflight, map[string]any{"id": open})
	require.NotEmpty(t, denied.Errors)
	require.True(t, allowed(f.admin, open))
}

// A list of spaces whose flags and status are both selected reads the viewer's standing once, and each face's status and
// flags agree: the member of a subspace is MEMBER and offered neither action, an applicant APPLIED, a viewer with no
// standing NONE and offered apply.
func TestListedSpacesReadTheStandingOnceOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	const apply = `mutation($actor:UUID!,$target:UUID!){apply(actor:$actor,target:$target,answers:[]){request{id}}}`
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications","parent_rights_policy":"inherit","subspace_invites":true,"allow_subspaces":true}`)
	listed := f.subspace(t)
	membershipSpaceFacts(t, f, listed, `{"membership_policy":"applications","parent_rights_policy":"inherit"}`)
	viewers := map[string]uuid.UUID{}
	for _, name := range []string{"member", "applicant", "stranger"} {
		viewers[name], _ = inviteUser(t, f.pool, "Listed "+name)
		f.grant(t, viewers[name], f.space, "member")
	}
	f.grant(t, viewers["member"], listed, "member")
	applied := f.do(t, viewers["applicant"], apply, map[string]any{"actor": viewers["applicant"], "target": listed})
	require.Empty(t, applied.Errors, "%+v", applied.Errors)
	const list = `query($id:UUID!){subtree(root:$id,maxDepth:1,types:["space"],first:50){edges{node{id ... on Space{can{join apply} membership{status request{id}}}}}}}`
	f.do(t, viewers["stranger"], list, map[string]any{"id": f.space}) // warm the handler
	for name, want := range map[string]struct {
		status       string
		apply        bool
		hasRequestID bool
	}{"member": {"MEMBER", false, false}, "applicant": {"APPLIED", false, true}, "stranger": {"NONE", true, false}} {
		trace := &statementCounter{names: map[string]int{}}
		f.tracer.delegate = trace
		answer := f.do(t, viewers[name], list, map[string]any{"id": f.space})
		f.tracer.delegate = nil
		require.Empty(t, answer.Errors, "%s: %+v", name, answer.Errors)
		var result struct {
			Subtree struct {
				Edges []struct {
					Node struct {
						ID         uuid.UUID
						Can        *struct{ Join, Apply bool }
						Membership *struct {
							Status  string
							Request *struct{ ID uuid.UUID }
						}
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal(answer.Data, &result))
		var found bool
		for _, edge := range result.Subtree.Edges {
			if edge.Node.ID != listed {
				continue
			}
			found = true
			require.NotNil(t, edge.Node.Membership, name)
			require.Equal(t, want.status, edge.Node.Membership.Status, name)
			require.Equal(t, want.apply, edge.Node.Can.Apply, "%s apply", name)
			require.False(t, edge.Node.Can.Join, "%s join", name)
			require.Equal(t, want.hasRequestID, edge.Node.Membership.Request != nil, "%s request", name)
		}
		require.True(t, found, name)
		require.Equal(t, 1, trace.names["ViewerOpenRequests"], "%s: %v", name, trace.names)
	}
}

// Space.subspaces' children are faced into the document after the page's own read, like late rows; a child's flags,
// membership status and request still follow the viewer's standing, and the standing is the one read of the viewer's
// open requests wherever the children are read.
func TestSubspacesReadTheViewersStandingOnceOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	const apply = `mutation($actor:UUID!,$target:UUID!){apply(actor:$actor,target:$target,answers:[]){request{id}}}`
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications","parent_rights_policy":"inherit","subspace_invites":true,"allow_subspaces":true}`)
	child := f.subspace(t)
	membershipSpaceFacts(t, f, child, `{"membership_policy":"applications","parent_rights_policy":"inherit"}`)
	viewers := map[string]uuid.UUID{}
	for _, name := range []string{"member", "applicant", "stranger"} {
		viewers[name], _ = inviteUser(t, f.pool, "Subspaces "+name)
		f.grant(t, viewers[name], f.space, "member")
	}
	f.grant(t, viewers["member"], child, "member")
	applied := f.do(t, viewers["applicant"], apply, map[string]any{"actor": viewers["applicant"], "target": child})
	require.Empty(t, applied.Errors, "%+v", applied.Errors)
	const children = `query($id:UUID!){node(id:$id){... on Space{subspaces{id can{join apply} membership{status request{id}}}}}}`
	f.do(t, viewers["stranger"], children, map[string]any{"id": f.space}) // warm the handler
	for name, want := range map[string]struct {
		status       string
		apply        bool
		hasRequestID bool
	}{"member": {"MEMBER", false, false}, "applicant": {"APPLIED", false, true}, "stranger": {"NONE", true, false}} {
		trace := &statementCounter{names: map[string]int{}}
		f.tracer.delegate = trace
		answer := f.do(t, viewers[name], children, map[string]any{"id": f.space})
		f.tracer.delegate = nil
		require.Empty(t, answer.Errors, "%s: %+v", name, answer.Errors)
		var result struct {
			Node struct {
				Subspaces []struct {
					ID         uuid.UUID
					Can        *struct{ Join, Apply bool }
					Membership *struct {
						Status  string
						Request *struct{ ID uuid.UUID }
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal(answer.Data, &result))
		require.Len(t, result.Node.Subspaces, 1, name)
		got := result.Node.Subspaces[0]
		require.Equal(t, child, got.ID, name)
		require.NotNil(t, got.Membership, name)
		require.NotNil(t, got.Can, name)
		require.Equal(t, want.status, got.Membership.Status, name)
		require.Equal(t, want.apply, got.Can.Apply, "%s apply", name)
		require.False(t, got.Can.Join, "%s join", name)
		require.Equal(t, want.hasRequestID, got.Membership.Request != nil, "%s request", name)
		require.Equal(t, 1, trace.names["ViewerOpenRequests"], "%s: %v", name, trace.names)
	}

	// each nesting asks for itself: the grandchildren's standing is read when their round loads them, and the children, which
	// did not ask, read none; a page that asks for itself too reads its own
	grand := f.subspaceOf(t, child)
	membershipSpaceFacts(t, f, grand, `{"membership_policy":"applications","parent_rights_policy":"inherit"}`)
	f.grant(t, viewers["member"], grand, "member")
	type statusOf struct {
		Can        *struct{ Join, Apply bool }
		Membership *struct{ Status string }
	}
	for name, want := range map[string]string{"member": "MEMBER", "applicant": "NONE", "stranger": "NONE"} {
		trace := &statementCounter{names: map[string]int{}}
		f.tracer.delegate = trace
		answer := f.do(t, viewers[name], `query($id:UUID!){node(id:$id){... on Space{subspaces{id subspaces{id can{join apply} membership{status}}}}}}`, map[string]any{"id": f.space})
		f.tracer.delegate = nil
		require.Empty(t, answer.Errors, "%s: %+v", name, answer.Errors)
		var nested struct {
			Node struct {
				Subspaces []struct{ Subspaces []statusOf }
			}
		}
		require.NoError(t, json.Unmarshal(answer.Data, &nested))
		require.Len(t, nested.Node.Subspaces, 1, name)
		require.Len(t, nested.Node.Subspaces[0].Subspaces, 1, name)
		grandchild := nested.Node.Subspaces[0].Subspaces[0]
		require.Equal(t, want, grandchild.Membership.Status, "%s grandchild", name)
		require.False(t, grandchild.Can.Apply && want == "MEMBER", "%s grandchild apply", name)
		require.Equal(t, 1, trace.names["ViewerOpenRequests"], "%s grandchildren: %v", name, trace.names)

		answer = f.do(t, viewers[name], `query($id:UUID!){node(id:$id){... on Space{membership{status} subspaces{membership{status}}}}}`, map[string]any{"id": f.space})
		require.Empty(t, answer.Errors, "%s: %+v", name, answer.Errors)
		var both struct {
			Node struct {
				statusOf
				Subspaces []statusOf
			}
		}
		require.NoError(t, json.Unmarshal(answer.Data, &both))
		require.Equal(t, "MEMBER", both.Node.Membership.Status, "%s page", name)
		require.Len(t, both.Node.Subspaces, 1, name)
		require.Equal(t, map[string]string{"member": "MEMBER", "applicant": "APPLIED", "stranger": "NONE"}[name], both.Node.Subspaces[0].Membership.Status, "%s child", name)
	}
}

// spaceFlags is a space as a standing selection reads it.
type spaceFlags struct {
	ID         uuid.UUID
	Can        *struct{ Join, Apply bool }
	Membership *struct{ Status string }
}

// combineFixture is a space with two subspaces, and three viewers who are members of the space: one also of the first
// subspace, one with an application on the second, one with no standing on either.
type combineFixture struct {
	*inviteFixture
	viewers        map[string]uuid.UUID
	child, sibling uuid.UUID
}

// want is the standing each viewer reads on each subspace: its status, and whether it is offered apply.
func (c *combineFixture) want(viewer string, space uuid.UUID) (status string, apply bool) {
	switch viewer + map[uuid.UUID]string{c.child: " child", c.sibling: " sibling"}[space] {
	case "member child":
		return "MEMBER", false
	case "applicant sibling":
		return "APPLIED", false
	}
	return "NONE", true
}

func newCombineFixture(t *testing.T) *combineFixture {
	t.Helper()
	f := newInviteFixture(t)
	const apply = `mutation($actor:UUID!,$target:UUID!){apply(actor:$actor,target:$target,answers:[]){request{id}}}`
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications","parent_rights_policy":"inherit","subspace_invites":true,"allow_subspaces":true}`)
	c := &combineFixture{inviteFixture: f, viewers: map[string]uuid.UUID{}, child: f.subspace(t), sibling: f.subspace(t)}
	for _, space := range []uuid.UUID{c.child, c.sibling} {
		membershipSpaceFacts(t, f, space, `{"membership_policy":"applications","parent_rights_policy":"inherit"}`)
	}
	for _, name := range []string{"member", "applicant", "stranger"} {
		c.viewers[name], _ = inviteUser(t, f.pool, "Combine "+name)
		f.grant(t, c.viewers[name], f.space, "member")
	}
	f.grant(t, c.viewers["member"], c.child, "member")
	applied := f.do(t, c.viewers["applicant"], apply, map[string]any{"actor": c.viewers["applicant"], "target": c.sibling})
	require.Empty(t, applied.Errors, "%+v", applied.Errors)
	f.do(t, c.viewers["stranger"], `query($id:UUID!){node(id:$id){id}}`, map[string]any{"id": f.space}) // warm the handler
	return c
}

// read decodes a viewer's answer to a document into its shape, and returns the reads of the viewer's open requests it took.
func (c *combineFixture) read(t *testing.T, viewer, document string, variables map[string]any, into any) int {
	t.Helper()
	trace := &statementCounter{names: map[string]int{}}
	c.tracer.delegate = trace
	answer := c.do(t, c.viewers[viewer], document, variables)
	c.tracer.delegate = nil
	require.Empty(t, answer.Errors, "%s: %+v", viewer, answer.Errors)
	require.NoError(t, json.Unmarshal(answer.Data, into))
	return trace.names["ViewerOpenRequests"]
}

// subspaceIDs are the ids of the listed spaces.
func subspaceIDs(listed []spaceFlags) []uuid.UUID {
	ids := make([]uuid.UUID, len(listed))
	for i, space := range listed {
		ids[i] = space.ID
	}
	return ids
}

// Space.subspaces and Space.parent reach the faces their steps name, in whichever order they come: the standing of every space
// face the page resolved is read once, by id, so the parent of a child is the page face itself, and the parent's subspaces are
// the page face and its siblings, each with the standing the viewer holds there.
func TestSubspacesAndParentCombineOverHTTP(t *testing.T) {
	t.Parallel()
	c := newCombineFixture(t)
	const downUp = `query($id:UUID!){node(id:$id){... on Space{subspaces{id parent{id can{join apply} membership{status}}}}}}`
	const upDown = `query($id:UUID!){node(id:$id){... on Space{parent{subspaces{id can{join apply} membership{status}}}}}}`
	const upDownUp = `query($id:UUID!){node(id:$id){... on Space{parent{subspaces{id parent{id can{join apply} membership{status}}}}}}}`
	for name := range c.viewers {
		// down, then up: each child's parent is the page face
		var down struct {
			Node struct {
				Subspaces []struct {
					ID     uuid.UUID
					Parent spaceFlags
				}
			}
		}
		require.Equal(t, 1, c.read(t, name, downUp, map[string]any{"id": c.space}, &down), "%s: down, then up", name)
		require.Len(t, down.Node.Subspaces, 2, name)
		require.ElementsMatch(t, []uuid.UUID{c.child, c.sibling}, []uuid.UUID{down.Node.Subspaces[0].ID, down.Node.Subspaces[1].ID}, "%s: both children", name)
		for _, listed := range down.Node.Subspaces {
			require.Equal(t, c.space, listed.Parent.ID, name)
			require.Equal(t, "MEMBER", listed.Parent.Membership.Status, "%s: the page face is a member of itself", name)
			require.False(t, listed.Parent.Can.Join || listed.Parent.Can.Apply, "%s: a member is offered neither join nor apply", name)
		}

		// up, then down: the parent's subspaces are the page face and its siblings
		var up struct {
			Node struct {
				Parent struct{ Subspaces []spaceFlags }
			}
		}
		require.Equal(t, 1, c.read(t, name, upDown, map[string]any{"id": c.child}, &up), "%s: up, then down", name)
		require.ElementsMatch(t, []uuid.UUID{c.child, c.sibling}, subspaceIDs(up.Node.Parent.Subspaces), "%s: the page face and its sibling", name)
		for _, listed := range up.Node.Parent.Subspaces {
			status, apply := c.want(name, listed.ID)
			require.Equal(t, status, listed.Membership.Status, "%s %s", name, listed.ID)
			require.Equal(t, apply, listed.Can.Apply, "%s %s apply", name, listed.ID)
			require.False(t, listed.Can.Join, "%s %s join", name, listed.ID)
		}

		// up, down, then up: the parents of the parent's children are the parent again
		var around struct {
			Node struct {
				Parent struct {
					Subspaces []struct {
						ID     uuid.UUID
						Parent spaceFlags
					}
				}
			}
		}
		require.Equal(t, 1, c.read(t, name, upDownUp, map[string]any{"id": c.child}, &around), "%s: up, down, up", name)
		require.Len(t, around.Node.Parent.Subspaces, 2, name)
		require.ElementsMatch(t, []uuid.UUID{c.child, c.sibling}, []uuid.UUID{around.Node.Parent.Subspaces[0].ID, around.Node.Parent.Subspaces[1].ID}, "%s: both children", name)
		for _, listed := range around.Node.Parent.Subspaces {
			require.Equal(t, c.space, listed.Parent.ID, name)
			require.Equal(t, "MEMBER", listed.Parent.Membership.Status, name)
			require.False(t, listed.Parent.Can.Join || listed.Parent.Can.Apply, "%s: a member is offered neither join nor apply", name)
		}
	}
}

// A resolved path asks the same: the standing of every space face its document resolved is read once, whichever part of the path
// selects it, the resolved node or its ancestors.
func TestSubspacesAndParentCombineThroughAResolvedPathOverHTTP(t *testing.T) {
	t.Parallel()
	c := newCombineFixture(t)
	var located struct{ Node struct{ URL string } }
	require.NoError(t, json.Unmarshal(c.do(t, c.admin, `query($id:UUID!){node(id:$id){... on Space{url}}}`, map[string]any{"id": c.child}).Data, &located))
	require.NotEmpty(t, located.Node.URL)
	variables := map[string]any{"url": located.Node.URL}
	const node = `query($url:String!){resolve(url:$url){node{... on Space{parent{subspaces{id can{join apply} membership{status}}}}}}}`
	const ancestors = `query($url:String!){resolve(url:$url){ancestors{... on Space{subspaces{id can{join apply} membership{status}}}}}}`
	for name := range c.viewers {
		var resolved struct {
			Resolve struct {
				Node struct {
					Parent struct{ Subspaces []spaceFlags }
				}
				Ancestors []struct{ Subspaces []spaceFlags }
			}
		}
		require.Equal(t, 1, c.read(t, name, node, variables, &resolved), "%s: the resolved node", name)
		listed := resolved.Resolve.Node.Parent.Subspaces
		require.ElementsMatch(t, []uuid.UUID{c.child, c.sibling}, subspaceIDs(listed), "%s: the resolved node's parent lists its children", name)
		require.Equal(t, 1, c.read(t, name, ancestors, variables, &resolved), "%s: its ancestors", name)
		require.Len(t, resolved.Resolve.Ancestors, 1, name)
		require.ElementsMatch(t, []uuid.UUID{c.child, c.sibling}, subspaceIDs(resolved.Resolve.Ancestors[0].Subspaces), "%s: the one ancestor lists its children", name)
		listed = append(listed, resolved.Resolve.Ancestors[0].Subspaces...)
		for _, space := range listed {
			status, apply := c.want(name, space.ID)
			require.Equal(t, status, space.Membership.Status, "%s %s", name, space.ID)
			require.Equal(t, apply, space.Can.Apply, "%s %s apply", name, space.ID)
		}
	}
}

// The faces an account's hosted spaces name load after the page's own faces, as the last of the document: their standing is read
// with every other space face's, once the document is complete, and equals what each space's own page gives its viewer.
func TestAnAccountsHostedSpacesReadTheViewersStandingOnceOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications","parent_rights_policy":"inherit"}`)
	own, _, _ := f.eligibility(t, f.admin, f.space, spaceEligibility)
	require.Equal(t, "MEMBER", own.Node.Membership.Status, "the viewer is a member of the space its account hosts")
	require.False(t, own.Node.Can.Apply, "a member is offered no apply")
	const hosted = `query($id:UUID!){node(id:$id){... on User{account{hosted{spaces{id can{join apply} membership{status}}}}}}}`
	trace := &statementCounter{names: map[string]int{}}
	f.tracer.delegate = trace
	answer := f.do(t, f.admin, hosted, map[string]any{"id": f.admin})
	f.tracer.delegate = nil
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var result struct {
		Node struct {
			Account struct{ Hosted struct{ Spaces []spaceFlags } }
		}
	}
	require.NoError(t, json.Unmarshal(answer.Data, &result))
	var found bool
	for _, space := range result.Node.Account.Hosted.Spaces {
		if space.ID != f.space {
			continue
		}
		found = true
		require.Equal(t, own.Node.Membership.Status, space.Membership.Status)
		require.Equal(t, own.Node.Can.Join, space.Can.Join, "join, as the space's own page gives it")
		require.Equal(t, own.Node.Can.Apply, space.Can.Apply, "apply, as the space's own page gives it")
	}
	require.True(t, found, "the account hosts the space")
	require.Equal(t, 1, trace.names["ViewerOpenRequests"], "%v", trace.names)
}

// A subtree walk that selects the viewer's standing on its spaces and an actor's membership reads no open requests before its
// page: the root it includes takes its standing from the document's keyed read, so a viewer with a pending application on it is
// offered no apply, instead of the standing none that an empty early read would stamp.
func TestPendingApplicationOnAWalksRootIsNotStampedNoneOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications","parent_rights_policy":"inherit"}`)
	viewer, _ := inviteUser(t, f.pool, "Pending applicant")
	applied := f.do(t, viewer, `mutation($actor:UUID!,$target:UUID!){apply(actor:$actor,target:$target,answers:[]){request{id}}}`, map[string]any{"actor": viewer, "target": f.space})
	require.Empty(t, applied.Errors, "%+v", applied.Errors)
	const walk = `query($id:UUID!){subtree(root:$id,maxDepth:1,includeRoot:true,types:["space"],first:50){edges{node{id
	  ... on Space{can{join apply} membership{status}} ... on Organization{membership{status}}}}}}`
	answer := f.do(t, viewer, walk, map[string]any{"id": f.space})
	require.Empty(t, answer.Errors, "%+v", answer.Errors)
	var result struct {
		Subtree struct{ Edges []struct{ Node spaceFlags } }
	}
	require.NoError(t, json.Unmarshal(answer.Data, &result))
	var found bool
	for _, edge := range result.Subtree.Edges {
		if edge.Node.ID != f.space {
			continue
		}
		found = true
		require.Equal(t, "APPLIED", edge.Node.Membership.Status)
		require.False(t, edge.Node.Can.Apply, "a pending application is offered no apply")
		require.False(t, edge.Node.Can.Join)
	}
	require.True(t, found, "the walk includes its root")
}

// The viewer document reads its own account's hosted spaces after its page, like any document that completes late: their standing
// is read with the document's other faces, once, and equals what each space's own page gives the viewer.
func TestTheViewersHostedSpacesReadTheStandingOnceOverHTTP(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	var hosted uuid.UUID
	located, _ := f.ask(t, &f.admin, `query{viewer{account{id}}}`, nil)
	require.Empty(t, located.Errors)
	var own struct {
		Viewer struct{ Account struct{ ID uuid.UUID } }
	}
	require.NoError(t, json.Unmarshal(located.Data, &own))
	account := own.Viewer.Account.ID // the viewer's own account
	require.NotEqual(t, uuid.Nil, account)
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),$1,'Hosted by the viewer',$2::jsonb,$3,$4)`,
		"h-"+uuid.NewString()[:8], inviteSpaceFacts, account, f.admin).Scan(&hosted))
	setSpaceFacts(t, f.pool, hosted, `{"membership_policy":"applications","parent_rights_policy":"inherit"}`)
	type answer struct {
		Can        *struct{ Join, Apply bool }
		Membership *struct{ Status string }
	}
	page, _ := f.ask(t, &f.admin, `query($id:UUID!){node(id:$id){... on Space{can{join apply} membership{status}}}}`, map[string]any{"id": hosted})
	oracle := nodeOf[answer](t, page)
	require.Equal(t, "MEMBER", oracle.Membership.Status, "the viewer is a member of the space its account hosts")
	require.False(t, oracle.Can.Apply, "a member is offered no apply")
	const viewerHosted = `query{viewer{account{hosted{spaces{id can{join apply} membership{status}}}}}}`
	before := f.trace.standingReads.Load()
	result, _ := f.ask(t, &f.admin, viewerHosted, nil)
	require.Empty(t, result.Errors)
	var data struct {
		Viewer struct {
			Account struct{ Hosted struct{ Spaces []spaceFlags } }
		}
	}
	require.NoError(t, json.Unmarshal(result.Data, &data))
	var found bool
	for _, space := range data.Viewer.Account.Hosted.Spaces {
		if space.ID != hosted {
			continue
		}
		found = true
		require.Equal(t, oracle.Membership.Status, space.Membership.Status)
		require.Equal(t, oracle.Can.Join, space.Can.Join, "join, as the space's own page gives it")
		require.Equal(t, oracle.Can.Apply, space.Can.Apply, "apply, as the space's own page gives it")
	}
	require.True(t, found, "the viewer's account hosts the space")
	require.EqualValues(t, 2, f.trace.standingReads.Load()-before, "the viewer's open requests are read once per request (ask runs the document twice)")
}

// The parent of a point page, with its flags and its membership status, request and joining preview, is read once for its standing: the field
// gate serves a reference face's membership for what the carried standing holds, so the parent answers its status and its
// request, as the page's own face does, and no second source answers for the parent.
func TestParentOfAPointPageReadsTheStandingOnceOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	sub := f.subspace(t)
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications","parent_rights_policy":"inherit","subspace_invites":true}`)
	membershipSpaceFacts(t, f, sub, `{"membership_policy":"open","parent_rights_policy":"inherit"}`)
	member, _ := inviteUser(t, f.pool, "Parent member")
	invitee, _ := inviteUser(t, f.pool, "Parent invitee")
	stranger, _ := inviteUser(t, f.pool, "Parent stranger")
	f.grant(t, member, f.space, "member")
	invited := f.do(t, f.admin, inviteMutation, map[string]any{"resource": f.space, "input": map[string]any{"actors": []uuid.UUID{invitee}, "roles": []string{"member"}}})
	require.Empty(t, invited.Errors)
	var invitation uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM membership_request WHERE actor_id=$1`, invitee).Scan(&invitation))
	const document = `query($id:UUID!){node(id:$id){... on Space{id parent{id can{join apply} membership{status request{id}}}}}}`
	f.do(t, member, document, map[string]any{"id": sub}) // warm the handler
	// The parent answers its status and its request from the standing the page read for it, as the page's own face does;
	// the viewer's own open invitation on the parent is the request.
	for name, want := range map[string]struct {
		viewer  uuid.UUID
		apply   bool
		status  string
		request *uuid.UUID
	}{"member": {member, false, "MEMBER", nil}, "invitee": {invitee, false, "INVITED", &invitation}, "stranger": {stranger, true, "NONE", nil}} {
		trace := &statementCounter{names: map[string]int{}}
		f.tracer.delegate = trace
		answer := f.do(t, want.viewer, document, map[string]any{"id": sub})
		f.tracer.delegate = nil
		require.Empty(t, answer.Errors, "%s: %+v", name, answer.Errors)
		var result struct {
			Node *struct {
				Parent *struct {
					Can        struct{ Join, Apply bool }
					Membership *struct {
						Status  string
						Request *struct{ ID uuid.UUID }
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal(answer.Data, &result))
		require.NotNil(t, result.Node, "%s reads the subspace", name)
		require.NotNil(t, result.Node.Parent, name)
		require.Equal(t, want.apply, result.Node.Parent.Can.Apply, "%s apply", name)
		require.False(t, result.Node.Parent.Can.Join, "%s join", name)
		require.NotNil(t, result.Node.Parent.Membership, "%s: the parent's standing is served, not masked", name)
		require.Equal(t, want.status, result.Node.Parent.Membership.Status, name)
		if want.request == nil {
			require.Nil(t, result.Node.Parent.Membership.Request, name)
		} else {
			require.NotNil(t, result.Node.Parent.Membership.Request, name)
			require.Equal(t, *want.request, result.Node.Parent.Membership.Request.ID, name)
		}
		require.Equal(t, 1, trace.names["ViewerOpenRequests"], "%s: %v", name, trace.names)

		// the joining preview is a standing field too: the invitee's parent previews the spaces its acceptance joins
		const preview = `query($id:UUID!){node(id:$id){... on Space{parent{membership{status wouldJoin{displayName}}}}}}`
		trace = &statementCounter{names: map[string]int{}}
		f.tracer.delegate = trace
		previewed := f.do(t, want.viewer, preview, map[string]any{"id": sub})
		f.tracer.delegate = nil
		require.Empty(t, previewed.Errors, "%s: %+v", name, previewed.Errors)
		var joining struct {
			Node struct {
				Parent struct {
					Membership *struct {
						Status    string
						WouldJoin []struct{ DisplayName string }
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal(previewed.Data, &joining))
		require.NotNil(t, joining.Node.Parent.Membership, "%s: the parent's preview is served, not masked", name)
		require.Equal(t, want.status, joining.Node.Parent.Membership.Status, name)
		require.Equal(t, want.request != nil, len(joining.Node.Parent.Membership.WouldJoin) != 0, "%s preview", name)
		require.Equal(t, 1, trace.names["ViewerOpenRequests"], "%s preview: %v", name, trace.names)
	}
}

// standingFace is a space face as a document reads its standing: its flags, status and request.
type standingFace struct {
	ID  uuid.UUID
	Can *struct{ Join, Apply bool }
	// Membership is a pointer so that a membership the document asked for and was refused shows as nil
	Membership *struct {
		Status  string
		Request *struct{ ID uuid.UUID }
	}
	Parent *standingFace
}

const standingSelectionFields = `id can{join apply} membership{status request{id}}`

// The standing of an ancestor is the standing its own page gives the same viewer, whichever path reaches it and however many
// levels above the page it is, and the page reads the viewer's open requests once for the faces the document asks about, and
// never for a face reached only through a path that asks nothing (a grandparent behind parent { id }).
func TestAncestorStandingFollowsTheSelectionPathOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	sub := f.subspace(t)
	subsub := f.subspaceOf(t, sub)
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications","parent_rights_policy":"inherit","subspace_invites":true,"allow_subspaces":true}`)
	membershipSpaceFacts(t, f, sub, `{"membership_policy":"applications","parent_rights_policy":"inherit","allow_subspaces":true}`)
	membershipSpaceFacts(t, f, subsub, `{"membership_policy":"open","parent_rights_policy":"inherit"}`)
	viewers := map[string]uuid.UUID{}
	for _, name := range []string{"member", "invitee", "stranger"} {
		viewers[name], _ = inviteUser(t, f.pool, "Path "+name)
	}
	f.grant(t, viewers["member"], f.space, "member")
	invited := f.do(t, f.admin, inviteMutation, map[string]any{"resource": f.space, "input": map[string]any{"actors": []uuid.UUID{viewers["invitee"]}, "roles": []string{"member"}}})
	require.Empty(t, invited.Errors, "%+v", invited.Errors)
	var url string
	var located struct{ Node struct{ URL string } }
	require.NoError(t, json.Unmarshal(f.do(t, f.admin, `query($id:UUID!){node(id:$id){... on Space{url}}}`, map[string]any{"id": subsub}).Data, &located))
	url = located.Node.URL
	require.NotEmpty(t, url)
	// a subspace closed to the members of its parent: a resolved path to it reads the parent as its closest readable face
	closed := f.subspace(t)
	membershipSpaceFacts(t, f, closed, `{"membership_policy":"applications","parent_rights_policy":"closed"}`)
	require.NoError(t, json.Unmarshal(f.do(t, f.admin, `query($id:UUID!){node(id:$id){... on Space{url}}}`, map[string]any{"id": closed}).Data, &located))
	closedURL := located.Node.URL
	require.NotEmpty(t, closedURL)
	// a subspace of the middle space, closed to its members: its closest readable face is the middle space, whose parent is the top
	deep := f.subspaceOf(t, sub)
	membershipSpaceFacts(t, f, deep, `{"membership_policy":"applications","parent_rights_policy":"closed"}`)
	require.NoError(t, json.Unmarshal(f.do(t, f.admin, `query($id:UUID!){node(id:$id){... on Space{url}}}`, map[string]any{"id": deep}).Data, &located))
	deepURL := located.Node.URL
	require.NotEmpty(t, deepURL)

	// read decodes a document's answer into the shape of its reads, counting the statements that read the viewer's requests
	read := func(viewer uuid.UUID, query string, variables map[string]any, into any) int {
		trace := &statementCounter{names: map[string]int{}}
		f.tracer.delegate = trace
		answer := f.do(t, viewer, query, variables)
		f.tracer.delegate = nil
		require.Empty(t, answer.Errors, "%s: %+v", query, answer.Errors)
		require.NoError(t, json.Unmarshal(answer.Data, into))
		return trace.names["ViewerOpenRequests"]
	}
	own := func(viewer, id uuid.UUID) standingFace {
		var page struct{ Node standingFace }
		read(viewer, `query($id:UUID!){node(id:$id){... on Space{`+standingSelectionFields+`}}}`, map[string]any{"id": id}, &page)
		require.NotNil(t, page.Node.Can)
		require.NotNil(t, page.Node.Membership)
		return page.Node
	}
	same := func(label string, got *standingFace, want standingFace) {
		t.Helper()
		require.NotNil(t, got, label)
		require.Equal(t, want.ID, got.ID, label)
		require.NotNil(t, got.Can, "%s: flags", label)
		require.Equal(t, *want.Can, *got.Can, "%s: flags follow the face's own page", label)
		require.NotNil(t, got.Membership, "%s: standing is served, not masked", label)
		require.Equal(t, want.Membership.Status, got.Membership.Status, "%s: status", label)
		require.Equal(t, want.Membership.Request, got.Membership.Request, "%s: request", label)
	}
	f.do(t, viewers["stranger"], `query($id:UUID!){node(id:$id){id}}`, map[string]any{"id": subsub}) // warm the handler

	const at = `query($id:UUID!){node(id:$id){... on Space{id parent{`
	for name, viewer := range viewers {
		top, middle := own(viewer, f.space), own(viewer, sub)
		for label, document := range map[string]string{
			"parent flags":              at + `id can{join apply}}}}}`,
			"parent status and request": at + `id membership{status request{id}}}}}}`,
			"parent, whole":             at + standingSelectionFields + `}}}}`,
		} {
			var page struct {
				Node struct{ Parent *standingFace }
			}
			require.Equal(t, 1, read(viewer, document, map[string]any{"id": subsub}, &page), "%s %s", name, label)
			require.NotNil(t, page.Node.Parent, label)
			require.Equal(t, sub, page.Node.Parent.ID, label)
			if strings.Contains(document, "can{") {
				require.NotNil(t, page.Node.Parent.Can, "%s %s: the selected flags are served", name, label)
				require.Equal(t, *middle.Can, *page.Node.Parent.Can, "%s %s: flags follow the parent's own page", name, label)
			}
			if strings.Contains(document, "membership{") {
				require.NotNil(t, page.Node.Parent.Membership, "%s %s: the selected standing is served", name, label)
				require.Equal(t, middle.Membership.Status, page.Node.Parent.Membership.Status, "%s %s", name, label)
				require.Equal(t, middle.Membership.Request, page.Node.Parent.Membership.Request, "%s %s", name, label)
			}
		}

		// the grandparent, asked alone, with the parent only named, and with both asking
		for label, document := range map[string]string{
			"grandparent alone":     `query($id:UUID!){node(id:$id){... on Space{parent{parent{` + standingSelectionFields + `}}}}}`,
			"grandparent and named": `query($id:UUID!){node(id:$id){... on Space{parent{id parent{` + standingSelectionFields + `}}}}}`,
			"both ask":              `query($id:UUID!){node(id:$id){... on Space{parent{` + standingSelectionFields + ` parent{` + standingSelectionFields + `}}}}}`,
		} {
			var page struct {
				Node struct{ Parent *standingFace }
			}
			require.Equal(t, 1, read(viewer, document, map[string]any{"id": subsub}, &page), "%s %s", name, label)
			require.NotNil(t, page.Node.Parent, label)
			same(name+" "+label+": grandparent", page.Node.Parent.Parent, top)
			if label == "both ask" {
				same(name+" "+label+": parent", page.Node.Parent, middle)
			}
		}

		// a face reached only through a path that asks nothing is never read for its standing
		var nothing struct {
			Node struct {
				Parent *struct{ Parent *struct{ URL string } }
			}
		}
		require.Zero(t, read(viewer, `query($id:UUID!){node(id:$id){... on Space{parent{id url parent{id url}}}}}`, map[string]any{"id": subsub}, &nothing), "%s: nothing asked", name)
		var named struct {
			Node struct{ Parent *struct{ ID uuid.UUID } }
		}
		require.Equal(t, 1, read(viewer, `query($id:UUID!){node(id:$id){... on Space{membership{status} parent{id url parent{id url}}}}}`, map[string]any{"id": subsub}, &named), "%s: only the page asks", name)

		// every ancestor of a resolved path, whatever its depth
		var resolved struct {
			Resolve struct{ Ancestors []standingFace }
		}
		require.Equal(t, 1, read(viewer, `query($url:String!){resolve(url:$url){ancestors{... on Space{`+standingSelectionFields+`}}}}`, map[string]any{"url": url}, &resolved), "%s: resolve", name)
		byID := map[uuid.UUID]standingFace{}
		for _, ancestor := range resolved.Resolve.Ancestors {
			byID[ancestor.ID] = ancestor
		}
		require.Contains(t, byID, f.space, name)
		require.Contains(t, byID, sub, name)
		for id, want := range map[uuid.UUID]standingFace{f.space: top, sub: middle} {
			got := byID[id]
			same(name+" resolve ancestor", &got, want)
		}

		// the closest readable face of a resolved path, when it is not the path's own node
		var closest struct {
			Resolve struct{ ClosestReadable *standingFace }
		}
		require.Equal(t, 1, read(viewer, `query($url:String!){resolve(url:$url){closestReadable{... on Space{`+standingSelectionFields+`}}}}`, map[string]any{"url": closedURL}, &closest), "%s: closest readable", name)
		require.NotNil(t, closest.Resolve.ClosestReadable, name)
		if name == "member" {
			require.Equal(t, f.space, closest.Resolve.ClosestReadable.ID, "the member reads the closed subspace's parent")
		}
		same(name+" closest readable", closest.Resolve.ClosestReadable, own(viewer, closest.Resolve.ClosestReadable.ID))

		// the parent of the closest readable face is asked through that face's own path, not the page face's
		var above struct {
			Resolve struct {
				ClosestReadable *struct {
					ID     uuid.UUID
					Parent *standingFace
				}
			}
		}
		require.Equal(t, 1, read(viewer, `query($url:String!){resolve(url:$url){closestReadable{... on Space{id parent{`+standingSelectionFields+`}}}}}`, map[string]any{"url": deepURL}, &above), "%s: parent of the closest readable face", name)
		if name == "member" {
			require.NotNil(t, above.Resolve.ClosestReadable, name)
			require.Equal(t, sub, above.Resolve.ClosestReadable.ID, "the member reads the closed subspace's parent")
		}
		if closestFace := above.Resolve.ClosestReadable; closestFace != nil && closestFace.ID == sub {
			same(name+" parent of the closest readable face", closestFace.Parent, top)
		}

		// the parent of each row of a list
		var listed struct {
			Subtree struct{ Edges []struct{ Node standingFace } }
		}
		require.Equal(t, 1, read(viewer, `query($id:UUID!){subtree(root:$id,maxDepth:2,types:["space"],first:50){edges{node{id ... on Space{parent{`+standingSelectionFields+`}}}}}}`,
			map[string]any{"id": f.space}, &listed), "%s: list", name)
		require.NotEmpty(t, listed.Subtree.Edges, name)
		for _, edge := range listed.Subtree.Edges {
			want := map[uuid.UUID]standingFace{sub: top, closed: top, subsub: middle, deep: middle}[edge.Node.ID]
			same(name+" list row parent", edge.Node.Parent, want)
		}
	}
}

// A page whose parent the document asks nothing of reads the viewer's standing once, as it did before the flags were
// standing-aware: the ancestors above the page are covered only when their own flags or status are selected, and then by
// the page's one read.
func TestAncestorsNobodyAskedAboutAddNoReadOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	sub := f.subspace(t)
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"open","parent_rights_policy":"inherit","subspace_invites":true}`)
	membershipSpaceFacts(t, f, sub, `{"membership_policy":"open","parent_rights_policy":"inherit"}`)
	member, _ := inviteUser(t, f.pool, "Ancestor member")
	f.grant(t, member, f.space, "member")
	f.grant(t, member, sub, "member")
	f.eligibility(t, member, sub, `query($id:UUID!){node(id:$id){id}}`) // warm the handler
	for label, document := range map[string]string{
		"status, parent unasked":    `query($id:UUID!){node(id:$id){... on Space{membership{status} parent{id url}}}}`,
		"flags and wide membership": `query($id:UUID!){node(id:$id){... on Space{can{join apply} membership{status request{id} wouldJoin{displayName}} parent{id url}}}}`,
		"status, parent flags":      `query($id:UUID!){node(id:$id){... on Space{membership{status} parent{id can{join apply}}}}}`,
	} {
		_, names, _ := f.eligibility(t, member, sub, document)
		require.Equal(t, 1, names["ViewerOpenRequests"], label)
	}
}
