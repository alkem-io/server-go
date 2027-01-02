package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/testkit"
)

func postControlsBlueprint(kind, name string, data map[string]any, choiceSets []any) map[string]any {
	data["content_kind"] = kind
	data["settings"] = map[string]any{}
	if data["response_policy"] == nil {
		data["response_policy"] = map[string]any{}
	}
	if choiceSets == nil {
		choiceSets = []any{}
	}
	return map[string]any{
		"v": 1, "root": "post", "nodes": []any{map[string]any{
			"key": "post", "parent": nil, "type": "post", "data": data,
			"profile": map[string]any{"display_name": name}, "attributes": []any{},
		}},
		"choiceSets": choiceSets, "labels": []any{}, "references": []any{}, "links": []any{},
		"defaults": []any{}, "files": []any{}, "assets": map[string]any{}, "artifacts": map[string]any{},
		"bindings": map[string]any{"assets": map[string]any{}, "documents": map[string]any{}},
	}
}

func postControlsStage(t *testing.T, f *documentFixture) uuid.UUID {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), `INSERT INTO choice_set(attribute_type_id,owner_entity_id)
SELECT id,$1 FROM attribute_type WHERE namespace='core' AND name='stage' ON CONFLICT DO NOTHING`, f.space)
	require.NoError(t, err)
	var stage uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO choice(choice_set_id,value,sort_order,created_by)
SELECT cs.id,'Fixture phase',-1,$2 FROM choice_set cs JOIN attribute_type a ON a.id=cs.attribute_type_id
WHERE cs.owner_entity_id=$1 AND a.namespace='core' AND a.name='stage' RETURNING id`, f.space, f.admin).Scan(&stage))
	return stage
}

const postControlsCreateMutation = `mutation($in:CreatePostInput!){createPost(input:$in){node{id}}}`

func postControlsCreate(t *testing.T, f *documentFixture, actor, parent uuid.UUID, blueprint map[string]any) (uuid.UUID, []string) {
	t.Helper()
	var data struct {
		CreatePost struct{ Node struct{ ID uuid.UUID } }
	}
	codes := f.call(t, actor, postControlsCreateMutation, map[string]any{
		"in": map[string]any{"parent": parent, "blueprint": blueprint},
	}, &data)
	return data.CreatePost.Node.ID, codes
}

// postWriteAcrossCohorts keeps the operation input identical for all four callers.
// Reads of the resulting state live in each test, beside the action they witness.
func postWriteAcrossCohorts(t *testing.T, f *documentFixture, name, document string, variables map[string]any, member string) (map[string]any, map[string]any) {
	t.Helper()
	var memberData, adminData map[string]any
	passed := true
	for _, c := range []struct {
		name   string
		actor  uuid.UUID
		err    string
		output *map[string]any
	}{
		{"anonymous", entity.AnonymousActorID, "FORBIDDEN", nil},
		{"outsider", f.outsider, "NOT_FOUND", nil},
		{"member", f.member, member, &memberData},
		{"administrator", f.admin, "", &adminData},
	} {
		if !t.Run(name+"/"+c.name, func(t *testing.T) {
			output := c.output
			if output == nil {
				output = new(map[string]any)
			}
			codes := f.call(t, c.actor, document, variables, output)
			if c.err == "" {
				require.Empty(t, codes)
			} else {
				require.Equal(t, []string{c.err}, codes)
			}
		}) {
			passed = false
		}
	}
	if !passed {
		t.FailNow()
	}
	return memberData, adminData
}

func createdPostID(t *testing.T, result map[string]any) uuid.UUID {
	t.Helper()
	node := result["createPost"].(map[string]any)["node"].(map[string]any)
	id, err := uuid.Parse(node["id"].(string))
	require.NoError(t, err)
	return id
}

func createPostAcrossCohorts(t *testing.T, f *documentFixture, name string, parent uuid.UUID, blueprint map[string]any, member string) (map[string]any, map[string]any) {
	t.Helper()
	return postWriteAcrossCohorts(t, f, name, postControlsCreateMutation, map[string]any{
		"in": map[string]any{"parent": parent, "blueprint": blueprint},
	}, member)
}

func TestCoreEventCreateUsesCalendarCreateAcrossCohorts(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	stage := postControlsStage(t, f)
	// The space's first flow state takes no new posts: a calendar event is not placed in a flow state (legacy kept events on
	// the space's calendar, calendar.service.ts:128-169), so it is still created, while a callout is refused.
	_, err := f.pool.Exec(t.Context(), `UPDATE choice SET settings=settings||'{"allow_new_posts":false}'::jsonb WHERE id=$1`, stage)
	require.NoError(t, err)
	_, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", "Callout in a closed state", map[string]any{}, nil))
	require.Equal(t, []string{"FORBIDDEN"}, codes)
	blueprint := postControlsBlueprint("event", "Open meeting", map[string]any{
		"starts_on": "2026-12-01", "ends_on": "2026-12-02",
	}, nil)
	_, created := createPostAcrossCohorts(t, f, "create event", f.space, blueprint, "FORBIDDEN")
	id := createdPostID(t, created)
	var gotStage *uuid.UUID
	var day string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT stage_id,starts_on::text FROM post WHERE id=$1`, id).Scan(&gotStage, &day))
	require.Nil(t, gotStage, "an event is in no flow state")
	require.Equal(t, "2026-12-01", day)

	// The type is the platform's core.event_type vocabulary, as imported posts store it: an imported type is replaced, not
	// kept beside the new one, and a value outside the vocabulary is refused.
	_, err = f.pool.Exec(t.Context(), `INSERT INTO label(entity_id,value_id,sort_order) SELECT $1,c.id,0 FROM choice c
 JOIN choice_set s ON s.id=c.choice_set_id JOIN attribute_type a ON a.id=s.attribute_type_id
 WHERE a.namespace='core' AND a.name='event_type' AND s.owner_entity_id=platform_id() AND c.value='meeting'`, id)
	require.NoError(t, err)
	var typed map[string]any
	const setType = `mutation($id:UUID!,$type:String!){setEvent(post:$id,input:{startsAt:"2026-12-01T12:00:00Z",
 endsAt:"2026-12-01T13:00:00Z",timezone:"UTC",location:"Delft",type:$type}){id}}`
	require.Empty(t, f.call(t, f.admin, setType, map[string]any{"id": id, "type": "deadline"}, &typed))
	var types []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT array_agg(c.value ORDER BY c.value) FROM label l JOIN choice c ON c.id=l.value_id
 JOIN choice_set s ON s.id=c.choice_set_id JOIN attribute_type a ON a.id=s.attribute_type_id
 WHERE l.entity_id=$1 AND a.namespace='core' AND a.name='event_type' AND s.owner_entity_id=platform_id()`, id).Scan(&types))
	require.Equal(t, []string{"deadline"}, types)
	var stray int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM label l JOIN choice c ON c.id=l.value_id
 JOIN choice_set s ON s.id=c.choice_set_id JOIN attribute_type a ON a.id=s.attribute_type_id
 WHERE l.entity_id=$1 AND a.namespace='core' AND a.name='event_type' AND s.owner_entity_id IS DISTINCT FROM platform_id()`, id).Scan(&stray))
	require.Zero(t, stray, "no type outside the platform vocabulary")
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, setType, map[string]any{"id": id, "type": "party"}, &typed))
	edit := `mutation($id:UUID!){setEvent(post:$id,input:{startsAt:"2026-12-01T12:00:00Z",endsAt:"2026-12-01T13:00:00Z",timezone:"UTC",rollUp:true,location:"Delft"}){id content{... on EventContent{allDay timezone rollUp}}}}`
	_, data := postWriteAcrossCohorts(t, f, "edit event", edit, map[string]any{"id": id}, "FORBIDDEN")
	content := data["setEvent"].(map[string]any)["content"]
	require.Equal(t, map[string]any{"allDay": false, "timezone": "UTC", "rollUp": true}, content)
	var timed, rollUp bool
	var location string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT p.starts_at IS NOT NULL AND p.starts_on IS NULL,p.roll_up,profile.location->>'city'
FROM post p JOIN profile ON profile.entity_id=p.id WHERE p.id=$1`, id).Scan(&timed, &rollUp, &location))
	require.True(t, timed)
	require.True(t, rollUp)
	require.Equal(t, "Delft", location)
	var room uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT r.id FROM room r JOIN entity e ON e.id=r.id WHERE e.parent_id=$1`, id).Scan(&room))
	postWriteAcrossCohorts(t, f, "delete event", `mutation($id:UUID!){deletePost(id:$id){deletedId}}`, map[string]any{"id": id}, "FORBIDDEN")
	var retired int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM entity WHERE id=ANY($1::uuid[]) AND entity_type='tombstone'`,
		[]uuid.UUID{id, room}).Scan(&retired))
	require.Equal(t, 2, retired)
}

func TestCorePostStagesResponsesAndReactions(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	faults := &fileFaults{}
	f := documentFixtureWithSQLStats(t, true, faults)
	first := postControlsStage(t, f)
	var data map[string]any
	stageInput := map[string]any{"owner": f.space, "in": map[string]any{"name": "Second phase", "settings": map[string]any{"visible": true}}}
	upsert := `mutation($owner:UUID!,$in:StageInput!){upsertStage(owner:$owner,input:$in){id}}`
	postWriteAcrossCohorts(t, f, "create stage", upsert, stageInput, "FORBIDDEN")
	var second uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT c.id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id
WHERE s.owner_entity_id=$1 AND c.value='Second phase'`, f.space).Scan(&second))

	current := `mutation($space:UUID!,$stage:UUID!){setCurrentStage(space:$space,stage:$stage){id}}`
	currentInput := map[string]any{"space": f.space, "stage": second}
	postWriteAcrossCohorts(t, f, "set current stage", current, currentInput, "FORBIDDEN")
	sequence := `mutation($in:ReorderInput!){reorderStages(input:$in){id}}`
	sequenceInput := map[string]any{"in": map[string]any{"parent": f.space, "ids": []uuid.UUID{second, first}}}
	postWriteAcrossCohorts(t, f, "reorder stages", sequence, sequenceInput, "FORBIDDEN")
	var selected uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT current_stage_id FROM space WHERE id=$1`, f.space).Scan(&selected))
	require.Equal(t, second, selected)

	newParent := func(name string) uuid.UUID {
		id, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", name, map[string]any{
			"response_kind": "text", "response_policy": map[string]any{"who": "members", "accept_new": true},
		}, nil))
		require.Empty(t, codes)
		return id
	}
	source, target := newParent("Source callout"), newParent("Target callout")
	memberResponse, _ := createPostAcrossCohorts(t, f, "create text response", source,
		postControlsBlueprint("text", "Member response", map[string]any{}, nil), "")
	response := createdPostID(t, memberResponse)
	moving := `mutation($id:UUID!,$parent:UUID!){movePost(id:$id,parent:$parent){post{id}}}`
	moveInput := map[string]any{"id": response, "parent": target}
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.member, moving, moveInput, &data))
	require.Equal(t, []string{"NOT_FOUND"}, f.call(t, f.outsider, moving, moveInput, &data))
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, entity.AnonymousActorID, moving, moveInput, &data))
	require.Empty(t, f.call(t, f.admin, moving, moveInput, &data))
	var storedParent uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT parent_id FROM entity WHERE id=$1`, response).Scan(&storedParent))
	require.Equal(t, target, storedParent)

	order := `mutation($in:ReorderInput!){reorderPosts(input:$in){id}}`
	postWriteAcrossCohorts(t, f, "reorder responses", order,
		map[string]any{"in": map[string]any{"parent": target, "ids": []uuid.UUID{response}}}, "FORBIDDEN")

	// Platform resource-admin MOVE on a response does
	// not give the actor UPDATE on the destination's ordinary post.
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role)
VALUES($1,platform_id(),'resource-admin')`, f.member)
	require.NoError(t, err)
	destinationCan := `query($id:UUID!){post(id:$id){can{update}}}`
	require.Empty(t, f.call(t, f.member, destinationCan, map[string]any{"id": source}, &data))
	require.Equal(t, false, data["post"].(map[string]any)["can"].(map[string]any)["update"])
	require.Empty(t, f.call(t, f.member, moving, map[string]any{"id": response, "parent": source}, &data))
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT parent_id FROM entity WHERE id=$1`, response).Scan(&storedParent))
	require.Equal(t, source, storedParent)

	t.Run("selected move result", func(t *testing.T) {
		const typenameOnly = `mutation($id:UUID!,$parent:UUID!,$hide:Boolean!){
 movePost(id:$id,parent:$parent){__typename post @skip(if:$hide){id} fromParent @skip(if:$hide){id}}
}`
		faults.fail.Store(new("ReadPosts"))
		codes := f.call(t, f.admin, typenameOnly, map[string]any{"id": response, "parent": target, "hide": true}, &data)
		faults.fail.Store(nil)
		require.Empty(t, codes)
		require.Equal(t, map[string]any{"__typename": "MovePostResult"}, data["movePost"])
		var face struct {
			MovePost struct {
				Old     struct{ ID uuid.UUID }
				Details struct{ About struct{ DisplayName string } }
			}
		}
		const formerParent = `mutation($id:UUID!,$parent:UUID!){
 movePost(id:$id,parent:$parent){...ParentID details:fromParent{about{displayName}}}
}
fragment ParentID on MovePostResult{old:fromParent{id}}`
		require.Empty(t, f.call(t, f.admin, formerParent, map[string]any{"id": response, "parent": source}, &face))
		require.Equal(t, target, face.MovePost.Old.ID)
		require.Equal(t, "Target callout", face.MovePost.Details.About.DisplayName)
	})
	t.Run("aliased move result pages", func(t *testing.T) {
		callout := newParent("Paged callout")
		for _, title := range []string{"First response", "Second response"} {
			_, codes := postControlsCreate(t, f, f.admin, callout, postControlsBlueprint("text", title, map[string]any{}, nil))
			require.Empty(t, codes)
		}
		type page struct {
			Edges []struct{ Node struct{ ID uuid.UUID } }
		}
		var result struct {
			MovePost struct{ Small, Large struct{ Responses page } }
		}
		const windows = `mutation($id:UUID!,$stage:UUID!){
 movePost(id:$id,stage:$stage){
  small:post{responses(first:1){edges{node{id}}}}
  large:post{responses(first:2){edges{node{id}}}}
 }
}`
		require.Empty(t, f.call(t, f.admin, windows, map[string]any{"id": callout, "stage": second}, &result))
		require.Len(t, result.MovePost.Small.Responses.Edges, 1)
		require.Len(t, result.MovePost.Large.Responses.Edges, 2)
		require.Equal(t, result.MovePost.Small.Responses.Edges[0], result.MovePost.Large.Responses.Edges[0])
		var movedStage uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT stage_id FROM post WHERE id=$1`, callout).Scan(&movedStage))
		require.Equal(t, second, movedStage)
	})

	moveStage := `mutation($id:UUID!,$stage:UUID!){movePost(id:$id,stage:$stage){post{id} from{id} to{id}}}`
	postWriteAcrossCohorts(t, f, "move post between stages", moveStage,
		map[string]any{"id": source, "stage": second}, "FORBIDDEN")
	removeStage := `mutation($id:UUID!){deleteStage(id:$id){id}}`
	postWriteAcrossCohorts(t, f, "delete stage", removeStage, map[string]any{"id": second}, "FORBIDDEN")
	var reflowed uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT stage_id FROM post WHERE id=$1`, source).Scan(&reflowed))
	require.Equal(t, first, reflowed)
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT current_stage_id FROM space WHERE id=$1`, f.space).Scan(&selected))
	require.Equal(t, first, selected)

	var emoji string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT c.value FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id
JOIN attribute_type a ON a.id=cs.attribute_type_id WHERE a.namespace='core' AND a.name='reaction' LIMIT 1`).Scan(&emoji))
	react := `mutation($id:UUID!,$emoji:String){react(post:$id,emoji:$emoji){id reactions{total myReactionEmoji allowed}}}`
	memberData, _ := postWriteAcrossCohorts(t, f, "add reaction", react,
		map[string]any{"id": source, "emoji": emoji}, "")
	summary := memberData["react"].(map[string]any)["reactions"].(map[string]any)
	require.Equal(t, emoji, summary["myReactionEmoji"])
	require.EqualValues(t, 1, summary["total"])
	require.Contains(t, summary["allowed"], emoji)
	_, adminData := postWriteAcrossCohorts(t, f, "remove reaction", react, map[string]any{"id": source}, "")
	summary = adminData["react"].(map[string]any)["reactions"].(map[string]any)
	require.Nil(t, summary["myReactionEmoji"])
	require.EqualValues(t, 0, summary["total"])
	var signals int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind='post.changed.v1'`, source).Scan(&signals))
	require.Equal(t, 4, signals)
}

func TestCoreLinkResponseUsesCurrentAdmissionAndEditsItsLink(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	parent, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", "Link collection", map[string]any{
		"response_kind": "link", "response_policy": map[string]any{"who": "admins", "accept_new": true},
	}, nil))
	require.Empty(t, codes)
	create := postControlsBlueprint("link", "Member link", map[string]any{}, nil)
	// The link role travels by its declared name (core.link_role); the server resolves this database's attribute id.
	create["links"] = []any{map[string]any{"owner": "post", "role": "item", "uri": "https://example.test/initial"}}
	unknown := postControlsBlueprint("link", "Unknown role link", map[string]any{}, nil)
	unknown["links"] = []any{
		map[string]any{"owner": "post", "role": "item", "uri": "https://example.test/item"},
		map[string]any{"owner": "post", "role": "no-such-role", "uri": "https://example.test/other", "sort_order": 1},
	}
	_, codes = postControlsCreate(t, f, f.admin, parent, unknown)
	require.Equal(t, []string{"VALIDATION"}, codes, "an undeclared link role name is refused")
	var residue int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM profile WHERE display_name='Unknown role link'`).Scan(&residue))
	require.Zero(t, residue, "the refused create leaves no post")
	createPostAcrossCohorts(t, f, "submit a link to an admin-only callout", parent, create, "FORBIDDEN")
	var data map[string]any
	changePolicy := `mutation($id:UUID!){updatePost(id:$id,responsePolicy:{who:"members"}){node{id}}}`
	postWriteAcrossCohorts(t, f, "change response admission", changePolicy, map[string]any{"id": parent}, "FORBIDDEN")
	memberResponse, _ := createPostAcrossCohorts(t, f, "submit a link as a contributor", parent, create, "")
	response := createdPostID(t, memberResponse)
	changeLink := `mutation($id:UUID!){updatePost(id:$id,content:{uri:"https://example.test/revised",title:"Revised"}){node{id}}}`
	postWriteAcrossCohorts(t, f, "edit link response", changeLink, map[string]any{"id": response}, "")
	var uri string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT uri FROM link WHERE owner_entity_id=$1`, response).Scan(&uri))
	require.Equal(t, "https://example.test/revised", uri)
	query := `query($id:UUID!){post(id:$id){content{... on LinkContent{link{uri}}}}}`
	require.Empty(t, f.call(t, f.member, query, map[string]any{"id": response}, &data))
	require.Equal(t, map[string]any{"content": map[string]any{"link": map[string]any{"uri": uri}}}, data["post"])
}

func TestCorePostManagedLinkCopiesOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	parent, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("text", "Link collection", map[string]any{
		"response_kind": "link", "response_policy": map[string]any{"who": "admins", "accept_new": true},
	}, nil))
	require.Empty(t, codes)
	attach := func(name string) uuid.UUID {
		t.Helper()
		source := f.uploaded(t, f.space, f.admin, "image/png", name)
		var data map[string]any
		require.Empty(t, f.call(t, f.admin, attachFileDocument, map[string]any{
			"owner": f.space, "file": source, "destination": "attachment", "name": name,
		}, &data))
		return source
	}
	source := attach("Initial image")
	create := func(parent uuid.UUID, kind, role, uri string) uuid.UUID {
		t.Helper()
		blueprint := postControlsBlueprint(kind, kind+" file", map[string]any{}, nil)
		blueprint["links"] = []any{map[string]any{"owner": "post", "role": role, "uri": uri}}
		post, codes := postControlsCreate(t, f, f.admin, parent, blueprint)
		require.Empty(t, codes)
		return post
	}
	check := func(owner, source uuid.UUID, suffix string) uuid.UUID {
		t.Helper()
		var copied uuid.UUID
		var uri string
		var ownCopy bool
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT l.file_id,l.uri,
  copied.id <> original.id AND copied.content_hash=original.content_hash
  AND copied.owner_entity_id=l.owner_entity_id AND copied.bucket_id=entity_bucket(l.owner_entity_id)
  AND original.owner_entity_id=$3
FROM link l JOIN file copied ON copied.id=l.file_id JOIN file original ON original.id=$2
WHERE l.owner_entity_id=$1`, owner, source, f.space).Scan(&copied, &uri, &ownCopy))
		require.True(t, ownCopy)
		require.Equal(t, "/api/files/"+copied.String()+suffix, uri)
		return copied
	}
	response := create(parent, "link", "item", "/api/files/"+source.String())
	responseFile := check(response, source, "")
	cta := create(f.space, "cta", "cta", "/api/private/rest/storage/document/"+source.String()+"?download=1")
	require.NotEqual(t, responseFile, check(cta, source, "?download=1"))

	edit := func(content map[string]any) []string {
		var data map[string]any
		return f.call(t, f.admin, `mutation($id:UUID!,$content:JSON!){updatePost(id:$id,content:$content){node{id}}}`,
			map[string]any{"id": response, "content": content}, &data)
	}
	require.Empty(t, edit(map[string]any{"title": "New title"}))
	require.Equal(t, responseFile, check(response, source, ""))
	require.Equal(t, []string{"VALIDATION"}, edit(map[string]any{"uri": "/api/files/" + uuid.NewString()}))
	require.Equal(t, responseFile, check(response, source, ""))
	replacement := attach("Replacement image")
	// The attachment was opened in Collabora: its WOPI token goes with its row.
	_, err := f.pool.Exec(t.Context(), `INSERT INTO access_tokens(token,file_id,actor_id,permissions,expires_at)
 VALUES(gen_random_uuid()::text,$1,$2,'read',now()+interval '1 hour')`, responseFile, f.admin)
	require.NoError(t, err)
	require.Empty(t, edit(map[string]any{"uri": "/api/files/" + replacement.String() + "#preview"}))
	require.NotEqual(t, responseFile, check(response, replacement, "#preview"))
	var released bool
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT NOT EXISTS(SELECT FROM file WHERE id=$1)
 AND NOT EXISTS(SELECT FROM access_tokens WHERE file_id=$1)
 AND EXISTS(SELECT FROM file s JOIN blob b ON b.content_hash=s.content_hash AND b.committed WHERE s.id=$2)`, responseFile, source).Scan(&released))
	require.True(t, released, "the replaced link file's row and token go; the shared blob stays")
}

func TestCorePollOptionSwapAndChain(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t, postPageTracer{})
	postControlsStage(t, f)
	const vote = `mutation($id:UUID!,$options:[UUID!]!){vote(post:$id,options:$options){id}}`
	const update = `mutation($id:UUID!,$options:[PollOptionInput!]!){updatePollOptions(post:$id,options:$options){content{... on PollContent{options{id value votes}}}}}`
	const ballot = `query($id:UUID!){post(id:$id){content{... on PollContent{myVotes}}}}`
	for _, edit := range []struct {
		name   string
		values [3]string
	}{{"swap", [3]string{"B", "A", "C"}}, {"chain", [3]string{"B", "C", "D"}}} {
		t.Run(edit.name, func(t *testing.T) {
			values := make([]any, 0, 3)
			for i, value := range []string{"A", "B", "C"} {
				values = append(values, map[string]any{"key": value, "value": value, "sort_order": i, "settings": map[string]any{}})
			}
			blueprint := postControlsBlueprint("poll", "Poll "+edit.name, map[string]any{}, []any{map[string]any{
				"key": "options", "owner": "post", "type": "core.poll_option", "name": "default",
				"settings": map[string]any{"question": "Which?", "max": 2}, "values": values,
			}})
			poll, codes := postControlsCreate(t, f, f.admin, f.space, blueprint)
			require.Empty(t, codes)
			var ids []uuid.UUID
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT ARRAY(SELECT c.id FROM choice c WHERE c.choice_set_id=cs.id ORDER BY c.sort_order)
 FROM choice_set cs WHERE cs.owner_entity_id=$1`, poll).Scan(&ids))
			require.Len(t, ids, 3)
			require.Empty(t, f.call(t, f.admin, vote, map[string]any{"id": poll, "options": ids[:1]}, new(any)))
			require.Empty(t, f.call(t, f.member, vote, map[string]any{"id": poll, "options": ids[1:]}, new(any)))
			options := make([]map[string]any, len(ids))
			for i, id := range ids {
				options[i] = map[string]any{"id": id, "value": edit.values[i]}
			}
			input := map[string]any{"id": poll, "options": options}
			var result struct {
				UpdatePollOptions struct {
					Content struct {
						Options []struct {
							ID    uuid.UUID
							Value string
							Votes int
						}
					}
				}
			}
			require.Empty(t, f.call(t, f.admin, update, input, &result))
			got := result.UpdatePollOptions.Content.Options
			require.Len(t, got, len(ids))
			for i, option := range got {
				require.Equal(t, ids[i], option.ID)
				require.Equal(t, edit.values[i], option.Value)
				require.Equal(t, 1, option.Votes)
			}
			options[0]["value"] = edit.values[1]
			require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, update, input, new(any)))
			for _, voter := range []struct {
				actor uuid.UUID
				ids   []uuid.UUID
			}{{f.admin, ids[:1]}, {f.member, ids[1:]}} {
				var data struct {
					Post struct{ Content struct{ MyVotes []uuid.UUID } }
				}
				require.Empty(t, f.call(t, voter.actor, ballot, map[string]any{"id": poll}, &data))
				require.ElementsMatch(t, voter.ids, data.Post.Content.MyVotes)
			}
		})
	}
}

func TestCorePostPollAndFormControls(t *testing.T) {
	// Serial: asserts a latency budget.
	unsetDocumentOpen(t)
	f := documentFixtureWithSQLStats(t, true)
	postControlsStage(t, f)
	var data map[string]any
	choiceSet := []any{map[string]any{
		"key": "options", "owner": "post", "type": "core.poll_option", "name": "default",
		"settings": map[string]any{"question": "When?", "allow_add": false},
		"values": []any{
			map[string]any{"key": "one", "value": "First", "sort_order": 0, "settings": map[string]any{}},
			map[string]any{"key": "two", "value": "Second", "sort_order": 1, "settings": map[string]any{}},
		},
	}}
	_, createdPoll := createPostAcrossCohorts(t, f, "create poll", f.space,
		postControlsBlueprint("poll", "Meeting poll", map[string]any{}, choiceSet), "")
	options := choiceSet[0].(map[string]any)["values"].([]any)
	options[1].(map[string]any)["value"] = "First"
	duplicate, duplicateCodes := postControlsCreate(t, f, f.admin, f.space,
		postControlsBlueprint("poll", "Duplicate poll answers", map[string]any{}, choiceSet))
	require.Equal(t, []string{"DUPLICATE_POLL_OPTION"}, duplicateCodes)
	require.Equal(t, uuid.Nil, duplicate)
	poll := createdPostID(t, createdPoll)
	var option uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT c.id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id
WHERE s.owner_entity_id=$1 AND c.value='First'`, poll).Scan(&option))
	vote := `mutation($id:UUID!,$options:[UUID!]!){vote(post:$id,options:$options){id content{... on PollContent{question myVotes}}}}`
	voteInput := map[string]any{"id": poll, "options": []uuid.UUID{option}}
	memberData, _ := postWriteAcrossCohorts(t, f, "vote", vote, voteInput, "")
	content := memberData["vote"].(map[string]any)["content"]
	require.Equal(t, map[string]any{"question": "When?", "myVotes": []any{option.String()}}, content)
	add := `mutation($id:UUID!){addPollOption(post:$id,value:"Third"){id}}`
	postWriteAcrossCohorts(t, f, "add poll option", add, map[string]any{"id": poll}, "FORBIDDEN")

	var second uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT c.id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id
WHERE s.owner_entity_id=$1 AND c.value='Second'`, poll).Scan(&second))
	editOptions := `mutation($id:UUID!,$options:[PollOptionInput!]!){updatePollOptions(post:$id,options:$options){id content{... on PollContent{options{id value} myVotes}}}}`
	editInput := map[string]any{"id": poll, "options": []map[string]any{
		{"id": option, "value": "Revised first", "sortOrder": 1}, {"id": second, "value": "Second", "sortOrder": 0},
	}}
	_, edited := postWriteAcrossCohorts(t, f, "edit poll options", editOptions, editInput, "FORBIDDEN")
	require.Equal(t, map[string]any{
		"options": []any{map[string]any{"id": second.String(), "value": "Second"}, map[string]any{"id": option.String(), "value": "Revised first"}},
		"myVotes": []any{option.String()},
	}, edited["updatePollOptions"].(map[string]any)["content"])

	closePoll := `mutation($id:UUID!){setPollStatus(post:$id,event:"close"){id}}`
	postWriteAcrossCohorts(t, f, "close poll", closePoll, map[string]any{"id": poll}, "FORBIDDEN")
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.member, vote, voteInput, &data))

	q := uuid.New()
	definition := map[string]any{"title": "Feedback", "questions": []any{map[string]any{"id": q, "prompt": "How was it?", "type": "short_text", "required": true}}}
	formBlueprint := postControlsBlueprint("form", "Feedback form", map[string]any{
		"response_defaults": definition, "response_policy": map[string]any{"read": "all", "who": "members", "accept_new": true},
	}, nil)
	_, createdForm := createPostAcrossCohorts(t, f, "create form", f.space, formBlueprint, "FORBIDDEN")
	form := createdPostID(t, createdForm)
	formID := map[string]any{"id": form}
	const policyRead = `query($id:UUID!){post(id:$id){responsePolicy}}`
	const policyCard = `query($id:UUID!){node(id:$id){... on Post{responsePolicy}}}`
	readPolicy := func(document, root, audience string) {
		t.Helper()
		var data map[string]struct{ ResponsePolicy map[string]any }
		require.Empty(t, f.call(t, f.admin, document, formID, &data))
		require.Equal(t, audience, data[root].ResponsePolicy["read"])
		require.Equal(t, "members", data[root].ResponsePolicy["who"])
	}
	readPolicy(policyRead, "post", "all")
	readPolicy(policyCard, "node", "all")
	responseBlueprint := postControlsBlueprint("form_response", "", map[string]any{"acknowledged_visibility": "members"}, nil)
	node := responseBlueprint["nodes"].([]any)[0].(map[string]any)
	delete(node, "profile")
	node["attributes"] = []any{map[string]any{"type": "core.form_answers", "value": []any{map[string]any{"questionID": q, "text": "Good"}}}}
	memberSubmission, _ := createPostAcrossCohorts(t, f, "submit form", form, responseBlueprint, "")
	response := createdPostID(t, memberSubmission)
	_, codes := postControlsCreate(t, f, f.member, form, responseBlueprint)
	require.Equal(t, []string{"FORBIDDEN"}, codes)
	var answer, title string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT p.response_defaults->>'title',a.value->0->>'prompt'
FROM post p JOIN entity_attribute a ON a.entity_id=$2 WHERE p.id=$1`, form, response).Scan(&title, &answer))
	require.Equal(t, "Feedback", title)
	require.Equal(t, "How was it?", answer)
	t.Run("Form moderation flags agree on the post and card", func(t *testing.T) {
		const query = `query($id:UUID!){
 post(id:$id){can{readAllResponses moderateResponses}}
 node(id:$id){... on Post{can{readAllResponses moderateResponses}}}
}`
		type capabilities struct {
			Can struct{ ReadAllResponses, ModerateResponses bool }
		}
		for _, sample := range []struct {
			actor    uuid.UUID
			moderate bool
		}{{f.admin, true}, {f.member, false}} {
			var values struct{ Post, Node capabilities }
			require.Empty(t, f.call(t, sample.actor, query, formID, &values))
			require.True(t, values.Post.Can.ReadAllResponses)
			require.Equal(t, sample.moderate, values.Post.Can.ModerateResponses)
			require.Equal(t, values.Node, values.Post)
		}
	})
	t.Run("Form response URL without other selections", func(t *testing.T) {
		const query = `query($id:UUID!){post(id:$id){url} node(id:$id){... on Post{url}}}`
		var values struct{ Post, Node struct{ URL string } }
		require.Empty(t, f.call(t, f.member, query, map[string]any{"id": response}, &values))
		require.NotEmpty(t, values.Post.URL)
		require.Equal(t, values.Post.URL, values.Node.URL)
	})
	editForm := `mutation($id:UUID!,$defaults:JSON!){updatePost(id:$id,responseDefaults:$defaults){node{id}}}`
	definition["questions"].([]any)[0].(map[string]any)["prompt"] = "  Updated prompt  "
	definition["default_collapsed"] = true
	input := map[string]any{"id": form, "defaults": definition}
	postWriteAcrossCohorts(t, f, "edit form definition", editForm, input, "FORBIDDEN")
	var updatedPrompt string
	var collapsed bool
	var promptLength int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT response_defaults->>'title',
 response_defaults->'questions'->0->>'prompt',(response_defaults->>'default_collapsed')::boolean FROM post WHERE id=$1`, form).Scan(&title, &updatedPrompt, &collapsed))
	require.Equal(t, "Feedback", title)
	require.Equal(t, "Updated prompt", updatedPrompt)
	require.True(t, collapsed)
	// the length cap counts the trimmed prompt, as it does when a form is created
	definition["questions"].([]any)[0].(map[string]any)["prompt"] = strings.Repeat("p", 512) + "   "
	require.Empty(t, f.call(t, f.admin, editForm, input, &data))
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT length(response_defaults->'questions'->0->>'prompt') FROM post WHERE id=$1`, form).Scan(&promptLength))
	require.Equal(t, 512, promptLength)
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT value->0->>'prompt' FROM entity_attribute WHERE entity_id=$1`, response).Scan(&answer))
	require.Equal(t, "How was it?", answer)

	editReaders := `mutation($id:UUID!,$policy:JSON!){updatePost(id:$id,responsePolicy:$policy){node{... on Post{responsePolicy}}}}`
	for _, audience := range []string{"admins", "own"} {
		_, edited := postWriteAcrossCohorts(t, f, "edit form readership", editReaders, map[string]any{"id": form, "policy": map[string]any{"read": audience}}, "FORBIDDEN")
		require.Equal(t, audience, edited["updatePost"].(map[string]any)["node"].(map[string]any)["responsePolicy"].(map[string]any)["read"])
		readPolicy(policyRead, "post", audience)
		readPolicy(policyCard, "node", audience)
	}
	samples := make([]testkit.BudgetSample, 0, testkit.BudgetWarmups+testkit.BudgetMeasurements)
	for range cap(samples) {
		start := time.Now()
		response := f.graphql(t, t.Context(), f.admin, policyRead, formID)
		elapsed := time.Since(start)
		var stats struct {
			Errors     []json.RawMessage
			Extensions struct{ SQLQueries, SQLControls int }
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &stats))
		require.Empty(t, stats.Errors, response.Body.String())
		require.Equal(t, 4, stats.Extensions.SQLQueries) // actor bind, posts, headers, one batched face
		samples = append(samples, testkit.BudgetSample{SQLQueries: stats.Extensions.SQLQueries, SQLControls: stats.Extensions.SQLControls, Elapsed: elapsed})
	}
	testkit.AssertBudget(t, policyRead, "read the saved form response audience", samples)
	readResponse := `query($id:UUID!){post(id:$id){id}}`
	require.Empty(t, f.call(t, f.admin, readResponse, map[string]any{"id": response}, &data))
	require.Nil(t, data["post"])

	deletePost := `mutation($id:UUID!){deletePost(id:$id){deletedId}}`
	// The member submitted this response and can withdraw it. Use a different
	// member for moderation so the administrator exercises the moderation grant.
	var respondent uuid.UUID
	name := "form-respondent-" + uuid.NewString()
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (create_user_graph($1,$2,'Form','Respondent','Form respondent')->>'user_id')::uuid`,
		name, name+"@test.invalid").Scan(&respondent))
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, respondent, f.space)
	require.NoError(t, err)
	moderated, codes := postControlsCreate(t, f, respondent, form, responseBlueprint)
	require.Empty(t, codes)
	postWriteAcrossCohorts(t, f, "moderate a private form response", deletePost,
		map[string]any{"id": moderated}, "NOT_FOUND")
	var tombstoned string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT entity_type FROM entity WHERE id=$1`, moderated).Scan(&tombstoned))
	require.Equal(t, "tombstone", tombstoned)

	withdrawInput := map[string]any{"id": response}
	require.Empty(t, f.call(t, f.member, deletePost, withdrawInput, &data))
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT entity_type FROM entity WHERE id=$1`, response).Scan(&tombstoned))
	require.Equal(t, "tombstone", tombstoned)
}

func TestFormResponseCapacityIsCheckedAtInsertOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t, postPageTracer{})
	postControlsStage(t, f)
	question := uuid.New()
	form := postControlsBlueprint("form", "Limited form", map[string]any{
		"response_defaults": map[string]any{"title": "Feedback", "questions": []any{
			map[string]any{"id": question, "prompt": "How was it?", "type": "short_text"},
		}},
		"response_policy": map[string]any{"read": "all", "max_per_contributor": 2},
	}, nil)
	parent, codes := postControlsCreate(t, f, f.admin, f.space, form)
	require.Empty(t, codes)
	answer := postControlsBlueprint("form_response", "", map[string]any{"acknowledged_visibility": "members"}, nil)
	node := answer["nodes"].([]any)[0].(map[string]any)
	delete(node, "profile")
	answers := map[string]any{"type": "core.form_answers"}
	node["attributes"] = []any{answers}
	for _, value := range [][]any{{}, {map[string]any{"questionID": question, "text": " \t "}}} {
		answers["value"] = value
		_, codes := postControlsCreate(t, f, f.member, parent, answer)
		require.Equal(t, []string{"VALIDATION"}, codes)
	}
	var stored int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM entity WHERE parent_id=$1 AND entity_type='post'`, parent).Scan(&stored))
	require.Zero(t, stored)
	answers["value"] = []any{map[string]any{"questionID": question, "text": "Good"}}
	for range 2 {
		trace := f.tracePostMutation(t, postControlsCreateMutation, map[string]any{
			"in": map[string]any{"parent": parent, "blueprint": answer},
		}, nil)
		require.NotContains(t, trace.statements, "PostCreationResponseCount")
		require.Equal(t, 1, trace.statements["InsertGraphBodyPost"].Calls)
	}
	_, codes = postControlsCreate(t, f, f.admin, parent, answer)
	require.Equal(t, []string{"FORBIDDEN"}, codes)
	_, codes = postControlsCreate(t, f, f.member, parent, answer)
	require.Empty(t, codes)
}

// Concurrent responses to one form all commit: each response's handle is its own id, never minted from the shared name.
func TestConcurrentFormResponsesOverHTTP(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	question := uuid.New()
	parent, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("form", "Open form", map[string]any{
		"response_defaults": map[string]any{"questions": []any{map[string]any{"id": question, "prompt": "Why?", "type": "short_text"}}},
		"response_policy":   map[string]any{"read": "all", "max_per_contributor": 10},
	}, nil))
	require.Empty(t, codes)
	answer := postControlsBlueprint("form_response", "", map[string]any{"acknowledged_visibility": "members"}, nil)
	node := answer["nodes"].([]any)[0].(map[string]any)
	delete(node, "profile")
	node["attributes"] = []any{map[string]any{"type": "core.form_answers", "value": []any{map[string]any{"questionID": question, "text": "Because"}}}}
	refusals := make([][]string, 6)
	var responses sync.WaitGroup
	for i := range refusals {
		responses.Go(func() { _, refusals[i] = postControlsCreate(t, f, []uuid.UUID{f.admin, f.member}[i%2], parent, answer) })
	}
	responses.Wait()
	require.Equal(t, [][]string{{}, {}, {}, {}, {}, {}}, refusals)
	var stored, ownHandle int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*),count(*) FILTER (WHERE handle=id::text) FROM entity
 WHERE parent_id=$1 AND entity_type='post'`, parent).Scan(&stored, &ownHandle))
	require.Equal(t, len(refusals), stored)
	require.Equal(t, stored, ownHandle)
}

// A form's title and description are stored trimmed, a blank one as none, on create and on edit
// (legacy callout.form.service.ts:52-53, 82-83, 252-255).
func TestFormTitleAndDescriptionAreTrimmedOverHTTP(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	questions := []any{map[string]any{"id": uuid.New(), "prompt": "Why?", "type": "short_text"}}
	form, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("form", "Trimmed form", map[string]any{
		"response_defaults": map[string]any{"title": "  Event sign-up  ", "description": "   ", "questions": questions},
		"response_policy":   map[string]any{"read": "all"},
	}, nil))
	require.Empty(t, codes)
	stored := func() map[string]any {
		var defaults map[string]any
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT response_defaults FROM post WHERE id=$1`, form).Scan(&defaults))
		delete(defaults, "questions")
		return defaults
	}
	require.Equal(t, map[string]any{"title": "Event sign-up"}, stored())
	var edited map[string]any
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!,$defaults:JSON!){updatePost(id:$id,responseDefaults:$defaults){node{id}}}`,
		map[string]any{"id": form, "defaults": map[string]any{"title": "   ", "description": " Bring a friend ", "questions": questions}}, &edited))
	require.Equal(t, map[string]any{"description": "Bring a friend"}, stored())
}

func TestCorePostLifecycleAndSharedFileEviction(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	_, created := createPostAcrossCohorts(t, f, "create ordinary post", f.space,
		postControlsBlueprint("text", "Lifecycle post", map[string]any{}, nil), "")
	id := createdPostID(t, created)
	var data map[string]any
	change := `mutation($id:UUID!,$event:String!,$notify:Boolean){setPostStatus(id:$id,event:$event,notify:$notify){id status}}`
	in := map[string]any{"id": id, "event": "unpublish"}
	postWriteAcrossCohorts(t, f, "unpublish post", change, in, "FORBIDDEN")
	in["event"], in["notify"] = "publish", true
	postWriteAcrossCohorts(t, f, "publish post with notification", change, in, "NOT_FOUND")
	require.Empty(t, f.call(t, f.admin, change, in, &data))
	var publications, notices int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*),count(*) FILTER (WHERE payload->>'notify'='true')
FROM outbox WHERE aggregate_id=$1 AND kind='post.published.v1'`, id).Scan(&publications, &notices))
	require.Equal(t, 2, publications)
	require.Equal(t, 1, notices)

	remove := `mutation($id:UUID!){deletePost(id:$id){deletedId}}`
	removeInput := map[string]any{"id": f.officePost}
	postWriteAcrossCohorts(t, f, "delete post with attached document", remove, removeInput, "FORBIDDEN")
	var retained, files int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT
 (SELECT count(*) FROM entity WHERE id=ANY($1::uuid[]) AND entity_type='tombstone'),
 (SELECT count(*) FROM file WHERE id=$2)`, []uuid.UUID{f.officePost, f.office}, f.content).Scan(&retained, &files))
	require.Equal(t, 2, retained)
	require.Zero(t, files)
}

func TestCoreTaskStageGateUsesTheBoard(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	_, createdBoard := createPostAcrossCohorts(t, f, "create task board", f.space,
		postControlsBlueprint("task_board", "Task board", map[string]any{}, nil), "")
	board := createdPostID(t, createdBoard)
	memberTask, adminTask := createPostAcrossCohorts(t, f, "add a task under the board", board,
		postControlsBlueprint("task", "Task card", map[string]any{}, nil), "")
	task, otherTask := createdPostID(t, adminTask), createdPostID(t, memberTask)
	var view map[string]any
	query := `query($id:UUID!){post(id:$id){columnPolicy{min max protectedFirst} content{... on TaskBoardContent{columns{name} tasks{id}}}}}`
	require.Empty(t, f.call(t, f.member, query, map[string]any{"id": board}, &view))
	boardView := view["post"].(map[string]any)
	require.Equal(t, map[string]any{"min": float64(1), "max": float64(20), "protectedFirst": float64(1)}, boardView["columnPolicy"])
	require.Equal(t, map[string]any{
		"columns": []any{map[string]any{"name": "To Do"}, map[string]any{"name": "In Progress"}, map[string]any{"name": "Done"}},
		"tasks":   []any{map[string]any{"id": task.String()}, map[string]any{"id": otherTask.String()}},
	}, boardView["content"])

	editTask := `mutation($id:UUID!){updatePost(id:$id,about:{displayName:"Edited task card"}){node{id}}}`
	postWriteAcrossCohorts(t, f, "edit task card", editTask, map[string]any{"id": task}, "FORBIDDEN")
	editColumn := `mutation($id:UUID!){upsertStage(owner:$id,input:{name:"Review"}){id}}`
	postWriteAcrossCohorts(t, f, "add task column", editColumn, map[string]any{"id": board}, "FORBIDDEN")

	var protected uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT c.id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id
WHERE s.owner_entity_id=$1 AND c.value='To Do'`, board).Scan(&protected))
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin,
		`mutation($id:UUID!){deleteStage(id:$id){id}}`, map[string]any{"id": protected}, &view))

	var done uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT c.id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id
WHERE s.owner_entity_id=$1 AND c.value='Done'`, board).Scan(&done))
	move := `mutation($id:UUID!,$stage:UUID!){movePost(id:$id,stage:$stage){post{id}}}`
	postWriteAcrossCohorts(t, f, "move task across columns", move,
		map[string]any{"id": task, "stage": done}, "")
	order := `mutation($in:ReorderInput!){reorderPosts(input:$in){id}}`
	postWriteAcrossCohorts(t, f, "reorder tasks under the board", order,
		map[string]any{"in": map[string]any{"parent": done, "ids": []uuid.UUID{task}}}, "")

	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `UPDATE inheritance SET excluded=array_append(excluded,'READ'::authz_privilege)
WHERE target_type='post' AND target_kind='task' AND edge='auth_source'`)
	require.NoError(t, err)
	f.pool.Reset() // a kind-level inheritance row is built once per backend: ask on fresh ones
	f.serving.Reset()
	var canMove, canRead bool
	require.NoError(t, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.actor',$1,true),set_config('app.requester',$1,true)`, f.member.String()); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT
 COALESCE(bool_or(allowed) FILTER (WHERE target=$1 AND privilege='MOVE_TASK'),false),
 COALESCE(bool_or(allowed) FILTER (WHERE target=$2 AND privilege='READ'),false)
FROM public.authz_evaluate(ARRAY[ROW($1::uuid,'MOVE_TASK')::authz_demand,ROW($2::uuid,'READ')::authz_demand],false)`,
			board, task).Scan(&canMove, &canRead)
	}))
	require.True(t, canMove, "the board still grants MOVE_TASK")
	require.False(t, canRead, "the task masks its own identity")
	require.Equal(t, []string{"NOT_FOUND"}, f.call(t, f.member, move, map[string]any{"id": task, "stage": protected}, &view))
	var retainedStage uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT stage_id FROM post WHERE id=$1`, task).Scan(&retainedStage))
	require.Equal(t, done, retainedStage)
}

func TestTaskCardCreatorCommentsWithoutContributing(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	var open uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT parent_id FROM entity WHERE id=$1`, f.publicBoard).Scan(&open))
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, f.member, open)
	require.NoError(t, err)
	f.space = open // the open Space takes the fixture phase and the posts
	postControlsStage(t, f)
	board, codes := postControlsCreate(t, f, f.admin, open, postControlsBlueprint("task_board", "Task board", map[string]any{}, nil))
	require.Empty(t, codes)
	card, codes := postControlsCreate(t, f, f.member, board, postControlsBlueprint("task", "Task card", map[string]any{}, nil))
	require.Empty(t, codes)
	// The creator leaves the open Space and keeps reading it, now without CONTRIBUTE: a contribution's creator still
	// comments on it (callout.contribution.service.authorization.ts:241-257).
	_, err = f.pool.Exec(ctx, `DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2`, f.member, open)
	require.NoError(t, err)
	var data struct {
		Post struct{ Can struct{ Read, Comment bool } }
	}
	require.Empty(t, f.call(t, f.member, `query($id:UUID!){post(id:$id){room{id} can{read comment}}}`, map[string]any{"id": card}, &data))
	require.True(t, data.Post.Can.Read)
	require.True(t, data.Post.Can.Comment)
}

func TestCoreNewSpaceStageSidebarOverHTTP(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	var subspace uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,'sidebar-child','Sidebar child',
 '{"allow_callouts":true,"parent_rights_policy":"closed","visibility":"active"}',NULL,$2)`, f.space, f.admin).Scan(&subspace))
	child := *f
	child.space = subspace
	childStage := postControlsStage(t, &child)
	type stageView struct {
		Name     string
		Settings struct {
			Sidebar       []string
			AllowNewPosts bool `json:"allow_new_posts"`
		}
	}
	const upsert = `mutation($owner:UUID!,$input:StageInput!){
 upsertStage(owner:$owner,input:$input){... on Space{stages{name settings}}}
}`
	const sharedSidebar = `["events","about"]`
	require.Empty(t, f.call(t, f.admin, upsert, map[string]any{
		"owner": subspace,
		"input": map[string]any{"id": childStage, "settings": map[string]any{"sidebar": json.RawMessage(sharedSidebar)}},
	}, new(any)))
	wantGeneric := []string{"intent", "createPost", "applicationButton", "search", "index"}
	for _, tc := range []struct {
		name     string
		owner    uuid.UUID
		settings map[string]any
		want     []string
	}{
		{"omitted", f.space, map[string]any{"allow_new_posts": true}, wantGeneric},
		{"empty", f.space, map[string]any{"allow_new_posts": true, "sidebar": []string{}}, []string{}},
		{"custom", f.space, map[string]any{"allow_new_posts": true, "sidebar": []string{"events", "about"}}, []string{"events", "about"}},
		{"subspace", subspace, map[string]any{"allow_new_posts": true}, wantGeneric},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var data struct {
				UpsertStage struct {
					Stages []stageView
				}
			}
			require.Empty(t, f.call(t, f.admin, upsert, map[string]any{
				"owner": tc.owner, "input": map[string]any{"name": tc.name, "settings": tc.settings},
			}, &data))
			stages := data.UpsertStage.Stages
			i := slices.IndexFunc(stages, func(stage stageView) bool { return stage.Name == tc.name })
			require.NotEqual(t, -1, i)
			require.True(t, stages[i].Settings.AllowNewPosts)
			require.Equal(t, tc.want, stages[i].Settings.Sidebar)
		})
	}
	var sidebar json.RawMessage
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (SELECT c.settings->'sidebar' FROM choice_set cs JOIN choice c ON c.choice_set_id=cs.id
 JOIN attribute_type a ON a.id=cs.attribute_type_id AND a.namespace='core' AND a.name='stage'
 WHERE cs.owner_entity_id=$1 ORDER BY c.sort_order,c.id LIMIT 1)`, subspace).Scan(&sidebar))
	require.JSONEq(t, sharedSidebar, string(sidebar))
}

func TestCoreStageUpdatesKeepOmittedFields(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	const save = `mutation($owner:UUID!,$input:StageInput!){upsertStage(owner:$owner,input:$input){id}}`
	update := func(input map[string]any) []string {
		var result json.RawMessage
		return f.call(t, f.admin, save, map[string]any{"owner": f.space, "input": input}, &result)
	}
	require.Empty(t, update(map[string]any{"name": "Original tab", "description": "Keep this", "settings": map[string]any{"allow_new_posts": true}}))
	var id uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT c.id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id
 WHERE s.owner_entity_id=$1 AND c.value='Original tab'`, f.space).Scan(&id))
	var renameErrors, sidebarErrors []string
	var edits sync.WaitGroup
	edits.Go(func() { renameErrors = update(map[string]any{"id": id, "name": "Renamed tab"}) })
	edits.Go(func() {
		sidebarErrors = update(map[string]any{"id": id, "settings": map[string]any{"sidebar": []string{"about"}}})
	})
	edits.Wait()
	require.Empty(t, renameErrors)
	require.Empty(t, sidebarErrors)
	var name, description string
	var settings json.RawMessage
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT value,description,settings FROM choice WHERE id=$1`, id).Scan(&name, &description, &settings))
	require.Equal(t, "Renamed tab", name)
	require.Equal(t, "Keep this", description)
	require.JSONEq(t, `{"allow_new_posts":true,"sidebar":["about"]}`, string(settings))
	require.Empty(t, update(map[string]any{"id": id, "settings": map[string]any{"allow_new_posts": nil}}))
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT settings FROM choice WHERE id=$1`, id).Scan(&settings))
	require.JSONEq(t, `{"sidebar":["about"]}`, string(settings))
	require.Empty(t, update(map[string]any{"id": id, "description": ""}))
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT description FROM choice WHERE id=$1`, id).Scan(&description))
	require.Empty(t, description)
	require.Equal(t, []string{"VALIDATION"}, update(map[string]any{"settings": map[string]any{"sidebar": []string{"about"}}}))
}

func TestCoreSubspaceStageUpdatesClearSharedSidebar(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t)
	var child uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,'sidebar-clear','Sidebar clear',
 '{"allow_callouts":true,"parent_rights_policy":"closed","visibility":"active"}',NULL,$2)`, f.space, f.admin).Scan(&child))
	f.space = child
	stage := postControlsStage(t, f)
	const save = `mutation($owner:UUID!,$input:StageInput!){upsertStage(owner:$owner,input:$input){id}}`
	update := func(settings map[string]any) {
		t.Helper()
		var result json.RawMessage
		require.Empty(t, f.call(t, f.admin, save, map[string]any{
			"owner": child, "input": map[string]any{"id": stage, "settings": settings},
		}, &result))
	}
	update(map[string]any{"sidebar": []string{"about"}})
	update(map[string]any{"allow_new_posts": true})
	var sidebar json.RawMessage
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (SELECT c.settings->'sidebar' FROM choice_set cs JOIN choice c ON c.choice_set_id=cs.id
 JOIN attribute_type a ON a.id=cs.attribute_type_id AND a.namespace='core' AND a.name='stage'
 WHERE cs.owner_entity_id=$1 ORDER BY c.sort_order,c.id LIMIT 1)`, child).Scan(&sidebar))
	require.JSONEq(t, `["about"]`, string(sidebar))
	update(map[string]any{"sidebar": nil})
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (SELECT c.settings->'sidebar' FROM choice_set cs JOIN choice c ON c.choice_set_id=cs.id
 JOIN attribute_type a ON a.id=cs.attribute_type_id AND a.namespace='core' AND a.name='stage'
 WHERE cs.owner_entity_id=$1 ORDER BY c.sort_order,c.id LIMIT 1)`, child).Scan(&sidebar))
	require.Nil(t, sidebar)
}

// stageReorderRace commits another administrator's reorder of the same stage set just before the served request's reorder
// statement starts, after that request has read the phases.
type stageReorderRace struct {
	postPageTracer
	commit atomic.Pointer[func()]
}

func (tr *stageReorderRace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if pgscope.StatementName(data.SQL) == "ReorderWriteChoices" {
		if commit := tr.commit.Swap(nil); commit != nil {
			(*commit)()
		}
	}
	return tr.postPageTracer.TraceQueryStart(ctx, conn, data)
}

// A subspace's sidebars belong to ranks. When another administrator's reorder commits between a request's read of the
// phases and its reorder, every rank still keeps its own sidebar.
func TestCoreSubspaceReorderKeepsEachRankItsSidebar(t *testing.T) {
	t.Parallel()
	race := &stageReorderRace{}
	f := newDocumentFixture(t, race)
	ctx := t.Context()
	var child uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,'reorder-race','Reorder race',
 '{"allow_callouts":true,"parent_rights_policy":"closed","visibility":"active"}',NULL,$2)`, f.space, f.admin).Scan(&child))
	f.space = child
	postControlsStage(t, f)
	_, err := f.pool.Exec(ctx, `INSERT INTO choice(choice_set_id,value,sort_order,created_by)
SELECT cs.id,'Race phase '||n,n,$2 FROM choice_set cs JOIN attribute_type a ON a.id=cs.attribute_type_id AND a.namespace='core' AND a.name='stage'
CROSS JOIN generate_series(1,2) n WHERE cs.owner_entity_id=$1`, child, f.admin)
	require.NoError(t, err)
	phases := func() (ids []uuid.UUID, sidebars []string) {
		t.Helper()
		rows, err := f.pool.Query(ctx, `SELECT c.id,COALESCE(c.settings->>'sidebar','') FROM choice_set cs JOIN choice c ON c.choice_set_id=cs.id
 JOIN attribute_type a ON a.id=cs.attribute_type_id AND a.namespace='core' AND a.name='stage'
 WHERE cs.owner_entity_id=$1 ORDER BY c.sort_order,c.id`, child)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			var sidebar string
			require.NoError(t, rows.Scan(&id, &sidebar))
			ids, sidebars = append(ids, id), append(sidebars, sidebar)
		}
		require.NoError(t, rows.Err())
		return ids, sidebars
	}
	ranked := func(order []uuid.UUID) {
		t.Helper()
		lists := make([]string, len(order))
		for i := range order {
			lists[i] = fmt.Sprintf(`["rank %d"]`, i)
		}
		_, err := f.pool.Exec(context.WithoutCancel(ctx), `UPDATE choice c SET sort_order=o.position-1,
 settings=jsonb_set(c.settings,'{sidebar}',($2::jsonb[])[o.position]) FROM unnest($1::uuid[]) WITH ORDINALITY o(id,position) WHERE c.id=o.id`,
			order, lists)
		require.NoError(t, err)
	}
	read, _ := phases()
	require.GreaterOrEqual(t, len(read), 3)
	ranked(read)
	overtaking := append([]uuid.UUID{read[len(read)-1]}, read[:len(read)-1]...) // the other administrator's order
	commit := func() { ranked(overtaking) }
	race.commit.Store(&commit)
	requested := append(slices.Clone(read[1:]), read[0]) // asked for from the phases as first read
	const reorder = `mutation($owner:UUID!,$ids:[UUID!]!){reorderStages(input:{parent:$owner,ids:$ids}){id}}`
	var result json.RawMessage
	require.Empty(t, f.call(t, f.admin, reorder, map[string]any{"owner": child, "ids": requested}, &result))
	require.Nil(t, race.commit.Load(), "the other reorder committed before this one's statement")
	ids, sidebars := phases()
	require.Equal(t, requested, ids)
	for i, sidebar := range sidebars {
		require.JSONEq(t, fmt.Sprintf(`["rank %d"]`, i), sidebar, "rank %d", i)
	}
}

func TestCoreStageWritesUseDeclaredOwnerPolicy(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	board, codes := postControlsCreate(t, f, f.admin, f.space,
		postControlsBlueprint("task_board", "Task board", map[string]any{}, nil))
	require.Empty(t, codes)

	// Older boards may have no set policy or per-column protection marker.
	_, err := f.pool.Exec(t.Context(), `UPDATE choice_set SET settings='{}'
WHERE owner_entity_id=$1`, board)
	require.NoError(t, err)
	var first uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `WITH first_column AS (
 SELECT c.id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id
 WHERE s.owner_entity_id=$1 ORDER BY c.sort_order,c.id LIMIT 1
)
UPDATE choice c SET settings=c.settings-'protected' FROM first_column f WHERE c.id=f.id RETURNING c.id`, board).Scan(&first))

	for _, c := range []struct {
		name            string
		owner           uuid.UUID
		existing, limit int
	}{
		{"space refuses a ninth stage", f.space, 1, 8},
		{"task board refuses a twenty-first column", board, 3, 20},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := f.pool.Exec(t.Context(), `INSERT INTO choice(choice_set_id,value,sort_order,created_by)
SELECT s.id,'Fixture '||n::text,n,$2 FROM choice_set s JOIN attribute_type a ON a.id=s.attribute_type_id
CROSS JOIN generate_series($3::int,$4::int) n
WHERE s.owner_entity_id=$1 AND a.namespace='core' AND a.name='stage'`, c.owner, f.admin, c.existing, c.limit-2)
			require.NoError(t, err)
			const upsert = `mutation($owner:UUID!,$name:String!){upsertStage(owner:$owner,input:{name:$name}){id}}`
			var data map[string]any
			require.Empty(t, f.call(t, f.admin, upsert, map[string]any{"owner": c.owner, "name": "Last allowed"}, &data))
			require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, upsert, map[string]any{"owner": c.owner, "name": "Over limit"}, &data))
			var count int
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM choice c JOIN choice_set s ON s.id=c.choice_set_id
JOIN attribute_type a ON a.id=s.attribute_type_id WHERE s.owner_entity_id=$1 AND a.namespace='core' AND a.name='stage'`, c.owner).Scan(&count))
			require.Equal(t, c.limit, count)
		})
	}
	t.Run("task board protects its unmarked first column", func(t *testing.T) {
		var data map[string]any
		require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, `mutation($id:UUID!){deleteStage(id:$id){id}}`,
			map[string]any{"id": first}, &data))
		var retained bool
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM choice WHERE id=$1)`, first).Scan(&retained))
		require.True(t, retained)
	})
}

func TestTaskCardServesItsFullPrivilegeSetOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	board, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("task_board", "Board", map[string]any{}, nil))
	require.Empty(t, codes)
	var task uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,content_kind,stage_id)
SELECT create_entity_with_profile('post',$1,NULL,'Task',NULL,NULL,$2),'task',c.id
FROM choice c JOIN choice_set s ON s.id=c.choice_set_id
WHERE s.owner_entity_id=$1 ORDER BY c.sort_order LIMIT 1 RETURNING id`, board, f.member).Scan(&task))
	type taskCard struct {
		ID  uuid.UUID
		Can struct{ Privileges []string }
	}
	var nested struct {
		Node struct{ Content struct{ Tasks []taskCard } }
	}
	const query = `query($id:UUID!){node(id:$id){... on Post{content{... on TaskBoardContent{tasks{id can{privileges}}}}}}}`
	require.Empty(t, f.call(t, f.member, query, map[string]any{"id": board}, &nested))
	require.Len(t, nested.Node.Content.Tasks, 1)
	var direct struct{ Node taskCard }
	const directQuery = `query($id:UUID!){node(id:$id){... on Post{id can{privileges}}}}`
	require.Empty(t, f.call(t, f.member, directQuery, map[string]any{"id": task}, &direct))
	require.Subset(t, direct.Node.Can.Privileges, []string{"READ", "UPDATE", "DELETE"})
	child := nested.Node.Content.Tasks[0]
	require.Equal(t, task, child.ID)
	require.ElementsMatch(t, direct.Node.Can.Privileges, child.Can.Privileges)
}

func TestCorePostPageBatchesTaskBoards(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t, postPageTracer{})
	postControlsStage(t, f)
	const cardsPerBoard = 103
	boards := make([]uuid.UUID, 2)
	boardCardKinds := map[uuid.UUID]string{}
	firstCardIDs := map[uuid.UUID]uuid.UUID{}
	for i, name := range []string{"Imported board", "New board"} {
		ownerKind, cardKind, cardName := "task_board", "task", "Fixture task"
		fields := map[string]any{}
		if i == 0 {
			ownerKind, cardKind, cardName = "text", "text", "Imported text card"
			fields["response_kind"] = "text"
		}
		board, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint(ownerKind, name, fields, nil))
		require.Empty(t, codes)
		boards[i], boardCardKinds[board] = board, cardKind
		if ownerKind == "text" {
			// The legacy import converted the board owner and kept its text response kind.
			_, err := f.pool.Exec(t.Context(), `UPDATE post SET content_kind='task_board' WHERE id=$1`, board)
			require.NoError(t, err)
			var set uuid.UUID
			require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO choice_set(attribute_type_id,owner_entity_id)
SELECT id,$1 FROM attribute_type WHERE namespace='core' AND name='stage' RETURNING id`, board).Scan(&set))
			_, err = f.pool.Exec(t.Context(), `INSERT INTO choice(choice_set_id,value,sort_order,created_by)
VALUES($1,'To Do',0,$2),($1,'In Progress',1,$2),($1,'Done',2,$2)`, set, f.admin)
			require.NoError(t, err)
		}
		_, err := f.pool.Exec(t.Context(), `INSERT INTO post(id,content_kind,stage_id,sort_order)
SELECT create_entity_with_profile('post',$1,'card-'||n::text,$4,NULL,NULL,$2),$5::authz_entity_kind,c.id,n
FROM choice c JOIN choice_set s ON s.id=c.choice_set_id CROSS JOIN generate_series(1,$3::int) n
WHERE s.owner_entity_id=$1 AND c.value='To Do'`, board, f.member, cardsPerBoard, cardName, cardKind)
		require.NoError(t, err)
		var first uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT p.id FROM entity e JOIN post p ON p.id=e.id
WHERE e.parent_id=$1 AND p.sort_order=1`, board).Scan(&first))
		firstCardIDs[board] = first
	}
	const boardFields = `id columns{id} columnPolicy{min max} content{... on TaskBoardContent{columns{id} tasks{id}}}`
	for _, operation := range []struct {
		name, query   string
		id            uuid.UUID
		boards, limit int
	}{
		{"post", `query($id:UUID!){post(id:$id){` + boardFields + `}}`, boards[0], 1, 3},
		{"spacePosts", `query($id:UUID!){spacePosts(space:$id,kinds:["task_board"]){edges{node{` + boardFields + ` reactions{total}}}}}`, f.space, 2, 6},
		{"node", `query($id:UUID!){node(id:$id){... on Post{` + boardFields + ` reactions{total}}}}`, boards[0], 1, 4},
		{"node with task cards", `query($id:UUID!){node(id:$id){... on Post{` + strings.Replace(boardFields,
			`tasks{id}`, `tasks{id contentKind sortOrder about{displayName}}`, 1) + `}}}`, boards[0], 1, 4},
	} {
		t.Run(operation.name, func(t *testing.T) {
			var wall []time.Duration
			var before map[string][2]int64
			for i := range 11 {
				trace := &postPageTrace{statements: map[string]postPageStatement{}}
				ctx := context.WithValue(t.Context(), postPageTraceKey{}, trace)
				start := time.Now()
				response := f.graphql(t, ctx, f.member, operation.query, map[string]any{"id": operation.id})
				elapsed := time.Since(start)
				_, err := f.serving.Exec(t.Context(), `SELECT pg_stat_force_next_flush()`)
				require.NoError(t, err)
				require.Equal(t, 200, response.Code)
				assertPostPageBoards(t, response.Body.Bytes(), operation.boards, cardsPerBoard, boardCardKinds, firstCardIDs, operation.name == "node with task cards")
				if strings.HasPrefix(operation.name, "node") {
					require.Equal(t, 1, trace.statements["ReadSubtreePage"].Calls)
					require.NotContains(t, trace.statements, "ReadPosts")
					require.NotContains(t, trace.statements, "BootHeaders")
				} else {
					require.Equal(t, 1, trace.statements["ReadPosts"].Calls)
				}
				var statements int
				var db time.Duration
				for name, statement := range trace.statements {
					db += statement.Time
					if name != "begin" && name != "commit" {
						require.Equal(t, 1, statement.Calls, name)
						statements++
					}
				}
				require.LessOrEqual(t, statements, operation.limit)
				if i > 0 {
					wall = append(wall, elapsed)
				}
				if i == 0 {
					before = postRelationReads(t, f)
				}
				if i == 10 {
					slices.Sort(wall)
					t.Logf("wall p50=%s p95=%s bytes=%d SQL signatures=%d driver sum=%s outside SQL=%s trace=%v",
						wall[4], wall[9], response.Body.Len(), statements, db, elapsed-trace.sqlWall(), trace.statements)
					deltas := map[string][2]int64{}
					for name, after := range postRelationReads(t, f) {
						if prior := before[name]; prior != after {
							deltas[name] = [2]int64{after[0] - prior[0], after[1] - prior[1]}
						}
					}
					t.Logf("ten-page relation deltas [seq_tup_read idx_tup_fetch]=%v; per request needs %d boards, %d tasks and %d columns", deltas,
						operation.boards, operation.boards*cardsPerBoard, operation.boards*3)
				}
			}
		})
	}

	const taskFlags = `can { read update moveTask }`
	selected := f.graphql(t, t.Context(), f.member,
		`query($id:UUID!){post(id:$id){can{privileges} content{... on TaskBoardContent{tasks{`+taskFlags+`}}}}}`,
		map[string]any{"id": boards[1]})
	direct := f.graphql(t, t.Context(), f.member, `query($id:UUID!){post(id:$id){`+taskFlags+`}}`,
		map[string]any{"id": firstCardIDs[boards[1]]})
	type actionResult struct {
		Errors []json.RawMessage
		Data   struct {
			Post struct {
				Can     json.RawMessage
				Content struct {
					Tasks []struct{ Can json.RawMessage }
				}
			}
		}
	}
	var board, task actionResult
	require.NoError(t, json.Unmarshal(selected.Body.Bytes(), &board))
	require.NoError(t, json.Unmarshal(direct.Body.Bytes(), &task))
	require.Empty(t, board.Errors)
	require.Empty(t, task.Errors)
	require.Contains(t, string(board.Data.Post.Can), `"READ"`)
	require.Len(t, board.Data.Post.Content.Tasks, cardsPerBoard)
	require.JSONEq(t, string(task.Data.Post.Can), string(board.Data.Post.Content.Tasks[0].Can))
}

func assertPostPageBoards(t *testing.T, response []byte, boards, cardsPerBoard int, cardKinds map[uuid.UUID]string, firstCardIDs map[uuid.UUID]uuid.UUID, rich bool) {
	t.Helper()
	type boardResult struct {
		ID           uuid.UUID
		Columns      []struct{ ID uuid.UUID }
		ColumnPolicy struct{ Min, Max int }
		Content      struct {
			Columns []struct{ ID uuid.UUID }
			Tasks   []struct {
				ID          uuid.UUID
				ContentKind string
				SortOrder   int
				About       struct{ DisplayName string }
			}
		}
	}
	var gql struct {
		Errors []json.RawMessage
		Data   struct {
			Post, Node *boardResult
			SpacePosts struct{ Edges []struct{ Node *boardResult } }
		}
	}
	require.NoError(t, json.Unmarshal(response, &gql))
	require.Empty(t, gql.Errors)
	var page []*boardResult
	if gql.Data.Post != nil {
		page = append(page, gql.Data.Post)
	}
	if gql.Data.Node != nil {
		page = append(page, gql.Data.Node)
	}
	for _, edge := range gql.Data.SpacePosts.Edges {
		page = append(page, edge.Node)
	}
	require.Len(t, page, boards)
	for _, board := range page {
		require.NotNil(t, board)
		require.Len(t, board.Content.Tasks, cardsPerBoard)
		require.Equal(t, firstCardIDs[board.ID], board.Content.Tasks[0].ID)
		require.Len(t, board.Columns, 3)
		require.Equal(t, board.Columns, board.Content.Columns)
		require.Equal(t, 1, board.ColumnPolicy.Min)
		require.Equal(t, 20, board.ColumnPolicy.Max)
		if rich {
			kind := cardKinds[board.ID]
			require.NotEmpty(t, kind)
			name := "Fixture task"
			if kind == "text" {
				name = "Imported text card"
			}
			for i, task := range board.Content.Tasks {
				require.Equal(t, kind, task.ContentKind)
				require.Equal(t, i+1, task.SortOrder)
				require.Equal(t, name, task.About.DisplayName)
			}
		}
	}
}

func postRelationReads(t *testing.T, f *documentFixture) map[string][2]int64 {
	t.Helper()
	conn, err := f.pool.Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()
	rows, err := conn.Query(t.Context(), `SELECT relname,seq_tup_read,idx_tup_fetch FROM pg_stat_user_tables`)
	require.NoError(t, err)
	defer rows.Close()
	counts := map[string][2]int64{}
	for rows.Next() {
		var name string
		var seq, idx int64
		require.NoError(t, rows.Scan(&name, &seq, &idx))
		counts[name] = [2]int64{seq, idx}
	}
	require.NoError(t, rows.Err())
	return counts
}

type postPageTraceKey struct{}
type postPageStatementKey struct{}
type postPageTracer struct{}

type postPageTrace struct {
	sync.Mutex
	statements map[string]postPageStatement
	intervals  [][2]time.Time
}

type postPageStatement struct {
	Calls int
	Rows  int64
	Time  time.Duration
}

func (trace *postPageTrace) sqlWall() time.Duration {
	slices.SortFunc(trace.intervals, func(a, b [2]time.Time) int { return a[0].Compare(b[0]) })
	var covered time.Duration
	var end time.Time
	for _, interval := range trace.intervals {
		start := interval[0]
		if start.Before(end) {
			start = end
		}
		if interval[1].After(start) {
			covered += interval[1].Sub(start)
			end = interval[1]
		}
	}
	return covered
}

func (postPageTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	name := pgscope.StatementName(data.SQL)
	if name == "raw SQL" {
		switch first := strings.ToLower(strings.Fields(data.SQL)[0]); first {
		case "with":
			name = "BootHeaders"
		case "select":
			name = "SetActorContext"
		default:
			name = first
		}
	}
	return context.WithValue(ctx, postPageStatementKey{}, struct {
		name string
		at   time.Time
	}{name, time.Now()})
}

func (postPageTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	trace, ok := ctx.Value(postPageTraceKey{}).(*postPageTrace)
	if !ok {
		return
	}
	start := ctx.Value(postPageStatementKey{}).(struct {
		name string
		at   time.Time
	})
	end := time.Now()
	trace.Lock()
	defer trace.Unlock()
	statement := trace.statements[start.name]
	statement.Calls++
	statement.Rows += data.CommandTag.RowsAffected()
	statement.Time += end.Sub(start.at)
	trace.statements[start.name] = statement
	trace.intervals = append(trace.intervals, [2]time.Time{start.at, end})
}

func (f *documentFixture) tracePostMutation(t *testing.T, query string, values map[string]any, into any) *postPageTrace {
	t.Helper()
	trace := &postPageTrace{statements: map[string]postPageStatement{}}
	ctx := context.WithValue(t.Context(), postPageTraceKey{}, trace)
	response := f.graphql(t, ctx, f.admin, query, values)
	var result struct {
		Data   json.RawMessage
		Errors []json.RawMessage
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	require.Empty(t, result.Errors, response.Body.String())
	if into != nil {
		require.NoError(t, json.Unmarshal(result.Data, into))
	}
	return trace
}

func TestSpaceStageFeedReadsOnlyTheSelectedPostFieldsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t, postPageTracer{})
	const document = `query($space:UUID!,$phase:Boolean!){
	  spacePosts(space:$space,order:MANUAL,first:100){
	    edges{cursor node{id sortOrder ... @include(if:$phase){
	      url status contentKind responseKind responsePolicy responseCount commentsEnabled tags
	      about{displayName description} can{update} stage{id}
	    }}}
	    pageInfo{hasNextPage endCursor}
	  }
	}`
	trace := &postPageTrace{statements: map[string]postPageStatement{}}
	ctx := context.WithValue(t.Context(), postPageTraceKey{}, trace)
	type node struct {
		ID        uuid.UUID
		SortOrder int
		About     *struct{ DisplayName string }
		Can       *struct{ Update bool }
	}
	read := func(actor uuid.UUID, phase bool) []node {
		t.Helper()
		var result struct {
			Errors []json.RawMessage
			Data   struct {
				SpacePosts struct {
					Edges []struct {
						Cursor string
						Node   node
					}
					PageInfo struct {
						HasNextPage bool
						EndCursor   string
					}
				}
			}
		}
		response := f.graphql(t, ctx, actor, document, map[string]any{"space": f.space, "phase": phase})
		require.Equal(t, 200, response.Code)
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
		require.Empty(t, result.Errors, response.Body.String())
		require.False(t, result.Data.SpacePosts.PageInfo.HasNextPage)
		require.NotEmpty(t, result.Data.SpacePosts.PageInfo.EndCursor)
		nodes := make([]node, 0, len(result.Data.SpacePosts.Edges))
		for _, edge := range result.Data.SpacePosts.Edges {
			require.NotEmpty(t, edge.Cursor)
			nodes = append(nodes, edge.Node)
		}
		return nodes
	}
	keys := read(f.admin, false)
	require.NotEmpty(t, keys)
	require.Equal(t, 1, trace.statements["ReadManualPostFeed"].Calls)
	for _, statement := range []string{"BootHeaders", "ReadSubtreePage", "ReadPostFace", "ReadPlainPostFace", "ReadDocumentFaces"} {
		require.NotContains(t, trace.statements, statement)
	}
	nodes := read(f.admin, true)
	require.Equal(t, 2, trace.statements["ReadManualPostFeed"].Calls)
	require.Len(t, nodes, len(keys))
	for i, post := range nodes {
		require.Equal(t, keys[i].ID, post.ID)
		require.Equal(t, keys[i].SortOrder, post.SortOrder)
		require.NotNil(t, post.About)
		require.NotNil(t, post.Can)
		require.True(t, post.Can.Update)
	}
	require.Equal(t, 1, trace.statements["ReadSubtreePage"].Calls)
	require.NotContains(t, trace.statements, "BootHeaders")
}

func TestSpaceStageFeedDoesNotExposeMetaOnlyDraft(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t)
	const stored = "Fixture description for a READ_META-only draft"
	_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES($1,'post','draft_filter',ROW('string',NULL,NULL,'draft')::authz_scalar)
 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=excluded.value`, f.officePost)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `UPDATE profile SET description=$2 WHERE entity_id=$1`, f.officePost, stored)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade)
 SELECT (SELECT max(id)+1 FROM grant_rule),$1,c.id,'READ_META',false FROM criterion c
 WHERE c.subject_match='audience' AND c.audience='registered' ORDER BY c.id LIMIT 1`, f.officePost)
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.member, Effective: f.member})
	for _, want := range []struct {
		id        uuid.UUID
		privilege string
		allowed   bool
	}{
		{f.space, "READ", true}, {f.officePost, "READ_META", true}, {f.officePost, "READ", false},
	} {
		got, err := f.store.Credentials().HasPrivilege(ctx, f.member, want.id, want.privilege)
		require.NoError(t, err)
		require.Equal(t, want.allowed, got, want.privilege)
	}
	query := `query($space:UUID!){spacePosts(space:$space,order:MANUAL,first:100){edges{node{id about{displayName description} can{update}}}}}`
	for _, actor := range []uuid.UUID{f.admin, f.member} {
		var result struct {
			SpacePosts struct {
				Edges []struct {
					Node struct {
						ID    uuid.UUID
						About struct{ Description *string }
					}
				}
			}
		}
		require.Empty(t, f.call(t, actor, query, map[string]any{"space": f.space}, &result))
		var found bool
		for _, edge := range result.SpacePosts.Edges {
			if edge.Node.ID == f.officePost {
				found = true
				require.NotNil(t, edge.Node.About.Description)
				require.Equal(t, stored, *edge.Node.About.Description)
			}
		}
		require.Equal(t, actor == f.admin, found)
	}
	t.Log("The reader with READ sees the selected description; the READ_META-only member receives no edge.")
}

func TestCorePostFaceReadsEveryKindInOnePass(t *testing.T) {
	// Serial: sets the environment for the test.
	unsetDocumentOpen(t)
	pool := testkit.RegistryDatabase(t)
	_, err := pool.Exec(t.Context(), `INSERT INTO attribute_type(namespace,name,kind,link_behavior,allowed_entity_types,governs)
SELECT namespace,'external_card',kind,link_behavior,ARRAY['post']::authz_entity_type[],governs
FROM attribute_type WHERE namespace='core.link_role' AND name='item'`)
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), `UPDATE post_kind SET options=jsonb_set(options,'{content,role}','"external_card"') WHERE kind='link'`)
	require.NoError(t, err)
	f := documentFixtureWithPool(t, pool, false, postPageTracer{})
	postControlsStage(t, f)
	posts := map[string]uuid.UUID{"document": f.officePost}
	insert := func(kind string, parent uuid.UUID, responseKind *string) {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,content_kind,allowed_response_types,starts_on)
SELECT create_entity_with_profile('post',$1,'case-'||replace($3,'_','-'),$3,NULL,NULL,$2),$3::authz_entity_kind,CASE $4::text WHEN 'link' THEN ARRAY['link'] WHEN 'task' THEN ARRAY['task'] ELSE '{}'::text[] END,
 CASE $3 WHEN 'event' THEN '2026-11-27'::date END RETURNING id`, parent, f.admin, kind, responseKind).Scan(&id))
		posts[kind] = id
	}
	for _, kind := range []string{"contributors", "cta", "event", "gallery", "poll", "spaces"} {
		insert(kind, f.space, nil)
	}
	insert("form", f.space, ptr("form_response"))
	insert("form_response", posts["form"], nil)
	insert("text", f.space, ptr("link"))
	insert("link", posts["text"], nil)
	insert("task_board", f.space, ptr("task"))
	insert("task", posts["task_board"], nil)

	data := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES ($1,'post','board_framing',ROW('string',NULL,NULL,'text')::authz_scalar)`, []any{posts["task_board"]}},
		{`INSERT INTO link(owner_entity_id,role,uri) SELECT $1,id,'https://example.test'
FROM attribute_type WHERE namespace='core.link_role' AND name=$2`, []any{posts["cta"], "cta"}},
		{`INSERT INTO link(owner_entity_id,role,uri) SELECT $1,id,'https://example.test'
FROM attribute_type WHERE namespace='core.link_role' AND name=$2`, []any{posts["link"], "external_card"}},
		{`INSERT INTO gallery_item(owner_entity_id,file_id,alt) VALUES($1,$2,'Example photo')`, []any{posts["gallery"], f.content}},
		{`INSERT INTO choice_set(attribute_type_id,owner_entity_id,settings)
SELECT id,$1,'{"question":"Which?"}' FROM attribute_type WHERE namespace='core' AND name='poll_option'`, []any{posts["poll"]}},
		{`INSERT INTO choice(choice_set_id,value,sort_order,created_by)
SELECT id,'One',0,$2 FROM choice_set WHERE owner_entity_id=$1`, []any{posts["poll"], f.admin}},
		{`INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
SELECT $1,id,'[]',$2 FROM attribute_type WHERE namespace='core' AND name='form_answers'`, []any{posts["form_response"], f.admin}},
	}
	for _, row := range data {
		_, err := f.pool.Exec(t.Context(), row.query, row.args...)
		require.NoError(t, err)
	}

	const query = `query($root:UUID!) {
  subtree(root:$root,maxDepth:2,types:["post"],first:50) {
    edges { node { ... on Post {
      id contentKind reactions { total }
      content {
        __typename
        ... on DocumentContent { document { id docType } }
        ... on GalleryContent { images { alt file { id } } }
        ... on LinkContent { link { uri } }
        ... on PollContent { question options { value } }
        ... on FormResponseContent { answers }
      }
    } } }
  }
}`
	var body []byte
	var wall []time.Duration
	var baseline map[string][2]int64
	var lastTrace *postPageTrace
	var lastWall time.Duration
	for sample := range 11 {
		trace := &postPageTrace{statements: map[string]postPageStatement{}}
		ctx := context.WithValue(t.Context(), postPageTraceKey{}, trace)
		start := time.Now()
		response := f.graphql(t, ctx, f.admin, query, map[string]any{"root": f.space})
		elapsed := time.Since(start)
		require.Equal(t, 200, response.Code)
		_, err := f.serving.Exec(t.Context(), `SELECT pg_stat_force_next_flush()`)
		require.NoError(t, err)
		for _, name := range []string{"SetActorContext", "ReadSubtreePage", "ReadPostFace", "ReadDocumentFaces"} {
			require.Equal(t, 1, trace.statements[name].Calls, "whole page statement census: %v", trace.statements)
		}
		require.Len(t, trace.statements, 6, "four SQL statements plus begin and commit: %v", trace.statements)
		if sample == 0 {
			baseline = postRelationReads(t, f)
		} else {
			wall = append(wall, elapsed)
		}
		body, lastTrace, lastWall = response.Body.Bytes(), trace, elapsed
	}
	deltas := map[string][2]int64{}
	for name, after := range postRelationReads(t, f) {
		if before := baseline[name]; before != after {
			deltas[name] = [2]int64{after[0] - before[0], after[1] - before[1]}
		}
	}
	slices.Sort(wall)
	var sum time.Duration
	for _, statement := range lastTrace.statements {
		sum += statement.Time
	}
	t.Logf("all 13 kinds: wall p50=%s p95=%s bytes=%d driver sum=%s outside SQL=%s trace=%v",
		wall[4], wall[9], len(body), sum, lastWall-lastTrace.sqlWall(), lastTrace.statements)
	t.Logf("ten-page relation deltas [seq_tup_read idx_tup_fetch]=%v; each response needs %d posts, 2 document faces, 1 gallery file",
		deltas, len(posts)+1)
	var gql struct {
		Errors []json.RawMessage
		Data   struct {
			Subtree struct {
				Edges []struct {
					Node struct {
						ID          uuid.UUID
						ContentKind string
						Content     struct {
							Link     struct{ URI string }
							Question string
							Options  []struct{ Value string }
							Answers  json.RawMessage
							Images   []struct {
								Alt  string
								File struct{ ID uuid.UUID }
							}
						}
					}
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal(body, &gql))
	require.Empty(t, gql.Errors, string(body))
	seen := map[string]bool{}
	for _, edge := range gql.Data.Subtree.Edges {
		seen[edge.Node.ContentKind] = true
		switch edge.Node.ID {
		case posts["gallery"]:
			require.Len(t, edge.Node.Content.Images, 1)
			require.Equal(t, f.content, edge.Node.Content.Images[0].File.ID)
			require.Equal(t, "Example photo", edge.Node.Content.Images[0].Alt)
		case posts["cta"], posts["link"]:
			require.Equal(t, "https://example.test", edge.Node.Content.Link.URI)
		case posts["poll"]:
			require.Equal(t, "Which?", edge.Node.Content.Question)
			require.Len(t, edge.Node.Content.Options, 1)
			require.Equal(t, "One", edge.Node.Content.Options[0].Value)
		case posts["form_response"]:
			require.JSONEq(t, `[]`, string(edge.Node.Content.Answers))
		}
	}
	for kind := range posts {
		require.True(t, seen[kind], kind)
	}
}

func assertContributorCardWebsites(t *testing.T, f *documentFixture, org uuid.UUID, readWebsite func() *string) {
	t.Helper()
	for _, website := range []struct{ raw, trimmed string }{
		{"  HTTPS://example.test/contributor  ", "HTTPS://example.test/contributor"},
		{"www.example.test", ""},
		{"javascript:void(0)", ""},
	} {
		_, err := f.pool.Exec(t.Context(), `UPDATE organization SET website=$2 WHERE id=$1`, org, website.raw)
		require.NoError(t, err)
		card := readWebsite()
		if website.trimmed == "" {
			require.Nil(t, card)
		} else {
			require.Equal(t, &website.trimmed, card)
		}
		var raw struct{ Node struct{ Website string } }
		require.Empty(t, f.call(t, f.member, `query($id:UUID!){node(id:$id){... on Organization{website}}}`, map[string]any{"id": org}, &raw))
		require.Equal(t, website.raw, raw.Node.Website)
	}
	_, err := f.pool.Exec(t.Context(), `UPDATE organization SET website='https://example.test/contributor' WHERE id=$1`, org)
	require.NoError(t, err)
}

type contributorDirectoryCount struct {
	Type  string
	Count int
}

func assertContributorDirectories(t *testing.T, f *documentFixture, post uuid.UUID, readers []uuid.UUID, want []contributorDirectoryCount, actors ...uuid.UUID) {
	t.Helper()
	const query = `query($id:UUID!){post(id:$id){content{... on ContributorsContent{
		settings contributors{id} contributorDetails{actor{id} roleLabel} counts{type count}
	}}}}`
	for _, reader := range readers {
		var data struct {
			Post struct {
				Content struct {
					Settings           json.RawMessage
					Contributors       []struct{ ID uuid.UUID }
					ContributorDetails []struct{ Actor struct{ ID uuid.UUID } }
					Counts             []contributorDirectoryCount
				}
			}
		}
		require.Empty(t, f.call(t, reader, query, map[string]any{"id": post}, &data))
		directory := data.Post.Content
		require.NotEmpty(t, directory.Settings)
		require.Equal(t, want, directory.Counts)
		cards := make([]uuid.UUID, len(directory.Contributors))
		for i, actor := range directory.Contributors {
			cards[i] = actor.ID
		}
		details := make([]uuid.UUID, len(directory.ContributorDetails))
		for i, detail := range directory.ContributorDetails {
			details[i] = detail.Actor.ID
		}
		require.ElementsMatch(t, actors, cards)
		require.ElementsMatch(t, actors, details)
	}
}

func TestContributorsContentOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t, postPageTracer{})
	var host, post, org, vc uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT parent_id FROM entity WHERE id=$1`, f.publicBoard).Scan(&host))
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (create_organization('contributor-org','A contributor organization',p_created_by=>$1)->>'organization_id')::uuid`, f.admin).Scan(&org))
	require.NoError(t, f.pool.QueryRow(t.Context(), `WITH e AS (
 SELECT create_entity_with_profile('virtual_contributor',(SELECT account_id FROM space WHERE id=$1),
 'contributor-agent','Z contributor agent',p_created_by=>$2) AS id
) INSERT INTO agent(id,kind,status,entity_type) SELECT id,'vc','ready','virtual_contributor' FROM e RETURNING id`, host, f.admin).Scan(&vc))
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,content_kind,settings)
SELECT create_entity_with_profile('post',$1,'contributors','Contributors',p_created_by=>$2),'contributors',
 '{"types":["user","organization","virtual_contributor"]}' RETURNING id`, host, f.admin).Scan(&post))
	for _, row := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO credential(actor_id,resource_id,role,expires_at,created_at)
VALUES($1,$4,'member',NULL,'2025-01-15'),($2,$4,'member',NULL,now()),($2,$4,'lead',NULL,now()),
 ($3,$4,'member',NULL,now()),($5,$4,'member',now()-interval '1 day',now()-interval '2 days')
ON CONFLICT DO NOTHING`, []any{f.member, org, vc, host, f.outsider}},
		{`INSERT INTO entity_reference(owner_entity_id,target_entity_id,role) VALUES($1,$2,'item'),($1,$3,'item')`, []any{post, vc, f.outsider}},
		{`UPDATE organization SET website='https://example.test/contributor' WHERE id=$1`, []any{org}},
		{`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'associate')`, []any{f.member, org}},
	} {
		_, err := f.pool.Exec(t.Context(), row.query, row.args...)
		require.NoError(t, err)
	}

	type contributorDetail struct {
		Actor struct {
			ID             uuid.UUID
			Website        *string
			AssociateCount *int
		}
		RoleLabel  string
		JoinedDate *time.Time
	}
	type content struct {
		Settings     json.RawMessage
		Contributors []struct {
			ID        uuid.UUID
			ActorType string
			Typename  string `json:"__typename"`
			About     struct{ DisplayName string }
		}
		SelectedIDs         []uuid.UUID
		ContributorDetails  []contributorDetail
		OrganizationDetails []contributorDetail
		UserDetails         []contributorDetail
		Counts              []contributorDirectoryCount
	}
	const selected = `content{... on ContributorsContent{
 contributors{id about{displayName}} counts{type count}
 contributorDetails{actor{id actorType url about{displayName tagline location avatar:facets(namespace:"profile",names:["avatar"]){namespace name value}}
   ... on User{skills keywords} ... on Organization{tags associateCount website}} roleLabel joinedDate}
}}`
	read := func(actor, id uuid.UUID, selection string) (content, *postPageTrace) {
		t.Helper()
		trace := &postPageTrace{statements: map[string]postPageStatement{}}
		ctx := context.WithValue(t.Context(), postPageTraceKey{}, trace)
		response := f.graphql(t, ctx, actor, `query($id:UUID!){post(id:$id){`+selection+`}}`, map[string]any{"id": id})
		var data struct {
			Errors []json.RawMessage
			Data   struct{ Post struct{ Content content } }
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &data))
		require.Empty(t, data.Errors, response.Body.String())
		return data.Data.Post.Content, trace
	}
	auto, listTrace := read(f.member, post, selected)
	require.Equal(t, []contributorDirectoryCount{{"user", 2}, {"organization", 1}, {"virtual_contributor", 1}}, auto.Counts)
	require.Len(t, auto.Contributors, 4)
	require.Equal(t, org, auto.Contributors[0].ID, "the organization lead is ranked before members")
	require.Equal(t, "A contributor organization", auto.Contributors[0].About.DisplayName)
	require.Equal(t, vc, auto.Contributors[3].ID)
	require.Len(t, auto.ContributorDetails, len(auto.Contributors))
	require.NotNil(t, auto.ContributorDetails[0].Actor.AssociateCount)
	require.Equal(t, 2, *auto.ContributorDetails[0].Actor.AssociateCount, "the creator and the added associate")
	require.NotNil(t, auto.ContributorDetails[0].Actor.Website)
	require.Equal(t, "https://example.test/contributor", *auto.ContributorDetails[0].Actor.Website)
	assertContributorCardWebsites(t, f, org, func() *string {
		card, _ := read(f.member, post, `content{... on ContributorsContent{contributorDetails(actorType:"organization"){actor{... on Organization{website}}}}}`)
		require.Len(t, card.ContributorDetails, 1)
		return card.ContributorDetails[0].Actor.Website
	})
	for i, entry := range auto.ContributorDetails {
		require.Equal(t, auto.Contributors[i].ID, entry.Actor.ID)
		switch entry.Actor.ID {
		case org, f.admin:
			require.Equal(t, "lead", entry.RoleLabel)
			if entry.Actor.ID == org {
				require.Nil(t, entry.JoinedDate)
			}
		case vc, f.member:
			require.Equal(t, "member", entry.RoleLabel)
			if entry.Actor.ID == f.member {
				require.NotNil(t, entry.JoinedDate)
				require.Equal(t, time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC), entry.JoinedDate.UTC())
			} else {
				require.Nil(t, entry.JoinedDate)
			}
		}
	}
	require.Equal(t, 1, listTrace.statements["ReadPostFace"].Calls)
	require.Equal(t, 1, listTrace.statements["ActorPlatformFieldRows"].Calls)

	_, err := f.pool.Exec(t.Context(), `INSERT INTO post(id,content_kind,settings)
SELECT create_entity_with_profile('post',$1,'second-contributor-list','Second contributor list',p_created_by=>$2),
 content_kind,settings FROM post WHERE id=$3`, host, f.admin, post)
	require.NoError(t, err)
	for _, root := range []struct {
		field string
		id    uuid.UUID
		query string
	}{
		{"node", post, `node(id:$id){... on Post{` + selected + `}}`},
		{"subtree", host, `subtree(root:$id,maxDepth:1,types:["post"],kinds:["contributors"],kindTypes:["post"]){edges{node{... on Post{` + selected + `}}}}`},
		{"spacePosts", host, `spacePosts(space:$id,kinds:["contributors"]){edges{node{` + selected + `}}}`},
	} {
		var response struct {
			Errors []json.RawMessage
			Data   struct {
				Node                struct{ Content content }
				Subtree, SpacePosts struct {
					Edges []struct{ Node struct{ Content content } }
				}
			}
		}
		trace := &postPageTrace{statements: map[string]postPageStatement{}}
		ctx := context.WithValue(t.Context(), postPageTraceKey{}, trace)
		payload := f.graphql(t, ctx, f.member, `query($id:UUID!){`+root.query+`}`, map[string]any{"id": root.id})
		require.NoError(t, json.Unmarshal(payload.Body.Bytes(), &response))
		require.Empty(t, response.Errors, payload.Body.String())
		require.Equal(t, 1, trace.statements["ActorPlatformFieldRows"].Calls, root.field)
		data := response.Data
		switch root.field {
		case "node":
			require.Equal(t, auto, data.Node.Content)
		case "subtree", "spacePosts":
			edges := data.Subtree.Edges
			if root.field == "spacePosts" {
				edges = data.SpacePosts.Edges
			}
			require.Len(t, edges, 2)
			for _, edge := range edges {
				require.Equal(t, auto, edge.Node.Content)
			}
		}
	}
	// A signed-out visitor reads the roster under the post's READ and each contributor's READ_META, as it reads the
	// space's members (#172).
	public, _ := read(entity.AnonymousActorID, post, selected)
	require.Equal(t, auto.Contributors, public.Contributors)
	require.Equal(t, auto.Counts, public.Counts)
	require.Len(t, public.ContributorDetails, len(auto.ContributorDetails))
	var guest uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_guest_graph('Directory guest',$1,now()+interval '1 hour')`,
		uuid.NewString()).Scan(&guest))
	directoryReaders := []uuid.UUID{entity.AnonymousActorID, guest, f.outsider}
	assertContributorDirectories(t, f, post, directoryReaders, auto.Counts, f.admin, f.member, org, vc)
	counts, countTrace := read(f.member, post, `content{... on ContributorsContent{counts{type count}}}`)
	require.Equal(t, auto.Counts, counts.Counts)
	require.Equal(t, countTrace.statements["ReadSubtreePage"].Calls+1, listTrace.statements["ReadSubtreePage"].Calls)
	settings, settingsTrace := read(f.member, post, `content{... on ContributorsContent{settings}}`)
	require.NotEmpty(t, settings.Settings)
	require.Equal(t, countTrace.statements["ReadSubtreePage"].Calls, settingsTrace.statements["ReadSubtreePage"].Calls)
	refs, refTrace := read(f.member, post, `content{... on ContributorsContent{contributors{id actorType __typename}}}`)
	require.Equal(t, countTrace.statements["ReadSubtreePage"].Calls, refTrace.statements["ReadSubtreePage"].Calls)
	require.Zero(t, countTrace.statements["ActorPlatformFieldRows"].Calls)
	require.Zero(t, refTrace.statements["ActorPlatformFieldRows"].Calls)
	require.Len(t, refs.Contributors, len(auto.Contributors))
	for i, actor := range refs.Contributors {
		require.Equal(t, auto.Contributors[i].ID, actor.ID)
	}
	require.Equal(t, "organization", refs.Contributors[0].ActorType)
	require.Equal(t, "Organization", refs.Contributors[0].Typename)
	require.Equal(t, "virtual_contributor", refs.Contributors[3].ActorType)
	require.Equal(t, "Agent", refs.Contributors[3].Typename)
	details, _ := read(f.member, post, `content{... on ContributorsContent{contributorDetails{roleLabel joinedDate}}}`)
	require.Len(t, details.ContributorDetails, len(auto.Contributors))
	require.Equal(t, "lead", details.ContributorDetails[0].RoleLabel)

	const card = `{actor{id about{displayName} ... on Organization{website associateCount}} roleLabel joinedDate}`
	allCards, allCardsTrace := read(f.member, post, `content{... on ContributorsContent{contributorDetails`+card+`}}`)
	organizationCards, organizationTrace := read(f.member, post, `content{... on ContributorsContent{
 counts{type count} contributorDetails(actorType:"organization")`+card+`}}`)
	require.Equal(t, allCards.ContributorDetails[:1], organizationCards.ContributorDetails)
	require.Equal(t, auto.Counts, organizationCards.Counts, "the active type does not narrow counts")
	require.Equal(t, allCardsTrace.statements["ReadSubtreePage"].Calls, organizationTrace.statements["ReadSubtreePage"].Calls)
	require.Less(t, organizationTrace.statements["ReadSubtreePage"].Rows, allCardsTrace.statements["ReadSubtreePage"].Rows, "inactive types are not hydrated")
	aliases, _ := read(f.member, post, `content{... on ContributorsContent{
 organizationDetails:contributorDetails(actorType:"organization")`+card+`
 userDetails:contributorDetails(actorType:"user")`+card+`}}`)
	require.Equal(t, allCards.ContributorDetails[:1], aliases.OrganizationDetails)
	require.Equal(t, allCards.ContributorDetails[1:3], aliases.UserDetails)

	_, err = f.pool.Exec(t.Context(), `UPDATE post SET settings=settings||'{"selection":{"mode":"custom"}}' WHERE id=$1`, post)
	require.NoError(t, err)
	custom, _ := read(f.member, post, selected)
	require.Len(t, custom.Contributors, 1)
	require.Equal(t, vc, custom.Contributors[0].ID)
	require.Equal(t, []contributorDirectoryCount{{"user", 0}, {"organization", 0}, {"virtual_contributor", 1}}, custom.Counts)
	const selection = `content{... on ContributorsContent{selectedIds}}`
	editor, _ := read(f.admin, post, selection)
	require.ElementsMatch(t, []uuid.UUID{vc, f.outsider}, editor.SelectedIDs, "the former member remains in the editable selection")
	viewer, _ := read(f.member, post, selection)
	require.Nil(t, viewer.SelectedIDs)
	var removed json.RawMessage
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!,$targets:[UUID!]!){setReferences(owner:$id,role:"item",targets:$targets){id}}`,
		map[string]any{"id": post, "targets": []uuid.UUID{vc}}, &removed))
	editor, _ = read(f.admin, post, selection)
	require.Equal(t, []uuid.UUID{vc}, editor.SelectedIDs)
	_, err = f.pool.Exec(t.Context(), `UPDATE post SET settings=jsonb_set(settings,'{types}','["user"]') WHERE id=$1`, post)
	require.NoError(t, err)
	deselected, _ := read(f.member, post, selected)
	require.NotNil(t, deselected.Contributors)
	require.Empty(t, deselected.Contributors)
	require.Equal(t, []contributorDirectoryCount{{"user", 0}, {"organization", 0}, {"virtual_contributor", 0}}, deselected.Counts)
	_, err = f.pool.Exec(t.Context(), `UPDATE space SET settings=settings||'{"user_information_visibility":"members"}' WHERE id=$1`, host)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `UPDATE post SET settings='{"types":["user","organization","virtual_contributor"]}' WHERE id=$1`, post)
	require.NoError(t, err)
	// Members only hides the member users from a non-member, signed in or not; organizations and agents stay, as legacy (#172 B).
	restricted, _ := read(f.outsider, post, selected)
	require.Equal(t, append(auto.Contributors[:0:0], auto.Contributors[0], auto.Contributors[3]), restricted.Contributors)
	require.Len(t, restricted.ContributorDetails, 2)
	require.Equal(t, []contributorDirectoryCount{{"user", 0}, {"organization", 1}, {"virtual_contributor", 1}}, restricted.Counts)
	hidden, _ := read(entity.AnonymousActorID, post, selected)
	require.Equal(t, restricted.Contributors, hidden.Contributors)
	require.Equal(t, restricted.Counts, hidden.Counts)
	assertContributorDirectories(t, f, post, directoryReaders, []contributorDirectoryCount{{"user", 0}, {"organization", 1}, {"virtual_contributor", 1}}, org, vc)
	stillMember, _ := read(f.member, post, selected)
	require.Equal(t, auto, stillMember)

	_, err = f.pool.Exec(t.Context(), `DELETE FROM credential WHERE resource_id=$1 AND actor_id=$2 AND role::authz_relation IN ('lead','member')`, host, f.admin)
	require.NoError(t, err)
	adminOnly, _ := read(f.member, post, selected)
	require.Len(t, adminOnly.ContributorDetails, len(auto.ContributorDetails))
	for _, entry := range adminOnly.ContributorDetails {
		if entry.Actor.ID == f.admin {
			require.Equal(t, "member", entry.RoleLabel)
			require.Nil(t, entry.JoinedDate)
		}
	}

	var hostless uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `WITH t AS (
 SELECT create_entity_with_profile('template',platform_id(),'hostless-contributors','Hostless template',
 p_created_by=>$1,p_detail=>'{"kind":"post"}') AS id
) INSERT INTO post(id,content_kind,settings)
SELECT create_entity_with_profile('post',t.id,'hostless-collection','Hostless collection',p_created_by=>$1),
 'contributors','{"types":["user"]}' FROM t RETURNING id`, f.admin).Scan(&hostless))
	empty, _ := read(f.admin, hostless, selected)
	require.NotNil(t, empty.Contributors)
	require.Empty(t, empty.Contributors)
	require.NotNil(t, empty.ContributorDetails)
	require.Empty(t, empty.ContributorDetails)
	require.NotNil(t, empty.Counts)
	require.Empty(t, empty.Counts)

	// Withhold the VC's own face in this isolated registry; the host and post stay readable.
	_, err = f.pool.Exec(t.Context(), `WITH removed AS (
 DELETE FROM grant_rule WHERE target_type='virtual_contributor' AND privilege='READ_META'
) DELETE FROM implication WHERE target_type='virtual_contributor' AND output='READ_META'`)
	require.NoError(t, err)
	f.serving.Reset()
	withheld, _ := read(f.member, post, selected)
	require.Len(t, withheld.Contributors, 3)
	require.Len(t, withheld.ContributorDetails, 3)
	require.Equal(t, []contributorDirectoryCount{{"user", 2}, {"organization", 1}, {"virtual_contributor", 0}}, withheld.Counts)
	assertContributorDirectories(t, f, post, directoryReaders, []contributorDirectoryCount{{"user", 0}, {"organization", 1}, {"virtual_contributor", 0}}, org)
	_, err = f.pool.Exec(t.Context(), `UPDATE space SET settings=settings-'user_information_visibility' WHERE id=$1`, host)
	require.NoError(t, err)
	assertContributorDirectories(t, f, post, directoryReaders, withheld.Counts, f.admin, f.member, org)
}

func TestCorePostFactoryCopiesTheAuthorizedTemplateBody(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	var template, body uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_entity_with_profile('template',$1,'starter-post','Starter Template',
NULL,NULL,$2,p_detail=>'{"kind":"post","captured_at":"2026-11-01T12:00:00Z"}')`, f.space, f.admin).Scan(&template))
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_entity_with_profile('post',$1,'starter-body','Starter post',
NULL,'The template body',$2,p_detail=>'{"content_kind":"text","settings":{},"response_policy":{}}')`, template, f.admin).Scan(&body))
	source := f.uploaded(t, f.space, f.admin, "image/png", "Template image")
	var data map[string]any
	require.Empty(t, f.call(t, f.admin, attachFileDocument, map[string]any{
		"owner": f.space, "file": source, "destination": "attachment", "name": "Template image",
	}, &data))
	legacyURI := "/api/private/rest/storage/document/" + source.String()
	_, err := f.pool.Exec(t.Context(), `INSERT INTO link(owner_entity_id,role,uri,created_by)
SELECT $1,id,$2,$3 FROM attribute_type WHERE namespace='core.link_role' AND name='cta'`, body, legacyURI, f.admin)
	require.NoError(t, err)
	args := map[string]any{"in": map[string]any{"parent": f.space, "template": template,
		"blueprint": map[string]any{"root": "post", "nodes": []any{map[string]any{"key": "post", "parent": nil,
			"profile": map[string]any{"display_name": "Copy of starter"}}}},
	}}
	memberCopy, adminCopy := postWriteAcrossCohorts(t, f, "create from a captured post template",
		postControlsCreateMutation, args, "")
	for _, copied := range []map[string]any{memberCopy, adminCopy} {
		post := createdPostID(t, copied)
		var origin uuid.UUID
		var title, description string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT p.origin_template_id,pr.display_name,pr.description
FROM post p JOIN profile pr ON pr.entity_id=p.id WHERE p.id=$1`, post).Scan(&origin, &title, &description))
		require.Equal(t, template, origin)
		require.Equal(t, "Copy of starter", title)
		require.Equal(t, "The template body", description)
		var file uuid.UUID
		var uri string
		var owned bool
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT l.file_id,l.uri,
  copied.owner_entity_id=l.owner_entity_id AND copied.content_hash=original.content_hash
FROM link l JOIN file copied ON copied.id=l.file_id JOIN file original ON original.id=$2
WHERE l.owner_entity_id=$1`, post, source).Scan(&file, &uri, &owned))
		require.True(t, owned)
		require.NotEqual(t, source, file)
		require.Equal(t, "/api/files/"+file.String(), uri)
	}
}

func TestCorePostActorReferencesUseTargetVerdicts(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	pool := testkit.RegistryDatabase(t)
	f := documentFixtureWithPool(t, pool, false, postPageTracer{})
	var organization, guest uuid.UUID
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT (g->>'organization_id')::uuid FROM create_organization($1,'A publisher',p_created_by=>$2) g`,
		"post-publisher-"+uuid.NewString(), f.admin).Scan(&organization))
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT create_guest_graph('A hidden publisher',$1,now()+interval '1 hour')`,
		"post-publisher-guest-"+uuid.NewString()).Scan(&guest))
	require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if err := pgscope.SetActorContext(t.Context(), tx, app.ActingIdentity{Requester: f.admin, Effective: f.admin}); err != nil {
			return err
		}
		for _, target := range []struct {
			id      uuid.UUID
			allowed bool
		}{{organization, true}, {guest, false}} {
			var allowed bool
			if err := tx.QueryRow(t.Context(), `SELECT v.allowed FROM public.authz_evaluate(
ARRAY[ROW($1::uuid,'READ_META')::public.authz_demand],false) v`, target.id).Scan(&allowed); err != nil {
				return err
			}
			require.Equal(t, target.allowed, allowed)
		}
		return nil
	}))
	_, err := pool.Exec(t.Context(), `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 VALUES($1,'post','draft_filter',ROW('string',NULL,NULL,'published')::authz_scalar)
 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, f.officePost)
	require.NoError(t, err)

	// Both source fields and a selected field of each target are served as
	// the real client asks. The document field keeps this a four-call detail.
	const detail = `query($id: UUID!){node(id:$id){id ... on Post{
 author{id about{displayName}} publishedBy{id about{displayName}}
 content{... on DocumentContent{document{id docType}}}
 }}}`
	type face struct {
		ID    uuid.UUID
		About *struct{ DisplayName string }
	}
	type node struct {
		ID                  uuid.UUID
		Author, PublishedBy *face
		Content             *struct {
			Document *face
			Tasks    []node
		}
	}
	read := func(t *testing.T, actor, id uuid.UUID, query string) (*node, *postPageTrace) {
		t.Helper()
		trace := &postPageTrace{statements: map[string]postPageStatement{}}
		ctx := context.WithValue(t.Context(), postPageTraceKey{}, trace)
		response := f.graphql(t, ctx, actor, query, map[string]any{"id": id})
		require.Equal(t, 200, response.Code)
		var result struct {
			Data   struct{ Node *node }
			Errors []json.RawMessage
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
		require.Empty(t, result.Errors, response.Body.String())
		return result.Data.Node, trace
	}
	checkCalls := func(t *testing.T, trace *postPageTrace, reads ...string) {
		t.Helper()
		for _, name := range append([]string{"SetActorContext", "begin", "commit"}, reads...) {
			assert.Equal(t, 1, trace.statements[name].Calls, "%s: %v", name, trace.statements)
		}
		assert.Len(t, trace.statements, len(reads)+3, "%v", trace.statements)
	}
	checkFace := func(t *testing.T, actual *face, expected *uuid.UUID) {
		t.Helper()
		if expected == nil {
			require.Nil(t, actual)
			return
		}
		require.NotNil(t, actual)
		require.Equal(t, *expected, actual.ID)
		require.NotNil(t, actual.About)
		require.NotEmpty(t, actual.About.DisplayName)
	}
	for _, sample := range []struct {
		name                                 string
		reader, author                       uuid.UUID
		publisher, wantAuthor, wantPublisher *uuid.UUID
		readPost                             bool
	}{
		{"administrator reads an organization face", f.admin, f.admin, &organization, &f.admin, &organization, true},
		{"member reads user faces", f.member, f.admin, &f.admin, &f.admin, &f.admin, true},
		{"denied publisher is null on a readable post", f.admin, f.admin, &guest, &f.admin, nil, true},
		{"denied author leaves publisher visible", f.admin, guest, &organization, nil, &organization, true},
		{"null publisher is independent of author", f.admin, f.admin, nil, &f.admin, nil, true},
		{"outsider cannot traverse a hidden source", f.outsider, f.admin, &organization, nil, nil, false},
		{"anonymous cannot traverse a hidden source", entity.AnonymousActorID, f.admin, &organization, nil, nil, false},
	} {
		t.Run(sample.name, func(t *testing.T) {
			_, err := pool.Exec(t.Context(), `UPDATE entity SET created_by=$2 WHERE id=$1`, f.officePost, sample.author)
			require.NoError(t, err)
			_, err = pool.Exec(t.Context(), `UPDATE post SET published_by=$2,
published_at=CASE WHEN $2::uuid IS NULL THEN NULL ELSE now() END WHERE id=$1`, f.officePost, sample.publisher)
			require.NoError(t, err)
			// The fixture stores both edges only in their foreign-key columns.
			var mirrored bool
			require.NoError(t, pool.QueryRow(t.Context(), `SELECT EXISTS(
 SELECT FROM entity_reference WHERE owner_entity_id=$1)`, f.officePost).Scan(&mirrored))
			require.False(t, mirrored)
			n, trace := read(t, sample.reader, f.officePost, detail)
			if !sample.readPost {
				require.Nil(t, n)
				return
			}
			require.NotNil(t, n)
			require.Equal(t, f.officePost, n.ID)
			checkFace(t, n.Author, sample.wantAuthor)
			checkFace(t, n.PublishedBy, sample.wantPublisher)
			require.NotNil(t, n.Content)
			require.NotNil(t, n.Content.Document)
			require.Equal(t, f.office, n.Content.Document.ID)
			checkCalls(t, trace, "ReadSubtreePage", "ReadPlainPostFace", "ReadDocumentFaces")
		})
	}
	t.Run("reference fields omitted", func(t *testing.T) {
		n, trace := read(t, f.admin, f.officePost, `query($id: UUID!){node(id:$id){id}}`)
		require.NotNil(t, n)
		require.Equal(t, f.officePost, n.ID)
		checkCalls(t, trace, "ReadSubtreePage")
	})
	t.Run("author alone", func(t *testing.T) {
		n, trace := read(t, f.admin, f.officePost,
			`query($id: UUID!){node(id:$id){id ... on Post{author{id about{displayName}}}}}`)
		require.NotNil(t, n)
		checkFace(t, n.Author, &f.admin)
		checkCalls(t, trace, "ReadSubtreePage")
	})
	t.Run("direct Post lookup", func(t *testing.T) {
		n, trace := read(t, f.admin, f.officePost,
			`query($id: UUID!){node:post(id:$id){id author{id about{displayName}} publishedBy{id about{displayName}}}}`)
		require.NotNil(t, n)
		checkFace(t, n.Author, &f.admin)
		checkFace(t, n.PublishedBy, &organization)
		checkCalls(t, trace, "ReadPosts", "ReadSubtreePage")
	})
	t.Run("nested task author", func(t *testing.T) {
		postControlsStage(t, f)
		board, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("task_board", "Board", map[string]any{}, nil))
		require.Empty(t, codes)
		task, codes := postControlsCreate(t, f, f.member, board, postControlsBlueprint("task", "First task", map[string]any{}, nil))
		require.Empty(t, codes)
		n, trace := read(t, f.admin, board, `query($id: UUID!){node(id:$id){... on Post{content{... on TaskBoardContent{
tasks{id author{id about{displayName}}}
}}}}}`)
		require.NotNil(t, n)
		require.NotNil(t, n.Content)
		require.Len(t, n.Content.Tasks, 1)
		require.Equal(t, task, n.Content.Tasks[0].ID)
		checkFace(t, n.Content.Tasks[0].Author, &f.member)
		checkCalls(t, trace, "ReadSubtreePage", "ReadPlainPostFace")

		n, trace = read(t, f.admin, task, `query($id: UUID!){node:post(id:$id){id reactions{total} parentPost{id}}}`)
		require.NotNil(t, n)
		require.Equal(t, task, n.ID)
		checkCalls(t, trace, "ReadPosts", "ReadSubtreePage", "ReadPlainPostFace")
		require.EqualValues(t, 1, trace.statements["ReadPlainPostFace"].Rows, "the header-only parent adds no Post face")
	})
}

func TestCorePostContentUsesTheDocumentFieldTier(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	pool := testkit.RegistryDatabase(t)
	_, err := pool.Exec(t.Context(), `UPDATE entity_type_config SET read_field_privileges=read_field_privileges ||
ARRAY[ROW('draftExpiresAt','UPDATE')::authz_read_field_privilege] WHERE entity_type='document'`)
	require.NoError(t, err)
	f := documentFixtureWithPool(t, pool, false, postPageTracer{})
	_, err = pool.Exec(t.Context(), `UPDATE document SET draft_expires_at='2099-01-01T00:00:00Z' WHERE id=$1`, f.office)
	require.NoError(t, err)
	const selection = `query($id:UUID!,$document:UUID!) {
  node(id:$id){... on Post{content{... on DocumentContent{document{id draftExpiresAt}}}}}
  direct:node(id:$document){... on Document{id draftExpiresAt}}
}`
	for _, actor := range []uuid.UUID{f.admin, f.member} {
		type document struct {
			ID             uuid.UUID
			DraftExpiresAt *string
		}
		var data struct {
			Node   struct{ Content struct{ Document document } }
			Direct document
		}
		require.Empty(t, f.call(t, actor, selection, map[string]any{"id": f.officePost, "document": f.office}, &data))
		doc := data.Node.Content.Document
		require.Equal(t, f.office, doc.ID)
		require.Equal(t, data.Direct, doc, "direct and nested Document reads use the same field declaration")
		if actor == f.admin {
			require.NotNil(t, doc.DraftExpiresAt)
			require.Contains(t, *doc.DraftExpiresAt, "2099-01-01")
		} else {
			require.Nil(t, doc.DraftExpiresAt)
		}
	}
}

func TestCorePostWritesOwnDocumentSlotsOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	officeFlag(t, f)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, f.office, f.content)
	require.NoError(t, err)
	draft, codes := f.createDocument(t, f.admin, map[string]any{
		"parent": f.space, "displayName": "Draft for a post", "docType": "EXCALIDRAW", "draft": true, "draftPurpose": "CALLOUT_DRAFT",
	})
	require.Empty(t, codes)
	blueprint := postControlsBlueprint("document", "Document post", map[string]any{}, nil)
	blueprint["nodes"] = append(blueprint["nodes"].([]any), map[string]any{
		"key": "body", "parent": "post", "type": "document", "role": "CONTENT", "adopt": draft,
	})
	for _, actor := range []uuid.UUID{uuid.Nil, f.outsider, f.member} {
		id, codes := postControlsCreate(t, f, actor, f.space, blueprint)
		require.NotEmpty(t, codes)
		require.Equal(t, uuid.Nil, id)
	}
	var otherSpace uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT parent_id FROM entity WHERE id=$1`, f.publicBoard).Scan(&otherSpace))
	foreignDraft, codes := f.createDocument(t, f.admin, map[string]any{
		"parent": otherSpace, "displayName": "Draft in another space", "docType": "EXCALIDRAW", "draft": true, "draftPurpose": "CALLOUT_DRAFT",
	})
	require.Empty(t, codes)
	nodes := blueprint["nodes"].([]any)
	adoption := nodes[len(nodes)-1].(map[string]any)
	adoption["adopt"] = foreignDraft
	response := f.graphql(t, ctx, f.admin, postControlsCreateMutation, map[string]any{"in": map[string]any{"parent": f.space, "blueprint": blueprint}})
	require.Contains(t, response.Body.String(), "AKB03")
	adoption["adopt"] = draft
	var parent uuid.UUID
	var expires *time.Time
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT e.parent_id,d.draft_expires_at FROM document d JOIN entity e USING(id) WHERE d.id=$1`, draft).Scan(&parent, &expires))
	require.Equal(t, f.space, parent)
	require.NotNil(t, expires)

	post, codes := postControlsCreate(t, f, f.admin, f.space, blueprint)
	require.Empty(t, codes)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT e.parent_id,d.draft_expires_at FROM document d JOIN entity e USING(id) WHERE d.id=$1`, draft).Scan(&parent, &expires))
	require.Equal(t, post, parent)
	response = f.graphql(t, ctx, f.admin, postControlsCreateMutation, map[string]any{"in": map[string]any{"parent": f.space, "blueprint": blueprint}})
	require.Contains(t, response.Body.String(), "AKB02")
	require.Nil(t, expires)
	const read = `query($id:UUID!){node(id:$id){... on Post{content{... on DocumentContent{document{id docType}}}}}}`
	var data struct {
		Node struct {
			Content struct{ Document *struct{ ID uuid.UUID } }
		}
	}
	require.Empty(t, f.call(t, f.admin, read, map[string]any{"id": post}, &data))
	require.NotNil(t, data.Node.Content.Document)
	require.Equal(t, draft, data.Node.Content.Document.ID)

	const typeOnly = `query($id:UUID!){node(id:$id){... on Post{content{__typename}}}}`
	response = f.graphql(t, ctx, f.admin, typeOnly, map[string]any{"id": post})
	require.Contains(t, response.Body.String(), `"__typename":"DocumentContent"`)

	const update = `mutation($id:UUID!,$content:JSON!){updatePost(id:$id,content:$content){node{id}}}`
	input := map[string]any{"id": post, "content": map[string]any{"document": map[string]any{"sourceDocument": f.office}}}
	require.NotEmpty(t, f.call(t, f.outsider, update, input, &data))
	require.Empty(t, f.call(t, f.admin, update, input, &data))
	require.Empty(t, f.call(t, f.admin, read, map[string]any{"id": post}, &data))
	require.NotNil(t, data.Node.Content.Document)
	replacement := data.Node.Content.Document.ID
	require.NotEqual(t, draft, replacement)
	require.NotEqual(t, f.office, replacement)
	var file uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT content_file_id FROM document WHERE id=$1`, replacement).Scan(&file))
	input["content"] = map[string]any{"document": nil}
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, update, input, &data))
	data.Node.Content.Document = nil
	require.Empty(t, f.call(t, f.admin, read, map[string]any{"id": post}, &data))
	require.NotNil(t, data.Node.Content.Document)
	require.Equal(t, replacement, data.Node.Content.Document.ID)
	var exists bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM file WHERE id=$1)`, file).Scan(&exists))
	require.True(t, exists)
	t.Run("a blueprint creates a blank document", func(t *testing.T) {
		blueprint := postControlsBlueprint("document", "Post with a new whiteboard", map[string]any{}, nil)
		blueprint["nodes"] = append(blueprint["nodes"].([]any), map[string]any{
			"key": "whiteboard", "parent": "post", "type": "document",
			"profile": map[string]any{"display_name": "Whiteboard"}, "attributes": []any{},
			"data": map[string]any{"doc_type": "excalidraw", "engine": "yjs", "role": "content", "has_content": false},
		})
		post, codes := postControlsCreate(t, f, f.admin, f.space, blueprint)
		require.Empty(t, codes)
		var kind, role string
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT d.doc_type,d.role FROM document d JOIN entity e USING(id)
	WHERE e.parent_id=$1`, post).Scan(&kind, &role))
		require.Equal(t, "excalidraw", kind)
		require.Equal(t, "content", role)
	})
}

func TestCorePostDocumentMoveAndDeleteOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	officeFlag(t, f)
	ctx := t.Context()
	responsePolicy := `{"allowed_document_types":["office_text"]}`
	source := seedDocumentPost(t, f, f.space, responsePolicy)
	target := seedDocumentPost(t, f, f.space, responsePolicy)
	post := seedDocumentPost(t, f, source, "{}")
	_, err := f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, f.office, f.content)
	require.NoError(t, err)
	doc, codes := f.createDocument(t, f.admin, map[string]any{"parent": post, "role": "CONTENT", "docType": "OFFICE_TEXT", "sourceDocument": f.office})
	require.Empty(t, codes)
	var file uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT content_file_id FROM document WHERE id=$1`, doc).Scan(&file))
	var data map[string]any
	const move = `mutation($id:UUID!,$parent:UUID!){movePost(id:$id,parent:$parent){post{id}}}`
	args := map[string]any{"id": post, "parent": target}
	require.NotEmpty(t, f.call(t, f.outsider, move, args, &data))
	// Model an imported attachment whose owner inherits the source post's bucket.
	_, err = f.pool.Exec(ctx, `UPDATE file SET bucket_id=$2 WHERE id=$1`, file, source)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `DELETE FROM storage_bucket WHERE entity_id=ANY($1::uuid[])`, []uuid.UUID{post, doc})
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `UPDATE storage_bucket SET quota_bytes=0 WHERE entity_id=$1`, target)
	require.NoError(t, err)
	response := f.graphql(t, ctx, f.admin, move, args)
	require.Contains(t, response.Body.String(), "QUOTA")
	var parent, bucket uuid.UUID
	const location = `SELECT e.parent_id,f.bucket_id FROM entity e CROSS JOIN file f WHERE e.id=$1 AND f.id=$2`
	require.NoError(t, f.pool.QueryRow(ctx, location, post, file).Scan(&parent, &bucket))
	require.Equal(t, source, parent)
	require.Equal(t, source, bucket)
	_, err = f.pool.Exec(ctx, `UPDATE storage_bucket SET quota_bytes=100 WHERE entity_id=$1`, target)
	require.NoError(t, err)
	require.Empty(t, f.call(t, f.admin, move, args, &data))
	require.NoError(t, f.pool.QueryRow(ctx, location, post, file).Scan(&parent, &bucket))
	require.Equal(t, target, parent)
	require.Equal(t, target, bucket)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT parent_id FROM entity WHERE id=$1`, doc).Scan(&parent))
	require.Equal(t, post, parent)

	const retire = `mutation($id:UUID!){deletePost(id:$id){deletedId}}`
	require.NotEmpty(t, f.call(t, f.outsider, retire, map[string]any{"id": post}, &data))
	require.Empty(t, f.call(t, f.admin, retire, map[string]any{"id": post}, &data))
	var live, fileExists bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM document WHERE id=$1), EXISTS(SELECT FROM file WHERE id=$2)`,
		doc, file).Scan(&live, &fileExists))
	require.False(t, live)
	require.False(t, fileExists)
}

func TestCorePostCopiesOfficeDocumentSlotsOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t, postPageTracer{})
	postControlsStage(t, f)
	officeFlag(t, f)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, f.office, f.content)
	require.NoError(t, err)
	var template uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('template',$1,'with-office','Office Template',
NULL,NULL,$2,p_detail=>'{"kind":"post","captured_at":"2026-11-01T12:00:00Z"}')`, f.space, f.admin).Scan(&template))
	body := seedDocumentPost(t, f, template, `{"allowed_document_types":["office_text"]}`)
	source, codes := f.createDocument(t, f.admin, map[string]any{"parent": body, "role": "CONTENT", "docType": "OFFICE_TEXT", "sourceDocument": f.office})
	require.Empty(t, codes)
	defaultSource, codes := f.createDocument(t, f.admin, map[string]any{
		"parent": body, "role": "RESPONSE_DEFAULT", "docType": "OFFICE_TEXT", "sourceDocument": f.office,
	})
	require.Empty(t, codes)
	const edit = `mutation($id:UUID!,$content:JSON!,$defaults:JSON){
		updatePost(id:$id,content:$content,responseDefaults:$defaults){node{id}}
	}`
	editPolicy := func(types ...string) map[string]any {
		return map[string]any{"id": body, "content": map[string]any{"templateBody": map[string]any{
			"responses": map[string]any{"kind": "document", "policy": map[string]any{"allowed_document_types": types}},
		}}}
	}
	defaults := func(post uuid.UUID) []uuid.UUID {
		t.Helper()
		var ids []uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT d.id FROM document d JOIN entity e USING(id)
 WHERE e.parent_id=$1 AND d.role='response_default')`, post).Scan(&ids))
		return ids
	}
	trace := f.tracePostMutation(t, edit, editPolicy("office_text", "office_sheet"), nil)
	require.Equal(t, 1, trace.statements["PostDocumentSlots"].Calls)
	require.Equal(t, []uuid.UUID{defaultSource}, defaults(body), "expanding the policy preserves the same default")
	input := map[string]any{"in": map[string]any{"parent": f.space, "template": template,
		"blueprint": map[string]any{"root": "post", "nodes": []any{map[string]any{"key": "post", "parent": nil,
			"profile": map[string]any{"display_name": "Office copy"}}}},
	}}
	var result map[string]any
	require.NotEmpty(t, f.call(t, f.outsider, postControlsCreateMutation, input, &result))
	trace = f.tracePostMutation(t, postControlsCreateMutation, input, &result)
	require.Equal(t, 1, trace.statements["PostDocumentSlots"].Calls, "both source roles share the slot read")
	copiedPost := createdPostID(t, result)
	for role, original := range map[string]uuid.UUID{"content": source, "response_default": defaultSource} {
		var copied uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT d.id FROM document d JOIN entity e USING(id)
WHERE e.parent_id=$1 AND d.role::text=$2`, copiedPost, role).Scan(&copied))
		require.NotEqual(t, original, copied)
		require.True(t, f.sameBytes(t, copied, f.content))
	}
	const clearDefaults = `mutation($id:UUID!,$defaults:JSON!){updatePost(id:$id,responseDefaults:$defaults){node{id}}}`
	require.Empty(t, f.call(t, f.admin, clearDefaults, map[string]any{"id": copiedPost, "defaults": map[string]any{"document": nil}}, &result))
	var roles []string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT d.role FROM document d JOIN entity e USING(id) WHERE e.parent_id=$1)`,
		copiedPost).Scan(&roles))
	require.Equal(t, []string{"content"}, roles)

	refuse := editPolicy("office_sheet")
	missing := uuid.New()
	refuse["content"].(map[string]any)["templateBody"].(map[string]any)["links"] = []map[string]any{
		{"uri": "/api/files/" + missing.String(), "file": missing},
	}
	require.NotEmpty(t, f.call(t, f.admin, edit, refuse, &result))
	require.Equal(t, []uuid.UUID{defaultSource}, defaults(body), "a failed later carrier write rolls back retirement")
	var types []string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT ARRAY(SELECT jsonb_array_elements_text(response_policy->'allowed_document_types'))
 FROM post WHERE id=$1`, body).Scan(&types))
	require.Equal(t, []string{"office_text", "office_sheet"}, types, "the failed edit also rolls back the policy")

	trace = f.tracePostMutation(t, edit, editPolicy("office_sheet"), nil)
	require.Equal(t, 1, trace.statements["PostDocumentSlots"].Calls)
	require.Empty(t, defaults(body), "excluding the saved default's type frees the slot")
	var exists bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM document WHERE id=$1)`, defaultSource).Scan(&exists))
	require.False(t, exists, "the incompatible document is retired")

	replace := editPolicy("office_text")
	replace["defaults"] = map[string]any{"document": map[string]any{"sourceDocument": f.office}}
	require.Empty(t, f.call(t, f.admin, edit, replace, &result))
	require.Len(t, defaults(body), 1)
	clearDefault := editPolicy("office_text", "office_sheet")
	clearDefault["defaults"] = map[string]any{"document": nil}
	trace = f.tracePostMutation(t, edit, clearDefault, nil)
	require.Equal(t, 1, trace.statements["PostDocumentSlots"].Calls)
	require.Empty(t, defaults(body), "explicit clear takes precedence over compatibility")

	require.Empty(t, f.call(t, f.admin, edit, replace, &result))
	require.Len(t, defaults(body), 1)
	textPolicy := map[string]any{"accept_new": true, "allowed_document_types": []string{"office_text"}}
	toText := map[string]any{"id": body, "content": map[string]any{"templateBody": map[string]any{
		"responses": map[string]any{"kind": "text", "policy": textPolicy},
	}}}
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, edit, toText, &result))
	require.Len(t, defaults(body), 1, "an invalid text policy leaves the document in place")
	delete(textPolicy, "allowed_document_types")
	trace = f.tracePostMutation(t, edit, toText, nil)
	require.Equal(t, 1, trace.statements["PostDocumentSlots"].Calls)
	require.Empty(t, defaults(body), "changing to text retires the document default")
	require.Empty(t, f.call(t, f.admin, postControlsCreateMutation, input, &result))
	copiedPost = createdPostID(t, result)
	var allowedResponseTypes []string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT allowed_response_types FROM post WHERE id=$1`, copiedPost).Scan(&allowedResponseTypes))
	require.Equal(t, []string{"post"}, allowedResponseTypes)
	require.Empty(t, defaults(copiedPost))
}

func TestCoreSpaceTemplateAppliesOfficePost(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t, postPageTracer{})
	postControlsStage(t, f)
	officeFlag(t, f)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `UPDATE file SET owner_entity_id=$1 WHERE id=$2`, f.office, f.content)
	require.NoError(t, err)
	var template, body uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_entity_with_profile('template',$1,'space-office','Office Space Template',
NULL,NULL,$2,p_detail=>'{"kind":"space","captured_at":"2026-11-01T12:00:00Z","settings":{"level":1}}')`, f.space, f.admin).Scan(&template))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,'office-body','Office Body',
'{"allow_callouts":true,"parent_rights_policy":"inherit"}',NULL,$2)`, template, f.admin).Scan(&body))
	source := *f
	source.space = body
	stage := postControlsStage(t, &source)
	post := seedDocumentPost(t, f, body, "{}")
	_, err = f.pool.Exec(ctx, `UPDATE post SET stage_id=$2 WHERE id=$1`, post, stage)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO post(id,content_kind,stage_id)
SELECT create_entity_with_profile('post',$1,NULL,'Another placement',NULL,NULL,$2),'text',$3`, body, f.admin, stage)
	require.NoError(t, err)
	document, codes := f.createDocument(t, f.admin, map[string]any{
		"parent": post, "role": "CONTENT", "docType": "OFFICE_TEXT", "sourceDocument": f.office,
	})
	require.Empty(t, codes)
	const apply = `mutation($space:UUID!,$template:UUID!,$mode:String!){applyTemplate(target:$space,template:$template,mode:$mode){node{id}}}`
	values := map[string]any{"space": f.space, "template": template, "mode": "add"}
	var data map[string]any
	require.Empty(t, f.call(t, f.admin, apply, values, &data))
	readCopy := func() uuid.UUID {
		var copyID uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT d.id FROM post p JOIN entity e USING (id)
JOIN entity child ON child.parent_id=p.id JOIN document d ON d.id=child.id
WHERE e.parent_id=$1 AND p.origin_template_id=$2 AND d.role='content'`, f.space, template).Scan(&copyID))
		require.NotEqual(t, document, copyID)
		return copyID
	}
	first := readCopy()
	require.True(t, f.sameBytes(t, first, f.content))
	var oldText uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT p.id FROM post p JOIN entity e USING(id)
WHERE e.parent_id=$1 AND p.origin_template_id=$2 AND p.content_kind='text'`, f.space, template).Scan(&oldText))
	values["mode"] = "replace"
	trace := f.tracePostMutation(t, apply, values, nil)
	require.Equal(t, 1, trace.statements["PostRetirementTree"].Calls)
	second := readCopy()
	require.NotEqual(t, first, second)
	var entityType string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT entity_type FROM entity WHERE id=$1`, first).Scan(&entityType))
	require.Equal(t, "tombstone", entityType)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT entity_type FROM entity WHERE id=$1`, oldText).Scan(&entityType))
	require.Equal(t, "tombstone", entityType)
}

// TestCorePDFDocumentResponseImportsThroughADraft witnesses legacy importCollaboraDocument on server-go
// (callout.resolver.mutations.ts:833, callout.service.ts:1237-1300 at 29f3090c8: a document contribution created from the
// uploaded file, never a blank), as the map's dispositions name it (requestUpload + createDocument(input{file})): the PDF is
// uploaded into the space's bucket, imported as a callout draft of the space whose type comes from the bytes, and adopted
// as the new response's content document in createPost (a draft is adopted within its own space). A PDF has no blank to create into (collabora.document.service.ts:731-750), so a response
// whose document node carries no content is refused and leaves nothing.
func TestCorePDFDocumentResponseImportsThroughADraft(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	officeFlag(t, f)
	ctx := t.Context()
	// A member responds, as on a callout open to members' document responses.
	callout := seedDocumentPost(t, f, f.space, `{"who":"members","accept_new":true,"allowed_document_types":["pdf"]}`)

	// (a) The upload ticket on the space, where the callout draft lives: an attachment of its bucket.
	var ticket struct{ RequestUpload *struct{ Token string } }
	require.Empty(t, f.call(t, f.member, `mutation($owner:UUID!){requestUpload(owner:$owner,mime:"application/pdf",size:3,
 action:"CREATE_AND_ATTACH",destination:"attachment",displayName:"Quarterly report.pdf"){token}}`,
		map[string]any{"owner": f.space}, &ticket))
	require.NotNil(t, ticket.RequestUpload)
	require.NotEmpty(t, ticket.RequestUpload.Token)
	// The PUT itself is the file container's (cmd/file); the committed, never-attached upload it leaves in the space's bucket
	// is modelled here.
	pdf := f.uploaded(t, f.space, f.member, "application/pdf", "Quarterly report.pdf")

	// (b) Imported as a callout draft of the space: the type is the bytes' (PDF), the name the file's without its extension.
	draft, codes := f.createDocument(t, f.member, map[string]any{"parent": f.space, "docType": "PDF", "draft": true, "draftPurpose": "CALLOUT_DRAFT", "file": pdf})
	require.Empty(t, codes)
	var docType string
	var expires *time.Time
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT doc_type::text,draft_expires_at FROM document WHERE id=$1`, draft).Scan(&docType, &expires))
	require.Equal(t, "pdf", docType)
	require.NotNil(t, expires, "a draft until a post adopts it")
	require.Equal(t, "Quarterly report", f.displayName(t, draft))
	require.True(t, f.sameBytes(t, draft, pdf), "the draft's content is its own row on the uploaded bytes")

	// (c) The response adopts the draft as its content document.
	response := postControlsBlueprint("document", "Quarterly report response", map[string]any{}, nil)
	response["nodes"] = append(response["nodes"].([]any), map[string]any{
		"key": "body", "parent": "post", "type": "document", "role": "CONTENT", "adopt": draft,
	})
	post, codes := postControlsCreate(t, f, f.member, callout, response)
	require.Empty(t, codes)
	const read = `query($id:UUID!){node(id:$id){... on Post{content{... on DocumentContent{document{id docType}}}}}}`
	var data struct {
		Node struct {
			Content struct {
				Document *struct {
					ID      uuid.UUID
					DocType string
				}
			}
		}
	}
	require.Empty(t, f.call(t, f.member, read, map[string]any{"id": post}, &data))
	require.NotNil(t, data.Node.Content.Document)
	require.Equal(t, draft, data.Node.Content.Document.ID)
	require.Equal(t, "PDF", data.Node.Content.Document.DocType)
	var parent uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT e.parent_id,d.draft_expires_at FROM document d JOIN entity e USING(id) WHERE d.id=$1`,
		draft).Scan(&parent, &expires))
	require.Equal(t, post, parent)
	require.Nil(t, expires, "adopted, no longer a draft")

	// A response with a PDF node and no content has no blank to create: refused, nothing written.
	blank := postControlsBlueprint("document", "Blank PDF response", map[string]any{}, nil)
	blank["nodes"] = append(blank["nodes"].([]any), map[string]any{
		"key": "body", "parent": "post", "type": "document",
		"profile": map[string]any{"display_name": "Blank PDF"}, "attributes": []any{},
		"data": map[string]any{"doc_type": "pdf", "engine": "wopi", "role": "content", "has_content": false},
	})
	_, codes = postControlsCreate(t, f, f.member, callout, blank)
	require.Equal(t, []string{"VALIDATION"}, codes)
	var residue int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM profile WHERE display_name IN ('Blank PDF response','Blank PDF')`).Scan(&residue))
	require.Zero(t, residue)
}

// TestSpacesContentOverHTTP: a spaces post serves its host's children (AUTO order) or its item references within the host's
// account (CUSTOM, reference order), each CUSTOM space under the reader's READ, hasHiddenSpaces naming only in-account spaces the
// reader may not READ (legacy space.collection.service.ts:118-251).
func TestSpacesContentOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t, postPageTracer{})
	var host, alpha, beta, other, post, closed uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT parent_id FROM entity WHERE id=$1`, f.publicBoard).Scan(&host))
	space := func(parent any, name, policy string, account, creator any, into *uuid.UUID) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,$2,$3,jsonb_build_object('allow_subspaces',true,
 'allow_callouts',true,'inherit_membership',false,'subspace_invites',false,'parent_rights_policy',$4::text,
 'allow_platform_support_as_admin',false,'visibility','active'),$5,$6)`, parent, "s-"+uuid.NewString()[:8], name, policy, account, creator).Scan(into))
	}
	space(host, "Alpha open", "inherit", nil, f.admin, &alpha)
	space(host, "Beta closed", "closed", nil, f.admin, &beta)
	var account uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'`, f.member).Scan(&account))
	space(entity.PlatformID, "Other account", "inherit", account, f.member, &other)
	_, err := f.pool.Exec(t.Context(), `UPDATE space SET pinned=true WHERE id=$1`, beta)
	require.NoError(t, err)
	collection := func(parent uuid.UUID, mode string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,content_kind,settings)
SELECT create_entity_with_profile('post',$1,'c-'||left(gen_random_uuid()::text,8),'Collection',p_created_by=>$2),'spaces',
 jsonb_build_object('selection',jsonb_build_object('mode',$3::text),'card_variant','compact') RETURNING id`, parent, f.admin, mode).Scan(&id))
		return id
	}
	post, closed = collection(host, "auto"), collection(f.space, "custom")

	type content struct {
		Settings        json.RawMessage
		HasHiddenSpaces bool
		SelectedIDs     []uuid.UUID
		Spaces          []struct {
			ID        uuid.UUID
			Pinned    bool
			About     struct{ DisplayName string }
			Subspaces []struct{ ID uuid.UUID }
		}
	}
	const selected = `content{... on SpacesContent{settings hasHiddenSpaces spaces{id pinned about{displayName}}}}`
	read := func(actor, id uuid.UUID, selection string) (*content, *postPageTrace) {
		t.Helper()
		trace := &postPageTrace{statements: map[string]postPageStatement{}}
		ctx := context.WithValue(t.Context(), postPageTraceKey{}, trace)
		response := f.graphql(t, ctx, actor, `query($id:UUID!){node(id:$id){... on Post{`+selection+`}}}`, map[string]any{"id": id})
		var data struct {
			Errors []json.RawMessage
			Data   struct{ Node *struct{ Content content } }
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &data))
		require.Empty(t, data.Errors, response.Body.String())
		if data.Data.Node == nil {
			return nil, trace
		}
		return &data.Data.Node.Content, trace
	}
	ids := func(c *content) []uuid.UUID {
		list := make([]uuid.UUID, 0, len(c.Spaces))
		for _, s := range c.Spaces {
			list = append(list, s.ID)
		}
		return list
	}
	auto, listTrace := read(f.outsider, post, selected)
	require.Equal(t, []uuid.UUID{beta, alpha}, ids(auto), "the host's children, pinned first")
	require.Equal(t, "Alpha open", auto.Spaces[1].About.DisplayName)
	require.False(t, auto.HasHiddenSpaces, "AUTO never flags")
	require.JSONEq(t, `{"selection":{"mode":"auto"},"card_variant":"compact"}`, string(auto.Settings))
	settings, settingsTrace := read(f.outsider, post, `content{... on SpacesContent{settings hasHiddenSpaces}}`)
	require.Empty(t, settings.Spaces)
	require.Equal(t, settingsTrace.statements["ReadPostFace"].Calls, listTrace.statements["ReadPostFace"].Calls)
	require.Equal(t, settingsTrace.statements["ReadSubtreePage"].Calls, listTrace.statements["ReadSubtreePage"].Calls,
		"the selected spaces join the page statement, no face read follows (Q15): %v", listTrace.statements)
	t.Logf("node spaces: %v; settings only: %v", listTrace.statements, settingsTrace.statements)

	_, err = f.pool.Exec(t.Context(), `UPDATE post SET settings=jsonb_set(settings,'{selection,mode}','"custom"') WHERE id=$1`, post)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `INSERT INTO entity_reference(owner_entity_id,target_entity_id,role,sort_order)
VALUES($1,$2,'item',0),($1,$3,'item',1),($1,$4,'item',2),($1,$5,'item',3)`, post, other, f.space, alpha, beta)
	require.NoError(t, err)
	// A referenced space read with the post's faces lists its own Space.subspaces too (#142)
	var alphaChild uuid.UUID
	space(alpha, "Alpha child", "inherit", nil, f.admin, &alphaChild)
	nested, _ := read(f.outsider, post, `content{... on SpacesContent{spaces{id subspaces{id}}}}`)
	listed := map[uuid.UUID][]struct{ ID uuid.UUID }{}
	for _, s := range nested.Spaces {
		listed[s.ID] = s.Subspaces
	}
	require.Equal(t, []struct{ ID uuid.UUID }{{alphaChild}}, listed[alpha], "%v", ids(nested))
	var spaceChild uuid.UUID
	space(f.space, "Documents child", "inherit", nil, f.admin, &spaceChild)
	// Read through the activity feed, an item space that is not on the page (f.space, another top-level space) is read with
	// the post's faces after it (readPostFaceReferences); its Space.subspaces still lists its child.
	_, err = f.pool.Exec(t.Context(), `WITH RECURSIVE up AS (SELECT id,parent_id FROM entity WHERE id=$2
	 UNION ALL SELECT e.id,e.parent_id FROM up u JOIN entity e ON e.id=u.parent_id WHERE u.parent_id<>u.id AND e.entity_type='space')
	 INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id)
	 SELECT 'post-created',$1,$3,$2,(SELECT id FROM up u WHERE (SELECT entity_type FROM entity WHERE id=u.parent_id)='platform')`, f.admin, host, post)
	require.NoError(t, err)
	var feed struct {
		Activity struct {
			Edges []struct {
				Node struct {
					Subject struct {
						ID      uuid.UUID
						Content struct {
							Spaces []struct {
								ID        uuid.UUID
								Subspaces *[]struct{ ID uuid.UUID }
							}
						}
					}
				}
			}
		}
	}
	require.Empty(t, f.call(t, f.admin, `query($space:UUID!){activity(space:$space){edges{node{subject{id ... on Post{content{
	 ... on SpacesContent{spaces{id subspaces{id}}}}}}}}}}`, map[string]any{"space": host}, &feed))
	require.Len(t, feed.Activity.Edges, 1)
	require.Equal(t, post, feed.Activity.Edges[0].Node.Subject.ID)
	var late *[]struct{ ID uuid.UUID }
	for _, s := range feed.Activity.Edges[0].Node.Subject.Content.Spaces {
		if s.ID == f.space {
			late = s.Subspaces
		}
	}
	require.NotNil(t, late)
	require.Equal(t, []struct{ ID uuid.UUID }{{spaceChild}}, *late)
	lateItemsCompleteAsPageRows(t, f, space, host, post, spaceChild)
	const selection = `content{... on SpacesContent{selectedIds}}`
	editor, _ := read(f.admin, post, selection)
	require.Equal(t, []uuid.UUID{other, f.space, alpha, beta}, editor.SelectedIDs, "the unavailable out-of-account target is editable")
	viewer, _ := read(f.outsider, post, selection)
	require.Nil(t, viewer.SelectedIDs)
	for _, reader := range []struct {
		name   string
		actor  uuid.UUID
		spaces []uuid.UUID
		hidden bool
	}{
		{"admin", f.admin, []uuid.UUID{f.space, alpha, beta}, false},
		{"member", f.member, []uuid.UUID{f.space, alpha}, true},
		{"outsider", f.outsider, []uuid.UUID{alpha}, true},
	} {
		custom, _ := read(reader.actor, post, selected)
		require.Equal(t, reader.spaces, ids(custom), "%s: the account's selected spaces it may READ, in reference order", reader.name)
		require.Equal(t, reader.hidden, custom.HasHiddenSpaces, reader.name)
	}
	for _, root := range []struct {
		field, query string
		id           uuid.UUID
	}{
		{"post", `post(id:$id){` + selected + `}`, post},
		{"subtree", `subtree(root:$id,maxDepth:1,types:["post"],kinds:["spaces"],kindTypes:["post"]){edges{node{... on Post{` + selected + `}}}}`, host},
		{"spacePosts", `spacePosts(space:$id,kinds:["spaces"]){edges{node{` + selected + `}}}`, host},
	} {
		var data struct {
			Post                *struct{ Content content }
			Subtree, SpacePosts struct {
				Edges []struct{ Node struct{ Content content } }
			}
		}
		trace := &postPageTrace{statements: map[string]postPageStatement{}}
		document := `query($id:UUID!){` + root.query + `}`
		response := f.graphql(t, context.WithValue(t.Context(), postPageTraceKey{}, trace), f.member, document, map[string]any{"id": root.id})
		var answer struct {
			Data   json.RawMessage
			Errors []json.RawMessage
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer))
		require.Empty(t, answer.Errors, response.Body.String())
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		sql := -2 // begin and commit
		for _, statement := range trace.statements {
			sql += statement.Calls
		}
		require.LessOrEqual(t, sql, testkit.Budget(t, document).MaxSQL, "%s: %v", root.field, trace.statements)
		got := data.Post
		if root.field != "post" {
			edges := data.Subtree.Edges
			if root.field == "spacePosts" {
				edges = data.SpacePosts.Edges
			}
			require.Len(t, edges, 1, root.field)
			got = &edges[0].Node
		}
		require.NotNil(t, got, root.field)
		require.Equal(t, []uuid.UUID{f.space, alpha}, ids(&got.Content), root.field)
		require.True(t, got.Content.HasHiddenSpaces, root.field)
	}

	_, err = f.pool.Exec(t.Context(), `DELETE FROM entity_reference WHERE owner_entity_id=$1 AND target_entity_id<>$2`, post, other)
	require.NoError(t, err)
	stale, _ := read(f.outsider, post, selected)
	require.Empty(t, stale.Spaces)
	require.False(t, stale.HasHiddenSpaces, "a space outside the host's account never flags")

	denied, _ := read(f.outsider, closed, selected)
	require.Nil(t, denied, "a collection the reader may not READ answers nothing")
	empty, _ := read(f.member, closed, selected)
	require.NotNil(t, empty)
	require.Empty(t, empty.Spaces)
	require.False(t, empty.HasHiddenSpaces, "an empty selection")
}

// TestSpacesContentAddsNoSendsWithoutASpacesPost: a tree page that selects SpacesContent.spaces and their membership
// status sends what the same page without them sends, first page and continuation, when it holds no spaces post.
// The continuation page's +2 are a spaces post's face read and the
// viewer's open requests, both only for a page whose spaces post lists spaces it does not hold.
func TestSpacesContentAddsNoSendsWithoutASpacesPost(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t, postPageTracer{})
	_, err := f.pool.Exec(t.Context(), `INSERT INTO post(id,content_kind)
SELECT create_entity_with_profile('post',$1,'w-'||g,'Post '||g,p_created_by=>$2),'text' FROM generate_series(1,3) g`, f.space, f.admin)
	require.NoError(t, err)
	page := func(arm string, after *string) (map[string]int, *string) {
		t.Helper()
		trace := &postPageTrace{statements: map[string]postPageStatement{}}
		response := f.graphql(t, context.WithValue(t.Context(), postPageTraceKey{}, trace), f.member, `query($id:UUID!,$after:String){
 subtree(root:$id,maxDepth:1,types:["post"],first:2,after:$after){edges{node{id ... on Post{content{__typename ...on SpacesContent{`+arm+`}}}}}
 pageInfo{endCursor}}}`, map[string]any{"id": f.space, "after": after})
		var answer struct {
			Errors []json.RawMessage
			Data   struct {
				Subtree struct{ PageInfo struct{ EndCursor *string } }
			}
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer))
		require.Empty(t, answer.Errors, response.Body.String())
		require.NotNil(t, answer.Data.Subtree.PageInfo.EndCursor)
		census := map[string]int{}
		for name, statement := range trace.statements {
			census[name] = statement.Calls
		}
		return census, answer.Data.Subtree.PageInfo.EndCursor
	}
	pages := func(arm string) []map[string]int {
		first, after := page(arm, nil)
		next, _ := page(arm, after) // a cursor binds its selection
		return []map[string]int{first, next}
	}
	without, with := pages(`settings`), pages(`settings spaces{id membership{status}}`)
	require.Equal(t, without, with, "no face read and no open-requests read without a spaces post, first page and continuation")
	require.NotContains(t, with[1], "ViewerOpenRequests")
}

// TestSpacesContentContinuationAddsNoSends: a SpaceTree continuation page whose spaces post lists the spaces page 1 held
// sends what the same page holding a text post sends, AUTO and CUSTOM, member and admin: the page statement admits the
// selected targets with its own rows (budgets.tsv subtree Q15), so no face read by id follows it. A selected
// membership status adds only the one keyed read of the viewer's open requests that resolves the standing of the spaces the
// post lists, once they are loaded.
func TestSpacesContentContinuationAddsNoSends(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t, postPageTracer{})
	children := make([]uuid.UUID, 2)
	for i := range children {
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,$2,$3,'{"allow_subspaces":true,"allow_callouts":true,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,
 "visibility":"active"}',NULL,$4)`, f.space, "q15-"+uuid.NewString()[:8], []string{"Child A", "Child B"}[i], f.admin).Scan(&children[i]))
	}
	var post uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,content_kind,settings)
SELECT create_entity_with_profile('post',$1,'q15-spaces','Spaces',p_created_by=>$2),'text','{"selection":{"mode":"auto"}}' RETURNING id`,
		f.space, f.admin).Scan(&post))
	_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_reference(owner_entity_id,target_entity_id,role,sort_order)
VALUES($1,$2,'item',0),($1,$3,'item',1)`, post, children[1], children[0])
	require.NoError(t, err)
	query := func(status string) string {
		return `query($id:UUID!,$first:Int!,$after:String){subtree(root:$id,maxDepth:1,types:["post","space"],first:$first,after:$after){
 edges{node{id ... on Space{pinned membership{roles} leads{id}} ... on Post{content{__typename ...on SpacesContent{hasHiddenSpaces
 spaces{id url pinned status isContentPublic tags ` + status + ` about{displayName} leads{id about{displayName}}}}}}}} pageInfo{endCursor}}}`
	}
	type spaces struct {
		ID         uuid.UUID
		Membership struct{ Status string }
		About      struct{ DisplayName string }
	}
	page := func(actor uuid.UUID, status string, first int, after *string) (ids []uuid.UUID, served []spaces, census map[string]int, cursor *string) {
		t.Helper()
		trace := &postPageTrace{statements: map[string]postPageStatement{}}
		response := f.graphql(t, context.WithValue(t.Context(), postPageTraceKey{}, trace), actor, query(status),
			map[string]any{"id": f.space, "first": first, "after": after})
		var answer struct {
			Errors []json.RawMessage
			Data   struct {
				Subtree struct {
					Edges []struct {
						Node struct {
							ID      uuid.UUID
							Content *struct{ Spaces []spaces }
						}
					}
					PageInfo struct{ EndCursor *string }
				}
			}
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer))
		require.Empty(t, answer.Errors, response.Body.String())
		census = map[string]int{}
		for name, statement := range trace.statements {
			census[name] = statement.Calls
		}
		for _, edge := range answer.Data.Subtree.Edges {
			ids = append(ids, edge.Node.ID)
			if edge.Node.ID == post && edge.Node.Content != nil {
				served = edge.Node.Content.Spaces
			}
		}
		return ids, served, census, answer.Data.Subtree.PageInfo.EndCursor
	}
	all, _, _, _ := page(f.admin, "", 100, nil)
	first := slices.Index(all, post)
	require.Positive(t, first)
	for _, child := range children {
		require.Less(t, slices.Index(all, child), first, "page 1 holds the post's spaces")
	}
	continuation := func(actor uuid.UUID, status string) ([]spaces, map[string]int) {
		held, _, _, cursor := page(actor, status, first, nil)
		require.NotContains(t, held, post)
		next, served, census, _ := page(actor, status, first, cursor)
		require.Equal(t, post, next[0])
		return served, census
	}
	for _, actor := range []struct {
		name string
		id   uuid.UUID
	}{{"member", f.member}, {"admin", f.admin}} {
		for _, status := range []string{"", "membership{status}"} {
			sends := map[string]map[string]int{}
			for _, mode := range []string{"text", "auto", "custom"} {
				kind := map[bool]string{true: "text", false: "spaces"}[mode == "text"]
				_, err := f.pool.Exec(t.Context(), `UPDATE post SET content_kind=$2::text::authz_entity_kind,
 settings=jsonb_set(settings,'{selection,mode}',to_jsonb($3::text)) WHERE id=$1`, post, kind, mode)
				require.NoError(t, err)
				served, census := continuation(actor.id, status)
				sends[mode] = census
				if mode == "text" {
					require.Empty(t, served)
					continue
				}
				want := map[string][]uuid.UUID{"auto": children, "custom": {children[1], children[0]}}[mode]
				got := make([]uuid.UUID, 0, len(served))
				for _, s := range served {
					got = append(got, s.ID)
					require.Equal(t, status != "", s.Membership.Status != "", "%s %s: the selected membership status", actor.name, mode)
					require.NotEmpty(t, s.About.DisplayName)
				}
				require.ElementsMatch(t, want, got, "%s %s", actor.name, mode)
			}
			t.Logf("%s %q continuation sends: text %v; auto %v; custom %v", actor.name, status, sends["text"], sends["auto"], sends["custom"])
			want := maps.Clone(sends["text"])
			require.Equal(t, 1, want["ReadPlainPostFace"], "the text post uses the smaller face read")
			delete(want, "ReadPlainPostFace")
			want["ReadPostFace"] = 1 // a spaces post needs its collection projection in that same send
			if status != "" {
				want["ViewerOpenRequests"] = 1 // the one keyed read of the listed spaces' standing, after their faces are loaded
			}
			require.Equal(t, want, sends["auto"], "%s %q: an AUTO spaces post adds no page read", actor.name, status)
			require.Equal(t, want, sends["custom"], "%s %q: a CUSTOM spaces post adds no page read", actor.name, status)
		}
	}
}

// TestSpacesContentStandingFollowsTheViewerOverHTTP: the spaces of a spaces post answer their flags and their membership status
// from the viewer's standing, as the same space's own page does, whether the page's own space rows ask for it as well or not,
// and the page reads the viewer's open requests once. A member of the space is offered neither action, an applicant neither,
// a stranger the application.
func TestSpacesContentStandingFollowsTheViewerOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t, postPageTracer{})
	var child, applicant uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT create_space_graph($1,$2,'Child A','{"allow_subspaces":true,"allow_callouts":true,
 "inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"inherit","allow_platform_support_as_admin":false,
 "visibility":"active"}',NULL,$3)`, f.space, "standing-"+uuid.NewString()[:8], f.admin).Scan(&child))
	_, err := f.pool.Exec(t.Context(), `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value) VALUES($1,'space','membership_policy',ROW('string',NULL,NULL,'applications')::authz_scalar)
 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=excluded.value`, child)
	require.NoError(t, err)
	name := "applicant-" + uuid.NewString()
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (create_user_graph($1,$2,'App','Licant','Space Applicant')->>'user_id')::uuid`, name, name+"@test.invalid").Scan(&applicant))
	// the viewers all read the space's parent; they differ in what they hold of the space itself
	for _, viewer := range []uuid.UUID{applicant, f.outsider} {
		_, err = f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, viewer, f.space)
		require.NoError(t, err)
	}
	_, err = f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, f.member, child)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `SELECT create_membership_request(uuidv7(),$1,'membership_application',$2,NULL,ARRAY['member']::public.authz_credential_role[],
 NULL,'[]'::jsonb,NULL,$2,now(),NULL,NULL)`, child, applicant)
	require.NoError(t, err)
	var post uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,content_kind,settings)
SELECT create_entity_with_profile('post',$1,'standing-spaces','Spaces',p_created_by=>$2),'spaces','{"selection":{"mode":"auto"}}' RETURNING id`, f.space, f.admin).Scan(&post))
	type standing struct {
		ID         uuid.UUID
		Can        *struct{ Join, Apply bool }
		Membership *struct{ Status string }
	}
	read := func(actor uuid.UUID, query string, variables map[string]any, into any) int {
		t.Helper()
		trace := &postPageTrace{statements: map[string]postPageStatement{}}
		response := f.graphql(t, context.WithValue(t.Context(), postPageTraceKey{}, trace), actor, query, variables)
		var answer struct {
			Errors []json.RawMessage
			Data   json.RawMessage
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer))
		require.Empty(t, answer.Errors, response.Body.String())
		require.NoError(t, json.Unmarshal(answer.Data, into))
		return trace.statements["ViewerOpenRequests"].Calls
	}
	const rowsAsk = `... on Space{can{join apply} membership{status}}`
	for label, rows := range map[string]string{"the space rows ask as well": rowsAsk, "only the content asks": ``} {
		document := `query($id:UUID!){subtree(root:$id,maxDepth:1,types:["post","space"],first:100){edges{node{id ` + rows + `
 ... on Post{content{__typename ...on SpacesContent{spaces{id can{join apply} membership{status}}}}}}}}}`
		for who, viewer := range map[string]uuid.UUID{"member": f.member, "applicant": applicant, "stranger": f.outsider} {
			var own struct{ Node standing }
			read(viewer, `query($id:UUID!){node(id:$id){... on Space{id can{join apply} membership{status}}}}`, map[string]any{"id": child}, &own)
			require.NotNil(t, own.Node.Can)
			require.NotNil(t, own.Node.Membership)
			var page struct {
				Subtree struct {
					Edges []struct {
						Node struct {
							standing
							Content *struct{ Spaces []standing }
						}
					}
				}
			}
			require.Equal(t, 1, read(viewer, document, map[string]any{"id": f.space}, &page), "%s, %s: one read of the open requests", label, who)
			var served []standing
			for _, edge := range page.Subtree.Edges {
				if edge.Node.ID == post && edge.Node.Content != nil {
					served = edge.Node.Content.Spaces
				}
				if edge.Node.ID == child && rows != "" {
					require.Equal(t, own.Node.Can, edge.Node.Can, "%s, %s: the row's flags", label, who)
					require.Equal(t, own.Node.Membership, edge.Node.Membership, "%s, %s: the row's status", label, who)
				}
			}
			var found bool
			for _, space := range served {
				if space.ID != child {
					continue
				}
				found = true
				require.NotNil(t, space.Can, "%s, %s", label, who)
				require.Equal(t, *own.Node.Can, *space.Can, "%s, %s: the content's flags follow the viewer's standing", label, who)
				require.NotNil(t, space.Membership, "%s, %s", label, who)
				require.Equal(t, own.Node.Membership.Status, space.Membership.Status, "%s, %s: the content's status", label, who)
			}
			require.True(t, found, "%s, %s: the post lists the space", label, who)
			if who == "member" {
				require.Equal(t, "MEMBER", own.Node.Membership.Status)
				require.False(t, own.Node.Can.Apply)
			}
			if who == "applicant" {
				require.Equal(t, "APPLIED", own.Node.Membership.Status)
				require.False(t, own.Node.Can.Apply)
			}
			if who == "stranger" {
				require.Equal(t, "NONE", own.Node.Membership.Status)
				require.True(t, own.Node.Can.Apply, "a viewer with no standing is offered the application")
			}
		}
	}
}

// TestCorePostTagsEditReplacesEveryVocabulary: a post's tags are its labels in every core.tags vocabulary, as subtree
// serves them. An imported post keeps them in its own vocabulary, a native
// one in the platform's; updatePost(tags:) replaces that one set, as legacy replaces the tagset's tags
// (tagset.service.ts:115-124), keeping the post's other vocabularies; a member without UPDATE changes nothing.
func TestCorePostTagsEditReplacesEveryVocabulary(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	stage := postControlsStage(t, f)
	imported := postControlsBlueprint("text", "Imported tags", map[string]any{}, []any{map[string]any{"key": "tags", "owner": "post",
		"type": "core.tags", "name": "default", "settings": map[string]any{}, "values": []any{
			map[string]any{"key": "1", "value": "Old one", "sort_order": 0, "settings": map[string]any{}},
			map[string]any{"key": "2", "value": "Old two", "sort_order": 1, "settings": map[string]any{}}}}})
	imported["labels"] = []any{map[string]any{"owner": "post", "value": "1", "sort_order": 0}, map[string]any{"owner": "post", "value": "2", "sort_order": 1}}
	post, codes := postControlsCreate(t, f, f.admin, f.space, imported)
	require.Empty(t, codes)
	native, codes := postControlsCreate(t, f, f.admin, f.space, postControlsBlueprint("event", "Native tags",
		map[string]any{"starts_on": "2026-12-01", "ends_on": "2026-12-02"}, nil))
	require.Empty(t, codes)
	_, err := f.pool.Exec(t.Context(), `INSERT INTO label(entity_id,value_id) SELECT $1,c.id FROM choice c JOIN choice_set s ON s.id=c.choice_set_id
 JOIN attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='event_type' AND c.value='meeting'`, native)
	require.NoError(t, err)
	tags := func(id uuid.UUID) []string {
		t.Helper()
		var page struct {
			Subtree struct {
				Edges []struct{ Node struct{ Tags []string } }
			}
		}
		require.Empty(t, f.call(t, f.admin, `query($id:UUID!){subtree(root:$id,includeRoot:true,maxDepth:0,types:["post"]){
 edges{node{... on Post{tags}}}}}`, map[string]any{"id": id}, &page))
		require.Len(t, page.Subtree.Edges, 1)
		return append([]string{}, page.Subtree.Edges[0].Node.Tags...)
	}
	require.Equal(t, []string{"Old one", "Old two"}, tags(post))

	const update = `mutation($id:UUID!,$tags:[String!]){updatePost(id:$id,tags:$tags){node{id}}}`
	var data map[string]any
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.member, update, map[string]any{"id": post, "tags": []string{"Member tag"}}, &data))
	require.Equal(t, []string{"Old one", "Old two"}, tags(post), "a member without UPDATE changes nothing")
	for _, edit := range []struct {
		name string
		post uuid.UUID
		tags []string
	}{
		{"imported: one kept, one dropped, one new", post, []string{"Old two", "New tag"}},
		{"imported: cleared", post, []string{}},
		{"native: set", native, []string{"First", "Second"}},
		{"native: replaced", native, []string{"Second"}},
	} {
		require.Empty(t, f.call(t, f.admin, update, map[string]any{"id": edit.post, "tags": edit.tags}, &data), edit.name)
		require.Equal(t, edit.tags, tags(edit.post), edit.name)
	}
	var typed int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM label l JOIN choice c ON c.id=l.value_id
 JOIN choice_set s ON s.id=c.choice_set_id JOIN attribute_type a ON a.id=s.attribute_type_id
 WHERE l.entity_id=$1 AND a.namespace='core' AND a.name='event_type'`, native).Scan(&typed))
	require.Equal(t, 1, typed, "another vocabulary of the post is not its tags")

	_, err = f.pool.Exec(t.Context(), "UPDATE post SET stage_id=$1 WHERE id=$2", stage, native)
	require.NoError(t, err)
	var feed struct {
		SpacePosts struct{ TagCounts []app.TagCount }
	}
	require.Empty(t, f.call(t, f.member, `query($space:UUID!,$stage:UUID!){
 spacePosts(space:$space,stage:$stage){tagCounts{tag count}}}`, map[string]any{"space": f.space, "stage": stage}, &feed))
	require.Equal(t, []app.TagCount{{Tag: "Second", Count: 1}}, feed.SpacePosts.TagCounts)
}

func TestResolvedSpacePageMatchesDirectNodeOverHTTP(t *testing.T) {
	t.Parallel()
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	var handle string
	require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT handle FROM entity WHERE id=$1", f.space).Scan(&handle))
	const query = `query($id:UUID!,$url:String!){
	  node(id:$id){...SpaceFields}
	  resolve(url:$url){space{id} spacePage:space{...SpaceFields}}
	}
	fragment SpaceFields on Space {
	  id handle status isContentPublic settings tags
	  about{displayName tagline description}
	  can{read createEvent update delete apply}
	  storage{maxFileSize allowedMimeTypes can{upload}}
	  membership{roles status request{id state direction message createdAt createdBy{id}}}
	  stages{id name description sortOrder settings} currentStage{id}
	  guidelines applicationForm host{id account{id}} leads{id} entitlements{name}
	}`
	for _, actor := range []uuid.UUID{entity.AnonymousActorID, f.member, f.admin} {
		var data struct {
			Node    json.RawMessage
			Resolve struct{ SpacePage json.RawMessage }
		}
		var reply struct {
			Data   json.RawMessage
			Errors []json.RawMessage
		}
		response := f.graphql(t, t.Context(), actor, query, map[string]any{"id": f.space, "url": "/" + handle})
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &reply))
		require.Empty(t, reply.Errors)
		require.NoError(t, json.Unmarshal(reply.Data, &data))
		require.JSONEq(t, string(data.Node), string(data.Resolve.SpacePage))
	}
}

func TestCoreSetPostPublisherOverHTTP(t *testing.T) {
	// Serial: asserts a latency budget.
	f := newFileFixture(t)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role)
VALUES($1,platform_id(),'content-full-access'),($2,platform_id(),'resource-admin')`, f.member, f.outsider)
	require.NoError(t, err)
	const operation = `mutation($id:UUID!,$user:UUID,$at:DateTime){
 setPostPublisher(id:$id,publishedBy:$user,publishedAt:$at){id status publishedAt publishedBy{id}}}`
	type post struct {
		ID          uuid.UUID
		Status      string
		PublishedAt time.Time
		PublishedBy *struct{ ID uuid.UUID }
	}
	audits := func() int {
		var count int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE subject_id=$1
 AND category='platform_resource' AND action='visibility_changed' AND payload->>'resourceKind'='callout-publisher'`, f.post).Scan(&count))
		return count
	}
	at := time.Date(2026, 12, 1, 13, 30, 0, 0, time.UTC)
	args := map[string]any{"id": f.post, "user": f.admin, "at": at}
	require.Equal(t, []string{"FORBIDDEN"}, f.do(t, f.admin, operation, args).codes())
	require.Zero(t, audits())
	var samples []testkit.BudgetSample
	for _, holder := range []struct {
		actor     uuid.UUID
		state     string
		disclosed bool
	}{{f.member, "draft", false}, {f.member, "draft", true}, {f.outsider, "published", true}} {
		_, err := f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,machine,value)
 VALUES($1,'post','draft_filter','post',ROW('string',NULL,NULL,$2::text)::authz_scalar)
 ON CONFLICT(entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, f.post, holder.state)
		require.NoError(t, err)
		if holder.disclosed {
			role := "member"
			if holder.state == "draft" {
				role = "admin"
			}
			_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, holder.actor, f.space, role)
			require.NoError(t, err)
		}
		start := time.Now()
		answer := f.do(t, holder.actor, operation, args)
		samples = append(samples, testkit.BudgetSample{SQLQueries: answer.Extensions.SQLQueries, SQLControls: answer.Extensions.SQLControls, Elapsed: time.Since(start)})
		require.Empty(t, answer.Errors, "holder on %s, committed audits %d, SQL %d", holder.state, audits(), answer.Extensions.SQLQueries)
		var data struct{ SetPostPublisher *post }
		require.NoError(t, json.Unmarshal(answer.Data, &data))
		result := data.SetPostPublisher
		if holder.disclosed {
			require.NotNil(t, result)
			require.Equal(t, f.post, result.ID)
			require.Equal(t, strings.ToUpper(holder.state), result.Status)
			require.True(t, at.Equal(result.PublishedAt))
			require.NotNil(t, result.PublishedBy)
			require.Equal(t, f.admin, result.PublishedBy.ID)
		} else {
			require.Nil(t, result, "the admitted correction discloses no unreadable draft")
		}
		var recorded, publisher uuid.UUID
		var storedAt time.Time
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT a.initiator_id,p.published_by,p.published_at
 FROM post p JOIN audit_entry a ON a.subject_id=p.id WHERE p.id=$1 AND a.initiator_id=$2
 AND a.action='visibility_changed' AND a.payload->>'resourceKind'='callout-publisher' ORDER BY a.created_at DESC LIMIT 1`,
			f.post, holder.actor).Scan(&recorded, &publisher, &storedAt))
		require.Equal(t, holder.actor, recorded)
		require.Equal(t, f.admin, publisher)
		require.True(t, at.Equal(storedAt))
	}
	for _, invalid := range []uuid.UUID{uuid.New(), f.space} {
		args["user"] = invalid
		require.Equal(t, []string{"VALIDATION"}, f.do(t, f.outsider, operation, args).codes())
	}
	args["user"], args["at"] = f.member, at.Add(time.Hour)
	statement := "AppendAuditEntry"
	f.faults.fail.Store(&statement)
	require.NotEmpty(t, f.do(t, f.outsider, operation, args).codes())
	f.faults.fail.Store(nil)
	var publisher uuid.UUID
	var publishedAt time.Time
	var publications int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT published_by,published_at,
 (SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind='post.published.v1') FROM post WHERE id=$1`, f.post).Scan(&publisher, &publishedAt, &publications))
	require.Equal(t, f.admin, publisher)
	require.True(t, at.Equal(publishedAt))
	require.Zero(t, publications)
	require.Equal(t, 3, audits())
	// Each argument is optional and whichever is given is applied, as legacy updateCalloutPublishInfo.
	later := at.Add(2 * time.Hour)
	for i, step := range []struct {
		args      map[string]any
		publisher uuid.UUID
		at        time.Time
	}{
		{map[string]any{"user": f.member}, f.member, at},
		{map[string]any{"at": later}, f.member, later},
	} {
		step.args["id"] = f.post
		require.Empty(t, f.do(t, f.outsider, operation, step.args).Errors, "step %d", i)
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT published_by,published_at FROM post WHERE id=$1`, f.post).Scan(&publisher, &publishedAt))
		require.Equal(t, step.publisher, publisher, "step %d", i)
		require.True(t, step.at.Equal(publishedAt), "step %d", i)
		require.Equal(t, 4+i, audits(), "every admitted call is audited")
	}
	// With neither argument the post is returned as it is and not written, as legacy; the call is still audited.
	var before, after time.Time
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT updated_at FROM post WHERE id=$1`, f.post).Scan(&before))
	untouched := f.do(t, f.outsider, operation, map[string]any{"id": f.post})
	require.Empty(t, untouched.Errors)
	var returned struct{ SetPostPublisher post }
	require.NoError(t, json.Unmarshal(untouched.Data, &returned))
	require.Equal(t, f.member, returned.SetPostPublisher.PublishedBy.ID)
	require.True(t, later.Equal(returned.SetPostPublisher.PublishedAt))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT updated_at FROM post WHERE id=$1`, f.post).Scan(&after))
	require.True(t, before.Equal(after), "post.updated_at moved from %s to %s", before, after)
	require.Equal(t, 6, audits())
	// A date alone cannot publish a post that never had a publisher (post_published_by_required).
	_, err = f.pool.Exec(ctx, `UPDATE post SET published_at=NULL,published_by=NULL WHERE id=$1`, f.post)
	require.NoError(t, err)
	dateOnly := f.do(t, f.outsider, operation, map[string]any{"id": f.post, "at": at})
	require.Equal(t, []string{"VALIDATION"}, dateOnly.codes())
	require.Equal(t, "publishedBy: required, this post has no publisher yet", dateOnly.Errors[0].Message)
	require.Empty(t, f.do(t, f.outsider, operation, map[string]any{"id": f.post, "user": f.admin}).Errors)
	require.Equal(t, 7, audits())
	args["user"], args["at"] = f.admin, at
	for len(samples) < testkit.BudgetWarmups+testkit.BudgetMeasurements {
		start := time.Now()
		answer := f.do(t, f.outsider, operation, args)
		require.Empty(t, answer.Errors)
		samples = append(samples, testkit.BudgetSample{SQLQueries: answer.Extensions.SQLQueries, SQLControls: answer.Extensions.SQLControls, Elapsed: time.Since(start)})
	}
	testkit.AssertBudget(t, operation, "publisher correction", samples)
}

func TestFormPresentationLengthLimitsOverHTTP(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	postControlsStage(t, f)
	questions := []any{map[string]any{"id": uuid.New(), "prompt": "Why?", "type": "short_text"}}
	const name = "Form presentation limit"
	call := func(query string, in map[string]any) fileAnswer {
		t.Helper()
		var result fileAnswer
		response := f.graphql(t, t.Context(), f.admin, query, in)
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
		return result
	}
	create := func(title, description string) fileAnswer {
		t.Helper()
		blueprint := postControlsBlueprint("form", name, map[string]any{
			"response_defaults": map[string]any{"title": title, "description": description, "questions": questions},
			"response_policy":   map[string]any{"read": "all"},
		}, nil)
		return call(postControlsCreateMutation, map[string]any{"in": map[string]any{"parent": f.space, "blueprint": blueprint}})
	}
	title, description := strings.Repeat("é", 512), strings.Repeat("é", 2048)
	over := []struct{ title, description, guidance string }{
		{title + "x", description, "title may have at most 512 characters"},
		{title, description + "x", "description may have at most 2048 characters"},
	}
	refused := func(answer fileAnswer, guidance string) {
		t.Helper()
		require.Equal(t, []string{"VALIDATION"}, answer.codes())
		require.Contains(t, answer.Errors[0].Message, guidance)
	}
	for _, values := range over {
		refused(create(values.title, values.description), values.guidance)
	}
	var count int
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT count(*) FROM profile WHERE display_name=$1`, name).Scan(&count))
	require.Zero(t, count)
	created := create(title, description)
	require.Empty(t, created.Errors)
	var data struct {
		CreatePost struct{ Node struct{ ID uuid.UUID } }
	}
	require.NoError(t, json.Unmarshal(created.Data, &data))
	form := data.CreatePost.Node.ID

	const edit = `mutation($id:UUID!,$defaults:JSON,$about:UpdateAboutInput){updatePost(id:$id,responseDefaults:$defaults,about:$about){node{id}}}`
	update := func(title, description, name string) fileAnswer {
		t.Helper()
		return call(edit, map[string]any{"id": form, "about": map[string]any{"displayName": name},
			"defaults": map[string]any{"title": title, "description": description, "questions": questions}})
	}
	require.Empty(t, update(title, description, "Edited form").Errors)
	for _, values := range over {
		refused(update(values.title, values.description, "Refused form"), values.guidance)
	}
	var storedTitle, storedDescription, storedName string
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT p.response_defaults->>'title',p.response_defaults->>'description',profile.display_name
 FROM post p JOIN profile ON profile.entity_id=p.id WHERE p.id=$1`, form).
		Scan(&storedTitle, &storedDescription, &storedName))
	require.Equal(t, "Edited form", storedName)
	require.Equal(t, title, storedTitle)
	require.Equal(t, description, storedDescription)

	_, err := f.pool.Exec(t.Context(), `UPDATE post SET response_defaults=jsonb_set(response_defaults,'{title}',to_jsonb($2::text)) WHERE id=$1`, form, title+"x")
	require.NoError(t, err)
	require.Empty(t, f.call(t, f.admin, edit, map[string]any{"id": form, "about": map[string]any{"displayName": "Edited legacy form"}}, &map[string]any{}))
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT response_defaults->>'title' FROM post WHERE id=$1`, form).Scan(&storedTitle))
	require.Equal(t, title+"x", storedTitle)
}

// lateItemsCompleteAsPageRows checks that a space a post's references add late answers exactly as the same space read as a
// page row, and that the late items complete in one pass.
func lateItemsCompleteAsPageRows(t *testing.T, f *documentFixture, space func(any, string, string, any, any, *uuid.UUID),
	host, post, spaceChild uuid.UUID) {
	t.Helper()
	var err error
	// A space a post's references add late answers exactly as the same space read as a page row with the same selection:
	// its children two levels deep and its own and its child's stage default templates.
	var spaceGrandchild, template uuid.UUID
	space(spaceChild, "Documents grandchild", "inherit", nil, f.admin, &spaceGrandchild)
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO template(id,kind)
 VALUES(create_entity_with_profile('template',$1,NULL,'Stage default',p_created_by=>$2),'post') RETURNING id`, host, f.admin).Scan(&template))
	for _, owner := range []uuid.UUID{f.space, spaceChild} {
		_, err = f.pool.Exec(t.Context(), `WITH set AS (INSERT INTO choice_set(owner_entity_id,attribute_type_id)
 SELECT $1,id FROM attribute_type WHERE namespace='core' AND name='stage' RETURNING id),
 stage AS (INSERT INTO choice(choice_set_id,value) SELECT id,'Stage' FROM set RETURNING id)
 INSERT INTO stage_template_default(stage_id,template_id) SELECT id,$2 FROM stage`, owner, template)
		require.NoError(t, err)
	}
	const face = `id stages{name defaultTemplate{id}} subspaces{id stages{name defaultTemplate{id}} subspaces{id}}`
	var page struct{ Node json.RawMessage }
	require.Empty(t, f.call(t, f.admin, `query($id:UUID!){node(id:$id){... on Space{`+face+`}}}`, map[string]any{"id": f.space}, &page))
	var lateFeed struct {
		Activity struct {
			Edges []struct {
				Node struct {
					Subject struct {
						Content struct{ Spaces []json.RawMessage }
					}
				}
			}
		}
	}
	require.Empty(t, f.call(t, f.admin, `query($space:UUID!){activity(space:$space){edges{node{subject{... on Post{content{
	 ... on SpacesContent{spaces{`+face+`}}}}}}}}}`, map[string]any{"space": host}, &lateFeed))
	require.Len(t, lateFeed.Activity.Edges, 1)
	type stage struct {
		Name            string
		DefaultTemplate *struct{ ID uuid.UUID }
	}
	var item struct {
		ID        uuid.UUID
		Stages    []stage
		Subspaces []struct {
			ID        uuid.UUID
			Stages    []stage
			Subspaces []struct{ ID uuid.UUID }
		}
	}
	var lateFace json.RawMessage
	for _, raw := range lateFeed.Activity.Edges[0].Node.Subject.Content.Spaces {
		require.NoError(t, json.Unmarshal(raw, &item))
		if item.ID == f.space {
			lateFace = raw
			break
		}
	}
	require.NotNil(t, lateFace, "f.space is a late item of the feed's post")
	require.JSONEq(t, string(page.Node), string(lateFace), "the late item's face equals its page face")
	bound := []stage{{"Stage", &struct{ ID uuid.UUID }{template}}}
	require.Equal(t, bound, item.Stages, "its own stage default")
	require.Len(t, item.Subspaces, 1)
	require.Equal(t, spaceChild, item.Subspaces[0].ID)
	require.Equal(t, bound, item.Subspaces[0].Stages, "its child's stage default")
	require.Equal(t, []struct{ ID uuid.UUID }{{spaceGrandchild}}, item.Subspaces[0].Subspaces)
	// The late items complete in one pass: a second referenced space with a bound stage costs no further statement.
	statements := func() int {
		trace := &postPageTrace{statements: map[string]postPageStatement{}}
		f.graphql(t, context.WithValue(t.Context(), postPageTraceKey{}, trace), f.admin, `query($space:UUID!){activity(space:$space){edges{
	 node{subject{... on Post{content{... on SpacesContent{spaces{`+face+`}}}}}}}}}`, map[string]any{"space": host})
		total := 0
		for _, statement := range trace.statements {
			total += statement.Calls
		}
		return total
	}
	one := statements()
	var second, itemAccount uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT account_id FROM space WHERE id=$1`, f.space).Scan(&itemAccount))
	space(entity.PlatformID, "Second late item", "inherit", itemAccount, f.admin, &second)
	_, err = f.pool.Exec(t.Context(), `WITH set AS (INSERT INTO choice_set(owner_entity_id,attribute_type_id)
 SELECT $1,id FROM attribute_type WHERE namespace='core' AND name='stage' RETURNING id),
 stage AS (INSERT INTO choice(choice_set_id,value) SELECT id,'Stage' FROM set RETURNING id),
 bound AS (INSERT INTO stage_template_default(stage_id,template_id) SELECT id,$2 FROM stage)
 INSERT INTO entity_reference(owner_entity_id,target_entity_id,role,sort_order) VALUES($3,$1,'item',4)`, second, template, post)
	require.NoError(t, err)
	require.Equal(t, one, statements(), "a second late space with a bound stage")
	var both struct {
		Activity struct {
			Edges []struct {
				Node struct {
					Subject struct {
						Content struct {
							Spaces []struct {
								ID     uuid.UUID
								Stages []stage
							}
						}
					}
				}
			}
		}
	}
	require.Empty(t, f.call(t, f.admin, `query($space:UUID!){activity(space:$space){edges{node{subject{... on Post{content{
	 ... on SpacesContent{spaces{id stages{name defaultTemplate{id}}}}}}}}}}}`, map[string]any{"space": host}, &both))
	var served []uuid.UUID
	for _, s := range both.Activity.Edges[0].Node.Subject.Content.Spaces {
		if s.ID == second || s.ID == f.space {
			require.Equal(t, bound, s.Stages, "late item %s", s.ID)
			served = append(served, s.ID)
		}
	}
	require.ElementsMatch(t, []uuid.UUID{f.space, second}, served, "both late items are listed once, with their stage defaults")
	// A reference cycle in the data: the stage default template of both late items has a spaces post body referencing both
	// of them. A spaces post lists spaces only where it is posted in a live space, and a template body is not, so the body
	// lists none and the late completion reads no further references: the read ends, at the statements of the same read
	// with a body that references nothing.
	var body uuid.UUID
	require.NoError(t, f.pool.QueryRow(t.Context(), `INSERT INTO post(id,content_kind,settings)
SELECT create_entity_with_profile('post',$1,'b-'||left(gen_random_uuid()::text,8),'Template body',p_created_by=>$2),'spaces',
 jsonb_build_object('selection',jsonb_build_object('mode','custom'),'card_variant','compact') RETURNING id`, template, f.admin).Scan(&body))
	const cycle = `query($space:UUID!){activity(space:$space){edges{node{subject{... on Post{content{
	 ... on SpacesContent{spaces{id stages{defaultTemplate{id body{id ... on Post{content{... on SpacesContent{spaces{id}}}}}}}}}}}}}}}}`
	read := func() ([]byte, int) {
		bounded, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		trace := &postPageTrace{statements: map[string]postPageStatement{}}
		response := f.graphql(t, context.WithValue(bounded, postPageTraceKey{}, trace), f.admin, cycle, map[string]any{"space": host})
		require.NoError(t, bounded.Err(), "the read ends")
		total := 0
		for _, statement := range trace.statements {
			total += statement.Calls
		}
		return response.Body.Bytes(), total
	}
	_, acyclic := read()
	_, err = f.pool.Exec(t.Context(), `INSERT INTO entity_reference(owner_entity_id,target_entity_id,role,sort_order)
VALUES($1,$2,'item',0),($1,$3,'item',1)`, body, f.space, second)
	require.NoError(t, err)
	cyclic, cost := read()
	require.Equal(t, acyclic, cost, "the body's references to the late items cost no statement")
	var answer struct {
		Errors []json.RawMessage
		Data   struct {
			Activity struct {
				Edges []struct {
					Node struct {
						Subject struct {
							Content struct {
								Spaces []struct {
									ID     uuid.UUID
									Stages []struct {
										DefaultTemplate struct {
											Body struct {
												ID      uuid.UUID
												Content struct{ Spaces []struct{ ID uuid.UUID } }
											}
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal(cyclic, &answer))
	require.Empty(t, answer.Errors, string(cyclic))
	var answered []uuid.UUID
	for _, s := range answer.Data.Activity.Edges[0].Node.Subject.Content.Spaces {
		for _, st := range s.Stages {
			require.Equal(t, body, st.DefaultTemplate.Body.ID)
			require.Empty(t, st.DefaultTemplate.Body.Content.Spaces, "a template body lists no spaces")
			answered = append(answered, s.ID)
		}
	}
	require.ElementsMatch(t, []uuid.UUID{f.space, second}, answered, "both late items answer their stage default's body, once each")
	_, err = f.pool.Exec(t.Context(), `DELETE FROM entity_reference WHERE owner_entity_id=$1 AND target_entity_id=$2`, post, second)
	require.NoError(t, err)
}
