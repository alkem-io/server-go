package graphql_test

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestPrivateSpaceApplicationFormAndRequiredAnswerOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	actor, _ := inviteUser(t, f.pool, "Private space applicant")
	membershipSpaceFacts(t, f, f.space, `{"membership_policy":"applications"}`)
	const form = `{"description":"One question","questions":[{"question":"Goal","explanation":"","required":true,"max_length":20,"sort_order":0}]}`
	_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT $1,id,$2::jsonb,$3 FROM attribute_type WHERE namespace='core' AND name='application_form'
 ON CONFLICT(entity_id,attribute_type_id) DO UPDATE SET value=excluded.value`, f.space, form, f.admin)
	require.NoError(t, err)

	const read = `query($space:UUID!){node(id:$space){... on Space{
   can{read apply join} applicationForm membership{status request{id} wouldJoin{displayName url}}
 }}}`
	before := f.do(t, actor, read, map[string]any{"space": f.space})
	require.Empty(t, before.Errors)
	require.JSONEq(t, `{"node":{"can":{"read":false,"apply":true,"join":false},"applicationForm":`+form+`,"membership":{"status":"NONE","request":null,"wouldJoin":[]}}}`, string(before.Data))

	const apply = `mutation($actor:UUID!,$space:UUID!,$answers:JSON!){apply(actor:$actor,target:$space,answers:$answers){request{state answers}}}`
	args := map[string]any{"actor": actor, "space": f.space, "answers": []any{}}
	require.Equal(t, "FORM_ANSWER_REQUIRED", f.do(t, actor, apply, args).code(t))
	args["answers"] = []any{map[string]any{"question": "Goal", "sort_order": 0, "value": " "}}
	require.Equal(t, "FORM_ANSWER_REQUIRED", f.do(t, actor, apply, args).code(t))
	args["answers"] = []any{map[string]any{"question": "Goal", "sort_order": 0, "value": "Example"}}
	application := f.do(t, actor, apply, args)
	require.Empty(t, application.Errors)
	require.JSONEq(t, `{"apply":{"request":{"state":"NEW","answers":[{"question":"Goal","sort_order":0,"value":"Example"}]}}}`, string(application.Data))
}

func TestPrivateSpaceJoinPreviewAndMembershipOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	actor, _ := inviteUser(t, f.pool, "Private space joiner")
	subspace := f.subspace(t)
	const preview = `query SpaceJoinPreview($id:UUID!){node(id:$id){id ... on Space{
   can{read apply join} applicationForm membership{status request{id} wouldJoin{displayName url}}
 }}}`
	const join = `mutation JoinSpace($actor:UUID!,$space:UUID!){joinSpace(actor:$actor,space:$space){node{id}}}`
	const standing = `query($id:UUID!){node(id:$id){... on Space{can{read join} membership{status}}}}`
	for _, entry := range []struct {
		id   uuid.UUID
		name string
	}{{f.space, "Invite space"}, {subspace, "Invite subspace"}} {
		membershipSpaceFacts(t, f, entry.id, `{"membership_policy":"open"}`)
		args := map[string]any{"id": entry.id}
		before := f.do(t, actor, standing, args)
		require.Empty(t, before.Errors)
		require.JSONEq(t, `{"node":{"can":{"read":false,"join":true},"membership":{"status":"NONE"}}}`, string(before.Data))
		counter := &statementCounter{names: map[string]int{}}
		f.tracer.delegate = counter
		joinPreview := f.do(t, actor, preview, args)
		f.tracer.delegate = nil
		require.Empty(t, joinPreview.Errors)
		require.Contains(t, string(joinPreview.Data), `"wouldJoin":[{"displayName":"`+entry.name+`","url":"/`)
		// the flags' one keyed read of the standing serves the status, the request and the preview as well
		require.Equal(t, 1, counter.names["ViewerOpenRequests"], "%v", counter.names)
		require.Equal(t, 1, counter.names["MembershipJoinPreview"], "%v", counter.names)
		require.Zero(t, counter.names["MembershipInviteTargets"]+counter.names["MembershipMissingAncestors"]+
			counter.names["MembershipResource"]+counter.names["RoleCapacity"], "%v", counter.names)
		joined := f.do(t, actor, join, map[string]any{"actor": actor, "space": entry.id})
		require.Empty(t, joined.Errors)
		require.JSONEq(t, fmt.Sprintf(`{"joinSpace":{"node":{"id":%q}}}`, entry.id), string(joined.Data))
		after := f.do(t, actor, standing, args)
		require.Empty(t, after.Errors)
		require.Contains(t, string(after.Data), `"status":"MEMBER"`)
	}
}
