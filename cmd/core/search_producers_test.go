package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

// producerFixture is core's composition with its services in reach, over the file fixture's space given three stages.
type producerFixture struct {
	*fileFixture
	svc    *app.Services
	store  *postgres.Store
	stages []uuid.UUID
}

// searchFact is one enqueued outbox row of a kind search consumes.
type searchFact struct {
	Kind      string
	Aggregate uuid.UUID
	Subjects  []uuid.UUID
}

func newProducerFixture(t *testing.T) *producerFixture {
	t.Helper()
	p := &producerFixture{}
	p.fileFixture = newFileFixture(t, func(services *app.Services, store *postgres.Store) { p.svc, p.store = services, store })
	_, err := p.pool.Exec(t.Context(), `INSERT INTO choice_set(attribute_type_id,owner_entity_id)
 SELECT id,$1 FROM attribute_type WHERE namespace='core' AND name='stage' ON CONFLICT DO NOTHING`, p.space)
	require.NoError(t, err)
	for i, name := range []string{"Plan", "Build", "Ship"} {
		var stage uuid.UUID
		require.NoError(t, p.pool.QueryRow(t.Context(), `INSERT INTO choice(choice_set_id,value,sort_order,created_by)
 SELECT cs.id,$2,$3,$4 FROM choice_set cs JOIN attribute_type a ON a.id=cs.attribute_type_id
 WHERE cs.owner_entity_id=$1 AND a.namespace='core' AND a.name='stage' RETURNING id`, p.space, name, i, p.admin).Scan(&stage))
		p.stages = append(p.stages, stage)
	}
	return p
}

func (p *producerFixture) as(actor uuid.UUID) context.Context {
	return app.WithActor(context.Background(), app.ActorContext{Requester: actor, Effective: actor})
}

// facts runs the intent and answers the consumed facts it enqueued.
func (p *producerFixture) facts(t *testing.T, intent func() error) []searchFact {
	t.Helper()
	var mark int64
	require.NoError(t, p.pool.QueryRow(t.Context(), `SELECT COALESCE(max(id),0) FROM outbox`).Scan(&mark))
	require.NoError(t, intent())
	rows, err := p.pool.Query(t.Context(), `SELECT kind,aggregate_id,payload FROM outbox WHERE id>$1 AND kind=ANY($2) ORDER BY id`, mark,
		[]string{"entity.changed.v1", "space.created.v1", "activity.subspace.created.v1", "post.published.v1", "post.response.created.v1",
			"identity.registered.v1", "document.deleted.v1"})
	require.NoError(t, err)
	defer rows.Close()
	facts := []searchFact{}
	for rows.Next() {
		var f searchFact
		var payload []byte
		require.NoError(t, rows.Scan(&f.Kind, &f.Aggregate, &payload))
		var refs struct {
			Refs struct{ Subjects []uuid.UUID }
		}
		require.NoError(t, json.Unmarshal(payload, &refs))
		f.Subjects = refs.Refs.Subjects
		facts = append(facts, f)
	}
	return facts
}

func changed(aggregate uuid.UUID) []searchFact {
	return []searchFact{{"entity.changed.v1", aggregate, []uuid.UUID{aggregate}}}
}

// failsWhole runs the intent with its outbox write failing: the intent fails, and neither the fact nor the write it shares
// the transaction with is left (probe reads the written value of id).
func (p *producerFixture) failsWhole(t *testing.T, probe string, id uuid.UUID, intent func() error) {
	t.Helper()
	read := func() (value *string) {
		require.NoError(t, p.pool.QueryRow(t.Context(), probe, id).Scan(&value))
		return value
	}
	before := read()
	name := "InsertOutbox"
	p.faults.fail.Store(&name)
	facts := p.facts(t, func() error {
		require.Error(t, intent())
		return nil
	})
	p.faults.fail.Store(nil)
	require.Empty(t, facts)
	require.Equal(t, before, read(), "the write is rolled back with its fact")
}

const (
	probePosts = `SELECT count(*)::text FROM entity WHERE parent_id=$1 AND entity_type='post'`
	probeName  = `SELECT display_name FROM profile WHERE entity_id=$1`
	probeTags  = `SELECT string_agg(c.value,',') FROM label l JOIN choice c ON c.id=l.value_id WHERE l.entity_id=$1 AND l.actor_id IS NULL`
	probeStage = `SELECT stage_id::text FROM post WHERE id=$1`
	probeType  = `SELECT entity_type::text FROM entity WHERE id=$1`
)

// createPost creates a text callout in the space through the served mutation.
func (p *producerFixture) createPost(t *testing.T, name string, input map[string]any) uuid.UUID {
	t.Helper()
	input["parent"], input["blueprint"] = p.space, postControlsBlueprint("text", name, map[string]any{}, nil)
	answer := p.do(t, p.admin, `mutation($in:CreatePostInput!){createPost(input:$in){node{id}}}`, map[string]any{"in": input})
	require.Empty(t, answer.Errors)
	var data struct {
		CreatePost struct{ Node struct{ ID uuid.UUID } }
	}
	require.NoError(t, json.Unmarshal(answer.Data, &data))
	return data.CreatePost.Node.ID
}

// draftPost is the intent creating a draft callout in the space through the served mutation; created receives its id.
// A draft has no publication fact, so its creation names the post in entity.changed.v1.
func (p *producerFixture) draftPost(t *testing.T, input map[string]any, created *uuid.UUID) func() error {
	return func() error {
		in := map[string]any{"parent": p.space, "publish": false}
		for key, value := range input {
			in[key] = value
		}
		answer := p.do(t, p.admin, `mutation($in:CreatePostInput!){createPost(input:$in){node{id}}}`, map[string]any{"in": in})
		if len(answer.Errors) > 0 {
			return errors.New(answer.Errors[0].Extensions.Code + ": " + answer.Errors[0].Message)
		}
		var data struct {
			CreatePost struct{ Node struct{ ID uuid.UUID } }
		}
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		*created = data.CreatePost.Node.ID
		return nil
	}
}

func TestEntityChangedSpaceUpdate(t *testing.T) {
	t.Parallel()
	p := newProducerFixture(t)
	admin := p.as(p.admin)
	rename := func() error {
		return p.svc.SpaceWrites.UpdateSpace(admin, app.UpdateSpaceInput{ID: p.space, Profile: &app.ProfilePatch{DisplayName: ptr("Renamed space")}})
	}
	p.failsWhole(t, probeName, p.space, rename)
	require.Equal(t, changed(p.space), p.facts(t, rename), "updateSpace writes the profile")
	tags := func() error {
		return p.svc.SpaceWrites.UpdateSpace(admin, app.UpdateSpaceInput{ID: p.space, Tags: []string{"alpha", "beta"}})
	}
	p.failsWhole(t, probeTags, p.space, tags)
	require.Equal(t, changed(p.space), p.facts(t, tags), "updateSpace replaces the tags")
	purpose := func() error {
		answer := p.do(t, p.admin, `mutation($id:UUID!){updateSpace(id:$id,about:{facets:[{namespace:"core",name:"purpose",value:{why:"Searchable reason",who:"Searchable people"}}]}){id}}`,
			map[string]any{"id": p.space})
		if len(answer.Errors) != 0 {
			return errors.New(answer.Errors[0].Extensions.Code)
		}
		return nil
	}
	require.Equal(t, changed(p.space), p.facts(t, purpose), "a purpose-only GraphQL edit emits a fact")
	require.Empty(t, p.facts(t, func() error {
		return p.svc.SpaceWrites.UpdateSpace(admin, app.UpdateSpaceInput{ID: p.space, Settings: json.RawMessage(`{"allow_subspaces":true}`)})
	}), "a settings edit writes no indexed field")
}

func TestEntityChangedPosts(t *testing.T) {
	t.Parallel()
	p := newProducerFixture(t)
	admin := p.as(p.admin)
	var published, draft uuid.UUID
	facts := p.facts(t, func() error { published = p.createPost(t, "Published callout", map[string]any{}); return nil })
	require.Len(t, facts, 1)
	require.Equal(t, []any{"post.published.v1", published}, []any{facts[0].Kind, facts[0].Aggregate}, "a published callout has its bound fact only")
	facts = p.facts(t, func() error { draft = p.createPost(t, "Draft callout", map[string]any{"publish": false}); return nil })
	require.Equal(t, changed(draft), facts, "a draft callout has no publication fact")

	edit := func() error {
		return p.svc.Post.Update(admin, draft, app.UpdatePostInput{Profile: &app.ProfilePatch{DisplayName: ptr("Edited draft")}})
	}
	p.failsWhole(t, probeName, draft, edit)
	require.Equal(t, changed(draft), p.facts(t, edit), "updatePost writes the profile")
	require.Empty(t, p.facts(t, func() error { return p.svc.Post.Update(admin, draft, app.UpdatePostInput{CommentsEnabled: ptr(false)}) }))
	require.Equal(t, changed(p.post), p.facts(t, func() error {
		slots := "PostFramingDocuments"
		p.faults.fail.Store(&slots)
		require.Error(t, p.svc.Post.Update(admin, p.post, app.UpdatePostInput{Content: map[string]any{"clearFraming": true}}),
			"framing whose documents cannot be read is not cleared")
		p.faults.fail.Store(nil)
		return p.svc.Post.Update(admin, p.post, app.UpdatePostInput{Content: map[string]any{"clearFraming": true}})
	}), "clearing the framing changes the post's kind")

	move := func() error {
		_, err := p.svc.Post.Move(admin, draft, nil, &p.stages[2], app.PostMoveFields{})
		return err
	}
	p.failsWhole(t, probeStage, draft, move)
	require.Equal(t, changed(draft), p.facts(t, move), "a move names the moved post; the projection brings its subtree")
	removeStage := func() error { _, err := p.svc.Post.DeleteStage(admin, p.stages[2]); return err }
	reflow := "ReflowStagePosts"
	p.faults.fail.Store(&reflow)
	require.Error(t, removeStage(), "a stage whose posts cannot be reflowed is not removed")
	p.faults.fail.Store(nil)
	p.failsWhole(t, probeStage, draft, removeStage)
	require.Equal(t, changed(draft), p.facts(t, removeStage), "a removed stage's posts are reflowed")

	remove := func() error { _, err := p.svc.Post.Delete(admin, draft); return err }
	p.failsWhole(t, probeType, draft, remove)
	require.Equal(t, changed(draft), p.facts(t, remove), "a deletion names the post; the projection removes what is under it")
}

func TestEntityChangedPostEvent(t *testing.T) {
	t.Parallel()
	p := newProducerFixture(t)
	admin := p.as(p.admin)
	input := map[string]any{"parent": p.space, "blueprint": postControlsBlueprint("event", "Open meeting",
		map[string]any{"starts_on": "2026-12-01", "ends_on": "2026-12-02"}, nil)}
	answer := p.do(t, p.admin, `mutation($in:CreatePostInput!){createPost(input:$in){node{id}}}`, map[string]any{"in": input})
	require.Empty(t, answer.Errors)
	var data struct {
		CreatePost struct{ Node struct{ ID uuid.UUID } }
	}
	require.NoError(t, json.Unmarshal(answer.Data, &data))
	event := data.CreatePost.Node.ID
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	schedule := app.EventWrite{StartsAt: &start, EndsAt: ptr(start.Add(time.Hour)), Timezone: ptr("UTC"), RollUp: ptr(true)}
	require.Empty(t, p.facts(t, func() error { return p.svc.Post.SetEvent(admin, event, schedule) }), "a schedule is not indexed")
	schedule.Location = ptr("Delft")
	locate := func() error { return p.svc.Post.SetEvent(admin, event, schedule) }
	p.failsWhole(t, `SELECT location->>'city' FROM profile WHERE entity_id=$1`, event, locate)
	require.Equal(t, changed(event), p.facts(t, locate), "an event's location is its profile's")
	schedule.Type = ptr("meeting")
	retype := func() error { return p.svc.Post.SetEvent(admin, event, schedule) }
	p.failsWhole(t, probeTags, event, retype)
	require.Equal(t, changed(event), p.facts(t, retype), "an event's type is one of its labels")
}

func TestEntityChangedDocuments(t *testing.T) {
	t.Parallel()
	p := newProducerFixture(t)
	admin := p.as(p.admin)
	var board uuid.UUID
	create := func() error {
		answer := p.do(t, p.admin, `mutation($in:CreateDocumentInput!){createDocument(input:$in){node{id}}}`,
			map[string]any{"in": map[string]any{"parent": p.space, "displayName": "Planning board", "docType": "EXCALIDRAW"}})
		if len(answer.Errors) > 0 {
			return errors.New(answer.Errors[0].Extensions.Code)
		}
		var data struct {
			CreateDocument struct{ Node struct{ ID uuid.UUID } }
		}
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		board = data.CreateDocument.Node.ID
		return nil
	}
	name := "InsertOutbox"
	p.faults.fail.Store(&name)
	require.Error(t, create(), "a document is created with its fact or not at all")
	p.faults.fail.Store(nil)
	facts := p.facts(t, create)
	require.Equal(t, changed(board), facts, "createDocument")

	rename := func() error {
		return p.svc.Document.Update(admin, app.UpdateDocumentInput{ID: board, Profile: &app.ProfilePatch{DisplayName: ptr("Renamed board")}})
	}
	p.failsWhole(t, probeName, board, rename)
	require.Equal(t, changed(board), p.facts(t, rename), "updateDocument writes the profile")
	require.Empty(t, p.facts(t, func() error {
		return p.svc.Document.Update(admin, app.UpdateDocumentInput{ID: board, UpdatePolicy: ptr("admins")})
	}), "the update policy is not indexed")

	file := p.upload(t, p.space, p.admin, "application/vnd.openxmlformats-officedocument.wordprocessingml.document", 0, 0)
	_, err := p.pool.Exec(t.Context(), `UPDATE document SET content_file_id=$2 WHERE id=$1`, board, file)
	require.NoError(t, err)
	save := func() error { return p.store.SaveCollaborationDocument(p.as(p.svc.CoreServiceActor), board, 2, nil) }
	probeVersion := `SELECT content_version::text FROM document WHERE id=$1`
	p.failsWhole(t, probeVersion, board, save)
	require.Equal(t, changed(board), p.facts(t, save), "successful saved metadata commits with the search fact")
	editor := func() error {
		renamed, err := p.store.RenameContentDocument(admin, file, "Editor's name", "Editor's name.docx")
		require.True(t, err != nil || renamed)
		return err
	}
	p.failsWhole(t, probeName, board, editor)
	require.Equal(t, changed(board), p.facts(t, editor), "the editor's rename")

	facts = p.facts(t, func() error {
		_, err := p.svc.Document.Delete(admin, board)
		return err
	})
	require.Len(t, facts, 1)
	require.Equal(t, []any{"document.deleted.v1", board}, []any{facts[0].Kind, facts[0].Aggregate}, "a deletion has its bound fact only")
}

func TestEntityChangedCreations(t *testing.T) {
	t.Parallel()
	p := newProducerFixture(t)
	_, err := p.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'support')`, p.admin)
	require.NoError(t, err)
	var organization uuid.UUID
	create := func() error {
		answer := p.do(t, p.admin, `mutation($blueprint:JSON!){createOrganization(blueprint:$blueprint){node{id}}}`, map[string]any{"blueprint": map[string]any{
			"v": 1, "root": "org", "nodes": []any{map[string]any{"key": "org", "parent": nil, "type": "organization", "attributes": []any{},
				"profile": map[string]any{"display_name": "Searchers " + uuid.NewString()[:8]}, "data": map[string]any{}}},
			"choiceSets": []any{}, "defaults": []any{}, "files": []any{}, "assets": map[string]any{}, "artifacts": map[string]any{}, "bindings": map[string]any{},
			"labels": []any{map[string]any{"owner": "org", "type": "core.tags", "name": "default", "value_text": "Searchable", "sort_order": 1}},
			"links":  []any{}, "references": []any{}}})
		if len(answer.Errors) > 0 {
			return errors.New(answer.Errors[0].Extensions.Code + ": " + answer.Errors[0].Message)
		}
		var data struct {
			CreateOrganization struct{ Node struct{ ID uuid.UUID } }
		}
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		organization = data.CreateOrganization.Node.ID
		return nil
	}
	p.failsWhole(t, `SELECT count(*)::text FROM entity WHERE entity_type='organization' AND created_by=$1`, p.admin, create)
	facts := p.facts(t, create)
	require.Equal(t, changed(organization), facts, "createOrganization, once although its labels are written through setLabels")

	facts = p.facts(t, func() error {
		answer := p.do(t, p.admin, `mutation($input:CreateSpaceInput!){createSpace(input:$input){node{id}}}`, map[string]any{"input": map[string]any{
			"parent": p.space, "blueprint": json.RawMessage(`{"v":1,"root":"s","nodes":[{"key":"s","parent":null,"type":"space","profile":{"display_name":"Child"}}]}`)}})
		require.Empty(t, answer.Errors)
		return nil
	})
	require.Len(t, facts, 1)
	require.Equal(t, "activity.subspace.created.v1", facts[0].Kind, "a subspace has its bound fact only")
}

// TestEntityChangedActors: an actor's own profile and tags, its labels by name, and its park and restore each leave the
// fact in the same transaction, or neither is left.
func TestEntityChangedActors(t *testing.T) {
	t.Parallel()
	p := newProducerFixture(t)
	self := p.as(p.member)
	edit := func() error {
		return p.svc.Actor.UpdateActor(self, app.UpdateActorInput{ID: p.member, Profile: &app.ProfilePatch{Tagline: ptr("Searchable tagline")}})
	}
	p.failsWhole(t, `SELECT tagline FROM profile WHERE entity_id=$1`, p.member, edit)
	require.Equal(t, changed(p.member), p.facts(t, edit), "updateActor writes the profile")
	tags := func() error {
		return p.svc.Actor.UpdateActor(self, app.UpdateActorInput{ID: p.member, Tags: []string{"finder"}})
	}
	p.failsWhole(t, probeTags, p.member, tags)
	require.Equal(t, changed(p.member), p.facts(t, tags), "updateActor replaces the tags")
	require.Empty(t, p.facts(t, func() error { return p.svc.Actor.UpdateActor(self, app.UpdateActorInput{ID: p.member}) }), "nothing indexed changes")
	labels := func() error {
		return p.svc.Actor.SetLabels(self, app.SetLabelsInput{Entity: p.member, Name: ptr("skills"), Values: []string{"seeker"}})
	}
	p.failsWhole(t, `SELECT count(*)::text FROM label WHERE entity_id=$1`, p.member, labels)
	require.Equal(t, changed(p.member), p.facts(t, labels), "setLabels")
	var skills uuid.UUID
	require.NoError(t, p.pool.QueryRow(t.Context(), `SELECT s.id FROM choice_set s JOIN attribute_type a ON a.id=s.attribute_type_id
 WHERE a.namespace='core' AND a.name='skills' AND s.owner_entity_id IS NULL AND s.name='default'`).Scan(&skills))
	inSet := func() error {
		return p.svc.Actor.SetLabels(self, app.SetLabelsInput{Entity: p.member, ChoiceSet: &skills, Values: []string{"scout"}})
	}
	p.failsWhole(t, probeTags, p.member, inSet)
	require.Equal(t, changed(p.member), p.facts(t, inSet), "setLabels with a choice set")

	organizations := make([]uuid.UUID, 2)
	for i := range organizations {
		var err error
		organizations[i], _, err = (app.Creation{Repo: p.store}).CreateOrganization(p.as(p.svc.CoreServiceActor), entity.PlatformID,
			p.svc.CoreServiceActor, nil, app.CreationProfile{Name: "Parked organization " + uuid.NewString()[:8]})
		require.NoError(t, err)
	}
	organization := organizations[0]
	_, err := p.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'users-admin')`, p.admin)
	require.NoError(t, err)
	park := func() error {
		return p.svc.ActorLifecycle.Park(p.as(p.admin), organization, app.ParkActorRequest{Mode: app.ParkKept})
	}
	p.failsWhole(t, probeType, organization, park)
	require.Equal(t, changed(organization), p.facts(t, park), "a parked actor leaves the index")
	restore := func() error { return p.svc.ActorLifecycle.Restore(p.as(p.admin), organization) }
	p.failsWhole(t, probeType, organization, restore)
	require.Equal(t, changed(organization), p.facts(t, restore), "a restored actor returns to it")
	scrub := func() error {
		return p.svc.ActorLifecycle.Park(p.as(p.admin), organizations[1], app.ParkActorRequest{Mode: app.ParkScrub})
	}
	p.failsWhole(t, probeName, organizations[1], scrub)
	require.Equal(t, changed(organizations[1]), p.facts(t, scrub), "a scrubbed actor's profile and labels are erased")
}

// TestEntityChangedSpaceMove: a moved space is named alone; the projection brings what is under it along.
func TestEntityChangedSpaceMove(t *testing.T) {
	t.Parallel()
	p := newProducerFixture(t)
	ctx := t.Context()
	var target, child, grandchild uuid.UUID
	require.NoError(t, p.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),'search-move-target','Move target',
 '{"allow_subspaces":true,"allow_callouts":true,"parent_rights_policy":"inherit","visibility":"active"}',
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),$1)`, p.outsider).Scan(&target))
	require.NoError(t, p.pool.QueryRow(ctx, `SELECT create_space_graph($1,'search-move-child','Moved child',
 '{"allow_subspaces":true,"allow_callouts":true,"parent_rights_policy":"inherit"}',NULL,$2)`, p.space, p.admin).Scan(&child))
	require.NoError(t, p.pool.QueryRow(ctx, `SELECT create_space_graph($1,'search-move-grandchild','Moved grandchild',
 '{"allow_subspaces":true,"allow_callouts":true,"parent_rights_policy":"inherit"}',NULL,$2)`, child, p.admin).Scan(&grandchild))
	_, err := p.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'resource-admin')`, p.admin)
	require.NoError(t, err)
	move := func() error { return p.svc.SpaceWrites.MoveSpace(p.as(p.admin), child, target, nil, false, nil) }
	p.failsWhole(t, `SELECT parent_id::text FROM entity WHERE id=$1`, child, move)
	require.Equal(t, changed(child), p.facts(t, move), "the moved space only, not its subspace")
}

func TestEntityChangedTemplateApplication(t *testing.T) {
	t.Parallel()
	p := newProducerFixture(t)
	ctx := t.Context()
	var template, body, stage, source uuid.UUID
	require.NoError(t, p.pool.QueryRow(ctx, `SELECT create_entity_with_profile('template',$1,'search-flow','Search Template',
NULL,NULL,$2,p_detail=>'{"kind":"space","captured_at":"2026-11-01T12:00:00Z","settings":{"level":1}}')`, p.space, p.admin).Scan(&template))
	require.NoError(t, p.pool.QueryRow(ctx, `SELECT create_space_graph($1,'search-body','Search Body',
'{"allow_callouts":true,"parent_rights_policy":"inherit"}',NULL,$2)`, template, p.admin).Scan(&body))
	_, err := p.pool.Exec(ctx, `INSERT INTO choice_set(attribute_type_id,owner_entity_id)
 SELECT id,$1 FROM attribute_type WHERE namespace='core' AND name='stage' ON CONFLICT DO NOTHING`, body)
	require.NoError(t, err)
	require.NoError(t, p.pool.QueryRow(ctx, `INSERT INTO choice(choice_set_id,value,sort_order,created_by)
 SELECT cs.id,'Plan',0,$2 FROM choice_set cs JOIN attribute_type a ON a.id=cs.attribute_type_id
 WHERE cs.owner_entity_id=$1 AND a.namespace='core' AND a.name='stage' RETURNING id`, body, p.admin).Scan(&stage))
	require.NoError(t, p.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind,stage_id)
 SELECT create_entity_with_profile('post',$1,NULL,'Template callout',NULL,NULL,$2),'text',$3 RETURNING id`, body, p.admin, stage).Scan(&source))
	callouts := func() (ids []uuid.UUID) {
		rows, err := p.pool.Query(ctx, `SELECT p.id FROM post p JOIN entity e USING(id) WHERE e.parent_id=$1 AND e.entity_type='post' ORDER BY p.id`, p.space)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			require.NoError(t, rows.Scan(&id))
			ids = append(ids, id)
		}
		return ids
	}
	reflowed := p.createPost(t, "Callout on removed stage", map[string]any{})
	_, err = p.pool.Exec(ctx, "UPDATE post SET stage_id=CASE WHEN id=$1 THEN $3::uuid ELSE $4::uuid END WHERE id IN ($1,$2)",
		p.post, reflowed, p.stages[0], p.stages[1])
	require.NoError(t, err)
	apply := func(mode string) func() error {
		return func() error {
			stats := &app.SQLStats{}
			_, err := p.svc.TemplateWrites.ApplyTemplate(app.WithSQLStats(p.as(p.admin), stats), p.space, template, mode)
			queries, _ := stats.Snapshot()
			t.Logf("applyTemplate %s: %d SQL sends", mode, queries+stats.Controls())
			return err
		}
	}
	assertFailedTemplateReplacements(t, p, template, reflowed, callouts)
	added := p.facts(t, apply("add"))
	require.Len(t, added, 1)
	require.Equal(t, p.space, added[0].Aggregate)
	before := callouts()
	require.Contains(t, before, p.post)
	written := slices.DeleteFunc(slices.Clone(before), func(id uuid.UUID) bool { return id == p.post })
	require.Contains(t, written, reflowed)
	require.ElementsMatch(t, append([]uuid.UUID{p.space}, written...), added[0].Subjects, "the copied and reflowed callouts, excluding the unchanged one")
	replaced := p.facts(t, apply("replace"))
	require.Len(t, replaced, 1)
	require.ElementsMatch(t, append(append([]uuid.UUID{p.space}, before...), callouts()...), replaced[0].Subjects, "the retired callouts and the created ones")
	before = callouts()
	deleted := p.facts(t, apply("delete"))
	require.Len(t, deleted, 1)
	require.Empty(t, callouts())
	require.ElementsMatch(t, append([]uuid.UUID{p.space}, before...), deleted[0].Subjects, "the retired callouts")
	_, err = p.pool.Exec(ctx, "DELETE FROM entity WHERE id=$1", source)
	require.NoError(t, err)
	require.Equal(t, changed(p.space), p.facts(t, apply("add")), "a flow with no source posts has no copied subjects")
	require.Empty(t, callouts())
}

func assertFailedTemplateReplacements(t *testing.T, p *producerFixture, template, reflowed uuid.UUID, callouts func() []uuid.UUID) {
	t.Helper()
	const mutation = `mutation($space:UUID!,$template:UUID!){applyTemplate(target:$space,template:$template,mode:"replace"){node{id}}}`
	before := callouts()
	for _, name := range []string{"WritePostChildren", "LastSpacePostOrder", "GraphSourceKeys", "GraphSourceReferences", "ReadPostTemplateBody"} {
		t.Run(name, func(t *testing.T) {
			facts := p.facts(t, func() error {
				p.faults.fail.Store(&name)
				defer p.faults.fail.Store(nil)
				reply := p.do(t, p.admin, mutation, map[string]any{"space": p.space, "template": template})
				require.NotEmpty(t, reply.Errors)
				return nil
			})
			require.Empty(t, facts)
			require.ElementsMatch(t, before, callouts(), "retirement and copies roll back together")
			var stage uuid.UUID
			require.NoError(t, p.pool.QueryRow(t.Context(), "SELECT stage_id FROM post WHERE id=$1", reflowed).Scan(&stage))
			require.Equal(t, p.stages[1], stage, "the failed replacement keeps the old workflow")
		})
	}
}

// TestEntityChangedPostCreationWrites: each write a callout's creation makes beside its entity — an adopted draft
// document, the blueprint's tags, the event's location, the tags copied from a post template — leaves the creation's
// fact in the same transaction, or neither is left.
func TestEntityChangedPostCreationWrites(t *testing.T) {
	t.Parallel()
	p := newProducerFixture(t)
	admin := p.as(p.admin)
	require.NoError(t, p.svc.SpaceWrites.UpdateSpace(admin, app.UpdateSpaceInput{ID: p.space, Tags: []string{"searchable"}}),
		"the platform tag a blueprint label names")

	t.Run("a draft document adopted as the content", func(t *testing.T) {
		answer := p.do(t, p.admin, `mutation($in:CreateDocumentInput!){createDocument(input:$in){node{id}}}`, map[string]any{"in": map[string]any{
			"parent": p.space, "displayName": "Draft board", "docType": "EXCALIDRAW", "draft": true, "draftPurpose": "CALLOUT_DRAFT"}})
		require.Empty(t, answer.Errors)
		var data struct {
			CreateDocument struct{ Node struct{ ID uuid.UUID } }
		}
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		draft := data.CreateDocument.Node.ID
		blueprint := postControlsBlueprint("document", "Adopting callout", map[string]any{}, nil)
		blueprint["nodes"] = append(blueprint["nodes"].([]any), map[string]any{
			"key": "body", "parent": "post", "type": "document", "role": "CONTENT", "adopt": draft})
		var post uuid.UUID
		create := p.draftPost(t, map[string]any{"blueprint": blueprint}, &post)
		p.failsWhole(t, `SELECT parent_id::text FROM entity WHERE id=$1`, draft, create)
		facts := p.facts(t, create)
		require.Equal(t, changed(post), facts, "the adoption moves the draft under the post its fact names")
		var parent uuid.UUID
		require.NoError(t, p.pool.QueryRow(t.Context(), `SELECT parent_id FROM entity WHERE id=$1`, draft).Scan(&parent))
		require.Equal(t, post, parent)
		for _, name := range []string{"DeleteDocumentAttestations", "InsertOutbox", "ClearPostCarriers"} {
			t.Run(name, func(t *testing.T) {
				facts := p.facts(t, func() error {
					p.faults.fail.Store(&name)
					defer p.faults.fail.Store(nil)
					answer := p.do(t, p.admin, `mutation($id:UUID!){updatePost(id:$id,content:{clearFraming:true}){node{id}}}`,
						map[string]any{"id": post})
					require.NotEmpty(t, answer.Errors)
					return nil
				})
				require.Empty(t, facts)
				var retained uuid.UUID
				require.NoError(t, p.pool.QueryRow(t.Context(), "SELECT parent_id FROM entity JOIN document USING(id) WHERE id=$1", draft).Scan(&retained))
				require.Equal(t, post, retained, "a failed clear leaves the framing document attached")
			})
		}

		stats := &app.SQLStats{}
		cleared := p.facts(t, func() error {
			return p.svc.Post.Update(app.WithSQLStats(admin, stats), post, app.UpdatePostInput{Content: map[string]any{"clearFraming": true}})
		})
		queries, _ := stats.Snapshot()
		t.Logf("clearFraming with a content document: %d SQL sends", queries+stats.Controls())
		require.Equal(t, []searchFact{
			{"document.deleted.v1", draft, []uuid.UUID{draft}},
			{"entity.changed.v1", post, []uuid.UUID{post}},
		}, cleared)
	})

	t.Run("a template framing edit retires an imported carrier", func(t *testing.T) {
		ctx := t.Context()
		var template, body, document uuid.UUID
		require.NoError(t, p.pool.QueryRow(ctx, `SELECT create_entity_with_profile('template',$1,NULL,'Imported template',
NULL,NULL,$2,p_detail=>'{"kind":"post","captured_at":"2026-11-01T12:00:00Z"}')`, p.space, p.admin).Scan(&template))
		require.NoError(t, p.pool.QueryRow(ctx, `SELECT create_entity_with_profile('post',$1,NULL,'Imported body',
NULL,NULL,$2,p_detail=>'{"content_kind":"text","settings":{},"response_policy":{}}')`, template, p.admin).Scan(&body))
		require.NoError(t, p.pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
 SELECT create_entity_with_profile('document',$1,NULL,'Imported board',NULL,NULL,$2,'excalidraw'),'excalidraw','content'
 RETURNING id`, body, p.admin).Scan(&document))
		content := func() map[string]any {
			return map[string]any{"templateBody": map[string]any{"kind": "gallery"}}
		}
		p.failsWhole(t, probeType, document, func() error {
			reply := p.do(t, p.admin, `mutation($id:UUID!,$content:JSON!){updatePost(id:$id,content:$content){node{id}}}`,
				map[string]any{"id": body, "content": content()})
			if len(reply.Errors) != 0 {
				return errors.New(reply.Errors[0].Extensions.Code)
			}
			return nil
		})
		stats := &app.SQLStats{}
		facts := p.facts(t, func() error {
			return p.svc.Post.Update(app.WithSQLStats(admin, stats), body, app.UpdatePostInput{Content: content()})
		})
		queries, _ := stats.Snapshot()
		t.Logf("template framing edit with a content document: %d SQL sends", queries+stats.Controls())
		require.Equal(t, []searchFact{
			{"document.deleted.v1", document, []uuid.UUID{document}},
		}, facts)
	})

	t.Run("the blueprint's tags", func(t *testing.T) {
		blueprint := postControlsBlueprint("text", "Tagged callout", map[string]any{}, nil)
		blueprint["labels"] = []any{map[string]any{"owner": "post", "type": "core.tags", "name": "default", "value_text": "searchable"}}
		var post uuid.UUID
		create := p.draftPost(t, map[string]any{"blueprint": blueprint}, &post)
		p.failsWhole(t, probePosts, p.space, create)
		facts := p.facts(t, create)
		require.Equal(t, changed(post), facts)
		var tags *string
		require.NoError(t, p.pool.QueryRow(t.Context(), probeTags, post).Scan(&tags))
		require.Equal(t, ptr("searchable"), tags)
	})

	t.Run("the event's location", func(t *testing.T) {
		blueprint := postControlsBlueprint("event", "Located meeting", map[string]any{"starts_on": "2026-12-01", "ends_on": "2026-12-02"}, nil)
		blueprint["nodes"].([]any)[0].(map[string]any)["profile"].(map[string]any)["location"] = map[string]any{"city": "Delft"}
		var event uuid.UUID
		create := p.draftPost(t, map[string]any{"blueprint": blueprint}, &event)
		p.failsWhole(t, probePosts, p.space, create)
		facts := p.facts(t, create)
		require.Equal(t, changed(event), facts)
		var city *string
		require.NoError(t, p.pool.QueryRow(t.Context(), `SELECT location->>'city' FROM profile WHERE entity_id=$1`, event).Scan(&city))
		require.Equal(t, ptr("Delft"), city)
	})

	t.Run("the tags of a post template", func(t *testing.T) {
		var template, body uuid.UUID
		require.NoError(t, p.pool.QueryRow(t.Context(), `SELECT create_entity_with_profile('template',$1,NULL,'Tagged template',
NULL,NULL,$2,p_detail=>'{"kind":"post","captured_at":"2026-11-01T12:00:00Z"}')`, p.space, p.admin).Scan(&template))
		require.NoError(t, p.pool.QueryRow(t.Context(), `SELECT create_entity_with_profile('post',$1,NULL,'Tagged body',
NULL,NULL,$2,p_detail=>'{"content_kind":"text","settings":{},"response_policy":{}}')`, template, p.admin).Scan(&body))
		_, err := p.pool.Exec(t.Context(), `INSERT INTO label(entity_id,value_id,sort_order) SELECT $1,l.value_id,0 FROM label l
 WHERE l.entity_id=$2 AND l.actor_id IS NULL`, body, p.space)
		require.NoError(t, err)
		var post uuid.UUID
		create := p.draftPost(t, map[string]any{"template": template, "blueprint": map[string]any{"root": "post", "nodes": []any{
			map[string]any{"key": "post", "parent": nil, "profile": map[string]any{"display_name": "From the tagged template"}}}}}, &post)
		p.failsWhole(t, probePosts, p.space, create)
		facts := p.facts(t, create)
		require.Equal(t, changed(post), facts)
		var tags *string
		require.NoError(t, p.pool.QueryRow(t.Context(), probeTags, post).Scan(&tags))
		require.Equal(t, ptr("searchable"), tags, "the template's tags are copied")
	})
}

// TestEntityChangedSpaceCreationWrites: a space created through createSpace, top-level on an account or as a subspace,
// copies its template into the new space and writes the supplied description; each leaves its bound creation fact naming
// the space in the same transaction, or neither is left.
func TestEntityChangedSpaceCreationWrites(t *testing.T) {
	t.Parallel()
	p := newProducerFixture(t)
	var account uuid.UUID
	require.NoError(t, p.pool.QueryRow(t.Context(), `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, p.admin).Scan(&account))
	_, err := p.pool.Exec(t.Context(), `WITH p AS (INSERT INTO license_plan(name,scope) VALUES($1,'account') RETURNING id),
 e AS (INSERT INTO plan_entitlement(plan_id,entitlement,quantity) SELECT id,'account-space-free',1 FROM p)
 INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$2 FROM p`, "search-"+uuid.NewString(), account)
	require.NoError(t, err)
	for _, c := range []struct {
		name, fact string
		input      map[string]any
	}{
		{"top-level", "space.created.v1", map[string]any{"account": account}},
		{"subspace", "activity.subspace.created.v1", map[string]any{"parent": p.space}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var space uuid.UUID
			c.input["blueprint"] = map[string]any{"v": 1, "root": "s", "nodes": []any{map[string]any{"key": "s", "parent": nil, "type": "space",
				"profile": map[string]any{"display_name": "Created " + c.name, "description": "Searchable description"}}}}
			create := func() error {
				answer := p.do(t, p.admin, `mutation($input:CreateSpaceInput!){createSpace(input:$input){node{id}}}`, map[string]any{"input": c.input})
				if len(answer.Errors) > 0 {
					return errors.New(answer.Errors[0].Extensions.Code + ": " + answer.Errors[0].Message)
				}
				var data struct {
					CreateSpace struct{ Node struct{ ID uuid.UUID } }
				}
				require.NoError(t, json.Unmarshal(answer.Data, &data))
				space = data.CreateSpace.Node.ID
				return nil
			}
			p.failsWhole(t, `SELECT count(*)::text FROM entity WHERE entity_type='space' AND created_by=$1`, p.admin, create)
			facts := p.facts(t, create)
			require.Len(t, facts, 1)
			require.Equal(t, []any{c.fact, space}, []any{facts[0].Kind, facts[0].Aggregate}, "the space's bound creation fact")
			var description *string
			require.NoError(t, p.pool.QueryRow(t.Context(), `SELECT description FROM profile WHERE entity_id=$1`, space).Scan(&description))
			require.Equal(t, ptr("Searchable description"), description, "the template copy writes the supplied description")
		})
	}
}

func TestEntityChangedCatalogueTemplates(t *testing.T) {
	t.Parallel()
	p := newProducerFixture(t)
	_, err := p.pool.Exec(t.Context(), `WITH plan AS (
 INSERT INTO license_plan(name,scope) VALUES('Template search', 'space') RETURNING id
), entitlement AS (
 INSERT INTO plan_entitlement(plan_id,entitlement,quantity) SELECT id,'space-flag-save-as-template',1 FROM plan
) INSERT INTO plan_assignment(plan_id,target_entity_id) SELECT id,$1 FROM plan`, p.space)
	require.NoError(t, err)
	source := p.createPost(t, "Template source", map[string]any{})
	call := func(document string, vars map[string]any, id *uuid.UUID) func() error {
		return func() error {
			answer := p.do(t, p.admin, document, vars)
			if len(answer.Errors) != 0 {
				return errors.New(answer.Errors[0].Message)
			}
			if id != nil {
				var data struct {
					Result struct{ Node struct{ ID uuid.UUID } }
				}
				require.NoError(t, json.Unmarshal(answer.Data, &data))
				*id = data.Result.Node.ID
				require.NotEqual(t, uuid.Nil, *id)
			}
			return nil
		}
	}
	var section uuid.UUID
	create := call(`mutation($scope:UUID!){result:createTemplate(scope:$scope,kind:RESPONSE_DEFAULT,
 about:{displayName:"Search default"},init:{section:{value:"A default response"}}){node{id}}}`, map[string]any{"scope": p.space}, &section)
	facts := p.facts(t, create)
	require.Equal(t, changed(section), facts)

	var captured uuid.UUID
	capture := call(`mutation($scope:UUID!,$source:UUID!){result:createTemplate(scope:$scope,kind:POST,source:$source,
 about:{displayName:"Search captured post"}){node{id}}}`, map[string]any{"scope": p.space, "source": source}, &captured)
	facts = p.facts(t, capture)
	require.Contains(t, facts, changed(captured)[0])

	refresh := call(`mutation($id:UUID!,$source:UUID!){updateTemplate(input:{id:$id,source:$source}){node{id}}}`,
		map[string]any{"id": captured, "source": source}, nil)
	require.Contains(t, p.facts(t, refresh), changed(captured)[0])

	edit := call(`mutation($id:UUID!){updateTemplate(input:{id:$id,about:{displayName:"New search title"},tags:["template-search"]}){node{id}}}`,
		map[string]any{"id": section}, nil)
	p.failsWhole(t, probeName, section, edit)
	require.Equal(t, changed(section), p.facts(t, edit))

	remove := call(`mutation($id:UUID!){deleteTemplate(id:$id){deletedId}}`, map[string]any{"id": section}, nil)
	p.failsWhole(t, probeType, section, remove)
	require.Contains(t, p.facts(t, remove), changed(section)[0])
}
