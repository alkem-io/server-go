package graphql_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

// nativeActivityFeedItem is client-web's NativeActivityFeedItem fragment as it stands on develop.
const nativeActivityFeedItem = `fragment NativeActivityFeedItem on Activity {
 id type createdAt messageText
 actor { id about { displayName avatar: facets(namespace: "profile", names: ["avatar"]) { namespace name value } } }
 space { id url about { displayName } }
 subject { id entityType
  ... on Post { url about { displayName } parentPost { id url about { displayName } } }
  ... on Document { url documentAbout: about { displayName } }
  ... on Space { url about { displayName } }
  ... on Actor { url actorAbout: about { displayName } }
 }
}`

const activityParentPostQuery = `query($space:UUID!){ spaceActivity(space:$space,first:15){ edges{ node{ ...NativeActivityFeedItem
 parentPost{ id about{ displayName } parentPost{ id about{ displayName } } } } } } }
` + nativeActivityFeedItem

const activityParentPostOnlyQuery = `query($space:UUID!){ spaceActivity(space:$space,first:15){ edges{ node{ id type
 parentPost{ id about{ displayName } parentPost{ id about{ displayName } } } } } } }`

type activityNamedPost struct {
	ID    uuid.UUID
	About struct{ DisplayName string }
	// ParentPost is the collection when this is a response.
	ParentPost *activityNamedPost
}

type activityParentPostNode struct {
	ID      uuid.UUID
	Subject *struct {
		ID            uuid.UUID
		DocumentAbout *struct{ DisplayName string }
		ParentPost    *activityNamedPost
	}
	ParentPost *activityNamedPost
}

// Activity.parentPost names the response post that holds a contribution's whiteboard or memo, and through its
// parentPost the collection, for rows written before the field existed, to an admin and to a member, inside
// the spaceActivity budget row.
func TestActivityNamesAContributionDocumentByItsPostsOverHTTP(t *testing.T) {
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	post := func(parent uuid.UUID, handle, name, columns, values string) (id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,published_at,published_by,`+columns+`)
		 SELECT create_entity_with_profile('post',$1,$2,$3,NULL,NULL,$4),now(),$4,`+values+` RETURNING id`, parent, handle, name, f.admin).Scan(&id))
		_, err := f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value) SELECT $1,'post','draft_filter',ROW('string',NULL,NULL,'published')::authz_scalar
		 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, id)
		require.NoError(t, err)
		return id
	}
	contribution := func(collection, response, docType, contributionType string) (responseID, document uuid.UUID) {
		board := post(f.space, "board-"+docType, collection, "content_kind,allowed_response_types,response_policy",
			`'text',ARRAY['`+contributionType+`'],'{"allowed_document_types":["`+docType+`"]}'`)
		responseID = post(board, "response-"+docType, response, "content_kind,response_policy", `'document','{}'`)
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
		 SELECT create_entity_with_profile('document',$1,NULL,'Own document name',p_created_by=>$2,p_doc_type=>$3),$3,'content' RETURNING id`,
			responseID, f.admin, docType).Scan(&document))
		return responseID, document
	}
	sketchPost, sketch := contribution("Ideas board", "Team sketch", "excalidraw", "whiteboard")
	_, notes := contribution("Notes", "Meeting notes", "richtext", "memo")
	framingPost := post(f.space, "framing-board", "Framing board", "content_kind", "'document'")
	var framing uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
	 SELECT create_entity_with_profile('document',$1,NULL,'Framing whiteboard',p_created_by=>$2,p_doc_type=>'excalidraw'),
	 'excalidraw','content' RETURNING id`, framingPost, f.admin).Scan(&framing))
	activity := func(kind string, subject uuid.UUID) (id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,visibility) VALUES($1,$2,$3,$4,$4,true) RETURNING id`,
			kind, f.admin, subject, f.space).Scan(&id))
		return id
	}
	documents := map[uuid.UUID]struct {
		subject           uuid.UUID
		response, callout string
	}{
		activity("whiteboard-created", sketch): {sketch, "Team sketch", "Ideas board"},
		activity("memo-created", notes):        {notes, "Meeting notes", "Notes"},
	}
	postCreated := activity("post-created", sketchPost)
	framingModified := activity("whiteboard-content-modified", framing)
	counted := activityTotalHandler(t, f)
	read := func(caller uuid.UUID, query string) map[uuid.UUID]activityParentPostNode {
		var page struct {
			Edges []struct{ Node activityParentPostNode }
		}
		require.NoError(t, json.Unmarshal(counted.call(caller, query, map[string]any{"space": f.space}).Data["spaceActivity"], &page))
		nodes := map[uuid.UUID]activityParentPostNode{}
		for _, edge := range page.Edges {
			nodes[edge.Node.ID] = edge.Node
		}
		return nodes
	}
	assertNames := func(t *testing.T, nodes map[uuid.UUID]activityParentPostNode, withSubject bool) {
		t.Helper()
		for id, want := range documents {
			node := nodes[id]
			require.NotNil(t, node.ParentPost, want.response)
			require.Equal(t, want.response, node.ParentPost.About.DisplayName)
			require.NotNil(t, node.ParentPost.ParentPost, want.callout)
			require.Equal(t, want.callout, node.ParentPost.ParentPost.About.DisplayName)
			if withSubject {
				require.Equal(t, want.subject, node.Subject.ID)
				require.Nil(t, node.Subject.DocumentAbout, "a content document answers no About")
			}
		}
		framed := nodes[framingModified]
		require.NotNil(t, framed.ParentPost)
		require.Equal(t, framingPost, framed.ParentPost.ID)
		require.Equal(t, "Framing board", framed.ParentPost.About.DisplayName)
		require.Nil(t, framed.ParentPost.ParentPost)
		if withSubject {
			require.NotNil(t, framed.Subject)
			require.Equal(t, framing, framed.Subject.ID)
		}
		node := nodes[postCreated]
		require.Nil(t, node.ParentPost, "a post subject has no Activity.parentPost")
		if withSubject {
			require.Equal(t, sketchPost, node.Subject.ID)
			require.Equal(t, "Ideas board", node.Subject.ParentPost.About.DisplayName)
		}
	}
	for name, caller := range map[string]uuid.UUID{"admin": f.admin, "member": f.member} {
		assertNames(t, read(caller, activityParentPostQuery), true)
		t.Logf("names answered to the %s", name)
	}

	t.Run("parentPost_without_subject", func(t *testing.T) {
		assertNames(t, read(f.member, activityParentPostOnlyQuery), false)
	})

	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for range cap(samples) {
		started := time.Now()
		timed := counted.call(f.admin, activityParentPostQuery, map[string]any{"space": f.space})
		samples = append(samples, testkit.BudgetSample{SQLQueries: timed.Extensions.SQLQueries, SQLControls: timed.Extensions.SQLControls, Elapsed: time.Since(started)})
	}
	t.Logf("client activity feed with parentPost sends=%d", samples[len(samples)-1].SQLQueries)
	testkit.AssertBudget(t, activityParentPostQuery, "the client's NativeActivityFeedItem with parentPost", samples)
}
