package graphql_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
)

// nativeOrganizationProfile is the client's NativeOrganizationProfile operation as it sends it (client-web
// src/domain/community/organization/context/OrganizationProfile.v2.graphql), with the one fragment it uses.
const nativeOrganizationProfile = `fragment OrganizationProfileSpace on Space {
  id
  url
  isContentPublic
  status
  about {
    displayName
    tagline
    card: facets(namespace: "profile", names: ["card"]) { namespace name value }
  }
}

query NativeOrganizationProfile($id: UUID!, $signedIn: Boolean!, $withRf3: Boolean! = false) {
  node(id: $id) {
    id
    ... on Organization {
      url
      website @include(if: $withRf3)
      contactEmail @include(if: $withRf3)
      tags
      capabilities @include(if: $withRf3)
      verification @include(if: $withRf3)
      associateCount @include(if: $withRf3)
      about {
        displayName
        tagline
        description
        location
        avatar: facets(namespace: "profile", names: ["avatar"]) { namespace name value }
        references: facets(namespace: "core") { namespace name value }
      }
      can { privileges join apply invite message }
      applicationForm @include(if: $signedIn)
      membership @include(if: $signedIn) {
        status
        request {
          id
          direction
          state
          message
          roles
          createdBy { about { displayName } }
        }
      }
      associates @include(if: $withRf3) {
        id
        url
        about {
          displayName
          avatar: facets(namespace: "profile", names: ["avatar"]) { namespace name value }
        }
      }
      spacesLed @include(if: $withRf3) { ...OrganizationProfileSpace }
      spacesMemberOf @include(if: $withRf3) { ...OrganizationProfileSpace }
    }
  }
}`

// verdict is the evaluator's own answer for the viewer (nil is anonymous) on the target: the one path every can flag reads.
func (f *profileFixture) verdict(t *testing.T, viewer *uuid.UUID, target uuid.UUID, privilege string) (allowed bool) {
	t.Helper()
	actor := app.ActorContext{Anonymous: true}
	if viewer != nil {
		actor = app.ActorContext{Requester: *viewer, Effective: *viewer}
	}
	require.NoError(t, pgscope.New(f.pool).Read(app.WithActor(t.Context(), actor), time.Minute, pgx.TxOptions{},
		func(ctx context.Context, view *pgscope.View) error {
			return view.QueryRow(ctx, `SELECT COALESCE(bool_or(v.allowed),false)
 FROM public.authz_evaluate(ARRAY[ROW($1::uuid,$2::public.authz_privilege)::public.authz_demand]) v`, target, privilege).Scan(&allowed)
		}))
	return allowed
}

// Dev issue 43: every organization page failed because the client selects can{invite} and the face answered UNAVAILABLE.
// ActorCan.invite is the INVITE verdict on the organization (legacy ROLESET_ENTRY_ROLE_INVITE, held by its admins and
// owners), answered by the organization's own face: true for its admin, false for a registered outsider and an anonymous
// caller, and the page's whole selection serves with it.
func TestOrganizationCanInviteOverHTTP(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	type face struct {
		Can *struct{ Invite bool }
	}
	for _, c := range []struct {
		name   string
		viewer *uuid.UUID
		want   bool
	}{{"org admin", &f.admin, true}, {"registered outsider", &f.outsider, false}, {"anonymous", nil, false}} {
		t.Run(c.name, func(t *testing.T) {
			answer, _ := f.ask(t, c.viewer, `query($id:UUID!){node(id:$id){... on Organization{can{invite}}}}`, map[string]any{"id": f.org})
			require.Empty(t, answer.Errors)
			org := nodeOf[face](t, answer)
			require.NotNil(t, org.Can)
			require.Equal(t, c.want, org.Can.Invite)
			require.Equal(t, f.verdict(t, c.viewer, f.org, "INVITE"), org.Can.Invite, "the flag is the evaluator's INVITE verdict")
			page, _ := f.ask(t, c.viewer, nativeOrganizationProfile, map[string]any{"id": f.org, "signedIn": c.viewer != nil, "withRf3": true})
			require.Empty(t, page.Errors, "the page's whole NativeOrganizationProfile selection serves")
			profile := nodeOf[*struct {
				ID  uuid.UUID
				Can struct{ Invite bool }
			}](t, page)
			require.NotNil(t, profile, "the organization node is not null")
			require.Equal(t, f.org, profile.ID)
			require.Equal(t, c.want, profile.Can.Invite)
		})
	}
	// the verdicts ride the face statement: selecting them adds no statement
	const some, all = `can{join apply message}`, `can{join apply message read update delete invite}`
	without, _ := f.ask(t, &f.admin, `query($id:UUID!){node(id:$id){... on Organization{`+some+`}}}`, map[string]any{"id": f.org})
	with, _ := f.ask(t, &f.admin, `query($id:UUID!){node(id:$id){... on Organization{`+all+`}}}`, map[string]any{"id": f.org})
	require.Empty(t, with.Errors)
	require.Equal(t, without.Extensions.SQL, with.Extensions.SQL, "the added can flags cost no statement")
}

// ActorCan.read, update and delete are the READ, UPDATE and DELETE verdicts on the actor, answered by its own face as
// invite is (dev issue 43): on a user and on an agent (a virtual contributor), for the one who owns it and for an outsider.
func TestActorCanReadUpdateDeleteOnFaces(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	var account, agent uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM entity WHERE entity_type='account' AND parent_id=$1`, f.admin).Scan(&account))
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (create_agent_graph($1,NULL,'Face VC','generic','{}','none',
 p_created_by=>$2)->>'agent_id')::uuid`, account, f.admin).Scan(&agent))
	type can struct{ Read, Update, Delete bool }
	for _, c := range []struct {
		face     string
		target   uuid.UUID
		document string
		owner    uuid.UUID
	}{
		{"user", f.subject, `query($id:UUID!){node(id:$id){... on User{can{read update delete}}}}`, f.subject},
		{"agent", agent, `query($id:UUID!){node(id:$id){... on Agent{can{read update delete}}}}`, f.admin},
	} {
		for name, viewer := range map[string]*uuid.UUID{"owner": &c.owner, "outsider": &f.outsider} {
			t.Run(c.face+"/"+name, func(t *testing.T) {
				answer, _ := f.ask(t, viewer, c.document, map[string]any{"id": c.target})
				require.Empty(t, answer.Errors)
				face := nodeOf[struct{ Can *can }](t, answer)
				require.NotNil(t, face.Can)
				require.Equal(t, f.verdict(t, viewer, c.target, "READ"), face.Can.Read, "read is the READ verdict")
				require.Equal(t, f.verdict(t, viewer, c.target, "UPDATE"), face.Can.Update, "update is the UPDATE verdict")
				require.Equal(t, f.verdict(t, viewer, c.target, "DELETE"), face.Can.Delete, "delete is the DELETE verdict")
				require.Equal(t, name == "owner", face.Can.Update, "its owner may update it, an outsider may not")
				require.Equal(t, name == "owner", face.Can.Delete, "its owner may delete it, an outsider may not")
			})
		}
	}
	// a space's leads are actor faces nested in the page, with no face check: before the Actor contexts their can answered
	// UNAVAILABLE, now each lead answers the evaluator's verdicts, a user and an organization alike
	t.Run("space leads", func(t *testing.T) {
		type flags struct{ Read, Update, Delete, Invite bool }
		type lead struct {
			ID  uuid.UUID
			Can *flags
		}
		const leadCan = `{can{read update delete invite}}`
		answer, _ := f.ask(t, &f.admin, `query($id:UUID!){node(id:$id){... on Space{leads{id ... on User`+leadCan+` ... on Organization`+leadCan+`}}}}`,
			map[string]any{"id": f.private})
		require.Empty(t, answer.Errors)
		byID := map[uuid.UUID]lead{}
		for _, l := range nodeOf[struct{ Leads []lead }](t, answer).Leads {
			byID[l.ID] = l
		}
		require.Contains(t, byID, f.subject, "the user lead is on the page")
		require.Contains(t, byID, f.org, "the organization lead is on the page")
		for id, l := range byID {
			require.NotNil(t, l.Can, "lead %s answers can", id)
			for privilege, got := range map[string]bool{"READ": l.Can.Read, "UPDATE": l.Can.Update, "DELETE": l.Can.Delete, "INVITE": l.Can.Invite} {
				require.Equal(t, f.verdict(t, &f.admin, id, privilege), got, "lead %s: %s", id, privilege)
			}
		}
		require.True(t, byID[f.org].Can.Invite, "the organization's admin may invite to it")
	})
}
