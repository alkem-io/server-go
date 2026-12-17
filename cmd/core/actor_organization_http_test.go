package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func TestActorProfileSaveOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	const update = `mutation($id:UUID!,$about:UpdateAboutInput){updateActor(id:$id,about:$about){id about{displayName}}}`
	save := func(actor, target uuid.UUID, name string) []string {
		t.Helper()
		var result struct {
			UpdateActor struct {
				ID    uuid.UUID
				About struct{ DisplayName string }
			}
		}
		codes := f.call(t, actor, update, map[string]any{"id": target, "about": map[string]any{"displayName": name}}, &result)
		if len(codes) == 0 {
			require.Equal(t, target, result.UpdateActor.ID)
			require.Equal(t, name, result.UpdateActor.About.DisplayName)
		}
		return codes
	}
	require.Equal(t, []string{"FORBIDDEN"}, save(f.member, f.outsider, "Unauthorized rename"))
	require.Empty(t, save(f.admin, f.admin, "Shared profile name"))
	require.Empty(t, save(f.member, f.member, "Shared profile name"))
	t.Run("user reads and clears a saved phone", func(t *testing.T) {
		const phoneQuery = `query($id:UUID!){node(id:$id){... on User{email phone}}}`
		const phoneMutation = `mutation($id:UUID!,$fields:JSON){updateActor(id:$id,fields:$fields){id}}`
		for _, phone := range []string{"+31201234567", ""} {
			var mutation struct{ UpdateActor struct{ ID uuid.UUID } }
			require.Empty(t, f.call(t, f.member, phoneMutation, map[string]any{"id": f.member, "fields": map[string]any{"phone": phone}}, &mutation))
			require.Equal(t, f.member, mutation.UpdateActor.ID)
			var face struct {
				Node struct{ Email, Phone *string }
			}
			require.Empty(t, f.call(t, f.member, phoneQuery, map[string]any{"id": f.member}, &face))
			require.NotNil(t, face.Node.Email)
			require.NotNil(t, face.Node.Phone)
			require.Equal(t, phone, *face.Node.Phone)
		}
	})
	var contributors [2]uuid.UUID
	for i := range contributors {
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (create_agent_graph(
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),NULL,
 'Shared contributor name','generic','{}','none',p_created_by=>$1)->>'agent_id')::uuid`, f.admin).Scan(&contributors[i]))
	}
	_, err := f.pool.Exec(t.Context(), `INSERT INTO credential(actor_id,resource_id,role)
 VALUES($1,platform_id(),'content-full-access')`, f.admin)
	require.NoError(t, err)
	for _, contributor := range contributors {
		require.Empty(t, save(f.admin, contributor, "Shared contributor name"))
	}

	t.Run("organization rename rejects another organization's exact name", func(t *testing.T) {
		ctx := app.WithActor(t.Context(), app.ActorContext{Requester: f.coreActor, Effective: f.coreActor})
		creation := app.Creation{Repo: postgres.NewStore(pgscope.New(f.pool), config.DefaultCorePolicy())}
		org, _, err := creation.CreateOrganization(ctx, entity.PlatformID, f.coreActor, nil, app.CreationProfile{Name: "First organization"})
		require.NoError(t, err)
		_, _, err = creation.CreateOrganization(ctx, entity.PlatformID, f.coreActor, nil, app.CreationProfile{Name: "Second organization"})
		require.NoError(t, err)
		require.NoError(t, creation.AssignRole(ctx, f.coreActor, f.admin, org, "associate"))
		require.NoError(t, creation.AssignRole(ctx, f.coreActor, f.admin, org, "admin"))

		require.Empty(t, save(f.admin, org, "First organization"))
		require.Equal(t, []string{"CONFLICT"}, save(f.admin, org, "Second organization"))
		var name string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT display_name FROM profile WHERE entity_id=$1`, org).Scan(&name))
		require.Equal(t, "First organization", name)
	})
}

// Renaming a user, organization or virtual contributor needs UPDATE_NAMEID on it, held by the actor's own admins:
// the user itself, the organization's admins, the hosting account's admins. Content Full Access, holding UPDATE
// everywhere, edits the profile but renames none of them.
func TestActorRenameNeedsUpdateNameIDOverHTTP(t *testing.T) {
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	org := uuid.New()
	_, err := f.pool.Exec(ctx, `SELECT create_organization(NULL,'Rename fixture',
	 p_created_by=>$1,p_id=>$2,p_account_id=>$3,p_creator_roles=>true)`, f.member, org, uuid.New())
	require.NoError(t, err)
	var contributor uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_agent_graph(
 (SELECT id FROM entity WHERE parent_id=$1 AND entity_type='account'),NULL,
 'Rename contributor','generic','{}','none',p_created_by=>$1)->>'agent_id')::uuid`, f.admin).Scan(&contributor))
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'content-full-access')`, f.outsider)
	require.NoError(t, err)
	rename := func(caller, target uuid.UUID) []string {
		t.Helper()
		handle := "renamed-" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
		var result struct{ UpdateActor struct{ ID uuid.UUID } }
		codes := f.call(t, caller, `mutation($id:UUID!,$handle:String){updateActor(id:$id,handle:$handle){id}}`,
			map[string]any{"id": target, "handle": handle}, &result)
		var stored string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT handle FROM entity WHERE id=$1`, target).Scan(&stored))
		require.Equal(t, len(codes) == 0, stored == handle)
		return codes
	}
	for _, target := range []uuid.UUID{f.member, org, contributor} {
		require.Equal(t, []string{"FORBIDDEN"}, rename(f.outsider, target))
	}
	require.Empty(t, rename(f.member, f.member))
	require.Empty(t, rename(f.member, org))
	require.Empty(t, rename(f.admin, contributor))
	var saved struct{ UpdateActor struct{ ID uuid.UUID } }
	require.Empty(t, f.call(t, f.outsider, `mutation($id:UUID!,$about:UpdateAboutInput){updateActor(id:$id,about:$about){id}}`,
		map[string]any{"id": f.member, "about": map[string]any{"tagline": "Edited with full access"}}, &saved))
	// resending the stored handle is no rename, so UPDATE alone saves it
	var current string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT handle FROM entity WHERE id=$1`, f.member).Scan(&current))
	require.Empty(t, f.call(t, f.outsider, `mutation($id:UUID!,$handle:String,$about:UpdateAboutInput){updateActor(id:$id,handle:$handle,about:$about){id}}`,
		map[string]any{"id": f.member, "handle": current, "about": map[string]any{"tagline": "Saved with its own handle"}}, &saved))
}

func TestCreateOrganizationThroughPublicGraphQL(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'support')`, f.admin)
	require.NoError(t, err)
	envelope := func(name string) map[string]any {
		return map[string]any{
			"v": 1, "root": "org", "nodes": []any{map[string]any{
				"key": "org", "parent": nil, "type": "organization", "attributes": []any{},
				"profile": map[string]any{"display_name": name, "tagline": "The tagline", "description": "The details", "location": map[string]any{"country": "NL"}},
				"data":    map[string]any{"legal_name": "Native Organization BV", "domain": "example.test", "website": "https://example.test", "contact_email": "contact@example.test"},
			}},
			"choiceSets": []any{}, "defaults": []any{}, "files": []any{}, "assets": map[string]any{}, "artifacts": map[string]any{}, "bindings": map[string]any{},
			"labels":     []any{map[string]any{"owner": "org", "type": "core.tags", "name": "default", "value_text": "Environment", "sort_order": 90}},
			"links":      []any{map[string]any{"owner": "org", "role": "reference", "uri": "https://example.test/reference", "title": "Reference", "sort_order": 99}},
			"references": []any{map[string]any{"owner": "org", "role": "host", "target": map[string]any{"external": f.outsider}, "sort_order": 0}},
		}
	}
	const mutation = `mutation($blueprint:JSON!,$handle:String){createOrganization(blueprint:$blueprint,handle:$handle){node{id} omissions{path code}}}`
	type createdResult struct {
		CreateOrganization struct {
			Node      struct{ ID uuid.UUID }
			Omissions []struct{ Path, Code string }
		}
	}
	create := func(actor uuid.UUID, blueprint any, handle *string) (createdResult, []string) {
		t.Helper()
		var result createdResult
		codes := f.call(t, actor, mutation, map[string]any{"blueprint": blueprint, "handle": handle}, &result)
		return result, codes
	}
	const name = "Native Organization"
	// A supplied handle with an uppercase letter is refused, as for every kind.
	upper := "NATIVE-ORG"
	_, codes := create(f.admin, envelope(name), &upper)
	require.Equal(t, []string{"VALIDATION"}, codes)
	var uppercaseResidue int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM profile WHERE display_name=$1)
 + (SELECT count(*) FROM entity WHERE handle IN ('native-org', 'NATIVE-ORG'))`, name).Scan(&uppercaseResidue))
	require.Zero(t, uppercaseResidue)
	supplied := "native-org"
	result, codes := create(f.admin, envelope(name), &supplied)
	require.Empty(t, codes)
	org := result.CreateOrganization.Node.ID
	require.NotEqual(t, uuid.Nil, org)
	require.Len(t, result.CreateOrganization.Omissions, 1)
	require.Equal(t, "references[0]", result.CreateOrganization.Omissions[0].Path)
	require.Equal(t, "REFERENCE_UNAVAILABLE", result.CreateOrganization.Omissions[0].Code)
	var account uuid.UUID
	var details, settingsStored, labels, links, roles, assignedBase bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT a.id,
 e.handle='native-org' AND p.display_name=$2 AND p.tagline='The tagline' AND p.description='The details' AND p.location->>'country'='NL'
 AND p.avatar_file_id IS NULL AND o.legal_name='Native Organization BV' AND o.domain='example.test'
 AND o.website='https://example.test' AND o.contact_email='contact@example.test' AND o.verification_state='not_verified',
 EXISTS(SELECT FROM entity_attribute x JOIN attribute_type at ON at.id=x.attribute_type_id WHERE x.entity_id=e.id AND at.namespace='core' AND at.name='org_settings'),
 EXISTS(SELECT FROM label l JOIN choice c ON c.id=l.value_id WHERE l.entity_id=e.id AND c.value='Environment'),
 (SELECT count(*) FROM link l WHERE owner_entity_id=e.id)=1 AND EXISTS(SELECT FROM link l WHERE owner_entity_id=e.id AND uri='https://example.test/reference' AND sort_order=0),
 (SELECT array_agg(role::text ORDER BY role::text) FROM credential WHERE actor_id=$3 AND resource_id=e.id)=ARRAY['admin','associate']
 AND EXISTS(SELECT FROM credential WHERE actor_id=e.id AND resource_id=a.id AND role::text='owner'),
 EXISTS(SELECT FROM plan_assignment pa JOIN license_plan p ON p.id=pa.plan_id WHERE pa.target_entity_id=a.id AND p.scope::text='account' AND p.enabled AND 'organization'=ANY(p.auto_assign_to::text[]))
 FROM entity e JOIN organization o USING(id) JOIN profile p ON p.entity_id=e.id
 JOIN entity a ON a.parent_id=e.id AND a.entity_type::text='account' WHERE e.id=$1`, org, name, f.admin).
		Scan(&account, &details, &settingsStored, &labels, &links, &roles, &assignedBase))
	require.NotEqual(t, uuid.Nil, account)
	require.True(t, details, "profile, specialization, handle, verification and no generated avatar")
	require.False(t, settingsStored, "creation stores no copy of the defaults")
	const settingsQuery = `query($id:UUID!){node(id:$id){... on Organization{settings}}}`
	var face struct {
		Node struct{ Settings json.RawMessage }
	}
	require.Empty(t, f.call(t, f.admin, settingsQuery, map[string]any{"id": org}, &face))
	require.JSONEq(t, `{"allow_domain_join":false,"allow_applications":true,"contribution_roles_publicly_visible":true,"membership":{"allow_space_invitations":true},"security":{"second_factor_required":false,"second_factor_required_since":null}}`, string(face.Node.Settings))
	var hidden struct {
		Node *struct{ Settings json.RawMessage }
	}
	require.Empty(t, f.call(t, f.outsider, settingsQuery, map[string]any{"id": org}, &hidden))
	if hidden.Node != nil {
		require.Equal(t, "null", string(hidden.Node.Settings))
	}
	require.True(t, labels)
	require.True(t, links)
	require.True(t, roles)
	require.True(t, assignedBase)

	_, codes = create(f.admin, envelope(name), nil)
	require.Equal(t, []string{"CONFLICT"}, codes)
	_, codes = create(f.admin, envelope("Duplicate handle"), &supplied)
	require.Equal(t, []string{"CONFLICT"}, codes)
	result, codes = create(f.admin, envelope("native organization"), nil)
	require.Empty(t, codes)
	var handle string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT handle FROM entity WHERE id=$1`, result.CreateOrganization.Node.ID).Scan(&handle))
	require.Equal(t, "native-organization", handle)
	minimal := envelope("Minimal organization")
	minimalRoot := minimal["nodes"].([]any)[0].(map[string]any)
	delete(minimalRoot, "data")
	minimalRoot["profile"] = map[string]any{"display_name": "Minimal organization"}
	_, codes = create(f.admin, minimal, nil)
	require.Empty(t, codes)
	_, codes = create(f.member, envelope("Refused creation"), nil)
	require.Equal(t, []string{"FORBIDDEN"}, codes)
	_, codes = create(entity.AnonymousActorID, envelope("Refused creation"), nil)
	require.Equal(t, []string{"FORBIDDEN"}, codes)
	_, codes = create(f.admin, map[string]any{"v": 1, "root": "org", "nodes": []any{}}, nil)
	require.Equal(t, []string{"VALIDATION"}, codes)
	wrong := envelope("Wrong root")
	wrong["nodes"].([]any)[0].(map[string]any)["type"] = "user"
	_, codes = create(f.admin, wrong, nil)
	require.Equal(t, []string{"VALIDATION"}, codes)
	_, codes = create(f.admin, envelope("x"), nil)
	require.Equal(t, []string{"VALIDATION"}, codes)
	for _, invalid := range []struct {
		name string
		edit func(map[string]any, map[string]any)
	}{
		{"Long legal name", func(_ map[string]any, root map[string]any) {
			root["data"].(map[string]any)["legal_name"] = strings.Repeat("x", 129)
		}},
		{"Contact email with a display name", func(_ map[string]any, root map[string]any) {
			root["data"].(map[string]any)["contact_email"] = "Contact <contact@example.test>"
		}},
		{"Unbound description asset", func(_ map[string]any, root map[string]any) {
			root["profile"].(map[string]any)["description"] = "![Logo](blueprint-asset://unbound)"
		}},
		{"Unbound link asset", func(body map[string]any, _ map[string]any) {
			body["links"].([]any)[0].(map[string]any)["asset"] = "unbound"
		}},
		{"Incomplete link", func(body map[string]any, _ map[string]any) {
			delete(body["links"].([]any)[0].(map[string]any), "uri")
		}},
		{"Foreign label namespace", func(body map[string]any, _ map[string]any) {
			body["labels"].([]any)[0].(map[string]any)["type"] = "other.tags"
		}},
		{"Invalid reference shape", func(body map[string]any, _ map[string]any) {
			body["references"].([]any)[0].(map[string]any)["target"] = map[string]any{"local": "org"}
		}},
		{"Reference without a role", func(body map[string]any, _ map[string]any) {
			delete(body["references"].([]any)[0].(map[string]any), "role")
		}},
		{"Local graph choices", func(body map[string]any, _ map[string]any) {
			body["choiceSets"] = []any{map[string]any{"key": "choice"}}
		}},
		{"Missing asset binding", func(body map[string]any, _ map[string]any) {
			body["assets"] = map[string]any{"missing": map[string]any{"digest": "missing", "size": 1}}
		}},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			body := envelope(invalid.name)
			invalid.edit(body, body["nodes"].([]any)[0].(map[string]any))
			_, validation := create(f.admin, body, nil)
			require.Equal(t, []string{"VALIDATION"}, validation)
			var residue int
			require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM profile WHERE display_name=$1`, invalid.name).Scan(&residue))
			require.Zero(t, residue)
		})
	}
	late := envelope("Late rollback")
	late["links"].([]any)[0].(map[string]any)["role"] = "unavailable-role"
	_, codes = create(f.admin, late, nil)
	require.Equal(t, []string{"VALIDATION"}, codes)
	unknownLabel := envelope("Unknown label set")
	unknownLabel["labels"].([]any)[0].(map[string]any)["type"] = "core.unknown"
	_, codes = create(f.admin, unknownLabel, nil)
	require.Equal(t, []string{"NOT_FOUND"}, codes)
	var residue int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM profile WHERE display_name IN ('Late rollback','Duplicate handle','Refused creation','Unknown label set')`).Scan(&residue))
	require.Zero(t, residue, "refusal rolls back both the organization and its account")
	t.Run("edit the organization through the admin form operations", func(t *testing.T) {
		const read = `query($id:UUID!){node(id:$id){...on Organization{handle legalName domain website contactEmail about{displayName tagline description location} links{id role uri} can{privileges}}}}`
		var current struct {
			Node struct {
				Handle       string
				ContactEmail *string
				Can          struct{ Privileges []string }
				Links        []struct {
					ID   uuid.UUID
					Role string
				}
			}
		}
		require.Empty(t, f.call(t, f.admin, read, map[string]any{"id": org}, &current))
		require.Equal(t, "native-org", current.Node.Handle)
		require.NotNil(t, current.Node.ContactEmail)
		require.Equal(t, "contact@example.test", *current.Node.ContactEmail)
		require.Contains(t, current.Node.Can.Privileges, "UPDATE")
		require.Len(t, current.Node.Links, 1)
		link := current.Node.Links[0]
		require.Empty(t, f.call(t, entity.AnonymousActorID, read, map[string]any{"id": org}, &current))
		require.Nil(t, current.Node.ContactEmail)
		require.NotContains(t, current.Node.Can.Privileges, "UPDATE")

		const update = `mutation($id:UUID!,$about:UpdateAboutInput,$fields:JSON){updateActor(id:$id,about:$about,fields:$fields){id}}`
		about := map[string]any{"displayName": "native organization", "tagline": "Edited tagline", "description": "Edited description", "location": map[string]any{"country": "NL", "city": "Delft"}}
		fields := map[string]any{"legalName": "Edited Organization BV", "domain": "edit.example.test", "website": "https://edit.example.test", "contactEmail": "edited@example.test"}
		variables := map[string]any{"id": org, "about": about, "fields": fields}
		var ignored any
		require.Equal(t, []string{"CONFLICT"}, f.call(t, f.admin, update, variables, &ignored))
		require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.outsider, update, variables, &ignored))
		var unchanged bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT p.display_name='Native Organization' AND p.tagline='The tagline' AND o.contact_email='contact@example.test'
 FROM profile p JOIN organization o ON o.id=p.entity_id WHERE o.id=$1`, org).Scan(&unchanged))
		require.True(t, unchanged)
		about["displayName"] = "Edited native organization"
		require.Empty(t, f.call(t, f.admin, update, variables, &ignored))
		const patchLink = `mutation($owner:UUID!,$id:UUID!,$role:String!){upsertLink(owner:$owner,id:$id,role:$role,uri:"https://edit.example.test/reference",title:"Edited reference"){id}}`
		require.Empty(t, f.call(t, f.admin, patchLink, map[string]any{"owner": org, "id": link.ID, "role": link.Role}, &ignored))
		var saved bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT e.handle='native-org' AND p.display_name='Edited native organization' AND p.tagline='Edited tagline'
 AND p.description='Edited description' AND p.location @> '{"country":"NL","city":"Delft"}'
 AND o.legal_name='Edited Organization BV' AND o.domain='edit.example.test' AND o.website='https://edit.example.test' AND o.contact_email='edited@example.test'
 AND l.uri='https://edit.example.test/reference' AND l.title='Edited reference'
 FROM entity e JOIN profile p ON p.entity_id=e.id JOIN organization o USING(id)
 JOIN link l ON l.owner_entity_id=e.id AND l.id=$2 WHERE e.id=$1`, org, link.ID).Scan(&saved))
		require.True(t, saved)
	})

	t.Run("copy a real avatar into the organization bucket", func(t *testing.T) {
		image := uuid.New()
		digest := sha256.Sum256([]byte("disposable organization avatar"))
		key := hex.EncodeToString(digest[:])
		require.NoError(t, pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO blob(content_hash,name,size,committed) VALUES($1,$2,1,true)`, digest[:], key); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO file(id,bucket_id,content_hash,mime,size,name,content_metadata,created_by,attachment_state)
 VALUES($1,entity_bucket($2),$3,'image/png',1,'avatar.png','{"format":"image/png","format_version":1,"imageWidth":128,"imageHeight":128}',$2,'attached')`, image, f.admin, digest[:])
			return err
		}))
		withAvatar := envelope("Organization with a picture")
		manifest := map[string]any{"digest": key, "size": 2}
		withAvatar["assets"] = map[string]any{key: manifest}
		withAvatar["bindings"] = map[string]any{"assets": map[string]any{key: "/api/files/" + image.String()}}
		withAvatar["files"] = []any{map[string]any{"owner": "org", "asset": key, "role": "avatar", "alt": "Organization logo", "sort_order": 0}}
		_, avatarCodes := create(f.admin, withAvatar, nil)
		require.Equal(t, []string{"VALIDATION"}, avatarCodes)
		manifest["size"] = 1
		bindings := withAvatar["bindings"].(map[string]any)["assets"].(map[string]any)
		bindings[key] = "not-a-file"
		_, avatarCodes = create(f.admin, withAvatar, nil)
		require.Equal(t, []string{"VALIDATION"}, avatarCodes)
		bindings[key] = "/api/files/" + uuid.NewString()
		_, avatarCodes = create(f.admin, withAvatar, nil)
		require.Equal(t, []string{"FORBIDDEN"}, avatarCodes)
		bindings[key] = "/api/files/" + image.String()
		file := withAvatar["files"].([]any)[0].(map[string]any)
		file["owner"] = "other"
		_, avatarCodes = create(f.admin, withAvatar, nil)
		require.Equal(t, []string{"VALIDATION"}, avatarCodes)
		file["owner"] = "org"
		root := withAvatar["nodes"].([]any)[0].(map[string]any)
		root["profile"].(map[string]any)["description"] = "![Logo](blueprint-asset://" + key + ")"
		link := withAvatar["links"].([]any)[0].(map[string]any)
		link["uri"], link["asset"] = "blueprint-asset://"+key, key
		created, avatarCodes := create(f.admin, withAvatar, nil)
		require.Empty(t, avatarCodes)
		var copied, descriptionRebased bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT f.id<>$2 AND f.bucket_id=entity_bucket($1) AND f.content_hash=$3,
 strpos(p.description,'/api/files/')>0 AND strpos(p.description,$2::uuid::text)=0
 FROM profile p JOIN file f ON f.id=p.avatar_file_id WHERE p.entity_id=$1`, created.CreateOrganization.Node.ID, image, digest[:]).Scan(&copied, &descriptionRebased))
		require.True(t, copied)
		require.True(t, descriptionRebased)
		var linkRebased bool
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT uri='/api/files/'||file_id::text AND file_id<>$2
 FROM link WHERE owner_entity_id=$1`, created.CreateOrganization.Node.ID, image).Scan(&linkRebased))
		require.True(t, linkRebased)
	})
}
