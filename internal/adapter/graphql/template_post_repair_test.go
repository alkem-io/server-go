package graphql_test

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/migrations"
)

func applyTemplatePostRepair(t *testing.T, f *createSpaceFixture) {
	t.Helper()
	names, err := fs.Glob(migrations.FS, "*_repair_template_post_data.up.sql")
	require.NoError(t, err)
	require.Len(t, names, 1)
	body, err := migrations.FS.ReadFile(names[0])
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), string(body))
	require.NoError(t, err)
}

func TestCreateSubspaceFromRepairedTaskBoardTemplate(t *testing.T) {
	f := newCaptureFixture(t)
	captured := f.capture(t, f.admin, map[string]any{"scope": f.space, "kind": "SPACE", "source": f.space})
	require.Empty(t, captured.Codes, captured.Messages)
	ctx := t.Context()
	var board, column, card uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,stage_id,content_kind,response_kind,sort_order)
 SELECT create_entity_with_profile('post',cs.owner_entity_id,NULL,'Example board',p_created_by=>$2),c.id,'task_board','text',-2
 FROM entity body JOIN choice_set cs ON cs.owner_entity_id=body.id JOIN choice c ON c.choice_set_id=cs.id
 WHERE body.parent_id=$1 AND body.entity_type='space' ORDER BY c.sort_order LIMIT 1 RETURNING id`, captured.ID, f.admin).Scan(&board))
	require.NoError(t, f.pool.QueryRow(ctx, `WITH columns AS (
 INSERT INTO choice_set(owner_entity_id,attribute_type_id,name)
 SELECT $1,id,'default' FROM attribute_type WHERE namespace='core' AND name='stage' RETURNING id)
 INSERT INTO choice(choice_set_id,value,created_by) SELECT id,'To do',$2 FROM columns RETURNING id`, board, f.admin).Scan(&column))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,stage_id,content_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'Example card',p_created_by=>$2),$3,'text') RETURNING id`, board, f.admin, column).Scan(&card))
	core, observed := observer.New(zap.ErrorLevel)
	handler := f.handler
	f.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(app.WithRequestLogger(r.Context(), zap.New(core))))
	})
	input := map[string]any{"parent": f.space.String(), "template": captured.ID.String(), "blueprint": blueprint("A new subspace", nil)}
	refusal := f.refused(t, f.admin, input, "VALIDATION")
	require.Equal(t, "invalid", refusal.Errors[0].Message)
	entries := observed.FilterMessage("graphql request failed").All()
	require.Len(t, entries, 1)
	require.Equal(t, "copying space body post: response kind does not match the fixed kind for the post framing", entries[0].ContextMap()["error"])

	applyTemplatePostRepair(t, f.createSpaceFixture)
	result := f.create(t, f.admin, input)
	require.Empty(t, result.Errors)
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM post p JOIN entity e ON e.id=p.id
 WHERE e.parent_id=$1 AND p.content_kind='task_board' AND p.response_kind='task'`, result.Data.CreateSpace.Node.ID))
	// The migration repaired the template's own card. A copy carries the board and starts with no cards.
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM post WHERE id=$1 AND stage_id=$2 AND content_kind='task'`, card, column))
	require.Zero(t, f.count(t, `SELECT count(*) FROM post p JOIN entity e ON e.id=p.id JOIN entity b ON b.id=e.parent_id WHERE b.parent_id=$1`,
		result.Data.CreateSpace.Node.ID))
}

func TestCreateSpaceSkipsInadmissibleWhiteboardDefault(t *testing.T) {
	f := newCaptureFixture(t)
	captured := f.capture(t, f.admin, map[string]any{"scope": f.space, "kind": "SPACE", "source": f.space})
	require.Empty(t, captured.Codes, captured.Messages)
	office, _, _ := f.bodyDocument(t, captured.ID, "Memo")
	ctx := t.Context()
	var post uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT parent_id FROM entity WHERE id=$1`, office).Scan(&post))
	stale := f.document(t, post, "Stray starting board", "excalidraw", "response_default")
	file := f.content(t, stale, "stray.yjs", "application/octet-stream", []byte("unused default"))

	f.planned(t, f.account, 1, 1)
	_, err := f.pool.Exec(ctx, `INSERT INTO plan_entitlement(plan_id,entitlement,quantity)
 VALUES($1,'space-flag-office-documents',1) ON CONFLICT DO NOTHING`, f.plusPlan)
	require.NoError(t, err)
	input := map[string]any{"account": f.account.String(), "plan": f.plusPlan.String(), "template": captured.ID.String(), "blueprint": blueprint("A new space", nil)}
	result := f.create(t, f.admin, input)
	require.Empty(t, result.Errors)
	f.bodyDocument(t, result.Data.CreateSpace.Node.ID, "Board")
	f.bodyDocument(t, result.Data.CreateSpace.Node.ID, "Memo")
	require.Zero(t, f.count(t, `SELECT count(*) FROM entity_subtree($1) e JOIN document d USING(id)
 WHERE d.role='response_default' AND d.doc_type='excalidraw'`, result.Data.CreateSpace.Node.ID))
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM document d JOIN file f ON f.id=d.content_file_id
 WHERE d.id=$1 AND f.id=$2 AND f.owner_entity_id=d.id`, stale, file))
}

func TestSpaceTemplateCopiesFormOpen(t *testing.T) {
	f := newCaptureFixture(t)
	var stage uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT c.id FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id WHERE cs.owner_entity_id=$1 ORDER BY c.sort_order LIMIT 1`, f.space).Scan(&stage))
	const create = `mutation($input: CreatePostInput!){createPost(input:$input){node{id}}}`
	createPost := func(parent uuid.UUID, body json.RawMessage) uuid.UUID {
		var blueprint map[string]any
		require.NoError(t, json.Unmarshal(body, &blueprint))
		for _, name := range []string{"choiceSets", "labels", "references", "links", "defaults", "files"} {
			blueprint[name] = []any{}
		}
		for _, name := range []string{"assets", "artifacts"} {
			blueprint[name] = map[string]any{}
		}
		blueprint["bindings"] = map[string]any{"assets": map[string]any{}, "documents": map[string]any{}}
		input := map[string]any{"parent": parent, "blueprint": blueprint, "publish": true, "notify": false}
		if parent == f.space {
			input["stage"] = stage
		}
		answer := f.graphql(t, create, map[string]any{"input": input})
		var result struct {
			CreatePost struct{ Node struct{ ID uuid.UUID } }
		}
		require.NoError(t, json.Unmarshal(answer.Data, &result))
		return result.CreatePost.Node.ID
	}
	form := createPost(f.space, json.RawMessage(`{"v":1,"root":"p","nodes":[{"key":"p","type":"post","parent":null,
 "profile":{"display_name":"Example form"},"attributes":[],"data":{"content_kind":"form","settings":{},"response_policy":{"read":"all","who":"members","accept_new":true},
 "response_defaults":{"title":"Feedback","questions":[{"id":"018f6302-6529-7cd0-b915-20f4d0d4b28d","prompt":"How was it?","type":"short_text","required":true}]}}}]}`))
	submit := func(form uuid.UUID) {
		var question uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (response_defaults#>>'{questions,0,id}')::uuid FROM post WHERE id=$1`, form).
			Scan(&question))
		answer := json.RawMessage(fmt.Appendf(nil, `{"v":1,"root":"p","nodes":[{"key":"p","type":"post","parent":null,
 "data":{"content_kind":"form_response","settings":{},"response_policy":{},"acknowledged_visibility":"members"},
 "attributes":[{"type":"core.form_answers","value":[{"questionID":%q,"text":"Example answer"}]}]}]}`, question))
		require.NotEqual(t, uuid.Nil, createPost(form, answer))
	}
	submit(form)
	closeForm := func(id uuid.UUID) {
		_, err := f.pool.Exec(t.Context(), `UPDATE post SET response_policy=jsonb_set(response_policy,'{accept_new}','false') WHERE id=$1`, id)
		require.NoError(t, err)
	}
	closeForm(form)
	template := f.capture(t, f.admin, map[string]any{"scope": f.space, "kind": "SPACE", "source": f.space})
	require.Empty(t, template.Codes, template.Messages)
	checkOpen := func(root uuid.UUID) (id uuid.UUID) {
		var open, sameQuestions bool
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT p.id,p.response_policy->'accept_new'='true',
 p.response_defaults #- '{questions,0,id}'=(SELECT response_defaults #- '{questions,0,id}' FROM post WHERE id=$2)
 FROM post p JOIN entity e ON e.id=p.id JOIN entity owner ON owner.id=e.parent_id
 WHERE (owner.id=$1 OR owner.parent_id=$1) AND p.content_kind='form'`, root, form).Scan(&id, &open, &sameQuestions))
		require.True(t, open)
		require.True(t, sameQuestions)
		require.Zero(t, f.count(t, `SELECT count(*) FROM entity e JOIN post p ON p.id=e.id WHERE e.parent_id=$1`, id))
		return id
	}
	// Previously saved templates may already contain a closed form, and a form description longer than today's cap.
	saved := checkOpen(template.ID)
	closeForm(saved)
	long := strings.Repeat("d", 2100)
	_, err := f.pool.Exec(t.Context(), `UPDATE post SET response_defaults=jsonb_set(response_defaults,'{description}',to_jsonb($2::text)) WHERE id=$1`, saved, long)
	require.NoError(t, err)
	instance := f.create(t, f.admin, map[string]any{"parent": f.space.String(), "template": template.ID.String(), "blueprint": blueprint("A new subspace", nil)})
	require.Empty(t, instance.Errors)
	var copiedForm uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT p.id FROM post p JOIN entity e ON e.id=p.id JOIN entity owner ON owner.id=e.parent_id
 WHERE (owner.id=$1 OR owner.parent_id=$1) AND p.content_kind='form' AND p.response_defaults->>'description'=$2`, instance.Data.CreateSpace.Node.ID, long).Scan(&copiedForm))
	submit(copiedForm)
	require.Equal(t, 1, f.count(t, `SELECT count(*) FROM post p JOIN entity e ON e.parent_id=p.id JOIN post r ON r.id=e.id
 WHERE p.id=$1 AND p.response_policy->'accept_new'='false' AND r.content_kind='form_response'`, form))
}
