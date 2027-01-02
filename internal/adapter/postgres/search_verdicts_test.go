package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type verdictFixture struct {
	*searchFixture
	member, stranger                            uuid.UUID
	public, private                             uuid.UUID
	publicCallout, publicResponse, draft, reply uuid.UUID
	privateCallout                              uuid.UUID
}

func newVerdictFixture(t *testing.T) *verdictFixture {
	t.Helper()
	f := &verdictFixture{searchFixture: newSearchFixture(t)}
	user := func(name string) (id, account uuid.UUID) {
		handle := name + "-" + uuid.NewString()[:8]
		require.NoError(t, f.pool.QueryRow(f.ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM create_user_graph($1,$2,$3,'Witness',$3) g`,
			handle, handle+"@example.test", name).Scan(&id, &account))
		return id, account
	}
	var account uuid.UUID
	f.member, account = user("member")
	f.stranger, _ = user("stranger")
	space := func(policy string) (id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(f.ctx, `SELECT create_space_graph(platform_id(),$1,'Verdict space',
 jsonb_set($2::jsonb,'{parent_rights_policy}',to_jsonb($3::text)),$4,$5)`, "verdict-"+uuid.NewString()[:8], searchSpaceFacts, policy, account, f.member).Scan(&id))
		return id
	}
	f.public, f.private = space("inherit"), space("closed")
	post := func(parent uuid.UUID, state string, responses bool) (id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(f.ctx, `INSERT INTO post(id,content_kind,allowed_response_types)
 VALUES(create_entity_with_profile('post',$1,NULL,'Verdict post',NULL,NULL,$2),'text',CASE WHEN $3 THEN ARRAY['post'] ELSE '{}'::text[] END) RETURNING id`,
			parent, f.member, responses).Scan(&id))
		_, err := f.pool.Exec(f.ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,$2::text)::authz_scalar WHERE entity_id=$1 AND fact_id='draft_filter'`, id, state)
		require.NoError(t, err)
		return id
	}
	f.publicCallout = post(f.public, "published", true)
	f.publicResponse = post(f.publicCallout, "published", false)
	f.draft = post(f.public, "draft", true)
	f.reply = post(f.draft, "published", false)
	f.privateCallout = post(f.private, "published", true)
	return f
}

// verdicts runs the visibility read as actor: face candidates at READ_META, content with its ancestors at READ.
func (f *verdictFixture) verdicts(t *testing.T, actor uuid.UUID, face, content []uuid.UUID) map[uuid.UUID]app.SearchVerdict {
	t.Helper()
	ctx := app.WithActor(context.Background(), app.ActorContext{Requester: actor, Effective: actor, Anonymous: actor == entity.AnonymousActorID})
	verdicts, err := f.store.SearchVisibility(ctx, face, content, nil)
	require.NoError(t, err)
	return verdicts
}

func visible(verdicts map[uuid.UUID]app.SearchVerdict) map[uuid.UUID]bool {
	out := map[uuid.UUID]bool{}
	for id, v := range verdicts {
		out[id] = v.Visible
	}
	return out
}

func TestSearchVisibilityAdmitsByTheDatabaseVerdict(t *testing.T) {
	t.Parallel()
	f := newVerdictFixture(t)
	content := []uuid.UUID{f.publicCallout, f.publicResponse, f.draft, f.reply, f.privateCallout}
	spaces := []uuid.UUID{f.public, f.private}
	for _, c := range []struct {
		name            string
		actor           uuid.UUID
		content, spaces map[uuid.UUID]bool
	}{
		{"a member with access", f.member,
			map[uuid.UUID]bool{f.publicCallout: true, f.publicResponse: true, f.draft: true, f.reply: true, f.privateCallout: true},
			map[uuid.UUID]bool{f.public: true, f.private: true}},
		{"a member without access", f.stranger,
			map[uuid.UUID]bool{f.publicCallout: true, f.publicResponse: true, f.draft: false, f.reply: false, f.privateCallout: false},
			map[uuid.UUID]bool{f.public: true, f.private: true}},
		{"the anonymous actor, who holds nothing on the platform node", entity.AnonymousActorID,
			map[uuid.UUID]bool{f.publicCallout: true, f.publicResponse: true, f.draft: false, f.reply: false, f.privateCallout: false},
			map[uuid.UUID]bool{f.public: true, f.private: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.content, visible(f.verdicts(t, c.actor, nil, content)), "content needs READ on itself and every ancestor up to its top-level space")
			require.Equal(t, c.spaces, visible(f.verdicts(t, c.actor, spaces, nil)), "a space is admitted at the face tier: a private space shows its face")
			both := f.verdicts(t, c.actor, spaces, content)
			require.Equal(t, c.content[f.reply], both[f.reply].Visible, "face and content candidates share one evaluation")
		})
	}
	placed := f.verdicts(t, f.member, nil, []uuid.UUID{f.publicCallout, f.publicResponse, f.doc})
	require.Equal(t, app.SearchVerdict{Visible: true, Type: "post", Space: &f.public}, placed[f.publicCallout], "a callout has no containing callout")
	require.Equal(t, app.SearchVerdict{Visible: true, Type: "post", Space: &f.public, ParentPost: &f.publicCallout}, placed[f.publicResponse])
	require.Equal(t, "document", placed[f.doc].Type)
	require.Equal(t, &f.callout, placed[f.doc].ParentPost, "a callout's content document names its callout")

	_, err := f.pool.Exec(f.ctx, `INSERT INTO credential(actor_id,role,resource_id,issued_by) VALUES($1,'member',$2,$1)`, f.stranger, f.public)
	require.NoError(t, err)
	members, err := f.store.SearchScopeMembers(f.as(f.member), f.public, []uuid.UUID{f.member, f.stranger, f.user})
	require.NoError(t, err)
	require.Contains(t, members, f.stranger, "the scope space's declared entry role")
	require.NotContains(t, members, f.user)

	tombstone := f.publicResponse
	_, err = f.pool.Exec(f.ctx, `WITH gone AS (DELETE FROM post WHERE id=$1) UPDATE entity SET entity_type='tombstone' WHERE id=$1`, tombstone)
	require.NoError(t, err)
	var template, templatePost uuid.UUID
	require.NoError(t, f.pool.QueryRow(f.ctx, `INSERT INTO template(id,kind,settings) VALUES(create_entity_with_profile('template',$1,NULL,'T',p_created_by=>$2),'post','{}') RETURNING id`, f.public, f.member).Scan(&template))
	require.NoError(t, f.pool.QueryRow(f.ctx, `INSERT INTO post(id,content_kind) VALUES(create_entity_with_profile('post',$1,NULL,'Body',NULL,NULL,$2),'text') RETURNING id`, template, f.member).Scan(&templatePost))
	gone := uuid.New()
	refused := f.verdicts(t, f.member, nil, []uuid.UUID{tombstone, templatePost, gone})
	require.False(t, refused[tombstone].Visible, "a tombstone")
	require.False(t, refused[templatePost].Visible, "template content")
	require.False(t, refused[gone].Visible, "an entity that no longer exists")
}

func (f *verdictFixture) as(actor uuid.UUID) context.Context {
	return app.WithActor(context.Background(), app.ActorContext{Requester: actor, Effective: actor})
}

func TestSearchStageOwnerIsTheStageSetsOwner(t *testing.T) {
	t.Parallel()
	f := newVerdictFixture(t)
	stage := func(owner uuid.UUID, attribute string) (id uuid.UUID) {
		require.NoError(t, f.pool.QueryRow(f.ctx, `WITH s AS (INSERT INTO choice_set(owner_entity_id,attribute_type_id,name)
 SELECT $1,id,COALESCE(options->>'instance_name','default') FROM attribute_type WHERE namespace='core' AND name=$2 RETURNING id)
 INSERT INTO choice(choice_set_id,value) SELECT id,'Phase' FROM s RETURNING id`, owner, attribute).Scan(&id))
		return id
	}
	publicStage, tag := stage(f.publicCallout, "stage"), stage(f.privateCallout, "tags")
	_, err := f.pool.Exec(f.ctx, "ANALYZE public.choice, public.choice_set")
	require.NoError(t, err)
	owner, err := f.store.SearchStageOwner(f.as(f.stranger), publicStage)
	require.NoError(t, err)
	require.Equal(t, &f.publicCallout, owner)
	for _, notStage := range []uuid.UUID{tag, uuid.New()} {
		owner, err = f.store.SearchStageOwner(f.as(f.stranger), notStage)
		require.NoError(t, err)
		require.Nil(t, owner, "a choice that is no stage, or no choice at all")
	}
}

func TestSearchTemplateCandidatesUseOnlyRankedKeysAndCurrentPack(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	pack := func(name string) (id uuid.UUID) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(f.ctx, `INSERT INTO innovation_pack(id,listed,discovery_scope)
 SELECT create_entity_with_profile('innovation_pack',id,NULL,$2,NULL,NULL,$1),true,'direct_link'
 FROM entity WHERE parent_id=$1 AND entity_type='account' RETURNING id`, f.user, name).Scan(&id))
		return id
	}
	template := func(parent uuid.UUID, kind string) (id uuid.UUID) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(f.ctx, `SELECT create_entity_with_profile('template',$1,NULL,'Template fixture',NULL,NULL,$2,
 p_detail=>jsonb_build_object('kind',$3::text))`, parent, f.user, kind).Scan(&id))
		return id
	}
	listed, other := pack("Ranked pack"), pack("Other pack")
	allowed := template(listed, "classification")
	unranked := template(listed, "classification")
	wrongPack := template(other, "classification")
	withoutBoard := template(listed, "document")
	kinds := []string{"classification", "document"}
	ranked := []uuid.UUID{withoutBoard, wrongPack, allowed, uuid.New()}
	hits, err := f.store.SearchTemplateCandidates(f.ctx, ranked, &listed, kinds)
	require.NoError(t, err)
	require.Equal(t, []app.MCPTemplateCandidate{{NodeID: allowed, PackID: listed, Kind: "classification"}}, hits)
	require.NotContains(t, ranked, unranked)

	hits, err = f.store.SearchTemplateCandidates(f.ctx, nil, &listed, kinds)
	require.NoError(t, err)
	require.Equal(t, []app.MCPTemplateCandidate{{NodeID: listed, PackID: listed}}, hits)
	_, err = f.pool.Exec(f.ctx, "UPDATE innovation_pack SET listed=false WHERE id=$1", listed)
	require.NoError(t, err)
	hits, err = f.store.SearchTemplateCandidates(f.ctx, ranked, &listed, kinds)
	require.NoError(t, err)
	require.Empty(t, hits)
}
