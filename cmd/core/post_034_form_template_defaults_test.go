package main

import (
	"testing"

	yjs "github.com/antst/go-yjs/crdt"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestPost034FormTemplateCopiesOrdinaryDefaultsAndStartingDocument(t *testing.T) {
	unsetDocumentOpen(t)
	files := &ingestingFileContainer{}
	t.Setenv("FILE_INTERNAL_URL", files.serve(t))
	f := newDocumentFixture(t)
	files.bind(t, f.pool)
	files.outsideTx.Store(f.serving)
	postControlsStage(t, f)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.admin, Effective: f.admin})
	_, err := f.pool.Exec(ctx, `WITH plan AS (
 INSERT INTO license_plan(name,scope) VALUES('Form capture fixture','space') RETURNING id
), permission AS (
 INSERT INTO plan_entitlement(plan_id,entitlement,quantity) SELECT id,'space-flag-save-as-template',1 FROM plan
) INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$1 FROM plan`, f.space)
	require.NoError(t, err)

	drawing := yjs.NewDoc("starter")
	t.Cleanup(drawing.Destroy)
	drawing.GetMap("elements").Set("starter-rectangle", yjs.NewYMap(map[string]any{"id": "starter-rectangle", "type": "rectangle"}))
	snapshot, err := yjs.EncodeStateAsUpdateV2(drawing, nil)
	require.NoError(t, err)
	storePostCopySnapshot(t, f, ctx, f.whiteboard, snapshot)
	starting, codes := f.createDocument(t, f.admin, map[string]any{
		"parent": f.space, "sourceDocument": f.whiteboard, "docType": "EXCALIDRAW", "draft": true, "draftPurpose": "CALLOUT_DRAFT",
	})
	require.Empty(t, codes)
	startingFile, startingBytes := readPostCopySnapshot(t, f, ctx, starting)
	require.NotEmpty(t, startingBytes)

	const formHeader, replyTitle, initialReply = "Private form introduction", "Ordinary reply name", "Original reply introduction"
	blueprint := postControlsBlueprint("form", "Form source", map[string]any{
		"allowed_response_types": []string{"whiteboard"},
		"response_policy":        map[string]any{"read": "admins", "ordinary": map[string]any{"who": "members", "accept_new": true}},
		"response_defaults": map[string]any{"description": formHeader,
			"ordinary":  map[string]any{"display_name": replyTitle, "description": initialReply},
			"questions": []any{map[string]any{"id": uuid.New(), "type": "short_text", "prompt": "Synthetic question", "required": true}}},
	}, nil)
	blueprint["nodes"] = append(blueprint["nodes"].([]any),
		map[string]any{"key": "default", "parent": "post", "type": "document", "role": "RESPONSE_DEFAULT", "adopt": starting})
	form, codes := postControlsCreate(t, f, f.admin, f.space, blueprint)
	require.Empty(t, codes)
	inspect := func(post uuid.UUID, reply string) (uuid.UUID, uuid.UUID) {
		t.Helper()
		var header, name, description string
		var document uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT p.response_defaults->>'description',p.response_defaults#>>'{ordinary,display_name}',
 p.response_defaults#>>'{ordinary,description}',d.id
 FROM post p JOIN entity e ON e.parent_id=p.id JOIN document d ON d.id=e.id AND d.role='response_default'
 WHERE p.id=$1`, post).Scan(&header, &name, &description, &document))
		require.Equal(t, []string{formHeader, replyTitle, reply}, []string{header, name, description})
		file, payload := readPostCopySnapshot(t, f, ctx, document)
		require.Equal(t, startingBytes, payload)
		return document, file
	}
	document, file := inspect(form, initialReply)
	require.Equal(t, starting, document)
	require.Equal(t, startingFile, file)

	type templateNode struct {
		ID   uuid.UUID
		Body struct{ ID uuid.UUID }
	}
	var captured struct{ CreateTemplate struct{ Node templateNode } }
	const capture = `mutation($scope:UUID!,$source:UUID!){createTemplate(scope:$scope,kind:POST,source:$source,
 about:{displayName:"Form template fixture"}){node{id ... on Template{body{id}}}}}`
	require.Empty(t, f.call(t, f.admin, capture, map[string]any{"scope": f.space, "source": form}, &captured))
	template := captured.CreateTemplate.Node
	oldDocument, oldFile := inspect(template.Body.ID, initialReply)
	require.NotEqual(t, starting, oldDocument)
	require.NotEqual(t, startingFile, oldFile)

	const edit = `mutation($id:UUID!,$defaults:JSON!){updatePost(id:$id,responseDefaults:$defaults){node{id}}}`
	editReply := func(id uuid.UUID, description string) {
		t.Helper()
		var data map[string]any
		require.Empty(t, f.call(t, f.admin, edit, map[string]any{
			"id": id, "defaults": map[string]any{"ordinary": map[string]any{"description": description}},
		}, &data))
	}
	const refreshedReply = "Refreshed reply introduction"
	editReply(form, refreshedReply)
	var refreshed struct{ UpdateTemplate struct{ Node templateNode } }
	const refresh = `mutation($id:UUID!,$source:UUID!){updateTemplate(input:{id:$id,source:$source}){
 node{id ... on Template{body{id}}}}}`
	require.Empty(t, f.call(t, f.admin, refresh, map[string]any{"id": template.ID, "source": form}, &refreshed))
	require.Equal(t, template.ID, refreshed.UpdateTemplate.Node.ID)
	refreshedBody := refreshed.UpdateTemplate.Node.Body.ID
	require.NotEqual(t, template.Body.ID, refreshedBody)
	refreshedDocument, refreshedFile := inspect(refreshedBody, refreshedReply)
	require.NotEqual(t, oldDocument, refreshedDocument)
	require.NotEqual(t, oldFile, refreshedFile)

	var copied struct {
		CreatePost struct{ Node struct{ ID uuid.UUID } }
	}
	override := map[string]any{"root": "post", "nodes": []any{map[string]any{"key": "post",
		"profile": map[string]any{"display_name": "Instantiated form fixture"}}}}
	require.Empty(t, f.call(t, f.admin, postControlsCreateMutation, map[string]any{"in": map[string]any{
		"parent": f.space, "template": template.ID, "blueprint": override,
	}}, &copied))
	instance := copied.CreatePost.Node.ID
	instanceDocument, instanceFile := inspect(instance, refreshedReply)
	require.NotEqual(t, refreshedDocument, instanceDocument)
	require.NotEqual(t, refreshedFile, instanceFile)

	const instanceReply = "Instance reply introduction"
	editReply(instance, instanceReply)
	finalDocument, finalFile := inspect(instance, instanceReply)
	require.Equal(t, instanceDocument, finalDocument)
	require.Equal(t, instanceFile, finalFile)
	inspect(refreshedBody, refreshedReply)

	reply := postControlsBlueprint("document", "", map[string]any{}, nil)
	reply["nodes"].([]any)[0].(map[string]any)["profile"] = map[string]any{}
	reply["nodes"] = append(reply["nodes"].([]any), map[string]any{
		"key": "body", "parent": "post", "type": "document", "attributes": []any{},
		"profile": map[string]any{"display_name": "Reply drawing"},
		"data":    map[string]any{"doc_type": "excalidraw", "engine": "yjs", "role": "content", "has_content": false},
	})
	child, codes := postControlsCreate(t, f, f.member, instance, reply)
	require.Empty(t, codes)
	var content uuid.UUID
	var name, description string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT d.id,p.display_name,p.description FROM profile p
 JOIN entity e ON e.parent_id=p.entity_id JOIN document d ON d.id=e.id AND d.role='content'
 WHERE p.entity_id=$1`, child).Scan(&content, &name, &description))
	require.Equal(t, []string{replyTitle, instanceReply}, []string{name, description})
	replyFile, replyBytes := readPostCopySnapshot(t, f, ctx, content)
	require.NotEqual(t, instanceFile, replyFile)
	require.Equal(t, startingBytes, replyBytes)
	replyDrawing := yjs.NewDoc("copied reply")
	t.Cleanup(replyDrawing.Destroy)
	require.NoError(t, yjs.ApplyUpdateV2(replyDrawing, replyBytes, nil))
	require.Contains(t, replyDrawing.GetMap("elements").Entries(), "starter-rectangle")
}

func TestPost034FormTemplateCanAddWhiteboardToNarrowedOfficeAdmission(t *testing.T) {
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	_, err := f.pool.Exec(t.Context(), `WITH plan AS (
 INSERT INTO license_plan(name,scope) VALUES('Office subset capture','space') RETURNING id
), permission AS (
 INSERT INTO plan_entitlement(plan_id,entitlement,quantity) SELECT id,'space-flag-save-as-template',1 FROM plan
) INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$1 FROM plan`, f.space)
	require.NoError(t, err)
	const header = "Private form title"
	source, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("form", "Form source", map[string]any{
		"allowed_response_types": []string{"collabora_document"},
		"response_policy":        map[string]any{"read": "own", "ordinary": map[string]any{"allowed_document_types": []string{"office_sheet", "office_text"}}},
		"response_defaults": map[string]any{"title": header,
			"questions": []any{map[string]any{"id": uuid.New(), "type": "short_text", "prompt": "Synthetic question"}}},
	}, nil))
	require.Empty(t, codes)
	var capture struct {
		CreateTemplate struct {
			Node struct{ Body struct{ ID uuid.UUID } }
		}
	}
	require.Empty(t, f.call(t, f.admin, `mutation($scope:UUID!,$source:UUID!){createTemplate(scope:$scope,kind:POST,source:$source,
 about:{displayName:"Office subset form"}){node{... on Template{body{id}}}}}`, map[string]any{"scope": f.space, "source": source}, &capture))
	body := capture.CreateTemplate.Node.Body.ID
	var edited map[string]any
	const edit = `mutation($id:UUID!,$policy:JSON!){updatePost(id:$id,responsePolicy:$policy){node{id}}}`
	refused := f.graphql(t, t.Context(), f.admin, edit, map[string]any{"id": source, "policy": map[string]any{
		"ordinary": map[string]any{"allowed_document_types": []string{"office_slides"}},
	}})
	require.Contains(t, refused.Body.String(), "AKP04")
	choices := []string{"whiteboard", "collabora_document"}
	require.Empty(t, f.call(t, f.admin, edit, map[string]any{"id": body, "policy": map[string]any{"allowed_response_types": choices}}, &edited))

	var allowed, stored []string
	var title string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT allowed_response_types,
 ARRAY(SELECT jsonb_array_elements_text(response_policy#>'{ordinary,allowed_document_types}')),
 response_defaults->>'title' FROM post WHERE id=$1`, body).Scan(&allowed, &stored, &title))
	require.Equal(t, choices, allowed)
	require.Equal(t, []string{"office_sheet", "office_text"}, stored)
	require.Equal(t, header, title)

	var view struct {
		Post struct {
			ResponsePolicy struct {
				Ordinary struct {
					Allowed []string `json:"allowed_document_types"`
				}
			}
		}
	}
	require.Empty(t, f.call(t, f.admin, `query($id:UUID!){post(id:$id){responsePolicy}}`, map[string]any{"id": body}, &view))
	require.Equal(t, []string{"excalidraw", "office_sheet", "office_text"}, view.Post.ResponsePolicy.Ordinary.Allowed)

	require.Empty(t, f.call(t, f.admin, edit, map[string]any{"id": body, "policy": map[string]any{"allowed_response_types": []string{"whiteboard"}}}, &edited))
	var stillRestricted bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (response_policy->'ordinary') ? 'allowed_document_types' FROM post WHERE id=$1`, body).Scan(&stillRestricted))
	require.False(t, stillRestricted)
}
