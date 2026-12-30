package graphql_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The seed rows are staged only in this test database until the paired fold.
func declarePostActorReferences(t *testing.T, f *spaceWritesFixture) {
	t.Helper()
	tag, err := f.pool.Exec(t.Context(), `UPDATE entity_type_config AS c SET options=jsonb_set(c.options,'{reference_sources}',
 COALESCE(c.options->'reference_sources','{}'::jsonb) ||
 '{"author":{"self":["entity","created_by"]},"publishedBy":{"self":["post","published_by"]}}'),
 read_reference_privileges =
 ARRAY(SELECT r::authz_read_reference_rule FROM unnest(c.read_reference_privileges) r
       WHERE r.field NOT IN ('author','publishedBy'))
 || ARRAY[ROW('author','privilege','READ_META'),ROW('publishedBy','privilege','READ_META')]::authz_read_reference_rule[]
 WHERE c.entity_type='post'`)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
	registry, err := postgres.LoadRegistryDeclarations(t.Context(), pgscope.New(f.pool), kind.GeneratedMirror())
	require.NoError(t, err)
	f.store.SetRegistry(registry)
}

// The Post face through the Post statement, as the
// client reads it: a post template body's face (SettingsPostTemplateContent) and an activity subject's parentPost
// (V2Dashboard); each value by the row's own tier, a hidden post null.
func TestPostFaceServesTheClientsPostSelectionsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	var post, response, link uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,response_kind,response_policy)
	 SELECT create_entity_with_profile('post',$1,'face-post','Face post',NULL,'Face description',$2),'text','text','{"who":"members"}' RETURNING id`,
		f.space, f.admin).Scan(&post))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind)
	 SELECT create_entity_with_profile('post',$1,'face-response','Face response',NULL,NULL,$2),'text' RETURNING id`, post, f.admin).Scan(&response))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO link(owner_entity_id,role,uri,title,sort_order)
	 SELECT $1,a.id,'https://example.test','Example',1 FROM attribute_type a WHERE a.kind='link_role' AND link_role_user_visible(a.id)
	 ORDER BY a.name LIMIT 1 RETURNING id`, post).Scan(&link))
	_, err := f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
	 SELECT $1,'post','comments_enabled',ROW('boolean',false,NULL,NULL)::authz_scalar
	 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, post)
	require.NoError(t, err)
	face := f.do(t, f.admin, `query($id: UUID!) { node(id: $id) { id ... on Post { about { displayName description } contentKind
	 links { id uri title description sortOrder } responseKind responsePolicy responseDefaults commentsEnabled } } }`, map[string]any{"id": post})
	require.Empty(t, face.Errors)
	require.JSONEq(t, `{"id":"`+post.String()+`","about":{"displayName":"Face post","description":"Face description"},"contentKind":"text",
	 "links":[{"id":"`+link.String()+`","uri":"https://example.test","title":"Example","description":null,"sortOrder":1}],
	 "responseKind":"text","responsePolicy":{"who":"members"},"responseDefaults":null,"commentsEnabled":false}`, string(face.Data["node"]))
	base := "/" + f.value(t, `SELECT handle FROM entity WHERE id=$1`, f.space).(string) + "/collaboration/face-post" // legacy /:space/collaboration/:callout
	subject := `query($id: UUID!) { node(id: $id) { id entityType ... on Post { url about { displayName } parentPost { id url about { displayName } } } } }`
	read := f.do(t, f.member, subject, map[string]any{"id": response})
	require.Empty(t, read.Errors)
	require.JSONEq(t, `{"id":"`+response.String()+`","entityType":"post","url":"`+base+`/posts/face-response","about":{"displayName":"Face response"},
	 "parentPost":{"id":"`+post.String()+`","url":"`+base+`","about":{"displayName":"Face post"}}}`, string(read.Data["node"]))
	hidden := f.do(t, f.stranger, subject, map[string]any{"id": response})
	require.Empty(t, hidden.Errors)
	require.Equal(t, "null", string(hidden.Data["node"]), "a post under a private space is no node to a stranger")
}

// A post template's body is its one child post, answered as the Post
// face (client SettingsPostTemplateContent; touches template_of/bootTemplate).
func TestPostTemplateBodyIsItsPostOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	var template, body uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO template(id,kind) SELECT create_entity_with_profile('template',$1,'post-tpl','Post template',NULL,NULL,$2),'post' RETURNING id`,
		f.space, f.admin).Scan(&template))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,response_kind) SELECT create_entity_with_profile('post',$1,'post-tpl-body','Body post',NULL,'Body description',$2),'text','text' RETURNING id`,
		template, f.admin).Scan(&body))
	document := `query SettingsPostTemplateContent($template: UUID!) { node(id: $template) { id ... on Template { kind body { id ... on Post {
	 about { displayName description } contentKind links { id uri title description sortOrder } responseKind responsePolicy responseDefaults commentsEnabled } } } } }`
	read := f.do(t, f.admin, document, map[string]any{"template": template})
	require.Empty(t, read.Errors)
	require.JSONEq(t, `{"id":"`+template.String()+`","kind":"POST","body":{"id":"`+body.String()+`","about":{"displayName":"Body post","description":"Body description"},
	 "contentKind":"text","links":[],"responseKind":"text","responsePolicy":{},"responseDefaults":null,"commentsEnabled":true}}`, string(read.Data["node"]))
}

// Post.content's served arms as the client selects them (SettingsPostTemplateContent):
// a cta post's link and a poll's question and options in order; the results matrix is app.PollResults' (unit-witnessed).
func TestPostContentArmsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	post := func(handle, kind string) (id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind) SELECT create_entity_with_profile('post',$1,$2,$2,NULL,NULL,$3),$4 RETURNING id`,
			f.space, handle, f.admin, kind).Scan(&id))
		return id
	}
	cta, poll, gallery := post("content-cta", "cta"), post("content-poll", "poll"), post("content-gallery", "gallery")
	var link, linked, set uuid.UUID
	linkHash := sha256.Sum256([]byte("cta " + cta.String()))
	_, err := f.pool.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,gen_random_uuid()::text,4,true)`, linkHash[:])
	require.NoError(t, err)
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata,owner_entity_id)
VALUES(entity_bucket($1),$2,'application/pdf',4,'cta.pdf',$3,'{"format":"x","format_version":1}',$1) RETURNING id`, cta, linkHash[:], f.admin).Scan(&linked))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO link(owner_entity_id,role,uri,title,sort_order,file_id) SELECT $1,a.id,'https://cta.example','Go',0,$2 FROM attribute_type a WHERE a.namespace='core.link_role' AND a.name='cta' RETURNING id`, cta, linked).Scan(&link))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO choice_set(attribute_type_id,owner_entity_id,name,settings)
	 SELECT a.id,$1,'default','{"question":"Which?"}' FROM attribute_type a WHERE a.namespace='core' AND a.name='poll_option' RETURNING id`, poll).Scan(&set))
	var yes, no uuid.UUID
	for _, o := range []struct {
		value string
		order int
		id    *uuid.UUID
	}{{"Yes", 0, &yes}, {"No", 1, &no}} {
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO choice(choice_set_id,value,sort_order,created_by) SELECT $1,$2,$3,$4 RETURNING id`,
			set, o.value, o.order, f.admin).Scan(o.id))
	}
	content := `query($id: UUID!) { node(id: $id) { id ... on Post { content {
	 ... on LinkContent { link { id uri title } } ... on GalleryContent { images { alt file { url } } }
	 ... on PollContent { question options { id value sortOrder } } } } } }`
	read := func(caller, id uuid.UUID) string {
		r := f.do(t, caller, content, map[string]any{"id": id})
		require.Empty(t, r.Errors)
		var node struct {
			Content json.RawMessage `json:"content"`
		}
		require.NoError(t, json.Unmarshal(r.Data["node"], &node))
		return string(node.Content)
	}
	require.JSONEq(t, `{"link":{"id":"`+link.String()+`","uri":"https://cta.example","title":"Go"}}`, read(f.member, cta))
	both := f.do(t, f.member, `query($id:UUID!){node(id:$id){... on Post{links{id} content{... on LinkContent{link{id}}}}}}`,
		map[string]any{"id": cta})
	require.Empty(t, both.Errors)
	require.JSONEq(t, `{"links":[{"id":"`+link.String()+`"}],"content":{"link":{"id":"`+link.String()+`"}}}`, string(both.Data["node"]))
	withFile := f.do(t, f.member, `query($id:UUID!){node(id:$id){... on Post{content{... on LinkContent{link{id file{id}}}}}}}`,
		map[string]any{"id": cta})
	require.Empty(t, withFile.Errors)
	require.JSONEq(t, `{"content":{"link":{"id":"`+link.String()+`","file":{"id":"`+linked.String()+`"}}}}`, string(withFile.Data["node"]),
		"a selected Link.file reads the content link's file")
	hash := sha256.Sum256([]byte("gallery " + gallery.String()))
	var file uuid.UUID
	_, err = f.pool.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,gen_random_uuid()::text,4,true)`, hash[:])
	require.NoError(t, err)
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
VALUES(entity_bucket($1),$2,'image/png',4,'gallery.png',$3,'{"format":"png","format_version":1}') RETURNING id`, gallery, hash[:], f.admin).Scan(&file))
	_, err = f.pool.Exec(ctx, `INSERT INTO gallery_item(owner_entity_id,file_id,alt) VALUES($1,$2,'The gallery image')`, gallery, file)
	require.NoError(t, err)
	require.JSONEq(t, `{"images":[]}`, read(f.member, gallery), "a gallery item does not confer access to a file")
	_, err = f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, gallery, file)
	require.NoError(t, err)
	require.JSONEq(t, `{"images":[{"alt":"The gallery image","file":{"url":"/api/files/`+file.String()+`"}}]}`, read(f.member, gallery))

	require.JSONEq(t, `{"question":"Which?","options":[{"id":"`+yes.String()+`","value":"Yes","sortOrder":0},
	 {"id":"`+no.String()+`","value":"No","sortOrder":1}]}`, read(f.member, poll))
}

// A form's response count is over the responses the reader may READ, its own
// count over the reader's own; both come from the one statement (its one verdict batch), read here through the reader.
func TestFormContentCountsReadableResponses(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	var form uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,response_kind,response_defaults) SELECT create_entity_with_profile('post',$1,'form-post','Form',NULL,NULL,$2),'form','form_response',
	 '{"questions":[{"question":"Why?"}]}' RETURNING id`, f.space, f.admin).Scan(&form))
	responses := make([]uuid.UUID, 0, 3)
	for i, author := range []uuid.UUID{f.admin, f.member, f.subAdmin} {
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind) SELECT create_entity_with_profile('post',$1,$2,'Response',NULL,NULL,$3),'form_response' RETURNING id`,
			form, "form-response-"+string(rune('a'+i)), author).Scan(&id))
		responses = append(responses, id)
	}
	store := postgres.NewStore(pgscope.New(f.pool), deploymentconfig.DefaultCorePolicy())
	subtree := &app.SubtreeService{Repository: store, Faces: store, Accounts: store}
	for _, reader := range []uuid.UUID{f.admin, f.member} {
		readerCtx := app.WithActor(ctx, app.ActorContext{Requester: reader, Effective: reader})
		selection := app.SpaceSelection{Fields: []string{"id", "content"}, Can: []string{}}
		listing, err := store.ReadSubtreePage(readerCtx, app.SubtreeQuery{IDs: []uuid.UUID{form}, Selection: selection}, nil, nil, 1)
		require.NoError(t, err)
		require.NoError(t, subtree.LoadFaces(readerCtx, listing.Headers, selection))
		header := listing.Headers[form]
		require.NotNil(t, header)
		require.NotNil(t, header.Details.Content)
		counts, ok := header.Details.Content.(app.PostFormContent)
		require.True(t, ok)
		readable := 0 // independently: the evaluator's READ on each response for this reader
		require.NoError(t, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
			for _, statement := range []string{"SET LOCAL app.requester='" + reader.String() + "'", "SET LOCAL app.actor='" + reader.String() + "'"} {
				if _, err := tx.Exec(ctx, statement); err != nil {
					return err
				}
			}
			return tx.QueryRow(ctx, `SELECT count(*) FROM public.authz_evaluate(ARRAY(SELECT ROW(r,'READ')::public.authz_demand FROM unnest($1::uuid[]) r),false) v
			 WHERE v.allowed`, responses).Scan(&readable)
		}))
		require.Equal(t, readable, counts.ResponseCount, "reader %s", reader)
		require.Equal(t, 1, counts.MyCount)
	}
}

// A post's lifecycle and authorship through the Post statement: its state, the
// events that state offers this reader (a transition needing no privilege, or one whose privilege it holds), its author
// and publisher as actor faces, its readable response count and its comments room. The events and count are checked
// against independent evaluator reads.
func TestPostLifecycleAndAuthorshipOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	declarePostActorReferences(t, f)
	ctx := t.Context()
	var post uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,response_kind,published_at,published_by) SELECT create_entity_with_profile('post',$1,'life-post','Life',NULL,NULL,$2),'text','text',now(),$2 RETURNING id`,
		f.space, f.admin).Scan(&post))
	_, err := f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value) SELECT $1,'post','draft_filter',ROW('string',NULL,NULL,'published')::authz_scalar
	 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, post)
	require.NoError(t, err)
	var room uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `WITH e AS (SELECT create_entity_with_profile('room',$1,NULL,'Life',NULL,NULL,$2) AS id)
	 INSERT INTO room(id,kind,message_count) SELECT id,'comments',3 FROM e RETURNING id`, post, f.admin).Scan(&room))
	responses := make([]uuid.UUID, 0, 2)
	for i, author := range []uuid.UUID{f.admin, f.member} {
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind) SELECT create_entity_with_profile('post',$1,$2,'Reply',NULL,NULL,$3),'text' RETURNING id`,
			post, "life-reply-"+string(rune('a'+i)), author).Scan(&id))
		responses = append(responses, id)
	}
	query := `query($id: UUID!) { node(id: $id) { id ... on Post { status availableEvents publishedAt updatedAt responseCount
	 author { id } publishedBy { id } room { id kind messageCount } } } }`
	for _, reader := range []uuid.UUID{f.admin, f.member} {
		var events []string
		var readable int
		require.NoError(t, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
			for _, statement := range []string{"SET LOCAL app.requester='" + reader.String() + "'", "SET LOCAL app.actor='" + reader.String() + "'"} {
				if _, err := tx.Exec(ctx, statement); err != nil {
					return err
				}
			}
			if err := tx.QueryRow(ctx, `SELECT COALESCE(array_agg(t.event ORDER BY t.event),'{}') FROM lifecycle_transition t WHERE t.kind='post' AND t.from_state='published'
			 AND (t.privilege IS NULL OR (SELECT v.allowed FROM public.authz_evaluate(ARRAY[ROW($1::uuid,t.privilege)::public.authz_demand],false) v))`, post).Scan(&events); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT count(*) FROM public.authz_evaluate(ARRAY(SELECT ROW(r,'READ')::public.authz_demand FROM unnest($1::uuid[]) r),false) v
			 WHERE v.allowed`, responses).Scan(&readable)
		}))
		r := f.do(t, reader, query, map[string]any{"id": post})
		require.Empty(t, r.Errors)
		var node struct {
			Status          string                  `json:"status"`
			AvailableEvents []string                `json:"availableEvents"`
			PublishedAt     *string                 `json:"publishedAt"`
			ResponseCount   int                     `json:"responseCount"`
			Author          *struct{ ID uuid.UUID } `json:"author"`
			PublishedBy     *struct{ ID uuid.UUID } `json:"publishedBy"`
			Room            json.RawMessage         `json:"room"`
		}
		require.NoError(t, json.Unmarshal(r.Data["node"], &node))
		require.Equal(t, "PUBLISHED", node.Status)
		require.Equal(t, events, node.AvailableEvents, "reader %s", reader)
		require.NotNil(t, node.PublishedAt)
		require.Equal(t, readable, node.ResponseCount)
		require.NotNil(t, node.Author)
		require.Equal(t, f.admin, node.Author.ID)
		require.NotNil(t, node.PublishedBy)
		require.Equal(t, f.admin, node.PublishedBy.ID)
		require.JSONEq(t, fmt.Sprintf(`{"id":%q,"kind":"COMMENTS","messageCount":3}`, room), string(node.Room))
	}
}

func TestPostRoomsPreservePageCursorsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	_, err := f.pool.Exec(t.Context(), `WITH posts AS (
  INSERT INTO post(id,content_kind,sort_order)
  SELECT create_entity_with_profile('post',$1,'paged-'||n,'Paged post',p_created_by=>$2),'text',n
  FROM generate_series(1,501) n RETURNING id,sort_order
 ) INSERT INTO room(id,kind) SELECT create_entity_with_profile('room',id,NULL,'Comments',p_created_by=>$2),'comments'
 FROM posts WHERE sort_order IN (1,100,101,500,501)`, f.space, f.admin)
	require.NoError(t, err)
	reader := &app.SubtreeService{Repository: f.store, Faces: f.store}
	boot := &app.BootService{Repository: f.store, Reader: reader}
	posts := &app.PostService{Repository: f.store, Boot: boot}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Boot: boot, Subtree: reader, Post: posts}}}), true, false)
	type connection struct {
		PageInfo struct {
			HasNextPage, HasPreviousPage bool
			StartCursor, EndCursor       *string
		}
		Edges []struct {
			Cursor string
			Node   struct {
				ID   uuid.UUID
				Room *struct{ ID uuid.UUID }
			}
		}
	}
	for _, tc := range []struct {
		name, args string
		first      int
	}{
		{"subtree", `root:$root, types:["post"], maxDepth:1`, 500},
		{"spacePosts", `space:$root`, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ask := func(fields string, after *string) (connection, int) {
				doc := fmt.Sprintf(`query($root:UUID!,$after:String){page:%s(%s,first:%d,after:$after){
				 pageInfo{hasNextPage hasPreviousPage startCursor endCursor} edges{cursor node{id %s}}}}`, tc.name, tc.args, tc.first, fields)
				r := f.do(t, f.admin, doc, map[string]any{"root": f.space, "after": after})
				require.Empty(t, r.Errors)
				var page connection
				require.NoError(t, json.Unmarshal(r.Data["page"], &page))
				return page, r.Extensions.SQLQueries
			}
			compare := func(after *string) connection {
				without, baseCalls := ask("", after)
				with, calls := ask(`... on Post { room{id} }`, after)
				require.Equal(t, baseCalls, calls, "the room is part of the existing page call")
				var rooms int
				for i := range with.Edges {
					if with.Edges[i].Node.Room != nil {
						rooms++
						with.Edges[i].Node.Room = nil
					}
				}
				require.Positive(t, rooms)
				require.Equal(t, without, with)
				return with
			}
			first := compare(nil)
			require.Len(t, first.Edges, tc.first)
			require.True(t, first.PageInfo.HasNextPage)
			require.NotNil(t, first.PageInfo.EndCursor)
			next := compare(first.PageInfo.EndCursor)
			require.True(t, next.PageInfo.HasPreviousPage)
			require.NotEqual(t, first.Edges[0].Node.ID, next.Edges[0].Node.ID)
		})
	}
}

// The Post statement runs once per read when a face field is selected.
// The shared page admits the author through its declared reference. Two post templates cost what one does.
func TestPostStatementRunsOncePerReadOnlyWhenSelected(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	declarePostActorReferences(t, f)
	ctx := t.Context()
	post := func(parent uuid.UUID, handle string) (id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,response_kind)
		 SELECT create_entity_with_profile('post',$1,$2,'Counted',NULL,NULL,$3),'text','text' RETURNING id`, parent, handle, f.admin).Scan(&id))
		return id
	}
	template := func(handle string) {
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO template(id,kind) SELECT create_entity_with_profile('template',$1,$2,'Counted template',NULL,NULL,$3),'post' RETURNING id`,
			f.space, handle, f.admin).Scan(&id))
		post(id, handle+"-body")
	}
	counted := post(f.space, "counted-post")
	configuration := f.pool.Config().Copy()
	configuration.ConnConfig.Tracer = postgres.SQLTracer{}
	traced, err := pgxpool.NewWithConfig(ctx, configuration)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := postgres.NewStore(pgscope.New(traced), deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(traced), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	reader := &app.SubtreeService{Repository: store, Faces: store, Accounts: store}
	server := graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Subtree: reader, Boot: &app.BootService{Reader: reader, Repository: store}}}}), true, false)
	statements := func(document string, variables map[string]any) int {
		t.Helper()
		body, err := json.Marshal(map[string]any{"query": document, "variables": variables})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin}),
			http.MethodPost, "/api/private/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		var result struct {
			Errors     []json.RawMessage
			Extensions struct {
				SQL int `json:"sqlQueries"`
			}
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
		require.Empty(t, result.Errors, response.Body.String())
		return result.Extensions.SQL
	}
	node := func(selection string) int {
		return statements(`query($id: UUID!){ node(id: $id) { id ... on Post { `+selection+` } } }`, map[string]any{"id": counted})
	}
	node("about { displayName } contentKind") // a fresh connection's one codec load, outside the counts
	card := node("about { displayName } contentKind")
	require.Equal(t, 2, card, "one actor bind and one shared page read")
	require.Equal(t, card+1, node("responseKind commentsEnabled"), "a face field adds the one Post statement")
	require.Equal(t, card, node("author { id }"), "the shared page admits the author without an extra statement")
	templates := `query($scope: UUID!){ templates(scope: $scope) { id body { id ... on Post { responseKind } } } }`
	template("counted-template-a")
	one := statements(templates, map[string]any{"scope": f.space})
	require.Equal(t, statements(`query($scope: UUID!){ templates(scope: $scope) { id } }`, map[string]any{"scope": f.space})+1, one,
		"the shared page admits the body, and one Post statement reads its extra fields")
	template("counted-template-b")
	require.Equal(t, one, statements(templates, map[string]any{"scope": f.space}), "a second post template costs no statement")
}

// A poll names its voters only where its results show them: full detail, to a reader the visibility setting lets see
// results and who holds platform READ_USERS. Counts and percentages never widen that.
func TestPollNamesItsVotersOnlyUnderFullDetail(t *testing.T) {
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	var space, poll, set, yes, no uuid.UUID
	// a space anyone may read, so that an anonymous reader, who holds no platform READ_USERS, reaches the poll
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Open polls',$2::jsonb,$3,$4)`, "open-"+uuid.NewString()[:12],
		strings.Replace(spaceWriteFacts, `"parent_rights_policy":"closed"`, `"parent_rights_policy":"inherit"`, 1), f.hostAccount, f.admin).Scan(&space))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind) SELECT create_entity_with_profile('post',$1,'voters-poll','Voters poll',NULL,NULL,$2),'poll' RETURNING id`,
		space, f.admin).Scan(&poll))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO choice_set(attribute_type_id,owner_entity_id,name,settings)
	 SELECT a.id,$1,'default','{"question":"Which?"}' FROM attribute_type a WHERE a.namespace='core' AND a.name='poll_option' RETURNING id`, poll).Scan(&set))
	for _, o := range []struct {
		value  string
		order  int
		id     *uuid.UUID
		voters []uuid.UUID
	}{{"Yes", 0, &yes, []uuid.UUID{f.admin, f.member}}, {"No", 1, &no, nil}} {
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO choice(choice_set_id,value,sort_order,created_by) SELECT $1,$2,$3,$4 RETURNING id`,
			set, o.value, o.order, f.admin).Scan(o.id))
		for _, voter := range o.voters {
			_, err := f.pool.Exec(ctx, `INSERT INTO label(entity_id,value_id,actor_id) VALUES($1,$2,$3)`, poll, *o.id, voter)
			require.NoError(t, err)
		}
	}
	type option struct {
		Value      string
		Votes      *int
		Percentage *int
		Voters     []struct {
			ID    uuid.UUID
			About struct{ DisplayName string }
		}
	}
	const options = `content { ... on PollContent { options { value votes percentage voters { id about { displayName } } } } }`
	decode := func(raw json.RawMessage) []option {
		var post struct {
			Content struct{ Options []option }
		}
		require.NoError(t, json.Unmarshal(raw, &post))
		require.Len(t, post.Content.Options, 2)
		return post.Content.Options
	}
	node := func(caller uuid.UUID) []option {
		r := f.do(t, caller, `query($id: UUID!) { node(id: $id) { id ... on Post { `+options+` } } }`, map[string]any{"id": poll})
		require.Empty(t, r.Errors)
		return decode(r.Data["node"])
	}
	post := func(caller uuid.UUID) []option {
		r := f.do(t, caller, `query($id: UUID!) { post(id: $id) { id `+options+` } }`, map[string]any{"id": poll})
		require.Empty(t, r.Errors)
		return decode(r.Data["post"])
	}
	tree := func(caller uuid.UUID) []option {
		r := f.do(t, caller, `query($root: UUID!) { subtree(root: $root, maxDepth: 1, types: ["post"]) { edges { node { id ... on Post { `+options+` } } } } }`,
			map[string]any{"root": space})
		require.Empty(t, r.Errors)
		var page struct {
			Edges []struct{ Node json.RawMessage }
		}
		require.NoError(t, json.Unmarshal(r.Data["subtree"], &page))
		for _, edge := range page.Edges {
			var id struct{ ID uuid.UUID }
			require.NoError(t, json.Unmarshal(edge.Node, &id))
			if id.ID == poll {
				return decode(edge.Node)
			}
		}
		require.Fail(t, "the poll is not in the space's subtree")
		return nil
	}
	settings := func(visibility, detail string) {
		_, err := f.pool.Exec(ctx, `UPDATE choice_set SET settings=jsonb_build_object('question','Which?','results_visibility',$2::text,'results_detail',$3::text) WHERE id=$1`,
			set, visibility, detail)
		require.NoError(t, err)
	}
	named := func(o option) []uuid.UUID {
		ids := make([]uuid.UUID, 0, len(o.Voters))
		for _, voter := range o.Voters {
			ids = append(ids, voter.ID)
		}
		return ids
	}
	for name, read := range map[string]func(uuid.UUID) []option{"node": node, "post": post, "subtree": tree} {
		// the declared defaults are visible results in full detail: the poll a client creates with voter avatars on
		_, err := f.pool.Exec(ctx, `UPDATE choice_set SET settings='{"question":"Which?"}' WHERE id=$1`, set)
		require.NoError(t, err)
		shown := read(f.subAdmin)
		require.ElementsMatch(t, []uuid.UUID{f.admin, f.member}, named(shown[0]), name)
		require.ElementsMatch(t, []string{"admin", "member"}, []string{shown[0].Voters[0].About.DisplayName, shown[0].Voters[1].About.DisplayName},
			"%s: a voter comes with the face fields selected under it", name)
		require.NotNil(t, shown[1].Voters, name)
		require.Empty(t, shown[1].Voters, name)
		require.Equal(t, 2, *shown[0].Votes, name)

		for _, detail := range []string{"count", "percentage"} {
			settings("visible", detail)
			for _, o := range read(f.admin) {
				require.Nil(t, o.Voters, "%s: %s detail names no voter, to a voter and the post's author either", name, detail)
			}
			require.Equal(t, detail == "count", read(f.admin)[0].Votes != nil, name)
			require.Equal(t, detail == "percentage", read(f.admin)[0].Percentage != nil, name)
		}

		for _, visibility := range []string{"hidden", "total-only"} {
			settings(visibility, "full")
			for _, o := range read(f.subAdmin) {
				require.Nil(t, o.Voters, "%s: %s results name no voter before the reader votes", name, visibility)
				require.Nil(t, o.Votes, name)
			}
			require.ElementsMatch(t, []uuid.UUID{f.admin, f.member}, named(read(f.member)[0]), "%s: %s results show once the reader voted", name, visibility)
		}

		settings("visible", "full")
		anonymous := read(uuid.Nil)
		require.Equal(t, 2, *anonymous[0].Votes, "%s: an anonymous reader still sees the tally", name)
		for _, o := range anonymous {
			require.Nil(t, o.Voters, "%s: a reader without platform READ_USERS is told no voter", name)
		}
	}

	_, err := f.pool.Exec(ctx, `DELETE FROM label WHERE entity_id=$1 AND value_id=$2`, poll, yes)
	require.NoError(t, err)
	for _, o := range node(f.subAdmin) {
		require.NotNil(t, o.Voters, "an allowed poll with no votes has an empty list for each option")
		require.Empty(t, o.Voters)
	}
	assertPollVoterBudget(t, f, poll, yes)
}

func assertPollVoterBudget(t *testing.T, f *spaceWritesFixture, poll, option uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	trace := &pollFaceTrace{}
	cfg := f.pool.Config().Copy()
	cfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	source := pgscope.New(pool)
	store := postgres.NewStore(source, deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, source, kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	reader := &app.SubtreeService{Repository: store, Faces: store}
	boot := &app.BootService{Repository: store, Reader: reader}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Directives: resolver.Directives(),
		Resolvers: &resolver.Resolver{Svc: &app.Services{Boot: boot, Subtree: reader}}}), true, false)

	const document = `query($id:UUID!,$voters:Boolean!){node(id:$id){... on Post{
	  contentKind author{id about{displayName}}
	  content{... on PollContent{options{votes voters @include(if:$voters){id about{displayName}}}}}
	}}}`
	request := func(voters bool) spaceWriteResponse {
		trace.statements = nil
		answer := f.do(t, f.subAdmin, document, map[string]any{"id": poll, "voters": voters})
		require.Empty(t, answer.Errors)
		return answer
	}
	addVote := func(voter uuid.UUID) {
		_, err := f.pool.Exec(ctx, `INSERT INTO label(entity_id,value_id,actor_id) VALUES($1,$2,$3)`, poll, option, voter)
		require.NoError(t, err)
	}

	addVote(f.admin) // author already on the post's page
	request(false)   // warm the connection's codecs before pinning statement counts
	without := request(false)
	baseline := trace.demands(t, f.pool, f.subAdmin)
	known := request(true)
	require.Contains(t, string(known.Data["node"]), `"voters":[{"id":"`+f.admin.String())
	require.Equal(t, 3, without.Extensions.SQLQueries)
	require.Equal(t, without.Extensions.SQLQueries, known.Extensions.SQLQueries)
	require.NotContains(t, baseline, "ReadKeyedFaces")
	require.NotContains(t, baseline, "ReadCardFaces")
	require.Contains(t, baseline, "ReadPlainPostFace")
	require.Zero(t, baseline["ReadPlainPostFace"])
	baseline["ReadPollPage"] = baseline["ReadSubtreePage"] + 1 // the shared platform READ_USERS demand
	delete(baseline, "ReadSubtreePage")
	require.Equal(t, baseline, trace.demands(t, f.pool, f.subAdmin))

	addVote(f.member) // a voter the page did not already read
	late := request(true)
	require.Contains(t, string(late.Data["node"]), f.member.String())
	require.Equal(t, without.Extensions.SQLQueries, late.Extensions.SQLQueries)
	baseline["ReadPollPage"]++ // only the missing voter's READ_META, in the same page read
	require.Equal(t, baseline, trace.demands(t, f.pool, f.subAdmin))
	assertPollFaceReadBudget(t, f, document, "poll voter faces with one voter already on the page", late.Extensions.SQLQueries, request)
	assertParentReactionFaceBudget(t, f, trace)
}

func assertParentReactionFaceBudget(t *testing.T, f *spaceWritesFixture, trace *pollFaceTrace) {
	t.Helper()
	ctx := t.Context()
	var parent, child uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,response_kind)
	 SELECT create_entity_with_profile('post',$1,'reaction-parent','Reaction parent',NULL,NULL,$2),'text','text' RETURNING id`,
		f.space, f.admin).Scan(&parent))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind)
	 SELECT create_entity_with_profile('post',$1,'reaction-response','Reaction response',NULL,NULL,$2),'text' RETURNING id`,
		parent, f.admin).Scan(&child))
	addReaction := func(actor uuid.UUID) {
		tag, err := f.pool.Exec(ctx, `INSERT INTO label(entity_id,value_id,actor_id)
		 SELECT $1,c.id,$2 FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id
		 JOIN attribute_type a ON a.id=cs.attribute_type_id
		 WHERE cs.owner_entity_id=platform_id() AND a.namespace='core' AND a.name='reaction' AND c.value='heart'`, parent, actor)
		require.NoError(t, err)
		require.EqualValues(t, 1, tag.RowsAffected())
	}
	addReaction(f.admin)

	const document = `query($id:UUID!,$names:Boolean!){node(id:$id){... on Post{
	  author{id about{displayName}}
	  parentPost{
	    reactions{total reactors @include(if:$names){actor{id about{displayName}}}}
	  }
	}}}`
	request := func(names bool) spaceWriteResponse {
		trace.statements = nil
		answer := f.do(t, f.subAdmin, document, map[string]any{"id": child, "names": names})
		require.Empty(t, answer.Errors)
		return answer
	}
	checkActors := func(answer spaceWriteResponse, reactors []uuid.UUID) {
		t.Helper()
		var childFace struct {
			ParentPost struct {
				Reactions struct {
					Reactors []struct{ Actor struct{ ID uuid.UUID } }
				}
			}
		}
		require.NoError(t, json.Unmarshal(answer.Data["node"], &childFace))
		parent := childFace.ParentPost
		actualReactors := make([]uuid.UUID, 0, len(parent.Reactions.Reactors))
		for _, reactor := range parent.Reactions.Reactors {
			actualReactors = append(actualReactors, reactor.Actor.ID)
		}
		require.ElementsMatch(t, reactors, actualReactors)
	}

	without := request(false)
	baseline := trace.demands(t, f.pool, f.subAdmin)
	require.Equal(t, 5, without.Extensions.SQLQueries)
	require.NotContains(t, baseline, "ReadKeyedFaces")
	require.NotContains(t, baseline, "ReadCardFaces")
	require.Zero(t, baseline["ReadPlainPostFace"])
	known := request(true)
	checkActors(known, []uuid.UUID{f.admin})
	require.Equal(t, without.Extensions.SQLQueries, known.Extensions.SQLQueries)
	baseline["ReadPlainPostFace"]++ // both passes reuse a single READ_USERS verdict
	require.Equal(t, baseline, trace.demands(t, f.pool, f.subAdmin))

	addReaction(f.stranger)
	late := request(true)
	checkActors(late, []uuid.UUID{f.admin, f.stranger})
	require.Equal(t, without.Extensions.SQLQueries+1, late.Extensions.SQLQueries)
	// the missing actor contributes one READ_META, in the keyed face read: its actor fields lie outside the card envelope
	baseline["ReadKeyedFaces"] = 1
	require.Equal(t, baseline, trace.demands(t, f.pool, f.subAdmin))
	assertPollFaceReadBudget(t, f, document, "late parent reactors", late.Extensions.SQLQueries, request)
}

func assertPollFaceReadBudget(t *testing.T, f *spaceWritesFixture, document, label string, statements int, request func(bool) spaceWriteResponse) {
	t.Helper()
	testkit.AnalyzeBeforeBudget(t, f.pool)
	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for range cap(samples) {
		start := time.Now()
		timed := request(true)
		require.Equal(t, statements, timed.Extensions.SQLQueries)
		samples = append(samples, testkit.BudgetSample{SQLQueries: timed.Extensions.SQLQueries,
			SQLControls: timed.Extensions.SQLControls, Elapsed: time.Since(start)})
	}
	testkit.AssertBudget(t, document, label, samples)
}

type pollFaceTrace struct {
	postgres.SQLTracer
	statements []pgx.TraceQueryStartData
}

func (p *pollFaceTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	p.capture(data)
	return p.SQLTracer.TraceQueryStart(ctx, conn, data)
}

func (p *pollFaceTrace) TraceBatchQuery(ctx context.Context, conn *pgx.Conn, data pgx.TraceBatchQueryData) {
	p.capture(pgx.TraceQueryStartData{SQL: data.SQL, Args: data.Args})
	p.SQLTracer.TraceBatchQuery(ctx, conn, data)
}

func (p *pollFaceTrace) capture(data pgx.TraceQueryStartData) {
	switch pgscope.StatementName(data.SQL) {
	case "ReadSubtreePage", "ReadPollPage", "ReadPlainPostFace", "ReadPostFace", "ReadKeyedFaces", "ReadCardFaces":
		p.statements = append(p.statements, data)
	}
}

type pollDemandPlan struct {
	Function string           `json:"Function Name"`
	Rows     float64          `json:"Actual Rows"`
	Filtered float64          `json:"Rows Removed by Filter"`
	Loops    float64          `json:"Actual Loops"`
	Children []pollDemandPlan `json:"Plans"`
}

func (p pollDemandPlan) demands() float64 {
	var count float64
	switch p.Function {
	case "authz_evaluate", "authz_evaluate_bound", "authz_native_check":
		count = (p.Rows + p.Filtered) * p.Loops
	}
	for _, child := range p.Children {
		count += child.demands()
	}
	return count
}

func (p *pollFaceTrace) demands(t *testing.T, pool *pgxpool.Pool, actor uuid.UUID) map[string]float64 {
	t.Helper()
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SELECT set_config('app.requester',$1,true),set_config('app.actor',$1,true)`, actor.String())
	require.NoError(t, err)
	values := map[string]float64{}
	for _, stmt := range p.statements {
		var plans []struct{ Plan pollDemandPlan }
		require.NoError(t, tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON, TIMING OFF) "+stmt.SQL, stmt.Args...).Scan(&plans))
		require.Len(t, plans, 1)
		values[pgscope.StatementName(stmt.SQL)] += plans[0].Plan.demands()
	}
	return values
}
