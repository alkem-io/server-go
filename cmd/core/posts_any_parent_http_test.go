package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

// A forum discussion is a Post whose parent is a forum_category: its reads and moves are those of every post.

func forumCategory(t *testing.T, f *documentFixture, handle string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM entity WHERE entity_type='forum_category' AND handle=$1`, handle).Scan(&id))
	return id
}

func postParentAndRoom(t *testing.T, f *documentFixture, post uuid.UUID) (uuid.UUID, uuid.UUID) {
	t.Helper()
	var parent, room uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT e.parent_id,r.id FROM entity e
JOIN entity r ON r.parent_id=e.id AND r.entity_type='room' WHERE e.id=$1`, post).Scan(&parent, &room))
	return parent, room
}

func TestCoreForumDiscussionReadsLikeAnyPost(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	help := forumCategory(t, f, "help")
	discussion, codes := postControlsCreate(t, f, f.member, help, postControlsBlueprint("text", "Forum topic", map[string]any{}, nil))
	require.Empty(t, codes)
	var forum uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT parent_id FROM entity WHERE id=$1`, help).Scan(&forum))
	_, room := postParentAndRoom(t, f, discussion)
	type face struct {
		ID        uuid.UUID
		URL       *string
		UpdatedAt string
		Room      struct{ ID uuid.UUID }
		Space     *struct{ ID uuid.UUID }
	}
	for name, actor := range map[string]uuid.UUID{"author": f.member, "signed in": f.admin, "signed out": entity.AnonymousActorID} {
		var read struct{ Post face }
		require.Empty(t, f.call(t, actor, `query($id:UUID!){post(id:$id){id url updatedAt room{id} space{id}}}`,
			map[string]any{"id": discussion}, &read), name)
		require.Equal(t, discussion, read.Post.ID, name)
		require.NotEmpty(t, read.Post.UpdatedAt, name)
		require.Equal(t, room, read.Post.Room.ID, name)
		require.Nil(t, read.Post.Space, name) // a post outside every Space has none (010 R31)
		require.NotNil(t, read.Post.URL, name)
		require.Equal(t, "/forum/discussion/forum-topic", *read.Post.URL, name)

		var resolved struct {
			Resolve struct {
				Node      face
				Ancestors []struct {
					ID         uuid.UUID
					EntityType string
				}
			}
		}
		require.Empty(t, f.call(t, actor, `query($u:String!){resolve(url:$u){node{id ... on Post{updatedAt room{id}}} ancestors{id entityType}}}`,
			map[string]any{"u": *read.Post.URL}, &resolved), name)
		require.Equal(t, discussion, resolved.Resolve.Node.ID, name)
		require.NotEmpty(t, resolved.Resolve.Node.UpdatedAt, name)
		require.Equal(t, room, resolved.Resolve.Node.Room.ID, name)
		require.Len(t, resolved.Resolve.Ancestors, 2, name) // root first: the forum, then the category
		require.Equal(t, forum, resolved.Resolve.Ancestors[0].ID, name)
		require.Equal(t, help, resolved.Resolve.Ancestors[1].ID, name)
	}
}

const resolvedPostDocument = `query($u:String!){resolve(url:$u){node{id ... on Post{updatedAt room{id}}} ancestors{id}}}`

func TestCoreResolvedPostServesItsFace(t *testing.T) {
	// Serial: asserts a latency budget.
	unsetDocumentOpen(t)
	f := documentFixtureWithSQLStats(t, true)
	postControlsStage(t, f)
	post, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", "Space topic", map[string]any{}, nil))
	require.Empty(t, codes)
	var space string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT handle FROM entity WHERE id=$1`, f.space).Scan(&space))
	_, room := postParentAndRoom(t, f, post)
	limit := testkit.Budget(t, resolvedPostDocument)
	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for range testkit.BudgetWarmups + testkit.BudgetMeasurements {
		start := time.Now()
		response := f.graphql(t, t.Context(), f.admin, resolvedPostDocument, map[string]any{"u": "/" + space + "/collaboration/space-topic"})
		elapsed := time.Since(start)
		var answer struct {
			Data struct {
				Resolve struct {
					Node struct {
						ID        uuid.UUID
						UpdatedAt string
						Room      struct{ ID uuid.UUID }
					}
					Ancestors []struct{ ID uuid.UUID }
				}
			}
			Errors     []json.RawMessage
			Extensions struct{ SQLQueries, SQLControls int }
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer))
		require.Empty(t, answer.Errors, response.Body.String())
		require.Equal(t, post, answer.Data.Resolve.Node.ID)
		require.NotEmpty(t, answer.Data.Resolve.Node.UpdatedAt)
		require.Equal(t, room, answer.Data.Resolve.Node.Room.ID)
		require.Len(t, answer.Data.Resolve.Ancestors, 1) // its Space, never the self-parented platform
		require.Equal(t, f.space, answer.Data.Resolve.Ancestors[0].ID)
		require.LessOrEqual(t, answer.Extensions.SQLQueries, limit.MaxSQL)
		samples = append(samples, testkit.BudgetSample{SQLQueries: answer.Extensions.SQLQueries, SQLControls: answer.Extensions.SQLControls, Elapsed: elapsed})
	}
	t.Logf("resolve of a Space post: sql=%d controls=%d", samples[len(samples)-1].SQLQueries, samples[len(samples)-1].SQLControls)
	testkit.AssertBudget(t, resolvedPostDocument, "resolve of a Space post with its updatedAt and room, as its space's host", samples)
}

func TestCoreForumDiscussionMovesBetweenCategories(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t, postPageTracer{})
	help, other := forumCategory(t, f, "help"), forumCategory(t, f, "other")
	discussion, codes := postControlsCreate(t, f, f.member, help, postControlsBlueprint("text", "Moving topic", map[string]any{}, nil))
	require.Empty(t, codes)
	_, room := postParentAndRoom(t, f, discussion)
	support := f.admin // tracePostMutation acts as the fixture's admin
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'support')`, support)
	require.NoError(t, err)
	move := `mutation($id:UUID!,$parent:UUID!){movePost(id:$id,parent:$parent){post{id} fromParent{id}}}`
	refused := func(actor, destination uuid.UUID, code string) {
		t.Helper()
		var data map[string]any
		require.Equal(t, []string{code}, f.call(t, actor, move, map[string]any{"id": discussion, "parent": destination}, &data))
		parent, _ := postParentAndRoom(t, f, discussion)
		require.Equal(t, help, parent)
	}
	refused(f.member, other, "FORBIDDEN") // the ordinary creator holds no MOVE (legacy: PLATFORM_FORUM_MANAGE alone)
	var undeclared uuid.UUID              // a category with no creation grant of its own: Support holds MOVE but may not create there
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_entity_with_profile('forum_category',parent_id,'archive','Archive',NULL,NULL,$2)
FROM entity WHERE id=$1`, help, f.admin).Scan(&undeclared))
	var can struct {
		Post struct{ Can struct{ Move bool } }
	}
	require.Empty(t, f.call(t, support, `query($id:UUID!){post(id:$id){can{move}}}`, map[string]any{"id": discussion}, &can))
	require.True(t, can.Post.Can.Move)
	refused(support, undeclared, "FORBIDDEN") // MOVE, but no CREATE in that category
	refused(support, f.space, "VALIDATION")   // the mover may create in this Space, but it is another container

	var moved struct {
		MovePost struct {
			Post       struct{ ID uuid.UUID }
			FromParent *struct{ ID uuid.UUID }
		}
	}
	trace := f.tracePostMutation(t, move, map[string]any{"id": discussion, "parent": other}, &moved)
	statements := 0
	for name, statement := range trace.statements {
		statements += statement.Calls
		t.Logf("movePost statement %s calls=%d", name, statement.Calls)
	}
	t.Logf("movePost of a forum discussion between categories: %d statements", statements)
	require.Equal(t, 1, trace.statements["PostCreationState"].Calls)  // the destination gate's read is the placement read
	require.Equal(t, 2, trace.statements["GetEntityAncestors"].Calls) // each parent's container, outside a Space
	require.Equal(t, 1, trace.statements["ReadPosts"].Calls)          // the moved post; a category parent is not reread
	require.Equal(t, discussion, moved.MovePost.Post.ID)
	require.Nil(t, moved.MovePost.FromParent) // the old parent is a category, not a Post
	parent, movedRoom := postParentAndRoom(t, f, discussion)
	require.Equal(t, other, parent)
	require.Equal(t, room, movedRoom) // the room follows its post
}

func TestCoreStandaloneDocumentServesItsURLAlone(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	var space string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT handle FROM entity WHERE id=$1`, f.space).Scan(&space))
	var memo uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO document(id,doc_type,role) SELECT create_entity_with_profile('document',$1,NULL,
'Notes',NULL,NULL,$2,'richtext'),'richtext','standalone' RETURNING id`, f.space, f.admin).Scan(&memo))
	for document, route := range map[uuid.UUID]string{f.whiteboard: "/" + space + "/whiteboards/board", memo: "/" + space + "/memos/notes"} {
		standaloneDocumentReads(t, f, document, route)
	}
}

func standaloneDocumentReads(t *testing.T, f *documentFixture, document uuid.UUID, route string) {
	t.Helper()
	type read struct {
		Node *struct {
			ID  uuid.UUID
			URL *string
		}
		Resolve struct {
			Node *struct {
				ID  uuid.UUID
				URL *string
			}
		}
	}
	ask := func(actor uuid.UUID) read {
		var node, resolved read
		require.Empty(t, f.call(t, actor, `query($id:UUID!){node(id:$id){id ... on Document{url}}}`, map[string]any{"id": document}, &node))
		require.Empty(t, f.call(t, actor, `query($u:String!){resolve(url:$u){node{id ... on Document{url}}}}`, map[string]any{"u": route}, &resolved))
		node.Resolve = resolved.Resolve
		return node
	}
	reader := ask(f.admin)
	require.NotNil(t, reader.Node)
	require.Equal(t, document, reader.Node.ID, route)
	require.NotNil(t, reader.Node.URL)
	require.Equal(t, route, *reader.Node.URL)
	require.NotNil(t, reader.Resolve.Node)
	require.Equal(t, document, reader.Resolve.Node.ID, route)
	require.NotNil(t, reader.Resolve.Node.URL, route)
	require.Equal(t, *reader.Node.URL, *reader.Resolve.Node.URL, route)       // one URL, whichever read serves it
	for _, masked := range []uuid.UUID{f.outsider, entity.AnonymousActorID} { // the closed space's document stays hidden
		got := ask(masked)
		require.Nil(t, got.Node)
		require.Nil(t, got.Resolve.Node)
	}
}

func TestCoreSpacePostMoveRefusalsUnchanged(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	first, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", "First callout", map[string]any{}, nil))
	require.Empty(t, codes)
	second, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", "Second callout", map[string]any{}, nil))
	require.Empty(t, codes)
	move := `mutation($id:UUID!,$parent:UUID!){movePost(id:$id,parent:$parent){post{id}}}`
	var data map[string]any // a template's own post is authored, not moved
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, move, map[string]any{"id": seedAuthoringDocumentPost(t, f), "parent": f.space}, &data))
	var hidden uuid.UUID // another user's closed space: the host can neither read nor create there
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph(platform_id(),$1,'Hidden','{"allow_subspaces":false,
 "allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed",
 "allow_platform_support_as_admin":false,"visibility":"active"}',(SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`,
		"hidden-"+uuid.NewString(), f.outsider).Scan(&hidden))
	responsive, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", "Responsive callout", map[string]any{
		"response_kind": "text", "response_policy": map[string]any{"who": "members", "accept_new": true},
	}, nil)) // admits the post as a response, but a top-level post's parent is a Space, not a post
	require.Empty(t, codes)
	for destination, code := range map[uuid.UUID]string{second: "VALIDATION", responsive: "VALIDATION", uuid.New(): "NOT_FOUND", hidden: "NOT_FOUND"} {
		var data map[string]any
		require.Equal(t, []string{code}, f.call(t, f.admin, move, map[string]any{"id": first, "parent": destination}, &data))
		parent, _ := postParentAndRoom(t, f, first)
		require.Equal(t, f.space, parent)
	}
}

func TestCoreForumDiscussionHandlesAreUniqueAcrossTheForum(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	help, other := forumCategory(t, f, "help"), forumCategory(t, f, "other")
	create := func(parent uuid.UUID, title string, handle *string) (uuid.UUID, []string) {
		t.Helper()
		in := map[string]any{"parent": parent, "blueprint": postControlsBlueprint("text", title, map[string]any{}, nil)}
		if handle != nil {
			in["handle"] = *handle
		}
		var data struct {
			CreatePost struct{ Node struct{ ID uuid.UUID } }
		}
		codes := f.call(t, f.member, postControlsCreateMutation, map[string]any{"in": in}, &data)
		return data.CreatePost.Node.ID, codes
	}
	handleOf := func(id uuid.UUID) string {
		t.Helper()
		var handle string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT handle FROM entity WHERE id=$1`, id).Scan(&handle))
		return handle
	}
	first, codes := create(help, "Shared topic", nil)
	require.Empty(t, codes)
	second, codes := create(other, "Shared topic!", nil) // another title, another category, the same base slug
	require.Empty(t, codes)
	third, codes := create(other, "Shared-Topic", nil)
	require.Empty(t, codes)
	require.Equal(t, "shared-topic", handleOf(first))
	require.Equal(t, "shared-topic-1", handleOf(second))
	require.Equal(t, "shared-topic-2", handleOf(third))

	taken, free := "shared-topic", "chosen-topic"
	var before int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM entity WHERE entity_type='post'`).Scan(&before))
	_, codes = create(other, "Explicit topic", &taken) // taken in another category of the forum
	require.Equal(t, []string{"CONFLICT"}, codes)
	var after int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM entity WHERE entity_type='post'`).Scan(&after))
	require.Equal(t, before, after)
	chosen, codes := create(help, "Explicit topic", &free)
	require.Empty(t, codes)
	require.Equal(t, free, handleOf(chosen))

	// An exact existing title in the forum is refused on create
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM entity WHERE entity_type='post'`).Scan(&before))
	_, codes = create(help, "Shared topic!", nil)
	require.Equal(t, []string{"VALIDATION"}, codes)
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM entity WHERE entity_type='post'`).Scan(&after))
	require.Equal(t, before, after)

	// a title whose base reaches 64 characters shortens it for its numbered candidates: those are compared too
	long := strings.Repeat("a", 70)
	full, shortened := strings.Repeat("a", 64), strings.Repeat("a", 62)+"-1"
	first, codes = create(help, long, nil)
	require.Empty(t, codes)
	require.Equal(t, full, handleOf(first))
	_, codes = create(other, "Taken numbered candidate", &shortened)
	require.Empty(t, codes)
	third, codes = create(other, long+"b", nil) // another title, the same base
	require.Empty(t, codes)
	require.Equal(t, strings.Repeat("a", 62)+"-2", handleOf(third))

	postControlsStage(t, f) // a Space keeps its own namespace: the forum's handle is free there
	spacePost, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", "Shared topic", map[string]any{}, nil))
	require.Empty(t, codes)
	require.Equal(t, "shared-topic", handleOf(spacePost))
}
