package main

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestCalloutUploadPrivilegesOverHTTP(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	callout, codes := postControlsCreate(t, f, f.admin, f.space,
		postControlsBlueprint("text", "Upload references", map[string]any{}, nil))
	require.Empty(t, codes)

	const query = `query($id:UUID!){
 node(id:$id){id ... on Post{can{privileges}} ... on Template{can{privileges}}
   ... on User{can{privileges}} ... on Organization{can{privileges}} ... on Agent{can{privileges}}}
}`
	for _, actor := range []uuid.UUID{f.admin, f.member} {
		response := f.graphql(t, t.Context(), actor, query, map[string]any{"id": callout})
		var result struct {
			Errors []json.RawMessage
			Data   struct {
				Node struct {
					ID  uuid.UUID
					Can struct{ Privileges []string }
				}
			}
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
		require.Empty(t, result.Errors, response.Body.String())
		require.Equal(t, callout, result.Data.Node.ID)
		require.Contains(t, result.Data.Node.Can.Privileges, "FILE_UPLOAD")
	}
	var outsider struct{ Node any }
	require.Empty(t, f.call(t, f.outsider, query, map[string]any{"id": callout}, &outsider))
	require.Nil(t, outsider.Node)
}

func TestCalendarCreateResponseServesOwningSpaceOverHTTP(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	const create = `mutation($input:CreatePostInput!){
 createPost(input:$input){node{id entityType ... on Post {id handle space{id url}}}}
}`
	blueprint := postControlsBlueprint("event", "Calendar meeting", map[string]any{
		"starts_on": "2026-12-01", "ends_on": "2026-12-02",
	}, nil)
	response := f.graphql(t, t.Context(), f.admin, create, map[string]any{
		"input": map[string]any{"parent": f.space, "blueprint": blueprint, "publish": true, "notify": true},
	})
	var result struct {
		Errors []json.RawMessage
		Data   struct {
			CreatePost struct {
				Node struct {
					ID     uuid.UUID
					Handle string
					Space  *struct {
						ID  uuid.UUID
						URL string
					}
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	require.Empty(t, result.Errors, response.Body.String())
	node := result.Data.CreatePost.Node
	require.NotEqual(t, uuid.Nil, node.ID)
	require.NotEmpty(t, node.Handle)
	require.NotNil(t, node.Space)
	require.Equal(t, f.space, node.Space.ID)
	require.NotEmpty(t, node.Space.URL)

	const edit = `mutation($post:UUID!,$input:EventInput!){
 setEvent(post:$post,input:$input){id handle about{displayName description location} tags
   content{... on EventContent{allDay startsAt endsAt startsOn endsOn type rollUp}}
   room{id messageCount can{react deleteAny}} can{comment} space{id url}}
}`
	var updated struct {
		SetEvent struct {
			ID    uuid.UUID
			Space struct{ URL string }
		}
	}
	require.Empty(t, f.call(t, f.admin, edit, map[string]any{"post": node.ID, "input": map[string]any{
		"allDay": true, "startsOn": "2026-12-01", "endsOn": "2026-12-02",
	}}, &updated))
	require.Equal(t, node.ID, updated.SetEvent.ID)
	require.Equal(t, node.Space.URL, updated.SetEvent.Space.URL)
}
