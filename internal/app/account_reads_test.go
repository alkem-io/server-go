package app

import (
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// The account step's planning over the demands of every entry point: which rows are
// fetched, which plans batch, whose hosted answers the marker and where each account is placed. Owner deduplication is
// the row fetch's alone; the composition probes are the "read before the page" rows.
func TestAccountReadsPlan(t *testing.T) {
	org, lead, space := uuid.New(), uuid.New(), uuid.New()
	actor := func(id uuid.UUID, account bool, reference bool) *NodeHeader {
		h := &NodeHeader{ID: id, Details: NodeDetails{IsActor: true, ReadFieldVerdicts: map[string]bool{"account": account}}}
		if reference {
			h.Details.SelectedReferences = map[string]*uuid.UUID{"account": new(uuid.New())}
		}
		return h
	}
	page := func(orgAccount, reference bool) BootDocument {
		return BootDocument{space: {ID: space, Details: NodeDetails{HostID: &org, LeadIDs: []uuid.UUID{lead, org}}},
			org: actor(org, orgAccount, reference), lead: actor(lead, true, false)}
	}
	plans, hosted, idOnly := &SpaceSelection{Account: true, AccountPlans: true}, &SpaceSelection{Account: true, Hosted: &SpaceSelection{}}, &SpaceSelection{}
	for _, c := range []struct {
		name         string
		before       SpaceSelection // the root's own selection of org's account, read before the page
		hostedBefore bool           // the read before the page carried hosted
		late         map[string]*SpaceSelection
		page         BootDocument
		fetch        []uuid.UUID // rows read after the page
		planned      []uuid.UUID // owners whose plans batch
		unread       []uuid.UUID // owners whose row holds no complete hosted: a selected hosted answers the marker
		placed       []uuid.UUID
	}{
		{"a late host's plans", SpaceSelection{}, false, map[string]*SpaceSelection{"host": plans}, page(true, false),
			[]uuid.UUID{org}, []uuid.UUID{org}, []uuid.UUID{org}, []uuid.UUID{org}},
		{"a late host's hosted: not read in full", SpaceSelection{}, false, map[string]*SpaceSelection{"host": hosted}, page(true, false),
			[]uuid.UUID{org}, nil, []uuid.UUID{org}, []uuid.UUID{org}},
		{"read before the page, plans selected late: no second row", SpaceSelection{Account: true}, false,
			map[string]*SpaceSelection{"host": plans}, page(true, false), nil, []uuid.UUID{org}, []uuid.UUID{org}, []uuid.UUID{org}},
		{"read before the page without hosted, hosted selected late: not read in full", SpaceSelection{Account: true}, false,
			map[string]*SpaceSelection{"host": hosted}, page(true, false), nil, nil, []uuid.UUID{org}, []uuid.UUID{org}},
		{"read before the page with hosted: complete", SpaceSelection{Account: true, Hosted: &SpaceSelection{}}, true,
			map[string]*SpaceSelection{"host": hosted}, page(true, false), nil, nil, nil, []uuid.UUID{org}},
		{"provenance: only the field that selects the account", SpaceSelection{}, false,
			map[string]*SpaceSelection{"host": plans}, page(true, false), []uuid.UUID{org}, []uuid.UUID{org}, []uuid.UUID{org}, []uuid.UUID{org}},
		{"two fields, one owner: the union", SpaceSelection{}, false, map[string]*SpaceSelection{"host": {Account: true}, "leads": plans},
			page(true, false), []uuid.UUID{lead, org}, []uuid.UUID{lead, org}, []uuid.UUID{lead, org}, []uuid.UUID{lead, org}},
		{"the id alone on the declared reference", SpaceSelection{}, false, map[string]*SpaceSelection{"host": idOnly},
			page(true, true), nil, nil, nil, nil},
		{"the id alone without a declared reference", SpaceSelection{}, false, map[string]*SpaceSelection{"host": idOnly},
			page(true, false), []uuid.UUID{org}, nil, []uuid.UUID{org}, []uuid.UUID{org}},
		{"the face's account-field verdict refused", SpaceSelection{}, false, map[string]*SpaceSelection{"host": plans},
			page(false, false), nil, nil, nil, nil},
	} {
		reads := &accountReads{}
		reads.demand([]uuid.UUID{org}, c.before)
		if unread := reads.unread(); len(unread) > 0 { // the read before the page
			reads.record(unread, map[uuid.UUID]*ViewerAccount{org: {ID: uuid.New(), AssignmentsAllowed: true}}, c.hostedBefore, &SubtreeQuery{})
		}
		reads.fromPage(c.page, c.late)
		fetch := reads.unread()
		rows := map[uuid.UUID]*ViewerAccount{}
		for _, id := range fetch {
			rows[id] = &ViewerAccount{ID: uuid.New(), AssignmentsAllowed: true}
		}
		reads.record(fetch, rows, false, nil)
		planned, marker, placed := []uuid.UUID{}, []uuid.UUID{}, []uuid.UUID{}
		for owner, account := range reads.accounts {
			if reads.planned()[account.ID] != nil {
				planned = append(planned, owner)
			}
			if account.HostedUnread {
				marker = append(marker, owner)
			}
		}
		reads.placeOn(c.page)
		for id, header := range c.page {
			if header.Details.AccountRead {
				placed = append(placed, id)
			}
		}
		sorted := func(ids []uuid.UUID) []uuid.UUID {
			slices.SortFunc(ids, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
			return ids
		}
		require.Equal(t, sorted(slices.Clone(c.fetch)), sorted(fetch), "%s: rows fetched after the page", c.name)
		require.ElementsMatch(t, c.planned, planned, "%s: plans", c.name)
		require.ElementsMatch(t, c.unread, marker, "%s: hosted not read in full", c.name)
		require.ElementsMatch(t, c.placed, placed, "%s: placed", c.name)
	}
}
