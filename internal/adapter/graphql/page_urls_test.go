package graphql_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// A page row's url takes the route rule its own kind matches (entity_route_rules: an event post's /calendar, a whiteboard or
// memo post's /collaboration, a standalone memo's /memos and whiteboard's /whiteboards); resolve answers each post's url
// with that post (legacy /:space/collaboration/:callout).
func TestKindRoutedURLsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newProfileFixture(t)
	ctx := t.Context()
	var space string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT handle FROM entity WHERE id=$1`, f.public).Scan(&space))
	type routed struct {
		id      uuid.UUID
		url     string
		resolve bool
	}
	insert := func(statement string, args ...any) uuid.UUID {
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, statement, append([]any{f.public, f.subject}, args...)...).Scan(&id))
		return id
	}
	post := func(handle, docType string) uuid.UUID { // a post whose content is a whiteboard or memo document
		id := insert(`INSERT INTO post(id,content_kind) SELECT create_entity_with_profile('post',$1,$3,'Post',p_created_by=>$2),'document' RETURNING id`, handle)
		_, err := f.pool.Exec(ctx, `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Content',p_created_by=>$2,p_doc_type=>$3),$3::authz_entity_kind,'content'`, id, f.subject, docType)
		require.NoError(t, err)
		return id
	}
	standalone := func(handle, docType string) uuid.UUID {
		return insert(`INSERT INTO document(id,doc_type,role) SELECT create_entity_with_profile('document',$1,$3,'Standalone',p_created_by=>$2,p_doc_type=>$4),$4::authz_entity_kind,'standalone' RETURNING id`,
			handle, docType)
	}
	rows := map[string]routed{
		"event post": {insert(`INSERT INTO post(id,content_kind,starts_at,ends_at,timezone) SELECT create_entity_with_profile('post',$1,'kind-event','Event',p_created_by=>$2),
 'event',now(),now()+interval '1 hour','UTC' RETURNING id`), "/" + space + "/calendar/kind-event", true},
		"whiteboard post":       {post("kind-whiteboard-post", "excalidraw"), "/" + space + "/collaboration/kind-whiteboard-post", true},
		"memo post":             {post("kind-memo-post", "richtext"), "/" + space + "/collaboration/kind-memo-post", true},
		"standalone memo":       {standalone("kind-memo", "richtext"), "/" + space + "/memos/kind-memo", false},
		"standalone whiteboard": {standalone("kind-whiteboard", "excalidraw"), "/" + space + "/whiteboards/kind-whiteboard", false},
	}
	for name, row := range rows {
		node, _ := f.ask(t, &f.subject, `query($id:UUID!){node(id:$id){... on Post{url} ... on Document{url docType}}}`, map[string]any{"id": row.id})
		require.Empty(t, node.Errors, name)
		require.Contains(t, string(node.Data), `"url":"`+row.url+`"`, name)
		if row.resolve {
			resolved, _ := f.ask(t, &f.subject, `query($url:String!){resolve(url:$url){state remainder node{id}}}`, map[string]any{"url": row.url})
			require.Empty(t, resolved.Errors, name)
			require.JSONEq(t, `{"resolve":{"state":"OK","remainder":[],"node":{"id":"`+row.id.String()+`"}}}`, string(resolved.Data), name)
		}
	}
}
