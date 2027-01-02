package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestSpaceVCConversion(t *testing.T) {
	t.Parallel()
	faults := &fileFaults{}
	f := newDocumentFixture(t, faults)
	ctx := t.Context()
	var agent, base, foreign uuid.UUID
	create := `SELECT (r->>'agent_id')::uuid,(r->>'knowledge_base_id')::uuid FROM (
	 SELECT create_agent_graph((SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),NULL,
	  'Conversion contributor','generic','{}','space',$2,p_created_by=>$1) r) fixture`
	require.NoError(t, f.pool.QueryRow(ctx, create, f.admin, f.space).Scan(&agent, &base))
	require.NoError(t, f.pool.QueryRow(ctx, create, f.outsider, f.space).Scan(&foreign, new(uuid.UUID)))
	const convert = `mutation($agent:UUID!){ convertAgentKnowledge(agent:$agent){ id knowledgeKind } }`
	in := map[string]any{"agent": agent}
	verifySelection := func(expected uuid.UUID) {
		t.Helper()
		var selector, owner uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT knowledge_entity_id FROM agent WHERE id=$1`, agent).Scan(&selector))
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT parent_id FROM entity WHERE id=$1`, f.officePost).Scan(&owner))
		require.Equal(t, expected, selector)
		require.Equal(t, expected, owner)
	}
	require.Contains(t, f.call(t, entity.AnonymousActorID, convert, in, new(any)), "FORBIDDEN")
	require.Contains(t, f.call(t, f.admin, convert, in, new(any)), "FORBIDDEN")
	verifySelection(f.space)
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'resource-admin')`, f.admin)
	require.NoError(t, err)
	require.Contains(t, f.call(t, f.admin, convert, map[string]any{"agent": foreign}, new(any)), "VALIDATION")
	verifySelection(f.space)

	var form uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind)
	 SELECT create_entity_with_profile('post',$1,'conversion-form','Conversion Form',NULL,NULL,$2),'form' RETURNING id`,
		f.space, f.admin).Scan(&form))
	reply := f.graphql(t, ctx, f.admin, convert, in)
	var refused struct {
		Errors []struct {
			Extensions struct {
				Details map[string]string
			}
		}
	}
	require.NoError(t, json.Unmarshal(reply.Body.Bytes(), &refused))
	require.Len(t, refused.Errors, 1)
	require.Equal(t, "FORM_TRANSFER_NOT_ALLOWED", refused.Errors[0].Extensions.Details["code"])
	verifySelection(f.space)
	_, err = f.pool.Exec(ctx, `DELETE FROM entity WHERE id=$1`, form)
	require.NoError(t, err)
	postControlsStage(t, f)
	board, boardCodes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("task_board", "Conversion board", map[string]any{
		"board_framing": "form", "response_policy": map[string]any{"read": "admins"},
		"response_defaults": map[string]any{"questions": []any{
			map[string]any{"id": uuid.New(), "type": "short_text", "prompt": "Synthetic question", "required": true},
		}},
	}, nil))
	require.Empty(t, boardCodes)
	reply = f.graphql(t, ctx, f.admin, convert, in)
	require.NoError(t, json.Unmarshal(reply.Body.Bytes(), &refused))
	require.Len(t, refused.Errors, 1)
	require.Equal(t, "FORM_TRANSFER_NOT_ALLOWED", refused.Errors[0].Extensions.Details["code"])
	verifySelection(f.space)
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){deletePost(id:$id){deletedId}}`, map[string]any{"id": board}, new(any)))
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
	  SELECT $1,id,'admin' FROM entity WHERE parent_id=$1 AND entity_type='account' ON CONFLICT DO NOTHING`, f.admin)
	require.NoError(t, err)
	readContext := app.WithActor(ctx, app.ActorContext{Requester: f.admin, Effective: f.admin})
	readable, err := f.store.Credentials().HasPrivilege(readContext, f.admin, agent, "READ")
	require.NoError(t, err)
	require.True(t, readable, "the native knowledge field requires READ")
	type knowledgeFace struct {
		KnowledgeKind *string
		Knowledge     *struct {
			ID    uuid.UUID
			About struct{ DisplayName string }
		}
	}
	readFace := func(actor uuid.UUID) knowledgeFace {
		t.Helper()
		var response struct {
			Data   struct{ Node knowledgeFace }
			Errors []json.RawMessage
		}
		reply := f.graphql(t, ctx, actor,
			`query($agent:UUID!){ node(id:$agent){ ... on Agent { memberships { space { id } } knowledgeKind knowledge { id about { displayName } } } } }`, in)
		require.NoError(t, json.Unmarshal(reply.Body.Bytes(), &response))
		require.Empty(t, response.Errors, reply.Body.String())
		return response.Data.Node
	}
	visible := readFace(f.admin)
	require.NotNil(t, visible.KnowledgeKind)
	require.Equal(t, "space", *visible.KnowledgeKind)
	require.NotNil(t, visible.Knowledge)
	require.Equal(t, f.space, visible.Knowledge.ID)
	require.Equal(t, "Documents", visible.Knowledge.About.DisplayName)
	for _, statement := range []string{"DecideAccess", "KnowledgeConversionPosts", "MovePostParent", "PostDocumentFileMove", "SelectOwnedAgentKnowledge", "AppendAuditEntry"} {
		faults.fail.Store(&statement)
		codes := f.call(t, f.admin, convert, in, new(any))
		faults.fail.Store(nil)
		require.NotEmpty(t, codes, statement)
		verifySelection(f.space)
	}
	for _, viewer := range []uuid.UUID{entity.AnonymousActorID, f.outsider} {
		meta := readFace(viewer)
		require.Nil(t, meta.KnowledgeKind)
		require.Nil(t, meta.Knowledge)
	}
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
	  VALUES($1,'virtual_contributor','who_may_read',ROW('string',NULL,NULL,'everyone')::authz_scalar)
	  ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, agent)
	require.NoError(t, err)
	setVisibility := func(value string) {
		t.Helper()
		result, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,$2)::authz_scalar
		  WHERE entity_id=$1 AND fact_id='visibility'`, f.space, value)
		require.NoError(t, err)
		require.EqualValues(t, 1, result.RowsAffected())
	}
	setVisibility("archived")
	unreadableTarget := readFace(f.outsider)
	require.NotNil(t, unreadableTarget.KnowledgeKind)
	require.Equal(t, "space", *unreadableTarget.KnowledgeKind)
	require.Nil(t, unreadableTarget.Knowledge)
	setVisibility("active")

	var result struct {
		ConvertAgentKnowledge struct {
			ID            uuid.UUID
			KnowledgeKind string
		}
	}
	require.Empty(t, f.call(t, f.admin, convert, in, &result))
	require.Equal(t, agent, result.ConvertAgentKnowledge.ID)
	require.Equal(t, "knowledge_base", result.ConvertAgentKnowledge.KnowledgeKind)
	verifySelection(base)
	converted := readFace(f.admin)
	require.NotNil(t, converted.KnowledgeKind)
	require.Equal(t, "knowledge_base", *converted.KnowledgeKind)
	require.Nil(t, converted.Knowledge)
	var doc, asset uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT e.parent_id,d.content_file_id FROM document d JOIN entity e ON e.id=d.id WHERE d.id=$1`,
		f.office).Scan(&doc, &asset))
	require.Equal(t, f.officePost, doc)
	require.Equal(t, f.content, asset)

	var emptySourceAgent, emptySourceBase, selector uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, create, f.admin, f.space).Scan(&emptySourceAgent, &emptySourceBase))
	failureVariables := map[string]any{"agent": emptySourceAgent}
	faults.fail.Store(new("TouchContentOwners"))
	codes := f.call(t, f.admin, convert, failureVariables, new(any))
	faults.fail.Store(nil)
	require.NotEmpty(t, codes)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT knowledge_entity_id FROM agent WHERE id=$1`, emptySourceAgent).Scan(&selector))
	require.Equal(t, f.space, selector, "the final write failure must roll back the selector")

	faults.fail.Store(new("ReadSubtreePage"))
	codes = f.call(t, f.admin, convert, failureVariables, new(any))
	faults.fail.Store(nil)
	require.NotEmpty(t, codes)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT knowledge_entity_id FROM agent WHERE id=$1`, emptySourceAgent).Scan(&selector))
	require.Equal(t, emptySourceBase, selector, "a separate response read cannot undo a committed conversion")
}

func TestAdminSpaceMovePreservesSpineAndHosting(t *testing.T) {
	t.Parallel()
	faults := &fileFaults{}
	f := newDocumentFixture(t, faults)
	ctx := t.Context()
	var target, child, descendant, sibling, otherSibling, destinationChild uuid.UUID
	const settings = `{"allow_subspaces":true,"allow_callouts":true,"parent_rights_policy":"inherit","visibility":"active"}`
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'move-target','Move target',$1,
	 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, settings, f.outsider).Scan(&target))
	const subspaceFacts = `{"allow_subspaces":true,"allow_callouts":true,"parent_rights_policy":"inherit"}`
	createSubspace := func(parent, creator uuid.UUID, handle string, id *uuid.UUID) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,$2,$2,$3,NULL,$4)`,
			parent, handle, subspaceFacts, creator).Scan(id))
	}
	createSubspace(f.space, f.admin, "move-origin", &child)
	createSubspace(child, f.admin, "move-descendant", &descendant)
	createSubspace(f.space, f.admin, "move-sibling", &sibling)
	createSubspace(f.space, f.admin, "move-other-sibling", &otherSibling)
	createSubspace(target, f.outsider, "move-destination-child", &destinationChild)
	var room uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO room(id,kind,state)
	 VALUES(create_entity_with_profile('room',$1,NULL,'Moved updates',p_created_by=>$2),'updates','provisioned') RETURNING id`,
		child, f.admin).Scan(&room))
	message := convImportedText(t, f.pool, room, f.admin, 1000, "An update before the move")
	const move = `mutation($id:UUID!,$parent:UUID!){moveSpace(id:$id,parent:$parent){id url}}`
	var result struct {
		MoveSpace struct {
			ID  uuid.UUID
			URL string
		}
	}
	run := func(parent uuid.UUID) []string {
		t.Helper()
		return f.call(t, f.admin, move, map[string]any{"id": child, "parent": parent}, &result)
	}
	require.Contains(t, f.call(t, entity.AnonymousActorID, move, map[string]any{"id": child, "parent": target}, &result), "FORBIDDEN")
	require.Contains(t, run(target), "FORBIDDEN")
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'resource-admin')`, f.admin)
	require.NoError(t, err)
	require.Contains(t, run(descendant), "VALIDATION")
	require.Contains(t, run(sibling), "VALIDATION", "a move must fit its whole descendant tree")
	require.NotEmpty(t, run(uuid.New()))
	// The cross-root move reaches the deepest subspace through the one walk: its request and roles go.
	var request uuid.UUID
	var deepRoles int
	require.NoError(t, f.pool.QueryRow(ctx, `WITH r AS (INSERT INTO membership_request(id,kind,actor_id,state,machine)
	 VALUES(create_entity_with_profile('membership_request',$1,NULL,NULL,p_created_by=>$2),'membership_application',$2,'new',
	  (authz_lifecycle_binding('membership_request','membership_application','state')).machine_kind) RETURNING id
	 ), fact AS (INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
	  SELECT id,'membership_request','lifecycle_state',ROW('string',NULL,NULL,'new')::authz_scalar FROM r)
	 SELECT id,(SELECT count(*) FROM credential c WHERE c.resource_id=$1 AND c.role::authz_relation IN ('member','lead','admin')) FROM r`,
		descendant, f.member).Scan(&request, &deepRoles))
	require.NotZero(t, deepRoles)
	for _, statement := range []string{"SpaceMovePlacement", "ReparentSpace", "SpaceMovePendingRequests", "SpaceMoveRoleHolders", "RevokeCredentials", "PostDocumentFileMove", "AppendAuditEntry"} {
		faults.fail.Store(&statement)
		codes := run(target)
		faults.fail.Store(nil)
		require.NotEmpty(t, codes, statement)
		var parent uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT parent_id FROM entity WHERE id=$1`, child).Scan(&parent))
		require.Equal(t, f.space, parent)
	}
	const moveWithMessage = `mutation($id:UUID!,$parent:UUID!,$message:String!){moveSpace(id:$id,parent:$parent,autoInvite:true,message:$message){id url}}`
	moveArgs := map[string]any{"id": child, "parent": target, "message": strings.Repeat("é", 501)}
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, moveWithMessage, moveArgs, &result))
	var beforeParent uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT parent_id FROM entity WHERE id=$1`, child).Scan(&beforeParent))
	require.Equal(t, f.space, beforeParent)
	moveArgs["message"] = strings.Repeat("é", 500)
	require.Empty(t, f.call(t, f.admin, moveWithMessage, moveArgs, &result))
	require.Equal(t, child, result.MoveSpace.ID)
	var requestState string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT r.state,(SELECT count(*) FROM credential c
	 WHERE c.resource_id=$2 AND c.role::authz_relation IN ('member','lead','admin')) FROM membership_request r WHERE r.id=$1`,
		request, descendant).Scan(&requestState, &deepRoles))
	require.Equal(t, "rejected", requestState)
	require.Zero(t, deepRoles)
	require.Contains(t, result.MoveSpace.URL, "move-target")
	var actualParent, grandchildParent uuid.UUID
	var account *uuid.UUID
	var hostCount int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT e.parent_id,s.account_id,
	 (SELECT count(*) FROM entity_reference r WHERE r.owner_entity_id=e.id AND r.role='host')
	 FROM entity e JOIN space s ON s.id=e.id WHERE e.id=$1`, child).Scan(&actualParent, &account, &hostCount))
	require.Equal(t, target, actualParent)
	require.Nil(t, account)
	require.Zero(t, hostCount)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT parent_id FROM entity WHERE id=$1`, descendant).Scan(&grandchildParent))
	require.Equal(t, child, grandchildParent)
	var messageRoom, roomParent uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT m.scope_id,e.parent_id FROM message m JOIN entity e ON e.id=m.scope_id
	 WHERE m.id=$1`, message).Scan(&messageRoom, &roomParent))
	require.Equal(t, room, messageRoom)
	require.Equal(t, child, roomParent)

	var destinationAccount, inheritedHost uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT a.id,e.target_entity_id
	 FROM entity a JOIN entity_reference e ON e.owner_entity_id=$1 AND e.role='host'
	 WHERE a.parent_id=$2 AND a.entity_type='account'`, target, f.outsider).Scan(&destinationAccount, &inheritedHost))
	require.Equal(t, destinationAccount, inheritedHost)
	const promote = `mutation($id:UUID!,$parent:UUID!,$account:UUID!){moveSpace(id:$id,parent:$parent,account:$account){id url}}`
	promotion := map[string]any{"id": child, "parent": entity.PlatformID, "account": destinationAccount}
	_, err = f.pool.Exec(ctx, `DELETE FROM entity_fact WHERE entity_id=$1 AND fact_id='visibility'`, target)
	require.NoError(t, err)
	require.Contains(t, f.call(t, f.admin, promote, promotion, &result), "UNAVAILABLE")
	_, err = f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
	 VALUES($1,'space','visibility',ROW('string',NULL,NULL,'active')::authz_scalar)`, target)
	require.NoError(t, err)
	require.Contains(t, f.call(t, f.admin, promote, promotion, &result), "ENTITLEMENT")
	_, err = f.pool.Exec(ctx, `WITH plan AS (
	  INSERT INTO license_plan(name,scope,tier) VALUES('Space move fixture','space','free') RETURNING id
	) INSERT INTO plan_entitlement(plan_id,entitlement) SELECT id,'space-free' FROM plan`)
	require.NoError(t, err)
	require.Contains(t, f.call(t, f.admin, promote, promotion, &result), "ENTITLEMENT")
	_, err = f.pool.Exec(ctx, `WITH plan AS (
	  INSERT INTO license_plan(name,scope,tier) VALUES('Space move account fixture','account','free') RETURNING id
	), capacity AS (INSERT INTO plan_entitlement(plan_id,entitlement,quantity) SELECT id,'account-space-free',3 FROM plan)
	INSERT INTO plan_assignment(plan_id,target_entity_id,assigned_by) SELECT id,$1,$2 FROM plan`, destinationAccount, f.admin)
	require.NoError(t, err)
	// Unrelated plans make the keyed catalogue read visible in the promotion fixture.
	_, err = f.pool.Exec(ctx, `INSERT INTO license_plan(name,scope,enabled)
	 SELECT 'move-unused-plan-'||i,'space',false FROM generate_series(1,1024) i`)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `ANALYZE license_plan`)
	require.NoError(t, err)
	for _, statement := range []string{"GraphSpacePlans", "SetSpaceMoveAccount", "UpsertSpaceFacts", "AssignGraphSpacePlans"} {
		faults.fail.Store(&statement)
		codes := f.call(t, f.admin, promote, promotion, &result)
		faults.fail.Store(nil)
		require.NotEmpty(t, codes, statement)
		var hosted bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT account_id IS NOT NULL OR EXISTS (
		 SELECT FROM entity_reference WHERE owner_entity_id=$1 AND role='host') FROM space WHERE id=$1`, child).Scan(&hosted))
		require.False(t, hosted)
	}
	// Top-level spaces hold the promoted handle and its first number: the promotion takes the next free one (#176).
	for _, handle := range []string{"move-origin", "move-origin-1"} {
		_, err = f.pool.Exec(ctx, `SELECT create_space_graph(platform_id(),$1,$1,$2,
		 (SELECT id FROM entity WHERE parent_id=$3 AND entity_type='account'),$3)`, handle, settings, f.admin)
		require.NoError(t, err)
	}
	require.Empty(t, f.call(t, f.admin, promote, promotion, &result))
	require.True(t, strings.HasSuffix(result.MoveSpace.URL, "/move-origin-2"), result.MoveSpace.URL)
	var promotedAccount, promotedHost uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT e.parent_id,s.account_id,h.target_entity_id
	 FROM entity e JOIN space s ON s.id=e.id JOIN entity_reference h ON h.owner_entity_id=e.id AND h.role='host'
	 WHERE e.id=$1`, child).Scan(&actualParent, &promotedAccount, &promotedHost))
	require.Equal(t, entity.PlatformID, actualParent)
	require.Equal(t, destinationAccount, promotedAccount)
	require.Equal(t, promotedAccount, promotedHost)
	var visibility string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (value).string_value FROM entity_fact WHERE entity_id=$1 AND fact_id='visibility'`,
		child).Scan(&visibility))
	require.Equal(t, "active", visibility)

	require.Empty(t, f.call(t, f.admin, move, map[string]any{"id": descendant, "parent": f.space}, &result))
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
	 VALUES($1,$2,'member'),($1,$3,'member')`, f.member, target, sibling)
	require.NoError(t, err)
	for _, tc := range []struct {
		name       string
		id, parent uuid.UUID
		invite     bool
	}{
		{"demote into a sibling", descendant, sibling, false},
		{"reparent within the same level", descendant, otherSibling, false},
		{"lift to own root", descendant, f.space, false},
		{"move under another root's child", sibling, destinationChild, true},
		{"lift to another root", sibling, f.space, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const withInvitation = `mutation($id:UUID!,$parent:UUID!,$invite:Boolean!){
			 moveSpace(id:$id,parent:$parent,autoInvite:$invite,message:"Rejoin after the move"){id url}}`
			variables := map[string]any{"id": tc.id, "parent": tc.parent, "invite": tc.invite}
			var statements []string
			switch {
			case tc.invite:
				statements = []string{"MembershipResource", "MembershipInviteTargets", "CreateMembershipRequest"}
			case tc.id == sibling:
				statements = []string{"SetMembershipRequestState", "RevokeCredentials"}
			}
			var before uuid.UUID
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT parent_id FROM entity WHERE id=$1`, tc.id).Scan(&before))
			for _, statement := range statements {
				faults.fail.Store(&statement)
				codes := f.call(t, f.admin, withInvitation, variables, &result)
				faults.fail.Store(nil)
				require.NotEmpty(t, codes, statement)
				var parent uuid.UUID
				require.NoError(t, f.pool.QueryRow(ctx, `SELECT parent_id FROM entity WHERE id=$1`, tc.id).Scan(&parent))
				require.Equal(t, before, parent)
			}
			require.Empty(t, f.call(t, f.admin, withInvitation, variables, &result))
			require.Equal(t, tc.id, result.MoveSpace.ID)
			var invitations int
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM membership_request r JOIN entity e ON e.id=r.id
			 WHERE e.parent_id=$1 AND r.actor_id=$2 AND r.kind='membership_invitation' AND r.state='invited'
			 AND r.message='Rejoin after the move' AND NOT r.invited_to_parent AND e.created_by=$3`, tc.id, f.member, f.admin).Scan(&invitations))
			expected := 0
			if tc.invite {
				expected = 1
			}
			require.Equal(t, expected, invitations)
		})
	}
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'license-manager')`, f.admin)
	require.NoError(t, err)
	require.Empty(t, f.call(t, f.admin, move, map[string]any{"id": descendant, "parent": entity.PlatformID}, &result))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT s.account_id,r.target_entity_id FROM space s JOIN entity_reference r
	 ON r.owner_entity_id=s.id AND r.role='host' WHERE s.id=$1`, descendant).Scan(&promotedAccount, &promotedHost))
	require.Equal(t, promotedAccount, promotedHost)
}
