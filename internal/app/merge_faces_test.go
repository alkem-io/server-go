package app

import (
	"reflect"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// Every field of SpaceSelection is either a face field MergeFaces copies back from the merge or one it keeps, so the two
// hosted merges (accountRows, selectOwnerAccount) cannot miss a field: a new field fails this test until it is classified.
func TestMergeFacesClassifiesEverySelectionField(t *testing.T) {
	faces := []string{"Fields", "Can", "ActorFields", "Facets", "ActorFacets", "ReferencePaths", "Leads", "Parents", "Host", "HubCurated", "OwnerAccounts", "SubspaceDepth"}
	kept := []string{"CommentRoom", "UserCredentialFields", "ActorSettingsInternal", "SummaryFields", "ProjectedFacets", "Issuers", "Payloads",
		"Account", "Platform", "Hosted", "HostedDepth", "AccountPlans", "AccountHost", "AccountDetails", "AccountID", "PlatformFields", "ChildDepths", "Total",
		"PostFields", "PostResponses", "ResponseFields", "TemplateDocuments", "MembershipStatus", "AncestorStanding", "ClosestStanding", "SpaceStanding", "ContentStanding", "RefStanding", "SubspaceStanding", "Requested", "MembershipRequestFields"}
	var all []string
	for field := range reflect.TypeFor[SpaceSelection]().Fields() {
		all = append(all, field.Name)
	}
	require.ElementsMatch(t, all, slices.Concat(faces, kept), "classify the new SpaceSelection field: a face field MergeFaces copies, or one it keeps")

	namespace := "profile"
	other := SpaceSelection{Fields: []string{"about"}, Can: []string{"read"}, ActorFields: []string{"displayName"}, Facets: FacetFilters{{Namespace: &namespace}},
		ActorFacets: FacetFilters{{Namespace: &namespace}}, ReferencePaths: []string{"host.id"}, Leads: true, Parents: true, Host: true, HubCurated: true, SubspaceDepth: 1,
		OwnerAccounts: map[string]*SpaceSelection{"host": {Account: true}},
		Account:       true, Hosted: &SpaceSelection{}, AccountPlans: true, Total: true} // what the page keeps for itself
	var page SpaceSelection
	page.MergeFaces(other)
	want, got := reflect.ValueOf(MergeSelections(SpaceSelection{}, other)), reflect.ValueOf(page)
	for _, name := range faces {
		require.False(t, got.FieldByName(name).IsZero(), "%s is taken from the merge", name)
		require.Equal(t, want.FieldByName(name).Interface(), got.FieldByName(name).Interface(), name)
	}
	require.False(t, page.Account || page.AccountPlans || page.Total || page.Hosted != nil, "the account schedule and the page's controls stay the page's")
}
