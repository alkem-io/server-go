package main

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const boardCreatorWithdraw = `mutation($id:UUID!){deletePost(id:$id){deletedId}}`

// A callout's creator keeps CREATE, READ, UPDATE and DELETE on it and its responses unless it is a form; a task board's
// creator keeps them on the same terms through the board's framing, as legacy kept them for every callout but a form
// (callout.service.authorization.ts:283-309). The creator then holds no role in the space, so only creator grants answer.
func TestBoardCreatorRightsFollowFramingOverHTTP(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	privileges := func(t *testing.T, id uuid.UUID) []string {
		t.Helper()
		var data struct {
			Node *struct{ Can struct{ Privileges []string } }
		}
		require.Empty(t, f.call(t, f.member, `query($id:UUID!){node(id:$id){... on Post{can{privileges}}}}`, map[string]any{"id": id}, &data))
		if data.Node == nil {
			return nil
		}
		return data.Node.Can.Privileges
	}
	type sample struct {
		name        string
		owner, card uuid.UUID
		keeps       bool
	}
	var samples []sample
	for _, framing := range []string{"text", "document", "cta", "gallery", "poll", "contributors", "spaces", "form"} {
		for _, kinds := range [][2]string{{framing, "text"}, {"task_board", "task"}} {
			s := sample{name: kinds[0] + "/" + framing, keeps: framing != "form"}
			require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'Creator post',p_created_by=>$2),$3) RETURNING id`, f.space, f.member, kinds[0]).Scan(&s.owner))
			if kinds[0] == "task_board" {
				_, err := f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES($1,'post','board_framing',ROW('string',NULL,NULL,$2)::authz_scalar)`, s.owner, framing)
				require.NoError(t, err)
			}
			require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'Card',p_created_by=>$2),$3) RETURNING id`, s.owner, f.admin, kinds[1]).Scan(&s.card))
			samples = append(samples, s)
		}
	}
	_, err := f.pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2`, f.member, f.space)
	require.NoError(t, err)
	var removed map[string]any
	for _, s := range samples {
		t.Run(s.name, func(t *testing.T) {
			if !s.keeps {
				require.Empty(t, privileges(t, s.owner))
				require.Empty(t, privileges(t, s.card))
				require.Equal(t, []string{"NOT_FOUND"}, f.call(t, f.member, boardCreatorWithdraw, map[string]any{"id": s.card}, &removed))
				return
			}
			require.Subset(t, privileges(t, s.owner), []string{"CREATE", "READ", "UPDATE", "DELETE"})
			require.Subset(t, privileges(t, s.card), []string{"READ", "UPDATE", "DELETE"})
			require.Empty(t, f.call(t, f.member, boardCreatorWithdraw, map[string]any{"id": s.card}, &removed))
		})
	}
}

// Answers on a form-framed board stay private, as on a form: each respondent reads and withdraws only their own, and the
// board's creator, demoted to a plain member, has no standing over another's (legacy callout.service.ts:338-358,557-571).
func TestFormBoardAnswersStayPrivateOverHTTP(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$3,'member'),($2,$3,'admin')`, f.outsider, f.member, f.space)
	require.NoError(t, err)
	q := uuid.New()
	board, codes := postControlsCreate(t, f, f.member, f.space, postControlsBlueprint("task_board", "Private answers", map[string]any{
		"board_framing":     "form",
		"response_defaults": map[string]any{"questions": []any{map[string]any{"id": q, "prompt": "Synthetic question", "type": "short_text", "required": true}}},
		"response_policy":   map[string]any{"read": "own", "who": "members", "accept_new": true, "max_per_contributor": 1},
	}, nil))
	require.Empty(t, codes)
	_, err = f.pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='admin'`, f.member, f.space)
	require.NoError(t, err)
	answer := postControlsBlueprint("form_response", "", map[string]any{"acknowledged_visibility": "admins"}, nil)
	node := answer["nodes"].([]any)[0].(map[string]any)
	delete(node, "profile")
	node["attributes"] = []any{map[string]any{"type": "core.form_answers", "value": []any{map[string]any{"questionID": q, "text": "Synthetic answer"}}}}
	answers := map[uuid.UUID]uuid.UUID{}
	for _, respondent := range []uuid.UUID{f.member, f.outsider} {
		answers[respondent], codes = postControlsCreate(t, f, respondent, board, answer)
		require.Empty(t, codes)
	}
	read := func(actor, id uuid.UUID) bool {
		var data struct{ Post *struct{ ID uuid.UUID } }
		require.Empty(t, f.call(t, actor, `query($id:UUID!){post(id:$id){id}}`, map[string]any{"id": id}, &data))
		return data.Post != nil
	}
	const intake = `mutation($id:UUID!,$policy:JSON!){updatePost(id:$id,responsePolicy:$policy){node{id}}}`
	setIntake := func(accept bool) {
		t.Helper()
		var result map[string]any
		require.Empty(t, f.call(t, f.admin, intake, map[string]any{"id": board, "policy": map[string]any{"accept_new": accept}}, &result))
	}
	setIntake(false)

	var removed map[string]any
	for actor, other := range map[uuid.UUID]uuid.UUID{f.member: answers[f.outsider], f.outsider: answers[f.member]} {
		require.True(t, read(actor, answers[actor]))
		require.False(t, read(actor, other))
		require.Equal(t, []string{"NOT_FOUND"}, f.call(t, actor, boardCreatorWithdraw, map[string]any{"id": other}, &removed))
	}
	for actor, own := range answers {
		require.Empty(t, f.call(t, actor, boardCreatorWithdraw, map[string]any{"id": own}, &removed))
		var kind string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT entity_type FROM entity WHERE id=$1`, own).Scan(&kind))
		require.Equal(t, "tombstone", kind)

		const submissions = `query($id:UUID!){post(id:$id){
		 responses(channel:SUBMISSIONS){totalCount edges{node{id}}}
		 content{... on TaskBoardContent{framing{... on FormContent{myResponseCount}}}}
		}}`
		var result struct {
			Post *struct {
				Responses struct {
					TotalCount int
					Edges      []struct{ Node struct{ ID uuid.UUID } }
				}
				Content struct {
					Framing *struct{ MyResponseCount int }
				}
			}
		}
		require.Empty(t, f.call(t, actor, submissions, map[string]any{"id": board}, &result))
		require.NotNil(t, result.Post)
		require.NotNil(t, result.Post.Content.Framing)
		require.Zero(t, result.Post.Responses.TotalCount)
		require.Empty(t, result.Post.Responses.Edges)
		require.Zero(t, result.Post.Content.Framing.MyResponseCount)
	}

	_, codes = postControlsCreate(t, f, f.member, board, answer)
	require.Equal(t, []string{"FORBIDDEN"}, codes)
	setIntake(true)
	submitted, codes := postControlsCreate(t, f, f.member, board, answer)
	require.Empty(t, codes)
	require.NotEqual(t, answers[f.member], submitted)
	_, codes = postControlsCreate(t, f, f.member, board, answer)
	require.Equal(t, []string{"FORBIDDEN"}, codes)
}

// An answer's author withdraws it from a form-framed board (grant 419). The same framing fact on a parent that is no
// board gives no withdrawal: predicate 244 checks the parent's kind on its own. The parents' creator is the admin, so the
// creator grants of the parent do not reach the answer.
func TestFormWithdrawalNeedsABoardParentOverHTTP(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	for _, c := range []struct {
		parent    string
		withdraws bool
	}{{"task_board", true}, {"text", false}} {
		t.Run(c.parent, func(t *testing.T) {
			var parent, answer uuid.UUID
			require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'Framed',p_created_by=>$2),$3) RETURNING id`, f.space, f.admin, c.parent).Scan(&parent))
			_, err := f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES($1,'post','board_framing',ROW('string',NULL,NULL,'form')::authz_scalar)`, parent)
			require.NoError(t, err)
			require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'Answer',p_created_by=>$2),'form_response') RETURNING id`, parent, f.member).Scan(&answer))
			var data struct {
				Node *struct{ Can struct{ Privileges []string } }
			}
			require.Empty(t, f.call(t, f.member, `query($id:UUID!){node(id:$id){... on Post{can{privileges}}}}`, map[string]any{"id": answer}, &data))
			require.NotNil(t, data.Node, "the author reads the answer in both cases, so the DELETE assertion is not vacuous")
			if c.withdraws {
				require.Contains(t, data.Node.Can.Privileges, "DELETE")
			} else {
				require.NotContains(t, data.Node.Can.Privileges, "DELETE")
			}
		})
	}
}
