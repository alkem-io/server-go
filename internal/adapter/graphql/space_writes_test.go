package graphql_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
)

// The client's documents, verbatim (client-web-rf2-dialogs spaceSettings/*.v2.graphql).
const (
	pinSubspaceDocument = `mutation PinSpaceSettingsSubspace($id: UUID!, $pinned: Boolean!) {
  pinSubspace(id: $id, pinned: $pinned) { id pinned sortOrder }
}`
	reorderSubspacesDocument = `mutation ReorderSpaceSettingsSubspaces($parent: UUID!, $ids: [UUID!]!) {
  reorderSubspaces(input: { parent: $parent, ids: $ids }) { id }
}`
	setSubspaceDefaultDocument = `mutation SetSpaceSettingsSubspaceDefaultTemplate($scope: UUID!, $template: UUID!) {
  setTemplateDefault(scope: $scope, slot: "subspace_default", template: $template) { slot template { id about { displayName } } }
}`
	updateSettingsDocument = `mutation SpaceSettingsUpdateSettings($id: UUID!, $settings: JSON!) {
  updateSpace(id: $id, settings: $settings) { id settings }
}`
	updateFormDocument = `mutation SpaceSettingsUpdateApplicationForm($id: UUID!, $applicationForm: JSON!) {
  updateSpace(id: $id, applicationForm: $applicationForm) { id applicationForm }
}`
	readFormDocument = `query SpaceSettingsApplicationForm($id: UUID!) {
  node(id: $id) { id entityType ... on Space { applicationForm } }
}`
	updateAboutDocument = `mutation SpaceSettingsUpdateAbout($id: UUID!, $about: UpdateAboutInput, $tags: [String!]) {
  updateSpace(id: $id, about: $about, tags: $tags) { id }
}`
)

type spaceWriteResponse struct {
	Data       map[string]json.RawMessage `json:"data"`
	Extensions struct {
		SQLQueries, SQLControls int
	} `json:"extensions"`
	Errors []struct {
		Message    string `json:"message"`
		Extensions struct {
			Code string `json:"code"`
			Slot string `json:"slot"`
		} `json:"extensions"`
	} `json:"errors"`
}

type spaceWritesFixture struct {
	pool                                    *pgxpool.Pool
	store                                   *postgres.Store
	handler                                 http.Handler
	writes                                  *app.SpaceWriteService
	admin, subAdmin, member, stranger       uuid.UUID
	space, first, second, third, grandchild uuid.UUID
	room, template, rootTemplate, foreign   uuid.UUID
	hostAccount                             uuid.UUID
}

const spaceWriteFacts = `{"allow_subspaces":true,"allow_callouts":false,"inherit_membership":false,"subspace_invites":false,
 "allow_platform_support_as_admin":false,"parent_rights_policy":"closed","visibility":"active","membership_policy":"applications"}`

func newSpaceWritesFixture(t *testing.T) *spaceWritesFixture {
	t.Helper()
	pool := testkit.RegistryDatabase(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	f := &spaceWritesFixture{pool: pool}
	user := func(name string) (id, account uuid.UUID) {
		handle := name + "-" + uuid.NewString()[:8]
		require.NoError(t, tx.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid
		 FROM create_user_graph($1,$2,$3,'Witness',$3) g`, handle, handle+"@example.test", name).Scan(&id, &account))
		return id, account
	}
	var strangerAccount uuid.UUID
	f.admin, f.hostAccount = user("admin")
	f.subAdmin, _ = user("subadmin")
	f.member, _ = user("member")
	f.stranger, strangerAccount = user("stranger")
	space := func(parent uuid.UUID, name string, account *uuid.UUID, roles bool) (id uuid.UUID) {
		require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph($1,$2,$3,$4::jsonb,$5,$6,p_creator_roles=>$7)`,
			parent, "sw-"+uuid.NewString()[:12], name, spaceWriteFacts, account, f.admin, roles).Scan(&id))
		return id
	}
	var platform uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT platform_id()`).Scan(&platform))
	f.space = space(platform, "Witness root", &f.hostAccount, true) // the creator, admin, is its admin
	f.first, f.second, f.third = space(f.space, "First", nil, false), space(f.space, "Second", nil, false), space(f.space, "Third", nil, false)
	f.grandchild = space(f.first, "Grandchild", nil, false)
	for id, order := range map[uuid.UUID]int{f.first: 5, f.second: 7, f.third: 30} {
		_, err = tx.Exec(ctx, `UPDATE space SET sort_order=$2 WHERE id=$1`, id, order)
		require.NoError(t, err)
	}
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_entity_with_profile('room',$1,NULL,'Witness root',NULL,NULL,$2)`, f.space, f.admin).Scan(&f.room))
	_, err = tx.Exec(ctx, `INSERT INTO room(id,kind) VALUES($1,'updates')`, f.room)
	require.NoError(t, err)
	template := func(owner uuid.UUID, settings string) (id uuid.UUID) {
		require.NoError(t, tx.QueryRow(ctx, `INSERT INTO template(id,kind,settings)
		 VALUES(create_entity_with_profile('template',$1,NULL,'Subspace template',p_created_by=>$2),'space',$3::jsonb) RETURNING id`,
			owner, f.admin, settings).Scan(&id))
		space(id, "Template body", nil, false)
		return id
	}
	f.template, f.rootTemplate = template(f.space, `{"level":1}`), template(f.space, `{"level":0}`)
	var elsewhere uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Private elsewhere',$2::jsonb,$3,$4)`,
		"sw-else-"+uuid.NewString()[:8], spaceWriteFacts, strangerAccount, f.stranger).Scan(&elsewhere))
	require.NoError(t, tx.QueryRow(ctx, `INSERT INTO template(id,kind,settings)
	 VALUES(create_entity_with_profile('template',$1,NULL,'Foreign template',p_created_by=>$2),'space','{"level":1}') RETURNING id`,
		elsewhere, f.stranger).Scan(&f.foreign))
	for _, c := range []struct {
		actor, resource uuid.UUID
		role            string
	}{{f.member, f.space, "member"}, {f.subAdmin, f.space, "member"}, {f.subAdmin, f.first, "member"}, {f.subAdmin, f.first, "admin"}} {
		_, err = tx.Exec(ctx, `INSERT INTO credential(actor_id,role,resource_id,issued_by) VALUES($1,$2::text::authz_credential_role,$3,$1)`, c.actor, c.role, c.resource)
		require.NoError(t, err, c.role)
	}
	require.NoError(t, tx.Commit(ctx))
	store := postgres.NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())
	registry, err := postgres.LoadRegistryDeclarations(ctx, pgscope.New(pool), kind.GeneratedMirror())
	require.NoError(t, err)
	store.SetRegistry(registry)
	f.store = store
	reader := &app.SubtreeService{Repository: store, Faces: store, Accounts: store}
	f.writes = &app.SpaceWriteService{Tx: store}
	boot := &app.BootService{Reader: reader, Repository: store}
	svc := &app.Services{Subtree: reader, Boot: boot, ActivityRead: &app.ActivityRead{Repo: store, Reader: reader}, SpaceWrites: f.writes, References: &app.ReferenceService{Tx: store},
		Post:          &app.PostService{Repository: store, Boot: boot, Tx: store, Schemas: registry.Schemas},
		SpaceTags:     store,
		Notifications: &app.NotificationService{Repo: store.Notifications(), Reader: reader},
		SpaceEvents:   &app.SpaceEvents{Repo: store, Reader: reader},
		Membership:    &app.MembershipService{Repository: store, Repo: store, Reader: store, Boot: boot},
		Viewer:        &app.ViewerService{Reader: store, Accounts: store, Subtree: reader},
		Actor: &app.ActorService{Repo: store.Actors(), Guard: &app.AuthzGuard{Access: store.Credentials(), Logger: zaptest.NewLogger(t)},
			Attributes: store, Settings: &app.SettingsService{Tx: store}}}
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: svc}, Directives: resolver.Directives()}), true, false)
	return f
}

func (f *spaceWritesFixture) do(t *testing.T, caller uuid.UUID, document string, variables map[string]any) spaceWriteResponse {
	t.Helper()
	body, err := json.Marshal(map[string]any{"query": document, "variables": variables})
	require.NoError(t, err)
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: caller, Effective: caller, Anonymous: caller == uuid.Nil})
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	middleware.RequestID(zaptest.NewLogger(t), f.handler).ServeHTTP(response, request)
	var result spaceWriteResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
	return result
}

func (f *spaceWritesFixture) refused(t *testing.T, response spaceWriteResponse, code string) {
	t.Helper()
	require.Len(t, response.Errors, 1, "%+v", response)
	require.Equal(t, code, response.Errors[0].Extensions.Code, response.Errors[0].Message)
}

func (f *spaceWritesFixture) value(t *testing.T, query string, args ...any) (v any) {
	t.Helper()
	require.NoError(t, f.pool.QueryRow(t.Context(), query, args...).Scan(&v))
	return v
}

func TestPinSubspaceNeedsUpdateOnTheParentOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	pin := func(caller, id uuid.UUID, pinned bool) spaceWriteResponse {
		return f.do(t, caller, pinSubspaceDocument, map[string]any{"id": id, "pinned": pinned})
	}
	f.refused(t, pin(f.subAdmin, f.first, true), "FORBIDDEN") // the subspace's own admin: legacy gates on the parent
	f.refused(t, pin(f.member, f.first, true), "FORBIDDEN")
	f.refused(t, pin(f.stranger, f.first, true), "NOT_FOUND")
	f.refused(t, pin(f.admin, f.space, true), "NOT_FOUND") // a top-level space is nobody's subspace
	require.Equal(t, false, f.value(t, `SELECT pinned FROM space WHERE id=$1`, f.first))
	response := pin(f.admin, f.first, true)
	require.Empty(t, response.Errors)
	require.JSONEq(t, `{"id":"`+f.first.String()+`","pinned":true,"sortOrder":5}`, string(response.Data["pinSubspace"]))
	require.Equal(t, true, f.value(t, `SELECT pinned FROM space WHERE id=$1`, f.first))
	require.Empty(t, pin(f.admin, f.first, true).Errors, "an unchanged value is no error")
}

func TestReorderSubspacesNumbersAsLegacyOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	reorder := func(caller uuid.UUID, ids ...uuid.UUID) spaceWriteResponse {
		return f.do(t, caller, reorderSubspacesDocument, map[string]any{"parent": f.space, "ids": ids})
	}
	orders := func() []int32 {
		rows, err := f.pool.Query(t.Context(), `SELECT sort_order FROM space WHERE id=ANY($1) ORDER BY array_position($1,id)`, []uuid.UUID{f.first, f.second, f.third})
		require.NoError(t, err)
		var out []int32
		for rows.Next() {
			var order int32
			require.NoError(t, rows.Scan(&order))
			out = append(out, order)
		}
		require.NoError(t, rows.Err())
		return out
	}
	f.refused(t, reorder(f.admin, f.third, f.first, f.third), "VALIDATION")
	f.refused(t, reorder(f.admin, f.third, f.grandchild), "NOT_FOUND") // not a direct child
	f.refused(t, reorder(f.member, f.third, f.first), "FORBIDDEN")
	f.refused(t, reorder(f.subAdmin, f.third, f.first), "FORBIDDEN")
	require.Equal(t, []int32{5, 7, 30}, orders())
	// a partial list takes min(listed)+10, +20 (space.service.ts:1472-1497); the unlisted sibling keeps its order
	response := reorder(f.admin, f.third, f.first)
	require.Empty(t, response.Errors)
	require.JSONEq(t, `{"id":"`+f.space.String()+`"}`, string(response.Data["reorderSubspaces"]))
	require.Equal(t, []int32{25, 7, 15}, orders())
	require.Empty(t, reorder(f.admin, f.second, f.third, f.first).Errors) // the client sends every child
	require.Equal(t, []int32{37, 17, 27}, orders())
}

func TestSetSubspaceDefaultTemplateOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	set := func(caller, scope, template uuid.UUID) spaceWriteResponse {
		return f.do(t, caller, setSubspaceDefaultDocument, map[string]any{"scope": scope, "template": template})
	}
	bound := func() any {
		return f.value(t, `SELECT count(*) FROM template_default WHERE owner_entity_id=$1 AND slot='subspace_default'`, f.space)
	}
	f.refused(t, set(f.member, f.space, f.template), "FORBIDDEN")
	f.refused(t, set(f.admin, f.first, f.template), "VALIDATION")         // subspace_default belongs to a top-level space
	f.refused(t, set(f.admin, f.space, f.foreign), "DEFAULT_UNAVAILABLE") // unreadable to the caller
	require.EqualValues(t, 0, bound())
	require.Empty(t, set(f.admin, f.space, f.rootTemplate).Errors) // a level-zero Space template is also eligible
	require.EqualValues(t, f.rootTemplate.String(), f.value(t, `SELECT template_id::text FROM template_default WHERE owner_entity_id=$1 AND slot='subspace_default'`, f.space))
	// the bind itself, and its answer
	response := set(f.admin, f.space, f.template)
	require.Empty(t, response.Errors)
	require.JSONEq(t, `[{"slot":"subspace_default","template":{"id":"`+f.template.String()+`","about":{"displayName":"Subspace template"}}}]`,
		string(response.Data["setTemplateDefault"]))
	require.EqualValues(t, 1, bound())
	require.EqualValues(t, f.template.String(), f.value(t, `SELECT template_id::text FROM template_default WHERE owner_entity_id=$1 AND slot='subspace_default'`, f.space))
	stage := f.do(t, f.admin, `mutation($scope: UUID!, $stage: UUID!, $template: UUID!) { setTemplateDefault(scope: $scope, slot: "stage", stage: $stage, template: $template) { slot } }`,
		map[string]any{"scope": f.space, "stage": uuid.New(), "template": f.template})
	f.refused(t, stage, "VALIDATION") // the stage default's shape is undecided
	// clearing with null
	cleared := f.do(t, f.admin, `mutation($scope: UUID!) { setTemplateDefault(scope: $scope, slot: "subspace_default", template: null) { slot template { id } } }`,
		map[string]any{"scope": f.space})
	require.Empty(t, cleared.Errors)
	require.EqualValues(t, 0, bound(), "clearing deletes the row, the slot inherits again")
	f.refused(t, f.do(t, f.admin, `mutation($scope: UUID!) { setTemplateDefault(scope: $scope, slot: "no_such_slot", template: null) { slot } }`,
		map[string]any{"scope": f.space}), "VALIDATION")
}

func TestUpdateSpaceSettingsSplitsFactsAndCoreKeysOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	update := func(caller uuid.UUID, settings map[string]any) spaceWriteResponse {
		return f.do(t, caller, updateSettingsDocument, map[string]any{"id": f.space, "settings": settings})
	}
	fact := func(name string) any {
		return f.value(t, `SELECT COALESCE((value).string_value,(value).boolean_value::text) FROM entity_fact WHERE entity_id=$1 AND fact_id=$2`, f.space, name)
	}
	f.refused(t, update(f.member, map[string]any{"sort_mode": "custom"}), "FORBIDDEN")
	f.refused(t, update(f.admin, map[string]any{"membership_policy": "anyone"}), "VALIDATION") // outside the fact's domain
	f.refused(t, update(f.admin, map[string]any{"allow_guests": "yes"}), "VALIDATION")
	f.refused(t, update(f.admin, map[string]any{"parent_rights_policy": "inherit"}), "VALIDATION") // setSpaceAudience's, not a setting
	f.refused(t, update(f.admin, map[string]any{"video_call_room_id": uuid.NewString()}), "VALIDATION")
	require.Equal(t, "applications", fact("membership_policy"))
	response := update(f.admin, map[string]any{"sort_mode": "custom", "allow_guests": true, "membership_policy": "open",
		"permissions": map[string]any{"members_video_call": true}})
	require.Empty(t, response.Errors)
	// the round trip: Space.settings answers the core keys and the facts as flat fact-id keys, one typed mapper both ways
	var served struct {
		Settings map[string]any `json:"settings"`
	}
	require.NoError(t, json.Unmarshal(response.Data["updateSpace"], &served))
	require.Equal(t, "custom", served.Settings["sort_mode"])
	require.Equal(t, "open", served.Settings["membership_policy"])
	require.Equal(t, true, served.Settings["allow_guests"])
	require.Equal(t, false, served.Settings["allow_callouts"], "an unchanged fact reads as stored")
	require.NotContains(t, served.Settings, "privacy", "audience is not a setting")
	require.NotContains(t, served.Settings, "visibility")
	require.Equal(t, "open", fact("membership_policy"))
	require.Equal(t, "true", fact("allow_guests"))
	var core map[string]any
	require.NoError(t, json.Unmarshal([]byte(f.value(t, `SELECT settings::text FROM space WHERE id=$1`, f.space).(string)), &core))
	require.Equal(t, "custom", core["sort_mode"])
	require.Equal(t, map[string]any{"members_video_call": true}, core["permissions"])
	require.NotContains(t, core, "membership_policy", "core.space_settings never holds a fact-owned key")
	require.NotContains(t, core, "allow_guests")
	// per key: a later write keeps the other keys
	require.Empty(t, update(f.admin, map[string]any{"user_information_visibility": "members"}).Errors)
	core = nil // decoded afresh: Unmarshal into a filled map would keep the earlier keys
	require.NoError(t, json.Unmarshal([]byte(f.value(t, `SELECT settings::text FROM space WHERE id=$1`, f.space).(string)), &core))
	require.Equal(t, "custom", core["sort_mode"])
	require.Equal(t, "members", core["user_information_visibility"])
}

func TestUpdateSpaceAboutRenamesContentRoomsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	update := func(caller uuid.UUID, about map[string]any, tags []string) spaceWriteResponse {
		return f.do(t, caller, updateAboutDocument, map[string]any{"id": f.space, "about": about, "tags": tags})
	}
	purpose := map[string]any{"namespace": "core", "name": "purpose", "value": map[string]any{"why": "To witness", "who": "Lanes"}}
	f.refused(t, update(f.member, map[string]any{"displayName": "Taken over"}, nil), "FORBIDDEN")
	f.refused(t, update(f.admin, map[string]any{"facets": []any{map[string]any{"namespace": "core", "name": "purpose", "value": map[string]any{"why": 1}}}}, nil), "VALIDATION")
	f.refused(t, update(f.admin, map[string]any{"facets": []any{map[string]any{"namespace": "core", "name": "space_settings", "value": map[string]any{}}}}, nil), "VALIDATION")
	require.Equal(t, "Witness root", f.value(t, `SELECT display_name FROM profile WHERE entity_id=$1`, f.room))
	response := update(f.admin, map[string]any{"displayName": "Renamed root", "tagline": "Now", "facets": []any{purpose}}, []string{"alpha", "beta"})
	require.Empty(t, response.Errors)
	require.JSONEq(t, `{"id":"`+f.space.String()+`"}`, string(response.Data["updateSpace"]))
	require.Equal(t, "Renamed root", f.value(t, `SELECT display_name FROM profile WHERE entity_id=$1`, f.space))
	require.Equal(t, "Renamed root", f.value(t, `SELECT display_name FROM profile WHERE entity_id=$1`, f.room), "rule 12: the content room's name follows")
	require.Equal(t, "First", f.value(t, `SELECT display_name FROM profile WHERE entity_id=$1`, f.first), "a subspace is not the space's room")
	require.JSONEq(t, `{"why":"To witness","who":"Lanes"}`, f.value(t, `SELECT a.value::text FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
	 WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='purpose'`, f.space).(string))
	require.EqualValues(t, 2, f.value(t, `SELECT count(*) FROM label l JOIN choice c ON c.id=l.value_id WHERE l.entity_id=$1 AND c.value IN ('alpha','beta')`, f.space))
}

func TestUpdateSpaceRefusalsAndWholeAttributesOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	update := func(caller uuid.UUID, arguments string, variables map[string]any) spaceWriteResponse {
		declared := `$id: UUID!`
		for name, kind := range map[string]string{"value": "JSON", "handle": "String"} {
			if _, ok := variables[name]; ok {
				declared += `, $` + name + `: ` + kind
			}
		}
		variables["id"] = f.space
		return f.do(t, caller, `mutation(`+declared+`) { updateSpace(id: $id, `+arguments+`) { id } }`, variables)
	}
	f.refused(t, update(f.admin, `listed: true`, map[string]any{}), "VALIDATION") // a pack and hub field
	f.refused(t, update(f.admin, `searchVisibility: HIDDEN`, map[string]any{}), "VALIDATION")
	f.refused(t, update(f.admin, `settings: $value`, map[string]any{"value": []any{"sort_mode"}}), "VALIDATION")
	f.refused(t, update(f.admin, `settings: $value`, map[string]any{"value": map[string]any{"sort_mode": "random"}}), "VALIDATION")
	f.refused(t, update(f.admin, `applicationForm: $value`, map[string]any{"value": map[string]any{"description": "Why?"}}), "VALIDATION")
	f.refused(t, update(f.stranger, `handle: $handle`, map[string]any{"handle": "renamed"}), "NOT_FOUND")
	f.refused(t, update(f.member, `handle: $handle`, map[string]any{"handle": "renamed"}), "FORBIDDEN")
	handle := "renamed-" + uuid.NewString()[:8] // the space admin holds handle_rename_requires (UPDATE_NAMEID, grant rows 80/86)
	require.Empty(t, update(f.admin, `handle: $handle`, map[string]any{"handle": handle}).Errors)
	require.Equal(t, handle, f.value(t, `SELECT handle FROM entity WHERE id=$1`, f.space))
	form := map[string]any{"description": "Tell us", "questions": []any{map[string]any{"question": "Why?", "explanation": "", "required": true, "max_length": 200, "sort_order": 1}}}
	guidelines := map[string]any{"text": "Be kind"}
	written := f.do(t, f.admin, updateFormDocument, map[string]any{"id": f.space, "applicationForm": form})
	require.Empty(t, written.Errors)
	raw, err := json.Marshal(form)
	require.NoError(t, err)
	require.JSONEq(t, `{"id":"`+f.space.String()+`","applicationForm":`+string(raw)+`}`, string(written.Data["updateSpace"]))
	read := f.do(t, f.member, readFormDocument, map[string]any{"id": f.space})
	require.Empty(t, read.Errors)
	require.JSONEq(t, `{"id":"`+f.space.String()+`","entityType":"space","applicationForm":`+string(raw)+`}`, string(read.Data["node"]))
	require.Empty(t, update(f.admin, `guidelines: $value`, map[string]any{"value": guidelines}).Errors)
	guided := f.do(t, f.member, `query($id: UUID!) { node(id: $id) { id ... on Space { guidelines } } }`, map[string]any{"id": f.space})
	require.Empty(t, guided.Errors)
	require.JSONEq(t, `{"id":"`+f.space.String()+`","guidelines":{"text":"Be kind"}}`, string(guided.Data["node"]))
	// Legacy puts applicationForm under About.membership (space.about.membership.resolver.fields.ts:65-74).
	preview := f.do(t, f.stranger, readFormDocument, map[string]any{"id": f.space})
	require.Empty(t, preview.Errors)
	require.JSONEq(t, `{"id":"`+f.space.String()+`","entityType":"space","applicationForm":`+string(raw)+`}`, string(preview.Data["node"]),
		"the READ_META audience can read the application form")
	attribute := func(name string) string {
		return f.value(t, `SELECT a.value::text FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
		 WHERE a.entity_id=$1 AND t.namespace='core' AND t.name=$2`, f.space, name).(string)
	}
	require.JSONEq(t, string(raw), attribute("application_form"), "legacy replaces the form whole (form.service.ts:43-55)")
	require.JSONEq(t, `{"text":"Be kind"}`, attribute("guidelines"))
}

// The client's setTemplateDefault answers the bound template through the templates read (template read_meta_fields).
// The client's space page shell (client-web SpacePageShell.v2.graphql, verbatim): the settings tab mounts on it, so it
// must pass the preflight whole, with the banner's aspect ratio (FileRef.aspectRatio) and the host's
// account (Space.host, Actor.account).
const spacePageShellDocument = `query SpacePageShell($id: UUID!) {
  node(id: $id) {
    id
    entityType
    ... on Space {
      handle
      url
      depth
      status
      isContentPublic
      tags
      settings
      videoCallUrl
      about {
        displayName
        tagline
        description
        facets { namespace name value }
      }
      can { read update createSubspace manageTemplates saveAsTemplate }
      membership { status }
      entitlements { name }
      host { id account { id } }
    }
  }
}`

func TestPlatformResourceAdminRenamesASupportedSpaceOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	var platform, supported uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT platform_id()`).Scan(&platform))
	facts := strings.Replace(spaceWriteFacts, `"allow_platform_support_as_admin":false`, `"allow_platform_support_as_admin":true`, 1)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,$2,'Supported',$3::jsonb,$4,$5,p_creator_roles=>true)`,
		platform, "sw-sup-"+uuid.NewString()[:8], facts, f.hostAccount, f.admin).Scan(&supported))
	holder := func(name string, roles ...string) (id uuid.UUID) {
		handle := name + "-" + uuid.NewString()[:8]
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (g->>'user_id')::uuid FROM create_user_graph($1,$2,$3,'Witness',$3) g`,
			handle, handle+"@example.test", name).Scan(&id))
		for _, role := range roles {
			_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,role,resource_id,issued_by) VALUES($1,$2::text::authz_credential_role,$3,$1)`, id, role, platform)
			require.NoError(t, err, role)
		}
		return id
	}
	both, resource, support := holder("both", "resource-admin", "support"), holder("resource", "resource-admin"), holder("support", "support")
	rename := func(caller, space uuid.UUID) (spaceWriteResponse, string) {
		handle := "renamed-" + uuid.NewString()[:8]
		return f.do(t, caller, `mutation($id: UUID!, $handle: String) { updateSpace(id: $id, handle: $handle) { id } }`,
			map[string]any{"id": space, "handle": handle}), handle
	}
	// updateSpace asks UPDATE (Platform Support on a space that allows it) and UPDATE_NAMEID (the Resource Admin)
	response, _ := rename(support, supported)
	f.refused(t, response, "FORBIDDEN")
	response, _ = rename(resource, supported)
	f.refused(t, response, "FORBIDDEN")
	response, _ = rename(both, f.space)
	f.refused(t, response, "FORBIDDEN") // this space does not allow platform support
	response, handle := rename(both, supported)
	require.Empty(t, response.Errors)
	require.Equal(t, handle, f.value(t, `SELECT handle FROM entity WHERE id=$1`, supported))
	require.Equal(t, int64(0), f.value(t, `SELECT count(*) FROM credential WHERE actor_id=$1 AND resource_id=$2`, both, supported),
		"the holder is not that space's admin")
}

func TestSpacePageShellServesTheClientsDocumentOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	ctx := t.Context()
	hash := sha256.Sum256([]byte("banner " + uuid.NewString()))
	var file uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,gen_random_uuid()::text,4,true)`, hash[:]); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO file(bucket_id,content_hash,mime,size,name,created_by,content_metadata)
		 VALUES(entity_bucket($1),$2,'image/png',4,'banner.png',$3,'{"format":"png","format_version":1}') RETURNING id`, f.space, hash[:], f.admin).Scan(&file); err != nil {
			return err
		}

		for _, statement := range []string{`UPDATE file SET owner_entity_id=$1 WHERE id=$2`,
			`UPDATE profile SET banner_file_id=$2,banner_alt='The banner',
 banner_wide_file_id=$2,banner_wide_alt='Wide banner' WHERE entity_id=$1`,
			`UPDATE file SET content_metadata=content_metadata||'{"imageAspectRatio":3.5}' WHERE id=$2 AND $1::uuid IS NOT NULL`} {
			if _, err := tx.Exec(ctx, statement, f.space, file); err != nil {
				return err
			}
		}
		return nil
	}))
	r := f.do(t, f.admin, spacePageShellDocument, map[string]any{"id": f.space})
	require.Empty(t, r.Errors)
	var node struct {
		ID    uuid.UUID `json:"id"`
		About struct {
			Facets metaResponseFacets `json:"facets"`
		} `json:"about"`
		Host *struct {
			ID      uuid.UUID `json:"id"`
			Account *struct {
				ID uuid.UUID `json:"id"`
			} `json:"account"`
		} `json:"host"`
	}
	require.NoError(t, json.Unmarshal(r.Data["node"], &node))
	require.Equal(t, f.space, node.ID)
	banner := node.About.Facets.image("banner")
	require.Equal(t, file.String(), banner["file_id"])
	require.Equal(t, 3.5, banner["aspect_ratio"])
	require.Equal(t, f.admin, node.Host.ID, "the host is the owner of the hosting account")
	require.NotNil(t, node.Host.Account, "the host sees its own account")
	require.Equal(t, f.hostAccount, node.Host.Account.ID)

	const wideOnly = `query($id: UUID!) { node(id: $id) { ... on Space {
	  can { read }
	  about { facets(namespace: "profile", names: ["banner_wide"]) { namespace name value } }
	} } }`
	variables := map[string]any{"id": f.space}
	face := f.do(t, uuid.Nil, wideOnly, variables)
	require.Empty(t, face.Errors)
	require.JSONEq(t, `{"can":{"read":false},"about":{"facets":[{"namespace":"profile","name":"banner_wide","value":{"file_id":"`+
		file.String()+`","alt":"Wide banner","aspect_ratio":10}}]}}`, string(face.Data["node"]))

	_, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('string',NULL,NULL,'archived')::authz_scalar
	 WHERE entity_id=$1 AND fact_id='visibility'`, f.space)
	require.NoError(t, err)
	hidden := f.do(t, f.stranger, wideOnly, variables)
	require.Empty(t, hidden.Errors)
	require.JSONEq(t, `null`, string(hidden.Data["node"]))
}

// Dashboard role filters constrain the roots before the reader expands their descendants.
func TestDashboardActivityFiltersSelectedSpaceByRole(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,role,resource_id,issued_by)
 VALUES($1,'member',$2,$1)`, f.member, f.first)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `INSERT INTO activity(type,actor_id,subject_id,scope_id,root_id)
 VALUES('callout-published',$1,$2,$2,$3)`, f.admin, f.first, f.space)
	require.NoError(t, err)

	const query = `query($space:UUID,$roles:[String!]) {
 activity(space:$space,roles:$roles){edges{node{id}}}
}`
	for _, c := range []struct {
		name  string
		space *uuid.UUID
		roles []string
		want  int
	}{
		{"all_spaces_member", nil, []string{"member"}, 1},
		{"selected_space_member", &f.space, []string{"member"}, 1},
		{"all_spaces_admin", nil, []string{"admin"}, 0},
		{"selected_space_admin", &f.space, []string{"admin"}, 0},
		{"selected_space_without_role_filter", &f.space, nil, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			response := f.do(t, f.member, query, map[string]any{"space": c.space, "roles": c.roles})
			require.Empty(t, response.Errors)
			var page struct{ Edges []json.RawMessage }
			require.NoError(t, json.Unmarshal(response.Data["activity"], &page))
			require.Len(t, page.Edges, c.want)
		})
	}

	const spaceFeed = `query($space:UUID!) { spaceActivity(space:$space){edges{node{id}}} }`
	response := f.do(t, f.member, spaceFeed, map[string]any{"space": f.space})
	require.Empty(t, response.Errors)
	var page struct{ Edges []json.RawMessage }
	require.NoError(t, json.Unmarshal(response.Data["spaceActivity"], &page))
	require.Len(t, page.Edges, 1)
}

func TestUpdateSubspaceHandleLengthOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	legacy := strings.Repeat("x", 29)
	_, err := f.pool.Exec(t.Context(), `UPDATE entity SET handle=$2 WHERE id=$1`, f.first, legacy)
	require.NoError(t, err)

	const edit = `mutation($id:UUID!,$handle:String,$about:UpdateAboutInput){updateSpace(id:$id,handle:$handle,about:$about){handle}}`
	in := map[string]any{"id": f.first, "about": map[string]any{"displayName": "Edited legacy subspace"}}
	require.Empty(t, f.do(t, f.subAdmin, edit, in).Errors)
	in["handle"] = legacy
	require.Empty(t, f.do(t, f.subAdmin, edit, in).Errors, "resending the stored handle leaves it eligible for other edits")
	in["about"] = map[string]any{"displayName": "Refused name"}
	for _, handle := range []string{"dd", strings.Repeat("a", 29)} {
		in["handle"] = handle
		f.refused(t, f.do(t, f.subAdmin, edit, in), "VALIDATION")
		require.Equal(t, legacy, f.value(t, `SELECT handle FROM entity WHERE id=$1`, f.first))
		require.Equal(t, "Edited legacy subspace", f.value(t, `SELECT display_name FROM profile WHERE entity_id=$1`, f.first))
	}
	in["handle"] = strings.Repeat("b", 28)
	require.Empty(t, f.do(t, f.subAdmin, edit, in).Errors)
	require.Equal(t, in["handle"], f.value(t, `SELECT handle FROM entity WHERE id=$1`, f.first))
}

// updateSpace writes spaces only: another entity the caller may update is not found, and nothing of it changes.
func TestUpdateSpaceHandleOnATemplateIsRefusedOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	const stored = `SELECT concat_ws('|',e.handle,p.display_name,e.updated_at) FROM entity e JOIN profile p ON p.entity_id=e.id WHERE e.id=$1`
	before := f.value(t, stored, f.template)
	for _, change := range []string{`handle:"template-handle"`, `about:{displayName:"Renamed template"}`} {
		f.refused(t, f.do(t, f.admin, `mutation($id:UUID!){updateSpace(id:$id,`+change+`){id}}`, map[string]any{"id": f.template}), "NOT_FOUND")
		require.Equal(t, before, f.value(t, stored, f.template), change)
	}
}

// Resending the stored handle is no rename, so it asks for no rename privilege.
func TestUpdateSpaceResentHandleNeedsNoRenamePrivilegeOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	_, err := f.pool.Exec(t.Context(), `INSERT INTO criterion(id,subject_match,mode,resource,view) VALUES(700000,'identity','exact',$1,'direct')`, f.stranger)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade) VALUES(700000,$1,700000,'READ',false),(700001,$1,700000,'UPDATE',false)`, f.first)
	require.NoError(t, err)
	const edit = `mutation($id:UUID!,$handle:String,$about:UpdateAboutInput){updateSpace(id:$id,handle:$handle,about:$about){id}}`
	in := map[string]any{"id": f.first, "about": map[string]any{"displayName": "Edited by an updater"},
		"handle": f.value(t, `SELECT handle FROM entity WHERE id=$1`, f.first)}
	require.Empty(t, f.do(t, f.stranger, edit, in).Errors)
	require.Equal(t, "Edited by an updater", f.value(t, `SELECT display_name FROM profile WHERE entity_id=$1`, f.first))
	in["handle"] = "another-handle"
	f.refused(t, f.do(t, f.stranger, edit, in), "FORBIDDEN")
}

// A rename onto a handle a sibling holds answers HANDLE_TAKEN, as createSpace does, at the top level and in a subspace,
// through updateSpace and the generic updateActor alike; the same handle under another parent is free.
func TestUpdateSpaceTakenHandleOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	other := "sw-taken-" + uuid.NewString()[:8]
	_, err := f.pool.Exec(t.Context(), `SELECT create_space_graph(platform_id(),$1,'Other root',$2::jsonb,$3,$4,p_creator_roles=>false)`,
		other, spaceWriteFacts, f.hostAccount, f.admin)
	require.NoError(t, err)
	const rename = `mutation($id:UUID!,$handle:String){updateSpace(id:$id,handle:$handle){id}}`
	handle := func(id uuid.UUID) any { return f.value(t, `SELECT handle FROM entity WHERE id=$1`, id) }
	for _, mutation := range []string{rename, `mutation($id:UUID!,$handle:String){updateActor(id:$id,handle:$handle){id}}`} {
		for id, taken := range map[uuid.UUID]any{f.space: other, f.first: handle(f.second)} {
			stored := handle(id)
			response := f.do(t, f.admin, mutation, map[string]any{"id": id, "handle": taken})
			f.refused(t, response, "HANDLE_TAKEN")
			require.Equal(t, "handle is taken", response.Errors[0].Message)
			require.Equal(t, stored, handle(id))
		}
	}
	require.Empty(t, f.do(t, f.admin, rename, map[string]any{"id": f.first, "handle": other}).Errors, "another parent's handle")
	require.Equal(t, other, handle(f.first))
}

// The 3 to 28 character limit is a subspace's: the body of a top-level Space template keeps the handle it is given.
func TestUpdateTemplateBodyHandleLimitOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	_, err := f.pool.Exec(t.Context(), `INSERT INTO criterion(id,subject_match,mode,resource,view) VALUES(700100,'identity','exact',$1,'direct')`, f.stranger)
	require.NoError(t, err)
	rule := 700100
	body := func(template uuid.UUID) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT id FROM entity WHERE parent_id=$1 AND entity_type='space'`, template).Scan(&id))
		for _, privilege := range []string{"READ", "UPDATE", "UPDATE_NAMEID"} {
			_, err := f.pool.Exec(t.Context(), `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade) VALUES($1,$2,700100,$3,false)`, rule, id, privilege)
			require.NoError(t, err)
			rule++
		}
		return id
	}
	const rename = `mutation($id:UUID!){updateSpace(id:$id,handle:"ab"){id}}`
	require.Empty(t, f.do(t, f.stranger, rename, map[string]any{"id": body(f.rootTemplate)}).Errors, "a top-level template body is no subspace")
	f.refused(t, f.do(t, f.stranger, rename, map[string]any{"id": body(f.template)}), "VALIDATION")
}

// A subspace's handle keeps its 3 to 28 characters through updateActor as through updateSpace, as legacy's input lengths,
// and a handle-only updateActor writes the space's updated_at.
func TestSubspaceHandleLimitOnBothEditsOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	_, err := f.pool.Exec(t.Context(), `INSERT INTO criterion(id,subject_match,mode,resource,view) VALUES(700200,'identity','exact',$1,'direct')`, f.stranger)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade)
 VALUES(700200,$1,700200,'READ',false),(700201,$1,700200,'UPDATE',false),(700202,$1,700200,'UPDATE_NAMEID',false)`, f.first)
	require.NoError(t, err)
	stored := f.value(t, `SELECT handle FROM entity WHERE id=$1`, f.first)
	for _, mutation := range []string{"updateSpace", "updateActor"} {
		for _, handle := range []string{"ab", strings.Repeat("a", 29)} {
			f.refused(t, f.do(t, f.stranger, `mutation($id:UUID!,$handle:String){`+mutation+`(id:$id,handle:$handle){id}}`,
				map[string]any{"id": f.first, "handle": handle}), "VALIDATION")
			require.Equal(t, stored, f.value(t, `SELECT handle FROM entity WHERE id=$1`, f.first), mutation+" "+handle)
		}
	}
	_, err = f.pool.Exec(t.Context(), `UPDATE entity SET updated_at='2000-01-01' WHERE id=$1`, f.first)
	require.NoError(t, err)
	renamed := "renamed-" + uuid.NewString()[:8]
	response := f.do(t, f.stranger, `mutation($id:UUID!,$handle:String){updateActor(id:$id,handle:$handle){id}}`,
		map[string]any{"id": f.first, "handle": renamed})
	require.Empty(t, response.Errors)
	require.Equal(t, renamed, f.value(t, `SELECT handle FROM entity WHERE id=$1`, f.first))
	require.Equal(t, true, f.value(t, `SELECT updated_at>'2000-01-02' FROM entity WHERE id=$1`, f.first), "the handle write sets updated_at")
}
