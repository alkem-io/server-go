package graphql_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// A hosted space answers the host and leads its hosted selection names as a direct read of that space does, whether the
// account is read before the page (the organization's own account), after it (a space's host account) or the space is one
// the page already holds (a user's memberships): the merged hosted selection carries Host and Leads.
func TestHostedSpacesAnswerHostAndLeadsOnThePage(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	type space struct {
		ID    uuid.UUID
		Host  *identified
		Leads []identified
	}
	type account struct {
		Account struct{ Hosted struct{ Spaces []space } }
	}
	const hosted = `account{hosted{spaces{id host{id} leads{id}}}}`
	for name, c := range map[string]struct {
		document string
		id       uuid.UUID
		spaces   func(profileAnswer) []space
	}{
		"before the page": {`query($id:UUID!){node(id:$id){... on Organization{` + hosted + `}}}`, f.org,
			func(a profileAnswer) []space { return nodeOf[account](t, a).Account.Hosted.Spaces }},
		"after the page": {`query($id:UUID!){node(id:$id){... on Space{id host{... on Organization{` + hosted + `}}}}}`, f.public,
			func(a profileAnswer) []space {
				return nodeOf[struct{ Host account }](t, a).Host.Account.Hosted.Spaces
			}},
		"a space the page holds": {`query($id:UUID!){node(id:$id){... on User{memberships{space{id host{... on Organization{` + hosted + `}}}}}}}`, f.admin,
			func(a profileAnswer) []space {
				var all []space
				for _, m := range nodeOf[struct {
					Memberships []struct{ Space struct{ Host account } }
				}](t, a).Memberships {
					all = append(all, m.Space.Host.Account.Hosted.Spaces...)
				}
				return all
			}},
	} {
		t.Run(name, func(t *testing.T) {
			answer, _ := f.ask(t, &f.admin, c.document, map[string]any{"id": c.id})
			require.Empty(t, answer.Errors)
			spaces := c.spaces(answer)
			require.NotEmpty(t, spaces)
			withLeads := 0
			for _, s := range spaces {
				directly, _ := f.ask(t, &f.admin, `query($id:UUID!){node(id:$id){... on Space{id host{id} leads{id}}}}`, map[string]any{"id": s.ID})
				want := nodeOf[space](t, directly)
				require.NotNil(t, want.Host)
				require.NotNil(t, s.Host, "space %s answers its host", s.ID)
				require.Equal(t, want.Host.ID, s.Host.ID)
				require.ElementsMatch(t, idsOf(want.Leads), idsOf(s.Leads), "space %s answers its leads", s.ID)
				if len(s.Leads) > 0 {
					withLeads++
				}
			}
			require.NotZero(t, withLeads, "the comparison is not vacuous: a hosted space has leads")
		})
	}
}

// A hosted homepage answers its curated items as a direct read of the hub does, before the page and for a hub the page
// already holds: the merged hosted selection carries HubCurated.
func TestHostedHubsAnswerCuratedItemsOnThePage(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	var hub uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_entity_with_profile('innovation_hub',$1,'curated-hub','Curated hub',
 p_created_by=>$2,p_detail=>'{"subdomain":"curatedhub","listed":true,"discovery_scope":"public"}')`, f.account, f.admin).Scan(&hub))
	_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_reference(owner_entity_id,target_entity_id,role,sort_order) VALUES($1,$2,'item',1)`, hub, f.public)
	require.NoError(t, err)
	type homepage struct {
		ID      uuid.UUID
		Curated []struct{ Node identified }
	}
	type account struct {
		Account struct {
			Hosted struct{ Homepages []homepage }
		}
	}
	const hosted = `account{hosted{homepages{id curated{node{id}}}}}`
	for name, c := range map[string]struct {
		document string
		id       uuid.UUID
		homepage func(profileAnswer) []homepage
	}{
		"before the page": {`query($id:UUID!){node(id:$id){... on Organization{` + hosted + `}}}`, f.org,
			func(a profileAnswer) []homepage { return nodeOf[account](t, a).Account.Hosted.Homepages }},
		"a hub the page holds": {`query($id:UUID!){node(id:$id){... on InnovationHub{id host{... on Organization{` + hosted + `}}}}}`, hub,
			func(a profileAnswer) []homepage {
				return nodeOf[struct{ Host account }](t, a).Host.Account.Hosted.Homepages
			}},
	} {
		t.Run(name, func(t *testing.T) {
			answer, _ := f.ask(t, &f.admin, c.document, map[string]any{"id": c.id})
			require.Empty(t, answer.Errors)
			var served *homepage
			for _, h := range c.homepage(answer) {
				if h.ID == hub {
					served = &h
				}
			}
			require.NotNil(t, served, "the hub is hosted by the organization's account")
			require.Len(t, served.Curated, 1, "the hosted hub answers its curated item")
			require.Equal(t, f.public, served.Curated[0].Node.ID)
		})
	}
}
