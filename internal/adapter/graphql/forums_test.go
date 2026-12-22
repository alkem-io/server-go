package graphql_test

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

// The forum read: node(forumSpace) answers the Forum with every readable category that is not archived in
// fixed-id order, each with its readable posts, in one page (SET + 1).
func TestForumTreeOverHTTP(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	ctx := t.Context()
	var forum uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='forum'`).Scan(&forum))
	// the shipped forum/forum_category READ disclosure serves a signed-in viewer's forum read
	rows, err := f.pool.Query(ctx, `SELECT id,handle FROM entity WHERE entity_type='forum_category' ORDER BY id`)
	require.NoError(t, err)
	var categories []uuid.UUID // the active ones: the other five carry core.archived (client-web#10932)
	handles := map[string]uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		var handle string
		require.NoError(t, rows.Scan(&id, &handle))
		handles[handle] = id
		if handle == "releases" || handle == "tips-and-tricks" || handle == "help" {
			categories = append(categories, id)
		}
	}
	require.NoError(t, rows.Err())
	require.Len(t, handles, 8)
	require.Len(t, categories, 3)
	discussion := func(name, privacy string) (id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,published_at,published_by)
 SELECT create_entity_with_profile('post',$1,NULL,$2,NULL,NULL,$3),'text',now(),$3 RETURNING id`, handles["help"], name, f.subject).Scan(&id))
		_, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,$2)::authz_scalar WHERE entity_id=$1 AND fact_id='discussion_privacy'`, id, privacy)
		require.NoError(t, err)
		return id
	}
	public, members := discussion("Public discussion", "public"), discussion("Members discussion", "authenticated")
	var room uuid.UUID // the public discussion's comment room (Post.room); the other has none yet
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO room(id,kind)
 SELECT create_entity_with_profile('room',$1,NULL,'Comments',p_created_by=>$2),'comments' RETURNING id`, public, f.subject).Scan(&room))
	const document = `query($id:UUID!){node(id:$id){id entityType ... on Forum{can{privileges}
 categories{id entityType handle archived can{privileges} posts{id url about{displayName} space{id} room{id}}}}}}`
	type tree struct {
		Node struct {
			ID         uuid.UUID
			EntityType string
			Can        struct{ Privileges []string }
			Categories []struct {
				ID       uuid.UUID
				Handle   string
				Archived *bool
				Posts    []struct {
					ID   uuid.UUID
					URL  *string
					Room *struct{ ID uuid.UUID }
				}
			}
		}
	}
	read := func(viewer *uuid.UUID) (tree, profileAnswer) {
		answer, _ := f.ask(t, viewer, document, map[string]any{"id": forum})
		require.Empty(t, answer.Errors, "%s", answer.Data)
		var data tree
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		return data, answer
	}
	posts := func(data tree) map[uuid.UUID][]uuid.UUID {
		listed := map[uuid.UUID][]uuid.UUID{}
		for _, category := range data.Node.Categories {
			for _, post := range category.Posts {
				listed[category.ID] = append(listed[category.ID], post.ID)
			}
		}
		return listed
	}
	registered, answer := read(&f.subject)
	require.Equal(t, forum, registered.Node.ID)
	require.Equal(t, "forum", registered.Node.EntityType)
	require.Contains(t, registered.Node.Can.Privileges, "READ")
	listed := make([]uuid.UUID, 0, len(registered.Node.Categories))
	for _, category := range registered.Node.Categories {
		listed = append(listed, category.ID)
		require.NotNil(t, category.Archived)
		require.False(t, *category.Archived, "the forum lists no archived category")
	}
	assertForumPageProjection(t, f, forum)
	require.Equal(t, categories, listed, "every active category, in fixed-id order")
	require.ElementsMatch(t, []uuid.UUID{public, members}, posts(registered)[handles["help"]])
	require.Equal(t, 2, answer.Extensions.SQL, "SET and one page for the forum, its categories and their posts")
	require.NotContains(t, string(answer.Data), `"space":{`, "a forum post has no containing space")
	for _, category := range registered.Node.Categories {
		for _, post := range category.Posts {
			require.NotNil(t, post.URL)
			require.Regexp(t, `^/forum/discussion/[^/]+$`, *post.URL, "a discussion's url skips its category")
			if post.ID == public {
				require.NotNil(t, post.Room)
				require.Equal(t, room, post.Room.ID, "a discussion answers its comment room")
			} else {
				require.Nil(t, post.Room)
			}
		}
	}

	// legacy parity: the forum's READ cascades to anonymous and registered alike and
	// discussion_privacy gates no read (S:forum.service.authorization.ts:73-83, discussion.service.authorization.ts:52-80)
	anonymous, _ := read(nil)
	require.ElementsMatch(t, []uuid.UUID{public, members}, posts(anonymous)[handles["help"]], "an anonymous reader lists both discussions")

	// a category read directly lists its own posts (depth 1 from it)
	direct, _ := f.ask(t, &f.subject, `query($id:UUID!){node(id:$id){... on ForumCategory{handle posts{id}}}}`, map[string]any{"id": handles["help"]})
	require.Empty(t, direct.Errors)
	require.Contains(t, string(direct.Data), `"handle":"help"`)
	require.Contains(t, string(direct.Data), public.String())

	// an archived category stays readable by its id and says so
	archived, _ := f.ask(t, nil, `query($id:UUID!){node(id:$id){... on ForumCategory{handle archived}}}`, map[string]any{"id": handles["newsletter"]})
	require.Empty(t, archived.Errors)
	require.JSONEq(t, `{"node":{"handle":"newsletter","archived":true}}`, string(archived.Data))

	// the forum routes, paired both ways (the category-transparent declaration): a discussion's url is
	// legacy's /forum/discussion/<handle> and resolves to it; /forum/<category> and /forum resolve to their documents
	var handle string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT handle FROM entity WHERE id=$1`, public).Scan(&handle))
	discussionURL := "/forum/discussion/" + handle
	require.Contains(t, string(answer.Data), `{"id":"`+public.String()+`","url":"`+discussionURL+`"`)
	for url, want := range map[string]uuid.UUID{discussionURL: public, "/forum/help": handles["help"], "/forum": forum} {
		resolved, _ := f.ask(t, &f.subject, `query($url:String!){resolve(url:$url){state node{id}}}`, map[string]any{"url": url})
		require.Empty(t, resolved.Errors, url)
		require.JSONEq(t, `{"resolve":{"state":"OK","node":{"id":"`+want.String()+`"}}}`, string(resolved.Data), url)
	}
	// a space's url is unchanged by the forum declarations, through the page reader and the boot reader alike
	var spaceHandle string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT handle FROM entity WHERE id=$1`, f.public).Scan(&spaceHandle))
	space, _ := f.ask(t, &f.subject, `query($id:UUID!){node(id:$id){... on Space{url}}}`, map[string]any{"id": f.public})
	require.Empty(t, space.Errors)
	require.JSONEq(t, `{"node":{"url":"/`+spaceHandle+`"}}`, string(space.Data))
	bootCtx := app.WithActor(ctx, app.ActorContext{Requester: f.subject, Effective: f.subject})
	page, err := f.store.ReadSubtreePage(bootCtx, app.SubtreeQuery{IDs: []uuid.UUID{public, handles["help"], forum, f.public}, Selection: app.SpaceSelection{Fields: []string{"url"}, Parents: true}}, nil, nil, 4)
	require.NoError(t, err)
	headers := page.Headers
	for id, want := range map[uuid.UUID]string{public: discussionURL, handles["help"]: "/forum/help", forum: "/forum", f.public: "/" + spaceHandle} {
		require.NotNil(t, headers[id], want)
		url := headers[id].URL(headers)
		require.NotNil(t, url, want)
		require.Equal(t, want, *url, "the boot reader's url")
	}
}

// A category's archived state is its own core.archived value: the forum leaves out a category given true and lists one
// whose value is false or absent, through the forum page reader and the general reader alike, each in one page.
func TestForumArchivedIsPerCategory(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	ctx := t.Context()
	var forum, help, newsletter uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT f.id,h.id,n.id FROM entity f,entity h,entity n WHERE f.entity_type='forum'
 AND h.entity_type='forum_category' AND h.handle='help' AND n.entity_type='forum_category' AND n.handle='newsletter'`).Scan(&forum, &help, &newsletter))
	_, err := f.pool.Exec(ctx, `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT $1,a.id,'true',$2 FROM attribute_type a WHERE a.namespace='core' AND a.name='archived'`, help, f.subject)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE entity_attribute v SET value='false',updated_at=now() FROM attribute_type a
 WHERE v.entity_id=$1 AND v.attribute_type_id=a.id AND a.namespace='core' AND a.name='archived'`, newsletter)
	require.NoError(t, err)
	const query = `query($id:UUID!){node(id:$id){... on Forum{categories{handle archived}} %s}}`
	for _, general := range []string{"", "... on Post { about { tagline } }"} {
		reads := f.trace.forumReads.Load()
		answer, _ := f.ask(t, &f.subject, fmt.Sprintf(query, general), map[string]any{"id": forum})
		require.Empty(t, answer.Errors)
		require.Equal(t, general == "", f.trace.forumReads.Load() > reads, "the forum page reader serves the narrow read only")
		require.JSONEq(t, `{"node":{"categories":[{"handle":"releases","archived":false},{"handle":"newsletter","archived":false},
 {"handle":"tips-and-tricks","archived":false}]}}`, string(answer.Data), general)
		require.Equal(t, 2, answer.Extensions.SQL, "SET and one page")
	}
	direct, _ := f.ask(t, &f.subject, `query($id:UUID!){node(id:$id){... on ForumCategory{handle archived}}}`, map[string]any{"id": help})
	require.Empty(t, direct.Errors)
	require.JSONEq(t, `{"node":{"handle":"help","archived":true}}`, string(direct.Data))
}

// A category's posts are complete past the public page size: the forum lists are unpaginated.
func TestForumCategoryListsPastPageSize(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	ctx := t.Context()
	var category uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='forum_category' AND handle='other'`).Scan(&category))
	_, err := f.pool.Exec(ctx, `INSERT INTO post(id,content_kind,published_at,published_by)
 SELECT create_entity_with_profile('post',$1,NULL,'Discussion '||g,NULL,NULL,$2),'text',now(),$2 FROM generate_series(1,$3::int) g`,
		category, f.subject, app.SpacesPageSize+1)
	require.NoError(t, err)
	answer, _ := f.ask(t, &f.subject, `query($id:UUID!){node(id:$id){... on ForumCategory{posts{id}}}}`, map[string]any{"id": category})
	require.Empty(t, answer.Errors)
	var data struct {
		Node struct{ Posts []struct{ ID uuid.UUID } }
	}
	require.NoError(t, json.Unmarshal(answer.Data, &data))
	require.Len(t, data.Node.Posts, app.SpacesPageSize+1)
}

func assertForumPageProjection(t *testing.T, f *profileFixture, forum uuid.UUID) {
	t.Helper()
	const query = `query($id:UUID!){node(id:$id){id entityType %s ... on Forum{can{privileges}
 categories{id entityType handle archived can{privileges}
 posts{id handle url createdAt about{displayName}
 author{id actorType url about{displayName avatar:facets(namespace:"profile",names:["avatar"]){namespace name value}}}
 room{id messageCount}}}}}}`
	var platform uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT platform_id()").Scan(&platform))
	for _, root := range []uuid.UUID{forum, f.public, platform, uuid.New()} {
		for _, viewer := range []*uuid.UUID{&f.subject, &f.operator, nil} {
			variables := map[string]any{"id": root}
			narrowReads := f.trace.forumReads.Load()
			narrow, _ := f.ask(t, viewer, fmt.Sprintf(query, ""), variables)
			require.Equal(t, narrowReads+2, f.trace.forumReads.Load())
			// A Post-only tagline forces the general reader without adding a field to these roots.
			general, _ := f.ask(t, viewer, fmt.Sprintf(query, "... on Post { about { tagline } }"), variables)
			require.Equal(t, narrowReads+2, f.trace.forumReads.Load())
			require.Empty(t, narrow.Errors)
			require.Equal(t, general.Errors, narrow.Errors)
			require.Equal(t, general.Data, narrow.Data)
			require.Equal(t, 2, narrow.Extensions.SQL, "SET and one forum page read")
		}
	}
}

// A forum list walks only below a root of its declaring type: a Forum fragment on a space node reads the space alone,
// while the same depth declared for the space's own type walks its children (the control).
func TestForumListsWalkOnlyBelowAForum(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	ctx := t.Context()
	var child uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind) SELECT create_entity_with_profile('post',$1,'walk-child','Child',p_created_by=>$2),'text' RETURNING id`,
		f.public, f.subject).Scan(&child))
	const query = `query($id:UUID!){node(id:$id){id ... on Space{entityType} %s ... on Forum{categories{posts{id}}}}}`
	answer, _ := f.ask(t, &f.subject, fmt.Sprintf(query, ""), map[string]any{"id": f.public})
	require.Empty(t, answer.Errors)
	require.JSONEq(t, `{"node":{"id":"`+f.public.String()+`","entityType":"space"}}`, string(answer.Data))
	require.Equal(t, 2, answer.Extensions.SQL)
	// The general statement receives depth zero and the normal bound for a non-forum root.
	general, _ := f.ask(t, &f.subject, fmt.Sprintf(query, "... on Post { about { tagline } }"), map[string]any{"id": f.public})
	require.Empty(t, general.Errors)
	require.Equal(t, answer.Data, general.Data)
	sent := f.trace.page.Load()
	require.NotNil(t, sent)
	arg := func(pattern string) any {
		position := regexp.MustCompile(pattern).FindStringSubmatch(sent.SQL)
		require.Len(t, position, 2, pattern)
		index, err := strconv.Atoi(position[1])
		require.NoError(t, err)
		return sent.Args[index-1]
	}
	require.Equal(t, int32(0), arg(`GREATEST\(\$(\d+)::integer,v\.list_depth\)`), "depth 0")
	require.Equal(t, int64(1), arg(`IS NULL THEN \$(\d+)::bigint ELSE`), "the node read's normal bound")
	reader := &app.SubtreeService{Repository: f.store, Faces: f.store, Accounts: f.store}
	boot := &app.BootService{Reader: reader, Repository: f.store}
	bootCtx := app.WithActor(ctx, app.ActorContext{Requester: f.subject, Effective: f.subject})
	walked := func(depths map[string]int32) bool {
		_, headers, err := boot.Node(bootCtx, f.public, app.SpaceSelection{Fields: []string{}, Can: []string{}, ChildDepths: depths})
		require.NoError(t, err)
		return headers[child] != nil
	}
	require.False(t, walked(map[string]int32{"forum": 2, "forum_category": 1}), "a space is no forum: its children are not read")
	require.True(t, walked(map[string]int32{"space": 1}), "the control: a matching root walks its children")
}
