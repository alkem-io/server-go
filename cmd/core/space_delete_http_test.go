package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

// TestSpaceDeletionOverHTTP deletes spaces through GraphQL and checks what moves, what is cleared and what stays.
func TestSpaceDeletionOverHTTP(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	t.Setenv("ELASTICSEARCH_URL", "")
	faults := &fileFaults{}
	f := documentFixtureWithSQLStats(t, true, faults)
	ctx := t.Context()
	var contentHash []byte
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT content_hash FROM file WHERE id=$1`, f.content).Scan(&contentHash))
	var sharedFile uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO file(bucket_id,owner_entity_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 SELECT entity_bucket($2),$2,content_hash,mime,size,name,content_metadata,created_by,attachment_state FROM file WHERE id=$1 RETURNING id`,
		f.content, f.publicBoard).Scan(&sharedFile))
	const mutation = `mutation($id:UUID!,$withParent:Boolean!){deleteSpace(id:$id){deletedId parent @include(if:$withParent){id}}}`
	const preview = `query($id:UUID!){deletePreflight(id:$id){allowed blockers{kind count}}}`
	const createChild = `SELECT create_space_graph($1,NULL,'Retirement fixture',
 '{"allow_subspaces":true,"allow_callouts":true,"parent_rights_policy":"inherit"}',NULL,$2)`
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := f.pool.Exec(ctx, statement, args...)
		require.NoError(t, err)
	}
	var l1, l2, room, request uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, createChild, f.space, f.admin).Scan(&l1))
	require.NoError(t, f.pool.QueryRow(ctx, createChild, l1, f.admin).Scan(&l2))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO room(id,kind,state)
 VALUES(create_entity_with_profile('room',$1,NULL,'Retirement updates',p_created_by=>$2),'updates','provisioned') RETURNING id`,
		f.space, f.admin).Scan(&room))
	require.NoError(t, f.pool.QueryRow(ctx, `WITH e AS (
 INSERT INTO entity(entity_type,parent_id,created_by) VALUES ('membership_request',$1,$2) RETURNING id
 ), offer AS (
 INSERT INTO membership_request(id,kind,state,machine,token_hash,expires_at)
 SELECT id,'membership_offer','open',(public.authz_lifecycle_binding('membership_request','membership_offer','state')).machine_kind,
 sha256(gen_random_bytes(32)),now()+interval '30 days' FROM e RETURNING id
 ) INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT id,'membership_request','lifecycle_state',ROW('string',NULL,NULL,'open')::public.authz_scalar FROM offer RETURNING entity_id`,
		f.space, f.admin).Scan(&request))
	exec(`WITH plan AS (INSERT INTO license_plan(name,scope) VALUES('Space retirement fixture','space') RETURNING id)
 INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$1 FROM plan`, f.space)
	roomReader, roomSubject := convOtherActor(t, f.pool, "retirement-room-reader", "Retirement room reader")
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, roomReader, f.space)
	stack := newMatrixMediaStack(t, f.pool, matrixMediaStackPrincipals{
		"retirement": {Subject: roomSubject, RequesterID: roomReader, EffectiveID: roomReader, DeviceID: "RETIREMENT"},
	})
	matrixRoom := "/_matrix/client/v3/rooms/" + url.PathEscape(stack.ids.Room(room)) + "/messages?dir=b"
	stack.call(t, stack.core, http.MethodGet, matrixRoom, "retirement", "", nil, http.StatusOK)

	type deleteAnswer struct {
		Data struct {
			DeleteSpace struct {
				DeletedID uuid.UUID
				Parent    *struct{ ID uuid.UUID }
			}
		}
		Errors []struct {
			Extensions struct{ Code string }
		}
		Extensions struct{ SQLQueries *int }
		wall       time.Duration
	}
	deleteSpace := func(actor, space uuid.UUID, withParent bool) deleteAnswer {
		t.Helper()
		begin := time.Now()
		reply := f.graphql(t, ctx, actor, mutation, map[string]any{"id": space, "withParent": withParent})
		wall := time.Since(begin)
		var result deleteAnswer
		require.NoError(t, json.Unmarshal(reply.Body.Bytes(), &result), reply.Body.String())
		result.wall = wall
		return result
	}
	refused := func(actor, space uuid.UUID, code string) {
		t.Helper()
		result := deleteSpace(actor, space, false)
		require.Len(t, result.Errors, 1)
		require.Equal(t, code, result.Errors[0].Extensions.Code)
	}
	retired := func(actor, target, parent uuid.UUID) {
		t.Helper()
		result := deleteSpace(actor, target, parent != uuid.Nil)
		require.Empty(t, result.Errors)
		require.Equal(t, target, result.Data.DeleteSpace.DeletedID)
		if parent != uuid.Nil {
			require.NotNil(t, result.Data.DeleteSpace.Parent)
			require.Equal(t, parent, result.Data.DeleteSpace.Parent.ID)
		}
		require.NotNil(t, result.Extensions.SQLQueries, "the budget needs the statement count")
		require.LessOrEqual(t, *result.Extensions.SQLQueries, testkit.Budget(t, mutation).MaxSQL)
		t.Logf("deleteSpace (parent selected %t): %d SQL sends, %s wall", parent != uuid.Nil, *result.Extensions.SQLQueries, result.wall)
	}
	refused(entity.AnonymousActorID, f.space, "FORBIDDEN")
	refused(f.outsider, f.space, "NOT_FOUND")
	refused(f.member, f.space, "FORBIDDEN")
	refused(f.admin, uuid.New(), "NOT_FOUND")
	peek := f.graphql(t, ctx, f.admin, preview, map[string]any{"id": l1})
	require.Contains(t, peek.Body.String(), `"kind":"CHILD_SPACES"`)
	refused(f.admin, l1, "CONFLICT")
	retired(f.admin, l2, l1)
	peek = f.graphql(t, ctx, f.admin, preview, map[string]any{"id": l1})
	require.Contains(t, peek.Body.String(), `"allowed":true`)
	var lateChild uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, createChild, l1, f.admin).Scan(&lateChild))
	refused(f.admin, l1, "CONFLICT")
	retired(f.admin, lateChild, l1)
	retired(f.admin, l1, f.space)
	// Nobody keeps a way into the relocated space, so nothing can be created under it.
	refused(f.admin, l1, "NOT_FOUND")

	// An admin who can delete the leaf is not entitled to see its root in the result.
	var hiddenParent, hiddenParentChild uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, createChild, f.space, f.admin).Scan(&hiddenParent))
	require.NoError(t, f.pool.QueryRow(ctx, createChild, hiddenParent, f.admin).Scan(&hiddenParentChild))
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'admin')`, f.outsider, hiddenParentChild)
	hidden := deleteSpace(f.outsider, hiddenParentChild, true)
	require.Empty(t, hidden.Errors)
	require.Nil(t, hidden.Data.DeleteSpace.Parent)

	retired(f.admin, hiddenParent, uuid.Nil)

	// A template a root space owns stays in the subtree: a default held elsewhere is cleared and a copy keeps its origin.
	var doomed, keeper, template, stage uuid.UUID
	createRoot := `SELECT create_space_graph(platform_id(),$2,'Template retirement',
 '{"parent_rights_policy":"closed","visibility":"active"}',(SELECT a.id FROM account a JOIN entity e USING(id) WHERE e.parent_id=$1),$1)`
	require.NoError(t, f.pool.QueryRow(ctx, createRoot, f.admin, "owns-template").Scan(&doomed))
	require.NoError(t, f.pool.QueryRow(ctx, createRoot, f.admin, "keeps-copy").Scan(&keeper))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO template(id,kind)
 VALUES(create_entity_with_profile('template',$1,NULL,'Space-owned template',p_created_by=>$2),'post') RETURNING id`,
		doomed, f.admin).Scan(&template))
	exec(`UPDATE space SET origin_template_id=$2 WHERE id=$1`, keeper, template)
	exec(`INSERT INTO choice_set(owner_entity_id,attribute_type_id)
 SELECT $1,id FROM attribute_type WHERE namespace='core' AND name='stage' ON CONFLICT DO NOTHING`, keeper)
	require.NoError(t, f.pool.QueryRow(ctx, `WITH c AS (INSERT INTO choice(choice_set_id,value,created_by)
 SELECT c.id,'Bound stage',$2 FROM choice_set c JOIN attribute_type a ON a.id=c.attribute_type_id
 WHERE c.owner_entity_id=$1 AND a.namespace='core' AND a.name='stage' RETURNING id)
 INSERT INTO stage_template_default(stage_id,template_id) SELECT id,$3 FROM c RETURNING stage_id`, keeper, f.admin, template).Scan(&stage))
	retired(f.admin, doomed, uuid.Nil)
	var cleared bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM entity WHERE id=$1 AND entity_type='template')
 AND NOT EXISTS(SELECT FROM stage_template_default WHERE stage_id=$2)
 AND EXISTS(SELECT FROM space WHERE id=$3 AND origin_template_id=$1)
 AND (SELECT count(*) FROM outbox WHERE kind='template.defaults_cleared.v1' AND payload->>'template_id'=$1::text)=1`,
		template, stage, keeper).Scan(&cleared))
	require.True(t, cleared, "the owned template stays, its outside binding is cleared once and the copy keeps its origin")

	// The space is also an actor: a membership it holds elsewhere goes with it.
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, f.space, keeper)

	// A parent that cannot be read fails that field only: the committed deletion still answers its id.
	var orphan uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, createChild, f.space, f.admin).Scan(&orphan))
	faults.fail.Store(new("ReadSubtreePage"))
	partial := f.graphql(t, ctx, f.admin, mutation, map[string]any{"id": orphan, "withParent": true})
	faults.fail.Store(nil)
	var half struct {
		Data struct {
			DeleteSpace *struct {
				DeletedID uuid.UUID
				Parent    *struct{ ID uuid.UUID }
			}
		}
		Errors []struct{ Path []string }
	}
	require.NoError(t, json.Unmarshal(partial.Body.Bytes(), &half), partial.Body.String())
	require.NotNil(t, half.Data.DeleteSpace, partial.Body.String())
	require.Equal(t, orphan, half.Data.DeleteSpace.DeletedID)
	require.Nil(t, half.Data.DeleteSpace.Parent)
	require.Equal(t, []string{"deleteSpace", "parent"}, half.Errors[0].Path)

	faults.fail.Store(new("AppendAuditEntry"))
	failed := deleteSpace(f.admin, f.space, false)
	faults.fail.Store(nil)
	require.NotEmpty(t, failed.Errors)
	var live, facts int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM entity e JOIN space s ON s.id=e.id
 WHERE e.id=$1 AND e.parent_id=platform_id() AND e.handle IS NOT NULL AND s.account_id IS NOT NULL
 AND EXISTS(SELECT FROM credential WHERE resource_id=$1)
 AND EXISTS(SELECT FROM membership_request WHERE id=$2 AND state='open')`, f.space, request).Scan(&live))
	require.Equal(t, 1, live, "a failed deletion leaves the space where it was")
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind=$2`, f.space, app.EntityChangedKind).Scan(&facts))
	require.Zero(t, facts)
	var host uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT account_id FROM space WHERE id=$1`, f.space).Scan(&host))
	retired(f.admin, f.space, uuid.Nil)
	refused(f.admin, f.space, "NOT_FOUND")
	var kept int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE category='entity_tombstoned'
 AND (subject_id=$1 AND payload->>'parent'=platform_id()::text AND payload->>'account'=$2::text
   OR subject_id=$3 AND payload->>'parent'=$1::text AND payload->'account'='null')`, f.space, host, l1).Scan(&kept))
	require.Equal(t, 2, kept, "the audit record keeps the former parent and account")
	var audits, held int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT
  (SELECT count(*) FROM audit_entry WHERE subject_id=$1 AND category='entity_tombstoned' AND action='deleteSpace'),
  (SELECT count(*) FROM credential c WHERE c.actor_id IN (SELECT id FROM entity_subtree($1))
   OR c.resource_id IN (SELECT id FROM entity_subtree($1)))`, f.space).Scan(&audits, &held))
	require.Equal(t, 1, audits)
	require.Zero(t, held)
	response := stack.call(t, stack.core, http.MethodGet, matrixRoom, "retirement", "", nil, http.StatusForbidden)
	require.Contains(t, string(response), `"M_FORBIDDEN"`)

	// Moved, not removed: content keeps its types and details, and the walk up from it still ends at the platform.
	var moved bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM entity e JOIN entity t ON t.id=e.parent_id
  JOIN space s ON s.id=e.id WHERE e.id=$1 AND t.entity_type='tombstones' AND t.parent_id=platform_id()
  AND e.entity_type='space' AND e.handle IS NULL AND e.created_by=$2 AND s.account_id IS NULL)
 AND NOT EXISTS(SELECT FROM entity_reference WHERE owner_entity_id=$1 AND role='host')
 AND EXISTS(SELECT FROM room WHERE id=$3) AND EXISTS(SELECT FROM file WHERE id=$4 AND content_hash=$6)
 AND (SELECT count(*) FROM entity WHERE id=ANY($7) AND entity_type IN ('space','document','post','room'))=6
 AND EXISTS(SELECT FROM membership_request r JOIN entity_fact f ON f.entity_id=r.id AND f.fact_id='lifecycle_state'
  WHERE r.id=$5 AND r.state='cancelled' AND (f.value).string_value='cancelled' AND r.decided_by=$2)
 AND (SELECT id FROM entity_ancestors($8) ORDER BY depth DESC LIMIT 1)=platform_id()`,
		f.space, f.admin, room, f.content, request, contentHash,
		[]uuid.UUID{f.space, f.office, f.officePost, f.memo, f.memoPost, room}, f.memo).Scan(&moved))
	require.True(t, moved, "the space and its content sit under the tombstones node")
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind=$2`, f.space, app.EntityChangedKind).Scan(&facts))
	require.Equal(t, 1, facts)
	// Content committed after the deletion lands inside the moved subtree, where nothing grants it.
	var late uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'Late post',p_created_by=>$2),'text') RETURNING id`, f.space, f.member).Scan(&late))
	var seen struct{ Node *struct{ ID uuid.UUID } }
	f.call(t, f.admin, `query($id:UUID!){node(id:$id){id}}`, map[string]any{"id": late}, &seen)
	require.Nil(t, seen.Node)
}

// TestSpaceDeletionParksSoleSourceContributorsOverHTTP checks that a deletion parks the contributors whose only source was the space.
func TestSpaceDeletionParksSoleSourceContributorsOverHTTP(t *testing.T) {
	// Serial: sets the environment for the test.
	t.Setenv("ELASTICSEARCH_URL", "")
	faults := &fileFaults{}
	f := documentFixtureWithSQLStats(t, true, faults)
	ctx := t.Context()
	account := func(actor uuid.UUID) (id uuid.UUID) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM account a JOIN entity e USING(id) WHERE e.parent_id=$1`, actor).Scan(&id))
		return id
	}
	adminAccount, otherAccount := account(f.admin), account(f.outsider)
	var source uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'sole-source','Sole source',
 '{"parent_rights_policy":"closed","visibility":"active"}',$1,$2)`, adminAccount, f.admin).Scan(&source))
	createMemo := func(owner uuid.UUID) (id uuid.UUID) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Retirement memo',NULL,NULL,$2,'richtext'),'richtext','standalone' RETURNING id`,
			owner, f.admin).Scan(&id))
		return id
	}
	sourceMemo := createMemo(source)
	createVC := func(host, creator, knowledge uuid.UUID, handle string) (id uuid.UUID) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_agent_graph($1,$2,$2,'generic','{}','space',$3,p_created_by=>$4)->>'agent_id')::uuid`,
			host, handle, knowledge, creator).Scan(&id))
		return id
	}
	owned := createVC(adminAccount, f.admin, source, "owned-vc")
	denied := createVC(otherAccount, f.outsider, source, "other-vc")
	independent := createVC(adminAccount, f.admin, f.space, "independent-vc")
	type ownedData struct{ persona, knowledge, secret, memo uuid.UUID }
	vcData := make(map[uuid.UUID]ownedData)
	for _, id := range []uuid.UUID{owned, denied} {
		var data ownedData
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT a.ai_persona_id,e.id FROM agent a
 JOIN entity e ON e.parent_id=a.id AND e.entity_type='knowledge_base' WHERE a.id=$1`, id).Scan(&data.persona, &data.knowledge))
		require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO secret(owner_entity_id,kind,ciphertext)
 VALUES($1,'retirement-fixture',decode('01','hex')) RETURNING id`, data.persona).Scan(&data.secret))
		data.memo = createMemo(data.knowledge)
		vcData[id] = data
	}
	// The widest composition the budget is measured on: content, a bound template and two sole-source contributors.
	_, err := f.pool.Exec(ctx, `INSERT INTO room(id,kind,state)
 VALUES(create_entity_with_profile('room',$1,NULL,'Retirement updates',p_created_by=>$2),'updates','provisioned')`, source, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `WITH e AS (
 INSERT INTO entity(entity_type,parent_id,created_by) VALUES ('membership_request',$1,$2) RETURNING id
 ), offer AS (
 INSERT INTO membership_request(id,kind,state,machine,token_hash,expires_at)
 SELECT id,'membership_offer','open',(public.authz_lifecycle_binding('membership_request','membership_offer','state')).machine_kind,
 sha256(gen_random_bytes(32)),now()+interval '30 days' FROM e RETURNING id
 ) INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT id,'membership_request','lifecycle_state',ROW('string',NULL,NULL,'open')::public.authz_scalar FROM offer`, source, f.admin)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO choice_set(owner_entity_id,attribute_type_id)
 SELECT $1,id FROM attribute_type WHERE namespace='core' AND name='stage' ON CONFLICT DO NOTHING`, f.space)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `WITH t AS (INSERT INTO template(id,kind)
 VALUES(create_entity_with_profile('template',$1,NULL,'Space-owned template',p_created_by=>$2),'post') RETURNING id
 ), c AS (INSERT INTO choice(choice_set_id,value,created_by) SELECT c.id,'Bound stage',$2 FROM choice_set c
 JOIN attribute_type a ON a.id=c.attribute_type_id WHERE c.owner_entity_id=$3 AND a.namespace='core' AND a.name='stage' RETURNING id)
 INSERT INTO stage_template_default(stage_id,template_id) SELECT c.id,t.id FROM c,t`, source, f.admin, f.space)
	require.NoError(t, err)
	arg := map[string]any{"id": source}
	const mutation = `mutation($id:UUID!){deleteSpace(id:$id){deletedId}}`
	const preflight = `query($id:UUID!){deletePreflight(id:$id){allowed blockers{kind count samples{selfResolvable node{id}}}}}`
	var plan struct {
		DeletePreflight struct {
			Allowed  bool
			Blockers []struct {
				Kind  string
				Count int
			}
		}
	}
	require.Empty(t, f.call(t, f.admin, preflight, arg, &plan))
	require.False(t, plan.DeletePreflight.Allowed)
	require.Len(t, plan.DeletePreflight.Blockers, 1)
	require.Equal(t, "KNOWLEDGE_USERS", plan.DeletePreflight.Blockers[0].Kind)
	require.Equal(t, 2, plan.DeletePreflight.Blockers[0].Count)
	var ignored any
	require.Equal(t, []string{"CONFLICT"}, f.call(t, f.admin, mutation, arg, &ignored))
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'admin')`, f.admin, otherAccount)
	require.NoError(t, err)
	require.Empty(t, f.call(t, f.admin, preflight, arg, &plan))
	require.True(t, plan.DeletePreflight.Allowed)
	faults.fail.Store(new("AppendAuditEntry"))
	require.NotEmpty(t, f.call(t, f.admin, mutation, arg, &ignored))
	faults.fail.Store(nil)
	var sourceLive bool
	var live int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM space WHERE id=$1),
 (SELECT count(*) FROM agent WHERE knowledge_entity_id=$1)`, source).Scan(&sourceLive, &live))
	require.True(t, sourceLive)
	require.Equal(t, 2, live)
	var answer struct {
		Data       struct{ DeleteSpace struct{ DeletedID uuid.UUID } }
		Errors     []struct{ Message string }
		Extensions struct{ SQLQueries *int }
	}
	begin := time.Now()
	reply := f.graphql(t, ctx, f.admin, mutation, arg)
	wall := time.Since(begin)
	require.NoError(t, json.Unmarshal(reply.Body.Bytes(), &answer), reply.Body.String())
	require.Empty(t, answer.Errors)
	require.Equal(t, source, answer.Data.DeleteSpace.DeletedID)
	t.Logf("deleteSpace (2 sole-source VCs): %d SQL sends, %s wall", *answer.Extensions.SQLQueries, wall)
	for id, data := range vcData {
		var retained bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM parked_actor p
 JOIN ai_persona persona ON persona.id=(p.retained->>'ai_persona_id')::uuid
 JOIN secret s ON s.owner_entity_id=persona.id AND s.id=$4
 JOIN entity k ON k.parent_id=p.id AND k.entity_type='knowledge_base' AND k.id=$3
 JOIN entity e ON e.parent_id=k.id AND e.id=$5
 JOIN document d ON d.id=e.id
 WHERE p.id=$1 AND p.parked_from='virtual_contributor' AND p.mode='kept'
 AND persona.id=$2 AND s.ciphertext=decode('01','hex')
		 AND NOT EXISTS(SELECT FROM agent WHERE id=p.id))`, id, data.persona, data.knowledge, data.secret, data.memo).Scan(&retained))
		require.True(t, retained, "each parked contributor keeps its own persona, secret and knowledge document")
	}
	var kept bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM entity s JOIN entity t ON t.id=s.parent_id
 JOIN entity d ON d.parent_id=s.id AND d.id=$2 AND d.entity_type='document' WHERE s.id=$1 AND t.entity_type='tombstones')`,
		source, sourceMemo).Scan(&kept))
	require.True(t, kept, "the space moves with its own document while contributor data is kept")
	require.NotNil(t, answer.Extensions.SQLQueries, "the budget needs the statement count")
	require.LessOrEqual(t, *answer.Extensions.SQLQueries, testkit.Budget(t, mutation).MaxSQL)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM agent WHERE id=$1 AND knowledge_entity_id=$2`, independent, f.space).Scan(&live))
	require.Equal(t, 1, live)
}
