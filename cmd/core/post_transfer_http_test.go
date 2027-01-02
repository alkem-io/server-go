package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

const transferPost = `mutation($id:UUID!,$space:UUID!){movePost(id:$id,parent:$space){post{id} to{id}}}`

func TestTaskCreationAppearsInSpaceActivityOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	board, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("task_board", "Tasks", map[string]any{}, nil))
	require.Empty(t, codes)
	task, codes := postControlsCreate(t, f, f.member, board, postControlsBlueprint("task", "Prepare meeting", map[string]any{}, nil))
	require.Empty(t, codes)
	var fact app.OutboxMessage
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id,kind,aggregate_id,payload,created_at,redelivery FROM outbox
 WHERE aggregate_id=$1 AND kind='post.response.created.v1'`, task).Scan(&fact.ID, &fact.Kind, &fact.AggregateID, &fact.Payload, &fact.CreatedAt, &fact.Redelivery))
	worker := app.WithActor(t.Context(), app.ActorContext{Requester: f.coreActor, Effective: f.coreActor})
	outcome, err := f.store.MaterializeActivity(worker, fact)
	require.NoError(t, err)
	require.Equal(t, "applied", outcome)
	const feed = `query($space:UUID!){spaceActivity(space:$space,types:["post-created"]){edges{node{type subject{id}}}}}`
	var data map[string]any
	require.Empty(t, f.call(t, f.admin, feed, map[string]any{"space": f.space}, &data))
	encoded, err := json.Marshal(data)
	require.NoError(t, err)
	require.JSONEq(t, `{"spaceActivity":{"edges":[{"node":{"type":"post-created","subject":{"id":"`+task.String()+`"}}}]}}`, string(encoded))
}

func TestCorePendingCalloutActivityFollowsTransferOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	postControlsStage(t, f)
	newSpace := func(parent uuid.UUID, name string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,NULL,$2,
 '{"allow_subspaces":true,"allow_callouts":true,"parent_rights_policy":"closed","visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$3 AND entity_type='account' AND $1=platform_id()),$3)`, parent, name, f.admin).Scan(&id))
		return id
	}
	root := newSpace(entity.PlatformID, "Other activity root")
	destination := newSpace(root, "Activity destination")
	dest := *f
	dest.space = destination
	postControlsStage(t, &dest)
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'resource-admin'),($1,platform_id(),'users-admin')`, f.admin)
	require.NoError(t, err)

	callout, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", "Pending callout", map[string]any{
		"response_kind": "text", "response_policy": map[string]any{"who": "members", "accept_new": true},
	}, nil))
	require.Empty(t, codes)
	response, codes := postControlsCreate(t, f, f.member, callout,
		postControlsBlueprint("text", "Pending contribution", map[string]any{}, nil))
	require.Empty(t, codes)
	_, room := postParentAndRoom(t, f, response)
	external := uuid.New()
	_, err = f.pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
 VALUES($1,'kratos',$2::uuid::text,'bound',now())`, f.admin, external)
	require.NoError(t, err)
	stack := newMatrixMediaStack(t, f.pool, matrixMediaStackPrincipals{
		"uploader": {Subject: external, RequesterID: f.admin, EffectiveID: f.admin, DeviceID: "PENDING-ACTIVITY"},
	})
	stack.send(t, room, "pending-comment", []byte(`{"msgtype":"m.text","body":"A pending comment"}`), http.StatusOK)

	type pendingActivity struct {
		event              app.OutboxMessage
		id, actor, subject uuid.UUID
		occurred           time.Time
		activityKind       string
	}
	pending := make([]pendingActivity, 0, 3)
	for _, source := range []struct {
		aggregate uuid.UUID
		kind      string
	}{{callout, "post.published.v1"}, {response, "post.response.created.v1"}, {room, "activity.post.comment.v1"}} {
		var p pendingActivity
		var scope, sourceRoot uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT o.id,o.kind,o.aggregate_id,o.payload,o.created_at,o.redelivery,
 p.id,p.created_at,p.type,p.actor_id,p.subject_id,p.scope_id,p.root_id
 FROM outbox o CROSS JOIN LATERAL activity_projection(o.kind,o.payload,o.id) p
 WHERE o.kind=$1 AND o.aggregate_id=$2`, source.kind, source.aggregate).Scan(&p.event.ID, &p.event.Kind, &p.event.AggregateID,
			&p.event.Payload, &p.event.CreatedAt, &p.event.Redelivery, &p.id, &p.occurred, &p.activityKind, &p.actor, &p.subject, &scope, &sourceRoot))
		require.Equal(t, f.space, scope)
		require.Equal(t, f.space, sourceRoot)
		pending = append(pending, p)
	}

	var data map[string]any
	require.Empty(t, f.call(t, f.admin, transferPost, map[string]any{"id": callout, "space": destination}, &data))
	worker := app.WithActor(ctx, app.ActorContext{Requester: f.coreActor, Effective: f.coreActor})
	want := make([]uuid.UUID, 0, len(pending))
	for _, p := range pending {
		outcome, err := f.store.MaterializeActivity(worker, p.event)
		require.NoError(t, err)
		require.Equal(t, "applied", outcome)
		outcome, err = f.store.MaterializeActivity(worker, p.event)
		require.NoError(t, err)
		require.Equal(t, "duplicate", outcome)
		var scope, projectedRoot, actor, subject uuid.UUID
		var activityKind string
		var projectedPayload, retainedPayload json.RawMessage
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT a.scope_id,a.root_id,a.actor_id,a.subject_id,a.type,a.payload,o.payload
 FROM activity a CROSS JOIN outbox o WHERE a.id=$1 AND a.created_at=$2 AND o.id=$3`, p.id, p.occurred, p.event.ID).Scan(
			&scope, &projectedRoot, &actor, &subject, &activityKind, &projectedPayload, &retainedPayload))
		require.Equal(t, destination, scope)
		require.Equal(t, root, projectedRoot)
		require.Equal(t, p.actor, actor)
		require.Equal(t, p.subject, subject)
		require.Equal(t, p.activityKind, activityKind)
		require.JSONEq(t, string(p.event.Payload), string(projectedPayload))
		require.JSONEq(t, string(p.event.Payload), string(retainedPayload))
		want = append(want, p.id)
	}
	feed := func(space uuid.UUID) []uuid.UUID {
		t.Helper()
		var result struct {
			Activity struct {
				Edges []struct{ Node struct{ ID uuid.UUID } }
			}
		}
		require.Empty(t, f.call(t, f.admin, `query($space:UUID!){activity(space:$space){edges{node{id}}}}`,
			map[string]any{"space": space}, &result))
		ids := make([]uuid.UUID, 0, len(result.Activity.Edges))
		for _, edge := range result.Activity.Edges {
			ids = append(ids, edge.Node.ID)
		}
		return ids
	}
	require.Empty(t, feed(f.space))
	require.ElementsMatch(t, want, feed(destination))
}

func TestCoreCrossSpacePostTransferOverHTTP(t *testing.T) {
	// Serial: asserts a latency budget.
	unsetDocumentOpen(t)
	faults := &fileFaults{}
	f := documentFixtureWithSQLStats(t, true, faults)
	ctx := t.Context()
	sourceStage := postControlsStage(t, f)
	var destination uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Transfer target',
 '{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,
 "parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM account WHERE id=(SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account')),$1)`, f.admin).Scan(&destination))
	dest := *f
	dest.space = destination
	stage := postControlsStage(t, &dest)
	post, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", "Transfer me", map[string]any{
		"response_kind": "text", "response_policy": map[string]any{"who": "members", "accept_new": true},
	}, nil))
	require.Empty(t, codes)
	_, room := postParentAndRoom(t, f, post)
	response, codes := postControlsCreate(t, f, f.member, post, postControlsBlueprint("text", "Contribution", map[string]any{}, nil))
	require.Empty(t, codes)

	assertParent := func(t *testing.T, id, want uuid.UUID) {
		t.Helper()
		var parent uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT parent_id FROM entity WHERE id=$1`, id).Scan(&parent))
		require.Equal(t, want, parent)
	}
	refuse := func(t *testing.T, id, wantParent uuid.UUID, code string) {
		t.Helper()
		var data map[string]any
		require.Equal(t, []string{code}, f.call(t, f.admin, transferPost, map[string]any{"id": id, "space": destination}, &data))
		assertParent(t, id, wantParent)
	}
	t.Run("stage only skips parent write", func(t *testing.T) {
		var nextStage uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO choice(choice_set_id,value,sort_order,created_by)
 SELECT choice_set_id,'Another phase',1,$2 FROM choice WHERE id=$1 RETURNING id`, sourceStage, f.admin).Scan(&nextStage))
		faults.fail.Store(new("MovePostParent"))
		defer faults.fail.Store(nil)
		const stageMove = `mutation($id:UUID!,$stage:UUID!){movePost(id:$id,stage:$stage){post{id} from{id name} to{id name}}}`
		for _, move := range []struct {
			name  string
			stage uuid.UUID
		}{{"same-parent", sourceStage}, {"cross-stage", nextStage}} {
			var answer struct {
				Data struct {
					MovePost struct {
						Post     struct{ ID uuid.UUID }
						From, To struct {
							ID   uuid.UUID
							Name string
						}
					}
				}
				Errors     []json.RawMessage
				Extensions struct{ SQLQueries int }
			}
			response := f.graphql(t, ctx, f.admin, stageMove, map[string]any{"id": post, "stage": move.stage})
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer), response.Body.String())
			require.Empty(t, answer.Errors, response.Body.String())
			require.Equal(t, post, answer.Data.MovePost.Post.ID)
			require.Equal(t, sourceStage, answer.Data.MovePost.From.ID)
			require.Equal(t, "Fixture phase", answer.Data.MovePost.From.Name)
			require.Equal(t, move.stage, answer.Data.MovePost.To.ID)
			require.NotEmpty(t, answer.Data.MovePost.To.Name)
			assertParent(t, post, f.space)
			t.Logf("transfer %s sends=%d", move.name, answer.Extensions.SQLQueries)
		}
	})
	refuse(t, post, f.space, "FORBIDDEN") // space admin may already move and create locally
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'resource-admin'),($1,platform_id(),'users-admin')`, f.admin)
	require.NoError(t, err)
	for _, privilege := range []string{"TRANSFER_RESOURCE_OFFER", "TRANSFER_RESOURCE_ACCEPT"} {
		t.Run(privilege, func(t *testing.T) {
			var id int64
			require.NoError(t, f.pool.QueryRow(ctx, `UPDATE grant_rule SET privilege='READ_META'
 WHERE target_type='platform' AND privilege=$1 RETURNING id`, privilege).Scan(&id))
			f.serving.Reset()
			t.Cleanup(func() {
				_, err := f.pool.Exec(ctx, `UPDATE grant_rule SET privilege=$1 WHERE id=$2`, privilege, id)
				require.NoError(t, err)
				f.serving.Reset()
			})
			refuse(t, post, f.space, "FORBIDDEN")
		})
	}
	refuse(t, response, post, "VALIDATION")
	var form uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 SELECT create_entity_with_profile('post',$1,NULL,'Form transfer',NULL,NULL,$2),'form' RETURNING id`, f.space, f.admin).Scan(&form))
	formRequest := f.graphql(t, ctx, f.admin, transferPost, map[string]any{"id": form, "space": destination})
	require.Contains(t, formRequest.Body.String(), "FORM_TRANSFER_NOT_ALLOWED")
	assertParent(t, form, f.space)
	t.Run("form board cannot transfer with or without answers", func(t *testing.T) {
		question := uuid.New()
		board, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("task_board", "Private board", map[string]any{
			"board_framing": "form",
			"response_defaults": map[string]any{"questions": []any{map[string]any{
				"id": question, "prompt": "Synthetic question", "type": "short_text", "required": true,
			}}},
			"response_policy": map[string]any{"read": "admins", "who": "members", "accept_new": true},
		}, nil))
		require.Empty(t, codes)
		refuseBoard := func() {
			t.Helper()
			result := f.graphql(t, ctx, f.admin, transferPost, map[string]any{"id": board, "space": destination})
			require.Contains(t, result.Body.String(), "FORM_TRANSFER_NOT_ALLOWED")
			assertParent(t, board, f.space)
		}
		refuseBoard()

		answer := postControlsBlueprint("form_response", "", map[string]any{"acknowledged_visibility": "admins"}, nil)
		node := answer["nodes"].([]any)[0].(map[string]any)
		delete(node, "profile")
		node["attributes"] = []any{map[string]any{"type": "core.form_answers",
			"value": []any{map[string]any{"questionID": question, "text": "Synthetic answer"}}}}
		response, codes := postControlsCreate(t, f, f.member, board, answer)
		require.Empty(t, codes)
		refuseBoard()
		assertParent(t, response, board)
	})
	refuse(t, f.officePost, f.space, "OFFICE_DOCUMENTS_NOT_ALLOWED")
	officeResponses := seedDocumentPost(t, f, f.space, `{"allowed_document_types":["office_text"]}`)
	refuse(t, officeResponses, f.space, "OFFICE_DOCUMENTS_NOT_ALLOWED")

	// Materialized publication, contribution and comment entries keep their occurrence data.
	var activityIDs []uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `WITH inserted AS (
 INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id,payload)
 VALUES ('callout-post-created',$1,$2,$5,$5,'{"fixture":"publication"}'),
 ('callout-post-created',$1,$3,$5,$5,'{"fixture":"contribution"}'),
 ('callout-discussion-comment',$1,$4,$5,$5,'{"fixture":"comment"}') RETURNING id
) SELECT array_agg(id) FROM inserted`, f.admin, post, response, room, f.space).Scan(&activityIDs))
	type activityRow struct {
		ID, ActorID, SubjectID uuid.UUID
		Type                   string
		Payload                json.RawMessage
		CreatedAt              time.Time
	}
	feed := func(space uuid.UUID) map[uuid.UUID]activityRow {
		t.Helper()
		var data struct {
			Activity struct {
				Edges []struct {
					Node struct {
						ID             uuid.UUID
						Type           string
						CreatedAt      time.Time
						Payload        json.RawMessage
						Actor, Subject *struct{ ID uuid.UUID }
					}
				}
			}
		}
		require.Empty(t, f.call(t, f.admin, `query($space:UUID!){activity(space:$space,mine:true){edges{node{id type createdAt payload actor{id} subject{id}}}}}`,
			map[string]any{"space": space}, &data))
		rows := map[uuid.UUID]activityRow{}
		for _, edge := range data.Activity.Edges {
			node := edge.Node
			if node.Actor != nil && node.Subject != nil {
				rows[node.ID] = activityRow{node.ID, node.Actor.ID, node.Subject.ID, node.Type, node.Payload, node.CreatedAt}
			}
		}
		return rows
	}
	before := feed(f.space)
	for _, id := range activityIDs {
		require.Contains(t, before, id)
		require.NotContains(t, feed(destination), id)
	}
	move := func(id, target uuid.UUID) (testkit.BudgetSample, uuid.UUID) {
		t.Helper()
		start := time.Now()
		r := f.graphql(t, ctx, f.admin, transferPost, map[string]any{"id": id, "space": target})
		var answer struct {
			Data struct {
				MovePost struct{ Post, To struct{ ID uuid.UUID } }
			}
			Errors     []json.RawMessage
			Extensions struct{ SQLQueries, SQLControls int }
		}
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), &answer), r.Body.String())
		require.Empty(t, answer.Errors, r.Body.String())
		require.Equal(t, id, answer.Data.MovePost.Post.ID)
		return testkit.BudgetSample{SQLQueries: answer.Extensions.SQLQueries, SQLControls: answer.Extensions.SQLControls, Elapsed: time.Since(start)}, answer.Data.MovePost.To.ID
	}
	faults.fail.Store(new("RescopeMovedPostActivity"))
	var ignored map[string]any
	require.NotEmpty(t, f.call(t, f.admin, transferPost, map[string]any{"id": post, "space": destination}, &ignored))
	faults.fail.Store(nil)
	assertParent(t, post, f.space)
	require.Equal(t, before, feed(f.space))
	_, gotStage := move(post, destination)
	require.Equal(t, stage, gotStage)
	assertParent(t, post, destination)
	assertParent(t, response, post)
	assertParent(t, room, post)
	from, into := feed(f.space), feed(destination)
	for _, id := range activityIDs {
		require.NotContains(t, from, id)
		require.Equal(t, before[id], into[id])
	}
	var moved int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM activity WHERE id=ANY($1) AND scope_id=$2 AND root_id=$2`, activityIDs, destination).Scan(&moved))
	require.Equal(t, len(activityIDs), moved)

	officeFlag(t, &dest)
	move(f.officePost, destination)
	assertParent(t, f.officePost, destination)

	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for i := 0; i < cap(samples); i++ {
		target := f.space
		if i%2 == 1 {
			target = destination
		}
		sample, _ := move(post, target)
		samples = append(samples, sample)
	}
	t.Logf("transfer success sql=%d controls=%d", samples[0].SQLQueries, samples[0].SQLControls)
	testkit.AssertBudget(t, transferPost, "cross-space post transfer", samples)

	// Isolate each visibility operand so inherited READ cannot mask a missing check.
	assertParent(t, post, f.space)
	_, err = f.pool.Exec(ctx, `DELETE FROM grant_rule WHERE privilege='READ'; DELETE FROM implication WHERE output='READ'`)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO criterion(id,subject_match,mode,resource,view) VALUES(500000,'identity','exact',$1,'direct')`, f.admin)
	require.NoError(t, err)
	for i, target := range []uuid.UUID{post, f.space, destination, entity.PlatformID} {
		_, err = f.pool.Exec(ctx, `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade) VALUES($1,$2,500000,'READ',false)`, 500000+i, target)
		require.NoError(t, err)
	}
	for i, denied := range []struct{ name, code string }{
		{"post READ", "NOT_FOUND"}, {"source READ", "FORBIDDEN"}, {"destination READ", "NOT_FOUND"},
	} {
		t.Run(denied.name, func(t *testing.T) {
			_, err := f.pool.Exec(ctx, `UPDATE grant_rule SET privilege='READ_META' WHERE id=$1`, 500000+i)
			require.NoError(t, err)
			f.serving.Reset()
			refuse(t, post, f.space, denied.code)
			if i == 0 {
				var data map[string]any
				for _, source := range []uuid.UUID{post, uuid.New()} {
					args := map[string]any{"id": source, "space": entity.PlatformID}
					require.Equal(t, []string{"NOT_FOUND"}, f.call(t, f.admin, transferPost, args, &data))
				}
			}
			_, err = f.pool.Exec(ctx, `UPDATE grant_rule SET privilege='READ' WHERE id=$1`, 500000+i)
			require.NoError(t, err)
			f.serving.Reset()
		})
	}
	_, err = f.pool.Exec(ctx, `DELETE FROM grant_rule WHERE privilege IN ('MOVE','CREATE','CREATE_CALLOUT');
 DELETE FROM implication WHERE output IN ('MOVE','CREATE','CREATE_CALLOUT')`)
	require.NoError(t, err)
	f.serving.Reset()
	move(post, destination)
	assertParent(t, post, destination)
}

func TestCoreCrossSpaceTransferReturnsMaskedPostAfterMove(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	postControlsStage(t, f)
	var destination uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Closed destination',
 '{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,
 "parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM account WHERE id=(SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account')),$1)`, f.outsider).Scan(&destination))
	dest := *f
	dest.space = destination
	stage := postControlsStage(t, &dest)
	post, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", "Draft by another author", map[string]any{}, nil))
	require.Empty(t, codes)
	_, err := f.pool.Exec(ctx, `UPDATE entity SET created_by=$1 WHERE id=$2`, f.member, post)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES($1,'post','draft_filter',ROW('string',NULL,NULL,'draft')::authz_scalar)
 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=excluded.value`, post)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'resource-admin')`, f.admin)
	require.NoError(t, err)

	var direct struct{ Post *struct{ ID uuid.UUID } }
	lookup := `query($id:UUID!){post(id:$id){id}}`
	args := map[string]any{"id": post, "space": destination}
	require.Empty(t, f.call(t, f.admin, lookup, args, &direct))
	require.NotNil(t, direct.Post)
	var result struct {
		MovePost *struct{ Post, To *struct{ ID uuid.UUID } }
	}
	require.Empty(t, f.call(t, f.admin, transferPost, args, &result))
	require.NotNil(t, result.MovePost)
	require.NotNil(t, result.MovePost.To)
	require.Equal(t, stage, result.MovePost.To.ID)
	require.Nil(t, result.MovePost.Post)
	require.Empty(t, f.call(t, f.admin, lookup, args, &direct))
	require.Nil(t, direct.Post)
	var parent uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT parent_id FROM entity WHERE id=$1`, post).Scan(&parent))
	require.Equal(t, destination, parent)
}

// A transfer that names no phase keeps the destination's phase of the same name, compared case-insensitively, else the
// destination's first phase (legacy classification.service.ts:198-224).
func TestCoreCrossSpaceTransferKeepsTheSameNamedPhaseOverHTTP(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	postControlsStage(t, f)
	var destination uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Phase destination',
 '{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,
 "parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}',
 (SELECT id FROM account WHERE id=(SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account')),$1)`, f.admin).Scan(&destination))
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'resource-admin')`, f.admin)
	require.NoError(t, err)
	dest := *f
	dest.space = destination
	first := postControlsStage(t, &dest)
	t.Run("prospective whiteboard uses the declared Yjs entitlement", func(t *testing.T) {
		id, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", "Future whiteboard", map[string]any{
			"allowed_response_types": []string{"whiteboard"},
		}, nil))
		require.Empty(t, codes)
		var hasDocument, hasSubtypePolicy bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT
 EXISTS(SELECT FROM entity e JOIN document d USING(id) WHERE e.parent_id=p.id),
 p.response_policy ? 'allowed_document_types'
 FROM post p WHERE p.id=$1`, id).Scan(&hasDocument, &hasSubtypePolicy))
		require.False(t, hasDocument)
		require.False(t, hasSubtypePolicy)

		// The production registry currently sets this entitlement only for WOPI.
		var original json.RawMessage
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT options FROM entity_type_config WHERE entity_type='document'`).Scan(&original))
		restore := func() {
			_, err := f.pool.Exec(ctx, `UPDATE entity_type_config SET options=$1 WHERE entity_type='document'`, original)
			require.NoError(t, err)
		}
		t.Cleanup(restore)
		_, err := f.pool.Exec(ctx, `UPDATE entity_type_config SET options=jsonb_set(options,
 '{introduction_entitlement_by_engine,yjs}',to_jsonb('space-flag-office-documents'::text))
 WHERE entity_type='document'`)
		require.NoError(t, err)
		var result map[string]any
		args := map[string]any{"id": id, "space": destination}
		require.Equal(t, []string{"OFFICE_DOCUMENTS_NOT_ALLOWED"}, f.call(t, f.admin, transferPost, args, &result))
		parent, _ := postParentAndRoom(t, f, id)
		require.Equal(t, f.space, parent)

		restore()
		require.Empty(t, f.call(t, f.admin, transferPost, args, &result))
		parent, _ = postParentAndRoom(t, f, id)
		require.Equal(t, destination, parent)
	})

	phase := func(space uuid.UUID, name string) (id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO choice(choice_set_id,value,sort_order,created_by)
SELECT cs.id,$2,5,$3 FROM choice_set cs JOIN attribute_type a ON a.id=cs.attribute_type_id
WHERE cs.owner_entity_id=$1 AND a.namespace='core' AND a.name='stage' RETURNING id`, space, name, f.admin).Scan(&id))
		return id
	}
	matching, current := phase(destination, "MATCHING PHASE"), phase(destination, "Current phase")
	unmatched := phase(f.space, "Source only phase")
	// Without a phase of the same name the post takes the destination's current phase, the first one without a current
	// phase (legacy classification.service.ts:217-221).
	// A current phase outside the destination's own phases (the column ties it to no set) is passed over for the first.
	for i, c := range []struct{ from, want, current uuid.UUID }{{phase(f.space, "Matching phase"), matching, uuid.Nil},
		{unmatched, first, uuid.Nil}, {unmatched, current, current}, {unmatched, first, unmatched}} {
		if c.current != uuid.Nil {
			_, err := f.pool.Exec(ctx, `UPDATE space SET current_stage_id=$2 WHERE id=$1`, destination, c.current)
			require.NoError(t, err)
		}
		post, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text",
			[]string{"Matching traveller", "Unmatched traveller", "Current traveller", "Foreign current traveller"}[i], map[string]any{}, nil))
		require.Empty(t, codes)
		var placed map[string]any
		require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!,$stage:UUID!){movePost(id:$id,stage:$stage){post{id}}}`,
			map[string]any{"id": post, "stage": c.from}, &placed))
		var moved struct {
			MovePost struct{ To struct{ ID uuid.UUID } }
		}
		require.Empty(t, f.call(t, f.admin, transferPost, map[string]any{"id": post, "space": destination}, &moved))
		require.Equal(t, c.want, moved.MovePost.To.ID)
	}
}
