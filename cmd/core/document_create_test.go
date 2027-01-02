package main

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/testkit"
)

// TestCreateDocumentMakesCollaborativeDocuments drives createDocument over core's served GraphQL handler: a whiteboard or
// memo is created under its role's creation rule on the parent (READ masks as NOT_FOUND), standalone in a space or as a
// post's content; a draft expires after documents/draft_ttl; an office document needs the space's office flag.
func TestCreateDocumentMakesCollaborativeDocuments(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	create := func(actor uuid.UUID, input map[string]any) (uuid.UUID, []string) {
		return f.createDocument(t, actor, input)
	}
	board := map[string]any{"parent": f.space, "displayName": "Planning board", "docType": "EXCALIDRAW"}
	_, codes := create(f.outsider, board)
	require.Equal(t, []string{"NOT_FOUND"}, codes)
	_, codes = create(f.member, board)
	require.Equal(t, []string{"FORBIDDEN"}, codes, "a member may not create a standalone document in the space")
	_, codes = create(f.admin, map[string]any{"parent": f.space, "displayName": "Sheet", "docType": "OFFICE_SHEET"})
	require.Equal(t, []string{"ENTITLEMENT"}, codes, "an office document needs the space's office flag")
	officeFlag(t, f)
	_, codes = create(f.admin, map[string]any{"parent": f.space, "displayName": "Sheet", "docType": "OFFICE_SHEET"})
	require.Equal(t, []string{"UNAVAILABLE"}, codes, "a blank office document needs the file container")
	blankCopy, codes := create(f.admin, map[string]any{"parent": f.space, "displayName": "From source", "docType": "EXCALIDRAW", "sourceDocument": f.whiteboard})
	require.Empty(t, codes)
	var blank bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT content_file_id IS NULL FROM document WHERE id=$1`, blankCopy).Scan(&blank))
	require.True(t, blank, "a never-saved source copies as an empty board")
	_, codes = create(f.admin, map[string]any{"parent": f.space, "docType": "EXCALIDRAW"})
	require.Equal(t, []string{"VALIDATION"}, codes, "a document needs its name")

	id, codes := create(f.admin, board)
	require.Empty(t, codes)
	var row struct {
		DocType, Role, Name string
		Parent, Author      uuid.UUID
		Draft               bool
	}
	read := func(id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT d.doc_type::text,d.role,p.display_name,e.parent_id,e.created_by,
 COALESCE(d.draft_expires_at BETWEEN now()+interval '7 days'-interval '1 minute' AND now()+interval '7 days',false)
 FROM document d JOIN entity e ON e.id=d.id JOIN profile p ON p.entity_id=d.id WHERE d.id=$1`, id).
			Scan(&row.DocType, &row.Role, &row.Name, &row.Parent, &row.Author, &row.Draft))
	}
	read(id)
	require.Equal(t, []any{"excalidraw", "standalone", "Planning board", f.space, f.admin, false},
		[]any{row.DocType, row.Role, row.Name, row.Parent, row.Author, row.Draft})

	id, codes = create(f.admin, map[string]any{"parent": f.space, "displayName": "Draft board", "docType": "EXCALIDRAW", "draft": true, "draftPurpose": "CALLOUT_DRAFT"})
	require.Empty(t, codes)
	read(id)
	require.True(t, row.Draft, "a draft expires after documents/draft_ttl (P7D)")

	_, codes = create(f.admin, map[string]any{"parent": f.officePost, "displayName": "Post memo", "docType": "RICHTEXT", "role": "CONTENT"})
	require.Equal(t, []string{"CONFLICT"}, codes, "a post's content slot already holding a document takes no second one")
	var post uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,content_kind)
 SELECT create_entity_with_profile('post',$1,NULL,'Vacant post',NULL,NULL,$2),'document' RETURNING id`, f.space, f.admin).Scan(&post))
	memo := map[string]any{"parent": post, "displayName": "Post memo", "docType": "RICHTEXT", "role": "CONTENT"}
	id, codes = create(f.admin, memo)
	require.Empty(t, codes)
	read(id)
	require.Equal(t, []any{"richtext", "content", post}, []any{row.DocType, row.Role, row.Parent})
	_, codes = create(f.admin, memo)
	require.Equal(t, []string{"CONFLICT"}, codes, "the post keeps one content document")

	name := "Replacement memo"
	input := app.CreateDocumentInput{Parent: post, Role: string(app.PostDocumentContent), DocType: "richtext", DisplayName: &name}
	require.ErrorIs(t, writePostDocuments(t, f, f.admin, func(ctx context.Context, tx app.Transaction) error {
		_, err := f.documents.CreateInTx(ctx, tx, input)
		return err
	}), domain.ErrConflict)

	var replacement uuid.UUID
	require.NoError(t, writePostDocuments(t, f, f.admin, func(ctx context.Context, tx app.Transaction) error {
		var err error
		replacement, err = f.documents.ReplacePostDocument(ctx, tx, post, app.PostDocumentContent, &input, nil)
		return err
	}))
	require.NotEqual(t, id, replacement)
	var replaced bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*)=1 AND bool_and(d.id=$2)
 FROM document d JOIN entity e USING(id) WHERE e.parent_id=$1 AND d.role='content'`, post, replacement).Scan(&replaced))
	require.True(t, replaced, "the replacement is the only content document")
}

func TestTemplateDraftUsesOwnerCreationOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	var account, pack uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, f.admin).Scan(&account))
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'admin') ON CONFLICT DO NOTHING`, f.admin, account)
	require.NoError(t, err)
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_entity_with_profile('innovation_pack',$1,'draft-pack','Draft pack',
 p_created_by=>$2,p_detail=>'{"listed":true,"discovery_scope":"public"}')`, account, f.admin).Scan(&pack))

	for _, owner := range []uuid.UUID{f.space, pack} {
		id, codes := f.createDocument(t, f.admin, map[string]any{"parent": owner, "displayName": "Template draft",
			"docType": "EXCALIDRAW", "draft": true, "draftPurpose": "TEMPLATE_DRAFT"})
		require.Empty(t, codes)
		var parent uuid.UUID
		var expiring bool
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT e.parent_id,d.draft_expires_at IS NOT NULL
 FROM document d JOIN entity e USING(id) WHERE d.id=$1`, id).Scan(&parent, &expiring))
		require.Equal(t, owner, parent)
		require.True(t, expiring)
	}
	input := map[string]any{"parent": f.space, "displayName": "Callout draft", "docType": "EXCALIDRAW", "draft": true}
	_, codes := f.createDocument(t, f.admin, input)
	require.Equal(t, []string{"VALIDATION"}, codes)
	input["draftPurpose"] = "TEMPLATE_DRAFT"
	_, codes = f.createDocument(t, f.member, input)
	require.Equal(t, []string{"FORBIDDEN"}, codes)
	input["draftPurpose"] = "CALLOUT_DRAFT"
	_, codes = f.createDocument(t, f.member, input)
	require.Empty(t, codes)
	input["parent"] = pack
	_, codes = f.createDocument(t, f.admin, input)
	require.Equal(t, []string{"FORBIDDEN"}, codes)
}

// TestResponseDefaultSeedsACalloutDraft is legacy's draft from a callout's whiteboard default (createWhiteboardDraftOnCalloutsSet
// sourceCalloutID, callouts.set.resolver.mutations.ts:99-107, callout.contribution.default.source.service.ts:50-66) over core's
// served GraphQL handler: the default is the post's child document with role RESPONSE_DEFAULT, which the subtree reader serves
// under its READ, and createDocument copies it as a draft under the space.
func TestResponseDefaultSeedsACalloutDraft(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := documentFixtureWithSQLStats(t, true)
	officeFlag(t, f)
	var callout, board, officeCallout uuid.UUID
	for _, row := range []struct {
		sql          string
		parent, into *uuid.UUID
	}{
		{`INSERT INTO post(id,content_kind,allowed_response_types,response_policy) SELECT create_entity_with_profile('post',$1,'board-callout',
 'Board callout',NULL,NULL,$2),'text',ARRAY['whiteboard'],'{"allowed_document_types":["excalidraw"]}' RETURNING id`, &f.space, &callout},
		{`INSERT INTO document(id,doc_type,role) SELECT create_entity_with_profile('document',$1,NULL,'Default board',NULL,NULL,$2,
 'excalidraw'),'excalidraw','response_default' RETURNING id`, &callout, &board},
		{`INSERT INTO post(id,content_kind,allowed_response_types,response_policy) SELECT create_entity_with_profile('post',$1,'text-callout',
 'Text callout',NULL,NULL,$2),'text',ARRAY['collabora_document'],'{"allowed_document_types":["office_text"]}' RETURNING id`, &f.space, &officeCallout},
	} {
		require.NoError(t, f.pool.QueryRow(t.Context(), row.sql, *row.parent, f.admin).Scan(row.into))
	}
	_, err := f.pool.Exec(t.Context(), `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, f.office, f.content)
	require.NoError(t, err)
	officeDefault, codes := f.createDocument(t, f.admin, map[string]any{"parent": officeCallout, "docType": "OFFICE_TEXT",
		"role": "RESPONSE_DEFAULT", "sourceDocument": f.office})
	require.Empty(t, codes)

	const query = `query($post:UUID!){subtree(root:$post,maxDepth:1,types:["document"]){edges{node{id ... on Document{role docType}}}}}`
	defaults := func(actor, post uuid.UUID) map[uuid.UUID]string {
		t.Helper()
		response := f.graphql(t, t.Context(), actor, query, map[string]any{"post": post})
		var answer fileAnswer
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer))
		require.Empty(t, answer.Errors, response.Body.String())
		require.LessOrEqual(t, answer.Extensions.SQLQueries, testkit.Budget(t, query).MaxSQL)
		var data struct {
			Subtree *struct {
				Edges []struct {
					Node struct {
						ID            uuid.UUID
						Role, DocType string
					}
				}
			}
		}
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		if data.Subtree == nil {
			return nil
		}
		found := map[uuid.UUID]string{}
		for _, edge := range data.Subtree.Edges {
			found[edge.Node.ID] = edge.Node.Role + " " + edge.Node.DocType
		}
		return found
	}
	require.Equal(t, map[uuid.UUID]string{board: "RESPONSE_DEFAULT EXCALIDRAW"}, defaults(f.member, callout), "a reader of the callout gets its default")
	require.Nil(t, defaults(f.outsider, callout), "a non-reader gets nothing")
	require.Equal(t, map[uuid.UUID]string{officeDefault: "RESPONSE_DEFAULT OFFICE_TEXT"}, defaults(f.admin, officeCallout))

	draft, codes := f.createDocument(t, f.admin, map[string]any{"parent": f.space, "displayName": "Default draft", "docType": "OFFICE_TEXT",
		"draft": true, "draftPurpose": "CALLOUT_DRAFT", "sourceDocument": officeDefault})
	require.Empty(t, codes)
	require.True(t, f.sameBytes(t, draft, f.content), "the draft is its own copy of the default's bytes")
	var parent uuid.UUID
	var expires bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT e.parent_id,d.draft_expires_at IS NOT NULL FROM document d JOIN entity e USING(id)
 WHERE d.id=$1`, draft).Scan(&parent, &expires))
	require.Equal(t, []any{f.space, true}, []any{parent, expires}, "a callout draft under the space")
}

// TestCreatedDocumentIsEditableByContributors drives createDocument and openDocument over core's served GraphQL handler: a
// post's whiteboard or memo created without an update policy starts under the contributors policy, as the legacy server
// created them, so a member who contributes in the space edits it and is not held to a viewer session.
func TestCreatedDocumentIsEditableByContributors(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	public := configureCollab(t)
	f := newDocumentFixture(t)
	for _, docType := range []string{"EXCALIDRAW", "RICHTEXT"} {
		var post uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,content_kind)
 SELECT create_entity_with_profile('post',$1,NULL,'Members post',NULL,NULL,$2),'document' RETURNING id`, f.space, f.admin).Scan(&post))
		id, codes := f.createDocument(t, f.admin, map[string]any{"parent": post, "displayName": "Members " + docType, "docType": docType, "role": "CONTENT"})
		require.Empty(t, codes)
		var policy string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (value).string_value FROM entity_fact WHERE entity_id=$1 AND fact_id='content_update'`,
			id).Scan(&policy))
		require.Equal(t, "contributors", policy, docType)
		opened, codes := f.open(t, f.member, id)
		require.Empty(t, codes)
		require.Equal(t, "edit", collabRole(t, public, opened.Token), "a contributing member edits the %s", docType)
	}
}
