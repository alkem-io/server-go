package graphql_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
)

func TestRoomMentionCandidatesOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	var guest uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_guest_graph('Mention Guest',$1,now()+interval '1 hour')`, uuid.NewString()).Scan(&guest))
	_, err := f.pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='member'`, f.admin, f.space)
	require.NoError(t, err)
	tag, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('boolean','true',NULL,NULL)::authz_scalar
	 WHERE entity_id=$1 AND fact_id='allow_guests'`, f.space)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
	for actor, name := range map[uuid.UUID]string{
		f.admin: "Mention Admin", f.member: "Mention Member", f.subAdmin: "Mention Service", f.stranger: "Mention Stranger",
	} {
		_, err := f.pool.Exec(ctx, `UPDATE profile SET display_name=$2 WHERE entity_id=$1`, actor, name)
		require.NoError(t, err)
	}
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
	 SELECT $1,id,'true',$1 FROM attribute_type WHERE namespace='core' AND name='service_profile'`, f.subAdmin)
	require.NoError(t, err)
	var direct bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM credential WHERE resource_id=$1 AND actor_id=$2)`, f.room, f.admin).Scan(&direct))
	require.False(t, direct, "space admin has inherited READ without a room credential")

	directory := &app.ActorDirectory{Repo: f.store, Reader: f.store, MentionRooms: f.store}
	handler := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: &app.Services{ActorDirectory: directory}}, Directives: resolver.Directives(),
	}), true, false)
	var seen = map[uuid.UUID]string{}
	var after *string
	for range 2 {
		reply := requestMentionPage(t, handler, f.member, f.room, "mEnTiOn", 1, after)
		require.Empty(t, reply.Errors)
		page := reply.Data.MentionCandidates
		require.Len(t, page.Edges, 1)
		require.NotContains(t, seen, page.Edges[0].Node.ID)
		seen[page.Edges[0].Node.ID] = page.Edges[0].Node.About.DisplayName
		after = page.PageInfo.EndCursor
		require.NotNil(t, after)
		require.Equal(t, len(seen) < 2, page.PageInfo.HasNextPage, "seen %v", seen)
	}
	require.Equal(t, map[uuid.UUID]string{f.admin: "Mention Admin", f.member: "Mention Member"}, seen)
	for _, prefix := range []string{"Mention Str", "Mention Ser", "Mention Guest", "Mention%", "Admin"} {
		reply := requestMentionPage(t, handler, f.member, f.room, prefix, 10, nil)
		require.Empty(t, reply.Errors)
		require.Empty(t, reply.Data.MentionCandidates.Edges)
	}
	outside := requestMentionPage(t, handler, f.stranger, f.room, "Mention", 10, nil)
	require.Contains(t, string(outside.Errors[0]), `"code":"FORBIDDEN"`)
	wrongTarget := requestMentionPage(t, handler, f.member, f.space, "Mention", 10, nil)
	require.Contains(t, string(wrongTarget.Errors[0]), `"code":"FORBIDDEN"`)
	invalidCursor := "bad cursor"
	invalid := requestMentionPage(t, handler, f.member, f.room, "Mention", 10, &invalidCursor)
	require.Contains(t, string(invalid.Errors[0]), `"code":"VALIDATION"`)
	invalid = requestMentionPage(t, handler, f.member, f.room, "Mention", 0, nil)
	require.Contains(t, string(invalid.Errors[0]), `"code":"VALIDATION"`)

	_, err = f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'inherit')::authz_scalar
	 WHERE entity_id=$1 AND fact_id='parent_rights_policy'`, f.space)
	require.NoError(t, err)
	guestReply := requestMentionPage(t, handler, f.member, f.room, "Mention Guest", 10, nil)
	require.Empty(t, guestReply.Errors)
	require.Len(t, guestReply.Data.MentionCandidates.Edges, 1)
	require.Equal(t, guest, guestReply.Data.MentionCandidates.Edges[0].Node.ID)
	require.Equal(t, "Mention Guest", guestReply.Data.MentionCandidates.Edges[0].Node.About.DisplayName)
	var contributor uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_agent_graph($1,NULL,'Mention Contributor','generic','{}','none',
	 p_created_by=>$2)->>'agent_id')::uuid`, f.hostAccount, f.admin).Scan(&contributor))
	contributorReply := requestMentionPage(t, handler, f.member, f.room, "Mention Contributor", 1, nil)
	require.Empty(t, contributorReply.Errors)
	require.Len(t, contributorReply.Data.MentionCandidates.Edges, 1)
	require.Equal(t, contributor, contributorReply.Data.MentionCandidates.Edges[0].Node.ID)
	testMentionActorKinds(t, f, guest)
	_, err = f.pool.Exec(ctx, `UPDATE guest SET expires_at=now()-interval '1 second' WHERE id=$1`, guest)
	require.NoError(t, err)
	expired := requestMentionPage(t, handler, f.member, f.room, "Mention Guest", 10, nil)
	require.Empty(t, expired.Errors)
	require.Empty(t, expired.Data.MentionCandidates.Edges)
	t.Run("cancel the database read", func(t *testing.T) {
		store, requestCtx, trace := resetInterruptedAt(t, f.pool, "RoomMentionCandidates")
		directory := &app.ActorDirectory{Repo: store, Reader: store, MentionRooms: store}
		handler := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
			Resolvers: &resolver.Resolver{Svc: &app.Services{ActorDirectory: directory}}, Directives: resolver.Directives(),
		}), true, false)
		cancelled := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(w, r.WithContext(app.WithActor(requestCtx, app.ActorFrom(r.Context()))))
		})
		reply := requestMentionPage(t, cancelled, f.member, f.room, "Mention", 10, nil)
		require.True(t, trace.fired)
		require.NotEmpty(t, reply.Errors)
		require.Empty(t, reply.Data.MentionCandidates.Edges)
	})
}

func TestCommentMentionsUseTheNearestPrivateCommunityOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	var post, room uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'Commented post',p_created_by=>$2),'text') RETURNING id`, f.first, f.admin).Scan(&post))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,'Comments',p_created_by=>$2),'comments') RETURNING id`, post, f.admin).Scan(&room))
	_, err := f.pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='member'`, f.admin, f.space)
	require.NoError(t, err)
	setOpen := func(space uuid.UUID) {
		t.Helper()
		_, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'inherit')::authz_scalar
 WHERE entity_id=$1 AND fact_id='parent_rights_policy'`, space)
		require.NoError(t, err)
	}
	setOpen(f.first)

	directory := &app.ActorDirectory{Repo: f.store, Reader: f.store, MentionRooms: f.store}
	handler := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
		Resolvers: &resolver.Resolver{Svc: &app.Services{ActorDirectory: directory}}, Directives: resolver.Directives(),
	}), true, false)
	lookup := func(prefix string) []uuid.UUID {
		t.Helper()
		reply := requestMentionPage(t, handler, f.member, room, prefix, 10, nil)
		require.Empty(t, reply.Errors)
		ids := make([]uuid.UUID, 0, len(reply.Data.MentionCandidates.Edges))
		for _, edge := range reply.Data.MentionCandidates.Edges {
			ids = append(ids, edge.Node.ID)
		}
		return ids
	}
	require.Equal(t, []uuid.UUID{f.member}, lookup("member"))
	require.Empty(t, lookup("admin"), "a reader with an admin role but no member role is outside the private community")
	setOpen(f.space)
	require.Equal(t, []uuid.UUID{f.admin}, lookup("admin"))
	require.Equal(t, []uuid.UUID{f.stranger}, lookup("stranger"))
}

func testMentionActorKinds(t *testing.T, f *spaceWritesFixture, guest uuid.UUID) {
	t.Helper()
	source := pgscope.New(f.pool)
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), source, kind.GeneratedMirror())
	require.NoError(t, err)
	policy := config.DefaultCorePolicy()
	require.NoError(t, registry.ValidateMentionableActorKinds(policy.Matrix.MentionableActorKinds))
	require.NoError(t, registry.ValidateMentionableActorKinds([]string{"space"}))
	require.ErrorContains(t, registry.ValidateMentionableActorKinds([]string{"post"}), "not an actor kind")
	require.ErrorContains(t, registry.ValidateMentionableActorKinds([]string{"typo"}), "not an actor kind")
	for _, kinds := range [][]string{{"guest"}, {}} {
		policy.Matrix.MentionableActorKinds = kinds
		store := postgres.NewStore(source, policy)
		store.SetRegistry(registry)
		directory := &app.ActorDirectory{Repo: store, Reader: store, MentionRooms: store}
		handler := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{
			Resolvers: &resolver.Resolver{Svc: &app.Services{ActorDirectory: directory}}, Directives: resolver.Directives(),
		}), true, false)
		reply := requestMentionPage(t, handler, f.member, f.room, "Mention", 1, nil)
		require.Empty(t, reply.Errors)
		require.Len(t, reply.Data.MentionCandidates.Edges, len(kinds))
		require.False(t, reply.Data.MentionCandidates.PageInfo.HasNextPage)
		if len(kinds) != 0 {
			require.Equal(t, guest, reply.Data.MentionCandidates.Edges[0].Node.ID)
		}
	}
}

type mentionPageReply struct {
	Data struct {
		MentionCandidates struct {
			Edges []struct {
				Node struct {
					ID    uuid.UUID
					About struct{ DisplayName string }
				}
			}
			PageInfo struct {
				EndCursor   *string
				HasNextPage bool
			}
		}
	}
	Errors []json.RawMessage
}

func requestMentionPage(t *testing.T, handler http.Handler, viewer, room uuid.UUID, prefix string, first int, after *string) mentionPageReply {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"query": `query Mentions($room: UUID!, $prefix: String!, $first: Int!, $after: String) {
			mentionCandidates(room:$room,prefix:$prefix,first:$first,after:$after) {
				edges { node { id about { displayName } } } pageInfo { endCursor hasNextPage }
			}
		}`,
		"variables": map[string]any{"room": room, "prefix": prefix, "first": first, "after": after},
	})
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: viewer, Effective: viewer})
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	var reply mentionPageReply
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &reply))
	return reply
}
