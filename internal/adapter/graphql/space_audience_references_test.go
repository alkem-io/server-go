package graphql_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// The client's documents, verbatim (client-web-rf2-dialogs spaceSettings/settings/SpaceSettingsSettings.v2.graphql).
const (
	setAudienceDocument = `mutation SpaceSettingsSetAudience($id: UUID!, $audience: Audience!) {
  setSpaceAudience(id: $id, audience: $audience) { id audience }
}`
	setTrustedOrganizationsDocument = `mutation SpaceSettingsSetTrustedOrganizations($owner: UUID!, $targets: [UUID!]!) {
  setReferences(owner: $owner, role: "trusted_org", targets: $targets) {
    id
    entityType
    ... on Space { curated { role sortOrder node { id entityType } } }
  }
}`
)

func TestSetSpaceAudienceWritesTheParentRightsPolicyFactAtEveryLevelOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	set := func(caller, id uuid.UUID, audience string) spaceWriteResponse {
		return f.do(t, caller, setAudienceDocument, map[string]any{"id": id, "audience": audience})
	}
	policy := func(id uuid.UUID) any {
		return f.value(t, `SELECT (value).string_value FROM entity_fact WHERE entity_id=$1 AND fact_id='parent_rights_policy'`, id)
	}
	readable := func(caller uuid.UUID) bool {
		r := f.do(t, caller, `query($id: UUID!) { node(id: $id) { id ... on Space { can { read } } } }`, map[string]any{"id": f.space})
		require.Empty(t, r.Errors)
		var node struct{ Can struct{ Read bool } }
		require.NoError(t, json.Unmarshal(r.Data["node"], &node))
		return node.Can.Read
	}
	f.refused(t, set(f.member, f.space, "PUBLIC"), "FORBIDDEN")
	f.refused(t, set(f.stranger, f.space, "PUBLIC"), "NOT_FOUND")
	f.refused(t, set(f.admin, f.room, "PUBLIC"), "NOT_FOUND") // a room is no space
	require.Equal(t, "closed", policy(f.space))
	require.False(t, readable(f.stranger))
	response := set(f.admin, f.space, "PUBLIC")
	require.Empty(t, response.Errors)
	require.JSONEq(t, `{"id":"`+f.space.String()+`","audience":"PUBLIC"}`, string(response.Data["setSpaceAudience"]))
	require.Equal(t, "inherit", policy(f.space))
	require.True(t, readable(f.stranger), "the verdicts follow the one fact live")
	// every level: the root's admin sets a subspace's audience
	sub := set(f.admin, f.first, "REGISTERED")
	require.Empty(t, sub.Errors)
	require.JSONEq(t, `{"id":"`+f.first.String()+`","audience":"REGISTERED"}`, string(sub.Data["setSpaceAudience"]))
	require.Equal(t, "registered", policy(f.first))
	require.Empty(t, set(f.admin, f.space, "RESTRICTED").Errors)
	require.Equal(t, "closed", policy(f.space))
}

func TestSetReferencesReplacesTheTrustedOrganizationsInOrderOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	var first, second uuid.UUID
	for _, org := range []*uuid.UUID{&first, &second} {
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT (g->>'organization_id')::uuid FROM create_organization($1,'Trusted org',p_created_by=>$2,p_creator_roles=>false) g`,
			"trusted-"+uuid.NewString()[:12], f.stranger).Scan(org))
	}
	set := func(caller uuid.UUID, targets ...uuid.UUID) spaceWriteResponse {
		if targets == nil {
			targets = []uuid.UUID{}
		}
		return f.do(t, caller, setTrustedOrganizationsDocument, map[string]any{"owner": f.space, "targets": targets})
	}
	role := func(name string, targets ...uuid.UUID) spaceWriteResponse {
		return f.do(t, f.admin, `mutation($owner: UUID!, $role: String!, $targets: [UUID!]!) { setReferences(owner: $owner, role: $role, targets: $targets) { id } }`,
			map[string]any{"owner": f.space, "role": name, "targets": targets})
	}
	rows := func() any {
		return f.value(t, `SELECT COALESCE(string_agg(target_entity_id::text||':'||sort_order,',' ORDER BY sort_order),'') FROM entity_reference
		 WHERE owner_entity_id=$1 AND role='trusted_org'`, f.space)
	}
	f.refused(t, set(f.member, first), "FORBIDDEN")
	f.refused(t, set(f.admin, first, first), "VALIDATION")
	f.refused(t, set(f.admin, f.member), "VALIDATION") // trusted_org takes organisations only (target_types)
	f.refused(t, set(f.admin, uuid.New()), "NOT_FOUND")
	f.refused(t, role("host", first), "VALIDATION") // written only beside space.account_id
	f.refused(t, role("item", first), "VALIDATION") // not a space's role
	f.refused(t, role("no_such_role", first), "VALIDATION")
	require.Equal(t, "", rows())
	response := set(f.admin, second, first)
	require.Empty(t, response.Errors)
	require.JSONEq(t, `{"id":"`+f.space.String()+`","entityType":"space","curated":[
	 {"role":"trusted_org","sortOrder":0,"node":{"id":"`+second.String()+`","entityType":"organization"}},
	 {"role":"trusted_org","sortOrder":1,"node":{"id":"`+first.String()+`","entityType":"organization"}}]}`, string(response.Data["setReferences"]))
	require.Equal(t, second.String()+":0,"+first.String()+":1", rows())
	// a full replace, read back by the settings tab's own fields
	require.Empty(t, set(f.admin, first).Errors)
	read := f.do(t, f.member, `query($id: UUID!) { node(id: $id) { id ... on Space { audience curated { role sortOrder node { id entityType } } } } }`,
		map[string]any{"id": f.space})
	require.Empty(t, read.Errors)
	require.JSONEq(t, `{"id":"`+f.space.String()+`","audience":"RESTRICTED","curated":[{"role":"trusted_org","sortOrder":0,"node":{"id":"`+first.String()+`","entityType":"organization"}}]}`,
		string(read.Data["node"]))
	require.Empty(t, set(f.admin).Errors, "an empty list clears the role")
	require.Equal(t, "", rows())
}

// The settings tab's read, verbatim (client-web spaceSettings/settings/SpaceSettingsSettings.v2.graphql): the preflight
// admits it whole, and the host card names the host's actor type, the header's own type.
const spaceSettingsSettingsDocument = `query SpaceSettingsSettings($id: UUID!) {
  node(id: $id) {
    id
    entityType
    ... on Space {
      settings
      audience
      host {
        id
        actorType
        about {
          displayName
        }
      }
      curated {
        role
        sortOrder
        node {
          id
          entityType
        }
      }
    }
  }
}`

func TestSpaceSettingsSettingsReadServesTheHostTypeOverHTTP(t *testing.T) {
	t.Parallel()
	f := newSpaceWritesFixture(t)
	r := f.do(t, f.admin, spaceSettingsSettingsDocument, map[string]any{"id": f.space})
	require.Empty(t, r.Errors)
	var node struct {
		Host struct {
			ID        uuid.UUID `json:"id"`
			ActorType string    `json:"actorType"`
		} `json:"host"`
	}
	require.NoError(t, json.Unmarshal(r.Data["node"], &node))
	require.Equal(t, f.admin, node.Host.ID, "the root's account is the admin's")
	require.Equal(t, "user", node.Host.ActorType)
}
