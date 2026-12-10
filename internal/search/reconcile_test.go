package search

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

var (
	platform = up(entity.PlatformID, "platform")
	spaceID  = uuid.New()
	inSpace  = up(spaceID, "space")
)

func TestSearchIndexabilityTable(t *testing.T) {
	d := testDeclarations(t)
	callout, response := uuid.New(), uuid.New()
	kb := up(uuid.New(), "knowledge_base")
	cases := []struct {
		name     string
		row      postgres.SearchEntity
		position string
		kind     string
	}{
		{"space", node(spaceID, "space", "S", platform), "", "space"},
		{"callout", node(callout, "post", "C", inSpace, platform), "callout", "text"},
		{"response", node(response, "post", "R", up(callout, "post"), inSpace, platform), "response", "text"},
		{"callout document", node(uuid.New(), "document", "D", up(callout, "post"), inSpace, platform), "callout", "excalidraw"},
		{"response document", node(uuid.New(), "document", "D", up(response, "post"), up(callout, "post"), inSpace, platform), "response", "excalidraw"},
		{"user", node(uuid.New(), "user", "U", platform), "", "user"},
		{"organization", node(uuid.New(), "organization", "O", platform), "", "organization"},
	}
	for _, c := range cases {
		doc := document(d, c.row)
		require.NotNil(t, doc, c.name)
		require.Equal(t, c.position, doc.Position, c.name)
		require.Equal(t, c.kind, doc.Kind, c.name)
		require.Equal(t, c.row.Ancestors[len(c.row.Ancestors)-1].ID, entity.PlatformID)
		if c.row.Type == "space" {
			require.Equal(t, 0, *doc.Depth, "a top-level space has no space above it")
		} else {
			require.Nil(t, doc.Depth, c.name)
		}
	}
	subspace := node(uuid.New(), "space", "Sub", inSpace, platform)
	require.Equal(t, 1, *document(d, subspace).Depth)
	draft := node(uuid.New(), "post", "Draft callout", inSpace, platform) // drafts are indexed: the verdict decides
	require.NotNil(t, document(d, draft))

	tombstone := node(uuid.New(), "tombstone", "T", inSpace, platform)
	template := node(uuid.New(), "post", "Template post", inSpace, platform)
	template.Authoring = true
	kbPost := node(uuid.New(), "post", "Knowledge", kb, platform)
	standalone := node(uuid.New(), "document", "Standalone", inSpace, platform)
	standalone.DocRole = "standalone"
	service := node(uuid.New(), "user", "Service", platform)
	service.ServiceProfile = true
	guest := node(uuid.New(), "guest", "Guest", platform)
	reply := node(uuid.New(), "post", "Reply", up(response, "post"), up(callout, "post"), inSpace, platform)
	poll := node(uuid.New(), "post", "Poll response", up(callout, "post"), inSpace, platform)
	poll.ContentKind = "poll" // the contributions type set holds text responses only
	for name, row := range map[string]postgres.SearchEntity{"tombstone": tombstone, "template": template, "knowledge base": kbPost,
		"standalone document": standalone, "service profile": service, "guest": guest, "reply to a response": reply, "poll response": poll} {
		require.Nil(t, document(d, row), name)
	}
}

func TestSearchDocumentFields(t *testing.T) {
	d := testDeclarations(t)
	stage, other := uuid.New(), uuid.New()
	callout := uuid.New()
	description := strings.Repeat("é", 20<<10) // 40 KiB of two-byte runes
	row := node(uuid.New(), "document", "Board", postgres.SearchAncestor{ID: callout, Type: "post", Stage: &stage}, inSpace, platform)
	row.Description, row.Location, row.Tags = &description, []byte(`{"city":"Delft","country":"NL","lat":1}`), []string{"Bee"}
	doc := document(d, row)
	require.Equal(t, &stage, doc.StageID, "a callout's document takes the callout's stage")
	require.Len(t, doc.Description, maxText, "truncated to 32 KiB at a rune boundary")
	euros := strings.Repeat("€", 12<<10) // three-byte runes: 32 KiB falls inside one
	row.Description = &euros
	require.Len(t, document(d, row).Description, maxText-maxText%3, "cut back to the rune boundary below the limit")
	require.Equal(t, "Delft NL", doc.Location)
	require.Equal(t, []uuid.UUID{callout, spaceID, entity.PlatformID}, doc.Ancestors)
	require.Equal(t, []string{"Bee"}, doc.Tags)
	own := node(callout, "post", "Callout", inSpace, platform)
	own.Stage = &other
	require.Equal(t, &other, document(d, own).StageID)
	require.Nil(t, document(d, node(spaceID, "space", "S", platform)).StageID)
}

func TestSearchReconcileActions(t *testing.T) {
	es := newFakeElastic(t)
	callout, child, moved, templatePost, gone, removed := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	template := node(templatePost, "post", "Template", inSpace, platform)
	template.Authoring = true
	tombstone := node(removed, "tombstone", "T", inSpace, platform)
	store := newFakeStore(node(callout, "post", "Callout", inSpace, platform), node(child, "document", "Board", up(callout, "post"), inSpace, platform),
		node(moved, "post", "Moved", inSpace, platform), template, tombstone)
	store.descendants[callout] = []uuid.UUID{child}
	s := newTestService(t, store, es.server.URL)
	ctx := t.Context()
	other := uuid.New()
	es.docs[moved.String()] = map[string]any{"ancestors": []any{other.String(), entity.PlatformID.String()}}
	es.docs[removed.String()] = map[string]any{"ancestors": []any{spaceID.String()}}
	plans, err := s.reconcile(ctx, []app.ReconcileTarget{{ID: callout, Subtree: true}, {ID: moved}, {ID: templatePost}, {ID: gone}, {ID: removed}})
	require.NoError(t, err)
	written := map[uuid.UUID]bool{}
	for _, plan := range plans {
		for _, a := range plan.actions {
			written[a.ID] = a.Document != nil
		}
	}
	require.Equal(t, child, plans[callout].actions[0].ID, "a descendant is written because of the entity that brought it")
	require.Equal(t, map[uuid.UUID]bool{callout: true, child: true, moved: true, templatePost: false, gone: false, removed: false}, written,
		"a new entity brings its descendants; a template post is only deleted")
	require.True(t, plans[gone].sweep)
	require.True(t, plans[removed].sweep)
	require.False(t, plans[templatePost].sweep, "a never-indexed template post gets no delete by ancestor")

	es.fail = func(path string) int {
		if strings.HasSuffix(path, "/_mget") {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	plans, err = s.reconcile(ctx, []app.ReconcileTarget{{ID: callout}})
	require.NoError(t, err)
	require.Len(t, plans[callout].actions, 1, "an ordinary fact updates only its target")
	plans, err = s.reconcile(ctx, []app.ReconcileTarget{{ID: callout, Subtree: true}})
	require.NoError(t, err)
	require.Len(t, plans[callout].actions, 2, "a subtree fact brings the descendants without looking up stored keys")
	es.fail = nil

	store.rows[templatePost] = node(templatePost, "post", "Was indexed", up(uuid.New(), "knowledge_base"), platform)
	es.docs[templatePost.String()] = map[string]any{}
	plans, err = s.reconcile(ctx, []app.ReconcileTarget{{ID: templatePost}})
	require.NoError(t, err)
	require.True(t, plans[templatePost].sweep, "an entry that is no longer indexable takes the entries under it")

	actions, err := s.documents(ctx, []uuid.UUID{callout, templatePost, gone})
	require.NoError(t, err)
	require.Len(t, actions, 1, "the pass variant writes indexable ids only and deletes nothing")
}

// TestSearchReconcileExpandsThroughEntitiesWithoutAnEntry: a response of a document kind has no entry of its own, so its
// fact must still bring the document indexed under it; template content writes and expands nothing.
func TestSearchReconcileExpandsThroughEntitiesWithoutAnEntry(t *testing.T) {
	es := newFakeElastic(t)
	callout, response, board, template, templateBoard := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	responseRow := node(response, "post", "Whiteboard response", up(callout, "post"), inSpace, platform)
	responseRow.ContentKind = "whiteboard"
	templateRow := node(template, "post", "Template", inSpace, platform)
	templateRow.Authoring = true
	store := newFakeStore(node(callout, "post", "Callout", inSpace, platform), responseRow,
		node(board, "document", "Board", up(response, "post"), up(callout, "post"), inSpace, platform), templateRow,
		node(templateBoard, "document", "Template board", up(template, "post"), inSpace, platform))
	store.descendants[response] = []uuid.UUID{board}
	store.descendants[template] = []uuid.UUID{templateBoard}
	s := newTestService(t, store, es.server.URL)
	plans, err := s.reconcile(t.Context(), []app.ReconcileTarget{{ID: response, Subtree: true}, {ID: template, Subtree: true}})
	require.NoError(t, err)
	written := map[uuid.UUID]bool{}
	for _, plan := range plans {
		require.False(t, plan.sweep, "neither had an entry")
		for _, a := range plan.actions {
			written[a.ID] = a.Document != nil
		}
	}
	require.Equal(t, map[uuid.UUID]bool{response: false, board: true, template: false}, written)
}

// TestSearchIndexedFieldsAreFaceFields pins the invariant that lets space and actor hits be admitted at the face tier:
// every text field the index holds for those types is one of the type's declared face fields, or the type declares none
// (an actor declaring none is a face as a whole). A new indexed field fails here until it is a face field or the hits of
// that type stop being admitted at the face tier.
func TestSearchIndexedFieldsAreFaceFields(t *testing.T) {
	pool := testkit.RegistryDatabase(t)
	faceOf := map[string]string{"display_name": "about", "tagline": "about", "description": "about", "location": "about", "tags": "tags", "why": "about", "who": "about"}
	keys := []string{"id", "entity_type", "kind", "position", "depth", "ancestors", "stage_id"}
	d := testDeclarations(t)
	for _, typ := range []string{"space", "user", "organization"} {
		var declared []string
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT read_meta_fields FROM entity_type_config WHERE entity_type=$1`, typ).Scan(&declared))
		row := node(uuid.New(), typ, "Name", platform)
		tagline, description := "Line", "About"
		row.Tagline, row.Description, row.Location, row.Tags = &tagline, &description, []byte(`{"city":"Delft"}`), []string{"tag"}
		row.Why, row.Who = "Why", "Who"
		doc := document(d, row)
		require.NotNil(t, doc, typ)
		raw, err := json.Marshal(doc)
		require.NoError(t, err)
		var fields map[string]any
		require.NoError(t, json.Unmarshal(raw, &fields))
		for field := range fields {
			if slices.Contains(keys, field) || len(declared) == 0 {
				continue
			}
			require.Contains(t, declared, faceOf[field], "%s.%s is indexed but is not a face field", typ, field)
		}
	}
}

func TestSearchReconcileRetainsEntryUntilDescendantsAreSwept(t *testing.T) {
	es := newFakeElastic(t)
	former, child := uuid.New(), uuid.New()
	s := newTestService(t, newFakeStore(node(former, "post", "Former callout", up(uuid.New(), "knowledge_base"), platform)), es.server.URL)
	es.docs[former.String()] = map[string]any{}
	es.docs[child.String()] = map[string]any{"ancestors": []any{former.String()}}
	failed := false
	es.fail = func(path string) int {
		if !failed && strings.HasSuffix(path, "/_refresh") {
			failed = true
			return http.StatusServiceUnavailable
		}
		return 0
	}
	outcomes, err := s.Reconcile(t.Context(), []app.ReconcileTarget{{ID: former}})
	require.NoError(t, err)
	require.ErrorContains(t, outcomes[former], "sweep search descendants")
	require.ElementsMatch(t, []string{former.String(), child.String()}, es.ids())
	outcomes, err = s.Reconcile(t.Context(), []app.ReconcileTarget{{ID: former}})
	require.NoError(t, err)
	require.Empty(t, outcomes)
	require.Empty(t, es.ids())
}

func TestSearchPriorEntryFailureOnlyRetriesAffectedTarget(t *testing.T) {
	es := newFakeElastic(t)
	former, independent := uuid.New(), uuid.New()
	store := newFakeStore(node(former, "post", "Former callout", up(uuid.New(), "knowledge_base"), platform),
		node(independent, "user", "Updated user", platform))
	s := newTestService(t, store, es.server.URL)
	es.docs[former.String()] = map[string]any{}
	es.fail = func(path string) int {
		if strings.HasSuffix(path, "/_mget") {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	targets := []app.ReconcileTarget{{ID: former, Subtree: true}, {ID: independent}}
	outcomes, err := s.Reconcile(t.Context(), targets)
	require.NoError(t, err)
	require.Error(t, outcomes[former])
	require.NotContains(t, outcomes, independent)
	require.ElementsMatch(t, []string{former.String(), independent.String()}, es.ids())
}

func TestSearchMoveRetriesDescendantsAfterPartialBulkFailure(t *testing.T) {
	es := newFakeElastic(t)
	root, nested, rejected, sibling := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	oldParent, newParent := uuid.New(), uuid.New()
	rootSpace, nestedSpace, parent := up(root, "space"), up(nested, "space"), up(newParent, "space")
	rows := []postgres.SearchEntity{
		node(root, "space", "Moved space", parent, platform),
		node(nested, "space", "Nested space", rootSpace, parent, platform),
		node(rejected, "post", "Rejected post", nestedSpace, rootSpace, parent, platform),
		node(sibling, "post", "Written sibling", nestedSpace, rootSpace, parent, platform),
	}
	store := newFakeStore(rows...)
	store.descendants[root] = []uuid.UUID{nested, rejected, sibling}
	store.descendants[nested] = []uuid.UUID{rejected, sibling}
	service := newTestService(t, store, es.server.URL)
	old := make(map[uuid.UUID][]uuid.UUID, len(rows))
	ids := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
		keys := document(service.deps.Declarations, row).Ancestors
		keys[len(keys)-2] = oldParent
		old[row.ID] = keys
		es.docs[row.ID.String()] = map[string]any{"ancestors": keys}
	}
	es.reject = map[string]bool{rejected.String(): true}
	ctx := t.Context()
	outcomes, err := service.Reconcile(ctx, []app.ReconcileTarget{{ID: root, Subtree: true}, {ID: nested, Subtree: true}})
	require.NoError(t, err)
	require.ErrorContains(t, outcomes[root], "search index rejected 1 bulk items")
	require.ErrorContains(t, outcomes[nested], "search index rejected 1 bulk items")

	stored, err := service.deps.Index.Stored(ctx, ids)
	require.NoError(t, err)
	require.Contains(t, stored[root].Ancestors, newParent, "the root was written despite the rejected item")
	require.Contains(t, stored[nested].Ancestors, newParent, "the nested root was also written")
	require.Equal(t, old[rejected], stored[rejected].Ancestors, "the rejected item was not overwritten")
	require.Contains(t, stored[sibling].Ancestors, newParent, "the bulk really wrote a sibling while rejecting the other item")

	es.mu.Lock()
	delete(es.reject, rejected.String())
	es.mu.Unlock()
	outcomes, err = service.Reconcile(ctx, []app.ReconcileTarget{{ID: root, Subtree: true}})
	require.NoError(t, err)
	require.Empty(t, outcomes)
	stored, err = service.deps.Index.Stored(ctx, ids)
	require.NoError(t, err)
	for _, row := range rows {
		require.Equal(t, document(service.deps.Declarations, row).Ancestors, stored[row.ID].Ancestors, "the root's retry repairs its whole subtree")
	}
}
