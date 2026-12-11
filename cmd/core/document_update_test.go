package main

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain/entity"
)

const updateDocumentMutation = `mutation($id:UUID!,$about:UpdateAboutInput,$policy:UpdatePolicy,$settings:JSON){
 updateDocument(id:$id,about:$about,updatePolicy:$policy,settings:$settings){id docType role updatePolicy about{displayName tagline} can{rename edit}}}`

type updatedDocument struct {
	ID           uuid.UUID
	DocType      string
	Role         string
	UpdatePolicy string
	About        struct{ DisplayName, Tagline string }
	Can          struct{ Rename, Edit bool }
}

// TestUpdateDocumentIsServedUnderUpdate drives updateDocument over core's served GraphQL handler: renaming and the content
// update policy need UPDATE for every document kind (legacy updateWhiteboard), a WOPI document's file
// takes the new name with its type's extension (legacy updateCollaboraDocument), the policy fact changes who may edit, an
// About facet is written under its own row, and anything that is not a document is not found.
func TestUpdateDocumentIsServedUnderUpdate(t *testing.T) {
	unsetDocumentOpen(t)
	public := configureCollab(t)
	f := newDocumentFixture(t)
	update := func(actor, document uuid.UUID, variables map[string]any) (updatedDocument, []string) {
		variables["id"] = document
		var data struct{ UpdateDocument *updatedDocument }
		codes := f.call(t, actor, updateDocumentMutation, variables, &data)
		if data.UpdateDocument == nil {
			return updatedDocument{}, codes
		}
		return *data.UpdateDocument, codes
	}
	rename := map[string]any{"about": map[string]any{"displayName": "Quarterly plan"}}

	_, codes := update(f.outsider, f.office, rename)
	require.Equal(t, []string{"NOT_FOUND"}, codes)
	_, codes = update(f.member, f.office, rename)
	require.Equal(t, []string{"FORBIDDEN"}, codes, "a reader without UPDATE may not rename")
	_, codes = update(f.admin, f.office, map[string]any{"settings": map[string]any{"preview": map[string]any{"mode": "fixed"}}})
	require.Equal(t, []string{"VALIDATION"}, codes, "settings.preview is not a document setting")
	_, codes = update(f.admin, f.office, map[string]any{"settings": "fixed"})
	require.Equal(t, []string{"VALIDATION"}, codes, "settings is an object")
	_, codes = update(f.admin, f.office, map[string]any{"settings": map[string]any{"previewSettings": map[string]any{"mode": "sideways"}}})
	require.Equal(t, []string{"VALIDATION"}, codes, "the declared preview_settings schema refuses an unknown mode")
	_, codes = update(f.admin, f.whiteboard, map[string]any{"settings": map[string]any{"previewSettings": map[string]any{"mode": "custom",
		"coordinates": map[string]any{"x": 1, "y": 2, "width": 300, "height": 120}}}})
	require.Empty(t, codes)
	var mode string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT a.value->>'mode' FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='preview_settings'`, f.whiteboard).Scan(&mode))
	require.Equal(t, "custom", mode, "settings.previewSettings writes core.preview_settings")
	_, codes = update(f.admin, f.whiteboard, map[string]any{"settings": map[string]any{"previewSettings": map[string]any{"mode": "auto"}},
		"about": map[string]any{"facets": []map[string]any{{"namespace": "core", "name": "preview_settings", "value": map[string]any{"mode": "fixed"}}}}})
	require.Equal(t, []string{"VALIDATION"}, codes, "the one setting through both paths is ambiguous")
	_, codes = update(f.admin, f.whiteboard, map[string]any{"about": map[string]any{"facets": []map[string]any{
		{"namespace": "core", "name": "preview_settings", "value": map[string]any{"mode": "auto"}},
		{"namespace": "core", "name": "preview_settings", "value": map[string]any{"mode": "fixed"}},
	}}})
	require.Equal(t, []string{"VALIDATION"}, codes, "duplicate facets cannot reach the database")
	_, codes = update(f.admin, f.office, map[string]any{"about": map[string]any{"facets": []map[string]any{{"namespace": "core", "name": "no_such_setting", "value": 1}}}})
	require.Equal(t, []string{"VALIDATION"}, codes, "an undeclared facet")
	_, codes = update(f.admin, f.office, map[string]any{"about": map[string]any{"displayName": "   "}})
	require.Equal(t, []string{"VALIDATION"}, codes, "a blank name")
	_, codes = update(entity.AnonymousActorID, f.publicBoard, rename)
	require.Equal(t, []string{"FORBIDDEN"}, codes, "an anonymous reader never writes")

	updated, codes := update(f.admin, f.office, map[string]any{"about": map[string]any{"displayName": "Quarterly plan", "tagline": "Q3",
		"facets": []map[string]any{{"namespace": "core", "name": "preview_settings", "value": map[string]any{"mode": "fixed"}}}}})
	require.Empty(t, codes)
	require.Equal(t, updatedDocument{ID: f.office, DocType: "OFFICE_TEXT", Role: "CONTENT", UpdatePolicy: "CONTRIBUTORS",
		Can: struct{ Rename, Edit bool }{true, true}}, updated, "a post's content document answers no About of its own")
	var name, title, preview string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT f.name,p.display_name FROM file f,profile p WHERE f.id=$1 AND p.entity_id=$2`,
		f.content, f.office).Scan(&name, &title))
	require.Equal(t, "Quarterly plan.docx", name, "the WOPI file is renamed with its type's extension")
	require.Equal(t, "Quarterly plan", title)
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT a.value->>'mode' FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='preview_settings'`, f.office).Scan(&preview))
	require.Equal(t, "fixed", preview)

	updated, codes = update(f.admin, f.whiteboard, map[string]any{"about": map[string]any{"displayName": "Team board", "tagline": "Ideas"}})
	require.Empty(t, codes)
	require.Equal(t, struct{ DisplayName, Tagline string }{"Team board", "Ideas"}, updated.About)
	for document, about := range map[uuid.UUID]*struct{ DisplayName string }{f.whiteboard: {"Renamed board"}, f.office: nil} {
		var data struct {
			UpdateDocument *struct {
				ID    uuid.UUID
				About *struct{ DisplayName string }
			}
		}
		codes := f.call(t, f.admin, `mutation($id:UUID!,$about:UpdateAboutInput){updateDocument(id:$id,about:$about){id about{displayName}}}`,
			map[string]any{"id": document, "about": map[string]any{"displayName": "Renamed board"}}, &data)
		require.Empty(t, codes, "a rename answering only its About")
		require.Equal(t, document, data.UpdateDocument.ID)
		require.Equal(t, about, data.UpdateDocument.About, "a standalone document's own About; a content document has none")
	}
	updated, codes = update(f.admin, f.memo, map[string]any{"policy": "ADMINS"})
	require.Empty(t, codes)
	require.Equal(t, "ADMINS", updated.UpdatePolicy)
	opened, codes := f.open(t, f.member, f.memo)
	require.Empty(t, codes)
	require.Equal(t, "view", collabRole(t, public, opened.Token), "the admins policy denies a member's edit")
	updated, codes = update(f.admin, f.memo, map[string]any{"policy": "CONTRIBUTORS"})
	require.Empty(t, codes)
	require.Equal(t, "CONTRIBUTORS", updated.UpdatePolicy)
	opened, codes = f.open(t, f.member, f.memo)
	require.Empty(t, codes)
	require.Equal(t, "edit", collabRole(t, public, opened.Token), "the contributors policy admits a member's edit")
	_, codes = update(f.member, f.memo, map[string]any{"about": map[string]any{"displayName": "Members memo"}})
	require.Equal(t, []string{"FORBIDDEN"}, codes, "editing content is not renaming")

	_, codes = update(f.admin, f.officePost, rename)
	require.Equal(t, []string{"NOT_FOUND"}, codes, "a post is not a document")
	var postName string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT display_name FROM profile WHERE entity_id=$1`, f.officePost).Scan(&postName))
	require.Equal(t, "Office post", postName, "nothing is written for a non-document")
}

// TestDocumentAboutDoesNotNeedRoleInTheSelection reads Document.about through updateDocument's answer over core's served GraphQL
// handler with and without role in the selection: a standalone document answers its About either way, a post's content document
// none (Document.about: only when standalone).
func TestDocumentAboutDoesNotNeedRoleInTheSelection(t *testing.T) {
	unsetDocumentOpen(t)
	configureCollab(t)
	f := newDocumentFixture(t)
	read := func(document uuid.UUID, name, selection string) *struct{ DisplayName string } {
		var data struct {
			UpdateDocument *struct{ About *struct{ DisplayName string } }
		}
		codes := f.call(t, f.admin, `mutation($id:UUID!,$about:UpdateAboutInput){ updateDocument(id:$id,about:$about){ `+selection+` } }`,
			map[string]any{"id": document, "about": map[string]any{"displayName": name}}, &data)
		require.Empty(t, codes, selection)
		require.NotNil(t, data.UpdateDocument, selection)
		return data.UpdateDocument.About
	}
	for _, selection := range []string{"about { displayName }", "role about { displayName }"} {
		about := read(f.whiteboard, "Team board", selection)
		require.NotNil(t, about, selection)
		require.Equal(t, "Team board", about.DisplayName, selection)
		require.Nil(t, read(f.office, "Quarterly plan", selection), "a post's content document answers no About of its own: "+selection)
	}
}

// TestNodeAnswersADocument reads a document through node(id) over core's served GraphQL handler (Document
// implements Node): its face fields and its About, the standalone document's About and the post content document's none.
func TestNodeAnswersADocument(t *testing.T) {
	unsetDocumentOpen(t)
	configureCollab(t)
	f := newDocumentFixture(t)
	type node struct {
		DocType, Role string
		About         *struct{ DisplayName string }
	}
	read := func(document uuid.UUID, selection string) *node {
		var data struct{ Node *node }
		codes := f.call(t, f.admin, `query($id:UUID!){ node(id:$id){ ... on Document { `+selection+` } } }`, map[string]any{"id": document}, &data)
		require.Empty(t, codes, selection)
		return data.Node
	}
	board := read(f.whiteboard, "docType role about { displayName }")
	require.Equal(t, &node{DocType: "EXCALIDRAW", Role: "STANDALONE", About: &struct{ DisplayName string }{"Board"}}, board)
	require.Equal(t, "Board", read(f.whiteboard, "about { displayName }").About.DisplayName, "about alone")
	office := read(f.office, "docType role about { displayName }")
	require.Equal(t, &node{DocType: "OFFICE_TEXT", Role: "CONTENT"}, office, "a post's content document answers no About of its own")
}
