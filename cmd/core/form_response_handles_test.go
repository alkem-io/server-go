package main

import (
	"encoding/json"
	"io/fs"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/migrations"
)

// The client's CalloutFormResponsePage read, with its ActorIdentity fragment written out.
const formResponsePageQuery = `query($id:UUID!,$first:Int!,$after:String){post(id:$id){id responses(first:$first,after:$after,order:NEWEST){
 edges{node{id createdAt author{id actorType url about{displayName avatar:facets(namespace:"profile",names:["avatar"]){namespace name value}}}
 content{__typename ... on FormResponseContent{answers}}}} pageInfo{hasNextPage endCursor} totalCount}}}`

// The form card's read of the viewer's own newest response (client-web SpacePostResponses, as usePostResponses sends it).
const ownFormResponseQuery = `query($post:UUID!,$first:Int!,$after:String,$mine:Boolean!=false,$order:PostOrder!=MANUAL){post(id:$post){id
 responses(first:$first,after:$after,mine:$mine,order:$order){edges{cursor node{id handle author{id}}} pageInfo{hasNextPage endCursor} totalCount}}}`

// The legacy import left imported form responses without a handle, and the responses page of their form then
// failed for every reader with INTERNAL at post.responses (alkem-io/alkemio#2265). The migration mints the missing
// handles; after it the page loads.
func TestImportedFormResponsesLoadOnceTheirHandlesAreMinted(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	question := uuid.New()
	form, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("form", "Feedback form", map[string]any{
		"response_defaults": map[string]any{"title": "Feedback", "questions": []any{
			map[string]any{"id": question, "prompt": "How was it?", "type": "short_text", "required": true},
		}},
		"response_policy": map[string]any{"read": "admins", "max_per_contributor": nil, "accept_new": true},
	}, nil))
	require.Empty(t, codes)
	answer := postControlsBlueprint("form_response", "", map[string]any{"acknowledged_visibility": "admins"}, nil)
	node := answer["nodes"].([]any)[0].(map[string]any)
	delete(node, "profile")
	node["attributes"] = []any{map[string]any{"type": "core.form_answers", "value": []any{map[string]any{"questionID": question, "text": "Good"}}}}
	for _, actor := range []uuid.UUID{f.member, f.admin} {
		_, codes = postControlsCreate(t, f, actor, form, answer)
		require.Empty(t, codes)
	}
	// As the legacy import wrote them: no handle.
	_, err := f.pool.Exec(t.Context(), `UPDATE entity SET handle=NULL,updated_at=updated_at WHERE parent_id=$1 AND entity_type='post'`, form)
	require.NoError(t, err)
	names, err := fs.Glob(migrations.FS, "*_mint_missing_post_handles.up.sql")
	require.NoError(t, err)
	require.Len(t, names, 1)
	mint, err := migrations.FS.ReadFile(names[0])
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), string(mint))
	require.NoError(t, err)

	var page struct {
		Post struct {
			Responses struct {
				Edges []struct {
					Node struct {
						ID      uuid.UUID
						Content struct{ Answers json.RawMessage }
					}
				}
				TotalCount int
			}
		}
	}
	codes = f.call(t, f.admin, formResponsePageQuery, map[string]any{"id": form, "first": 50}, &page)
	require.Empty(t, codes)
	require.Len(t, page.Post.Responses.Edges, 2)
	require.Equal(t, 2, page.Post.Responses.TotalCount)
	for _, edge := range page.Post.Responses.Edges {
		require.JSONEq(t, `[{"questionID":"`+question.String()+`","prompt":"How was it?","type":"short_text","text":"Good","selectedOptions":null}]`, string(edge.Node.Content.Answers))
	}
	// The same rows through the form card's own-response read, which failed the whole Space page for each respondent
	// (alkem-io/server-go#150). Two authors: each reads its own response and never the other's.
	for _, actor := range []uuid.UUID{f.member, f.admin} {
		var own struct {
			Post struct {
				Responses struct {
					Edges []struct {
						Node struct {
							Handle string
							Author struct{ ID uuid.UUID }
						}
					}
					TotalCount int
				}
			}
		}
		codes = f.call(t, actor, ownFormResponseQuery, map[string]any{"post": form, "first": 1, "mine": true, "order": "NEWEST"}, &own)
		require.Empty(t, codes)
		require.Len(t, own.Post.Responses.Edges, 1)
		require.Equal(t, 1, own.Post.Responses.TotalCount)
		require.Equal(t, actor, own.Post.Responses.Edges[0].Node.Author.ID)
		require.NotEmpty(t, own.Post.Responses.Edges[0].Node.Handle)
	}
	var handles []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT array_agg(handle ORDER BY handle) FROM entity WHERE parent_id=$1 AND entity_type='post'`, form).Scan(&handles))
	require.Equal(t, []string{"response", "response-1"}, handles)
}
