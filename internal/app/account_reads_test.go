package app

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// The account step's planning over the demands of every entry point: which rows are
// fetched, which plans batch, whose row lacks hosted and where each account is placed. Owner deduplication is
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
		bare         []uuid.UUID // owners whose row lacks hosted: none a path selects hosted of
		placed       []uuid.UUID
	}{
		{"a late host's plans", SpaceSelection{}, false, map[string]*SpaceSelection{"host": plans}, page(true, false),
			[]uuid.UUID{org}, []uuid.UUID{org}, []uuid.UUID{org}, []uuid.UUID{org}},
		{"a late host's hosted: read in full", SpaceSelection{}, false, map[string]*SpaceSelection{"host": hosted}, page(true, false),
			[]uuid.UUID{org}, nil, nil, []uuid.UUID{org}},
		{"read before the page, plans selected late: no second row", SpaceSelection{Account: true}, false,
			map[string]*SpaceSelection{"host": plans}, page(true, false), nil, []uuid.UUID{org}, []uuid.UUID{org}, []uuid.UUID{org}},
		{"read before the page without hosted, hosted selected late: its hosted read again", SpaceSelection{Account: true}, false,
			map[string]*SpaceSelection{"host": hosted}, page(true, false), []uuid.UUID{org}, nil, nil, []uuid.UUID{org}},
		{"read before the page with hosted: complete", SpaceSelection{Account: true, Hosted: &SpaceSelection{}}, true,
			map[string]*SpaceSelection{"host": hosted}, page(true, false), nil, nil, nil, []uuid.UUID{org}},
		{"provenance: only the field that selects the account", SpaceSelection{}, false,
			map[string]*SpaceSelection{"host": plans}, page(true, false), []uuid.UUID{org}, []uuid.UUID{org}, []uuid.UUID{org}, []uuid.UUID{org}},
		{"two fields, one owner: the union", SpaceSelection{}, false, map[string]*SpaceSelection{"host": {Account: true}, "leads": plans},
			page(true, false), []uuid.UUID{lead, org}, []uuid.UUID{lead, org}, []uuid.UUID{lead, org}, []uuid.UUID{lead, org}},
		{"a mixed late batch: hosted for its owner alone", SpaceSelection{}, false, map[string]*SpaceSelection{"host": hosted, "leads": plans},
			page(true, false), []uuid.UUID{lead, org}, []uuid.UUID{lead, org}, []uuid.UUID{lead}, []uuid.UUID{lead, org}},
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
			var hosted []uuid.UUID
			if c.hostedBefore {
				hosted = unread
			}
			plans := slices.DeleteFunc(slices.Clone(unread), func(id uuid.UUID) bool { return !reads.requested[id].plans })
			reads.record(unread, map[uuid.UUID]*ViewerAccount{org: {ID: uuid.New(), AssignmentsAllowed: true}}, hosted, plans, true, &SubtreeQuery{})
		}
		reads.fromPage(c.page, c.late)
		fetch := reads.unread()
		rows := map[uuid.UUID]*ViewerAccount{}
		for _, id := range fetch {
			rows[id] = &ViewerAccount{ID: uuid.New(), AssignmentsAllowed: true}
		}
		before := maps.Clone(reads.accounts)
		withHosted := slices.DeleteFunc(slices.Clone(fetch), func(id uuid.UUID) bool { return !reads.requested[id].hosted || reads.carried[id].hosted })
		withPlans := slices.DeleteFunc(slices.Clone(fetch), func(id uuid.UUID) bool { return !reads.requested[id].plans || reads.carried[id].plans })
		details := len(withPlans) != 0 || slices.ContainsFunc(fetch, func(id uuid.UUID) bool { return reads.requested[id].details && !reads.carried[id].details })
		reads.record(fetch, rows, withHosted, withPlans, details, nil)
		planned, bare, placed := plannedOwners(reads), []uuid.UUID{}, []uuid.UUID{}
		for owner, account := range reads.accounts {
			if !reads.carried[owner].hosted {
				bare = append(bare, owner)
			}
			if before[owner] != nil {
				require.Same(t, before[owner], account, "%s: a re-read keeps the row read before the page", c.name)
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
		require.ElementsMatch(t, c.bare, bare, "%s: rows without hosted", c.name)
		require.ElementsMatch(t, c.placed, placed, "%s: placed", c.name)
	}
}

// plannedOwners is the owners whose readable plans a path selects, from their account read or the late batch.
func plannedOwners(reads *accountReads) []uuid.UUID {
	planned := []uuid.UUID{}
	for owner, account := range reads.accounts {
		if account != nil && account.AssignmentsAllowed && reads.requested[owner].plans {
			planned = append(planned, owner)
		}
	}
	return planned
}

// A row read without details is read again, for them alone, when a later round selects them, and keeps the hosted read
// first; a row that holds both is not read again.
func TestAccountReadsCompleteARowReadWithoutDetails(t *testing.T) {
	org, rows := uuid.New(), &detailRows{space: uuid.New()}
	reads := &accountReads{}
	reads.want(org, SpaceSelection{Account: true, Hosted: &SpaceSelection{}})
	require.NoError(t, reads.read(t.Context(), rows, nil))
	first := reads.accounts[org]
	reads.want(org, SpaceSelection{Account: true, AccountDetails: true})
	require.NoError(t, reads.read(t.Context(), rows, nil))
	require.Same(t, first, reads.accounts[org], "a re-read completes the row its holders keep")
	reads.want(org, SpaceSelection{Account: true, AccountDetails: true, Hosted: &SpaceSelection{}})
	require.NoError(t, reads.read(t.Context(), rows, nil))
	require.Equal(t, []string{"hosted", "details"}, rows.calls, "read again once, for its details alone")
	require.True(t, reads.accounts[org].CanAcceptTransfer)
	require.Equal(t, []uuid.UUID{rows.space}, reads.accounts[org].Hosted.Spaces, "the hosted read first is kept")
	require.Equal(t, []uuid.UUID{rows.space}, reads.late.IDs, "its hosted queued once")
}

// Owners sharing an account, its agents or an organization and its agent, each get the plan assignments their paths
// select from the one account read. A row read before a path selects its plans is not read again: those plans are one
// batch after the rounds.
func TestAccountReadsPlanEveryOwnerOfASharedAccount(t *testing.T) {
	first, second, rows := uuid.New(), uuid.New(), &detailRows{space: uuid.New(), account: uuid.New()}
	reads := &accountReads{}
	for _, id := range []uuid.UUID{first, second} {
		reads.want(id, SpaceSelection{Account: true, AccountPlans: true, AccountDetails: true})
	}
	require.NoError(t, reads.read(t.Context(), rows, nil))
	require.Equal(t, []string{"plans", "plans"}, rows.calls, "one read carries both owners' plans")
	require.NoError(t, reads.place(t.Context(), rows, BootDocument{}, SpaceSelection{}, nil))
	require.Equal(t, []string{"plans", "plans"}, rows.calls, "and no plan batch follows")
	require.NotNil(t, reads.accounts[first].Assignments)
	require.NotNil(t, reads.accounts[second].Assignments)

	late, rows := uuid.New(), &detailRows{space: uuid.New()}
	reads = &accountReads{}
	reads.want(late, SpaceSelection{Account: true, AccountDetails: true})
	require.NoError(t, reads.read(t.Context(), rows, nil))
	reads.want(late, SpaceSelection{Account: true, AccountPlans: true, AccountDetails: true})
	require.NoError(t, reads.read(t.Context(), rows, nil))
	require.NoError(t, reads.place(t.Context(), rows, BootDocument{}, SpaceSelection{}, nil))
	require.Equal(t, []string{"details", "batch"}, rows.calls, "the row is kept and its late plans are one batch")
	require.NotNil(t, reads.accounts[late].Assignments)

	// two owners of one account select its plans late: the batch asks for that one account, and both get its assignment
	rows = &detailRows{space: uuid.New(), account: uuid.New(), assignment: uuid.New()}
	reads = &accountReads{}
	for _, id := range []uuid.UUID{first, second} {
		reads.want(id, SpaceSelection{Account: true, AccountDetails: true})
	}
	require.NoError(t, reads.read(t.Context(), rows, nil))
	for _, id := range []uuid.UUID{first, second} {
		reads.want(id, SpaceSelection{Account: true, AccountPlans: true, AccountDetails: true})
	}
	require.NoError(t, reads.read(t.Context(), rows, nil))
	require.NoError(t, reads.place(t.Context(), rows, BootDocument{}, SpaceSelection{}, nil))
	require.Equal(t, []uuid.UUID{rows.account}, rows.batched, "one account in the late batch")
	for _, id := range []uuid.UUID{first, second} {
		require.Equal(t, []SpacePlanAssignment{{ID: rows.assignment}}, reads.accounts[id].Assignments)
	}
}

func (d *detailRows) BatchSpacePlanAssignments(_ context.Context, ids []uuid.UUID) (map[uuid.UUID][]SpacePlanAssignment, error) {
	d.calls = append(d.calls, "batch")
	d.batched = append(d.batched, ids...)
	if d.assignment == uuid.Nil {
		return nil, nil
	}
	assignments := map[uuid.UUID][]SpacePlanAssignment{}
	for _, id := range ids {
		assignments[id] = []SpacePlanAssignment{{ID: d.assignment}}
	}
	return assignments, nil
}

// detailRows answers each actor's account row: the actor's own id, or account for every actor when set.
type detailRows struct {
	PlatformFieldReader
	space, account, assignment uuid.UUID
	calls                      []string
	batched                    []uuid.UUID
}

func (d *detailRows) ReadActorAccounts(_ context.Context, actors, hosted, plans []uuid.UUID, details bool) (map[uuid.UUID]*ViewerAccount, error) {
	rows := map[uuid.UUID]*ViewerAccount{}
	for _, id := range actors {
		account := id
		if d.account != uuid.Nil {
			account = d.account
		}
		rows[id] = &ViewerAccount{ID: account, CanAcceptTransfer: details, AssignmentsAllowed: details}
		// like the store, an actor in both lists gets both fields; the call keeps one label, hosted first
		label := ""
		if details {
			label = "details"
		}
		if slices.Contains(plans, id) {
			rows[id].Assignments = []SpacePlanAssignment{}
			label = "plans"
		}
		if slices.Contains(hosted, id) {
			rows[id].Hosted.Spaces = []uuid.UUID{d.space}
			label = "hosted"
		}
		if label != "" {
			d.calls = append(d.calls, label)
		}
	}
	return rows, nil
}

type noAccountRows struct{ PlatformFieldReader }

func (noAccountRows) ReadActorAccounts(context.Context, []uuid.UUID, []uuid.UUID, []uuid.UUID, bool) (map[uuid.UUID]*ViewerAccount, error) {
	return nil, nil
}

// The page read before an account step faces what the owners' hosted selects, its parents, host, leads, curated hub items and reference paths included.
func TestAccountRowsFaceHostedParentsHostAndLeads(t *testing.T) {
	var query SubtreeQuery
	_, err := accountRows(t.Context(), noAccountRows{}, []uuid.UUID{uuid.New()}, nil, &query,
		SpaceSelection{Account: true, Hosted: &SpaceSelection{Parents: true, Host: true, Leads: true, HubCurated: true, ReferencePaths: []string{"host.id"}}})
	require.NoError(t, err)
	require.True(t, query.Selection.Parents)
	require.True(t, query.Selection.Host)
	require.True(t, query.Selection.Leads)
	require.True(t, query.Selection.HubCurated)
	require.Equal(t, []string{"host.id"}, query.Selection.ReferencePaths)
}
