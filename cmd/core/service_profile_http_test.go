package main

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

// A Roles Admin sets and clears a user's service-profile marker, SET_SERVICE_PROFILE asked on the platform, through
// setSettings and through a marker-only updateActor that asks nothing of the user; a platform admin without it and the
// user itself are refused, and nothing changes. Each change and each refusal is audited (legacy user.service.ts:1116-1214),
// each change tells search, an update that fails beside the marker leaves the marker as it was, and only a marked user can
// be given Spaces Reader (#304).
func TestServiceProfileMarkerOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	admin, member, rolesAdmin := f.admin, f.member, f.outsider
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'roles-admin'),
 ($2,platform_id(),'users-admin'),($2,platform_id(),'operations-admin')`, rolesAdmin, admin)
	require.NoError(t, err)
	const settings = `mutation($user:UUID!,$value:JSON!){setSettings(id:$user,namespace:"core",name:"service_profile",value:$value){id}}`
	const facet = `mutation($user:UUID!,$value:JSON!){updateActor(id:$user,about:{facets:[{namespace:"core",name:"service_profile",value:$value}]}){id}}`
	const mixed = `mutation($user:UUID!,$value:JSON!){updateActor(id:$user,about:{displayName:"Renamed",
 facets:[{namespace:"core",name:"service_profile",value:$value}]}){id}}`
	write := func(caller uuid.UUID, doc string, variables map[string]any) []string {
		t.Helper()
		var data any
		return f.call(t, caller, doc, variables, &data)
	}
	audited := func(outcome, payload string) {
		t.Helper()
		var got json.RawMessage
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload FROM audit_entry WHERE category='platform_role_assignment'
 AND action='set_service_profile' AND subject_id=$1 AND outcome=$2 ORDER BY created_at DESC,id DESC LIMIT 1`, member, outcome).Scan(&got))
		require.JSONEq(t, payload, string(got))
	}
	markerOf := func(user uuid.UUID) (value json.RawMessage) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (SELECT a.value FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='service_profile')`, user).Scan(&value))
		return value
	}
	marker := func() json.RawMessage { return markerOf(member) }
	changes := func(user uuid.UUID) (n int) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE aggregate_id=$1 AND kind=$2`, user, app.EntityChangedKind).Scan(&n))
		return n
	}

	for _, caller := range []uuid.UUID{admin, member} {
		require.Equal(t, []string{"FORBIDDEN"}, write(caller, settings, map[string]any{"user": member, "value": true}))
		audited("refused", `{"rejected_rule":"SET_SERVICE_PROFILE","service_profile":true}`)
		require.Equal(t, []string{"FORBIDDEN"}, write(caller, facet, map[string]any{"user": member, "value": true}))
		require.Nil(t, marker())
	}
	require.Equal(t, []string{"FORBIDDEN"}, write(admin, mixed, map[string]any{"user": member, "value": true}),
		"beside other changes the marker is still asked on the platform, and nothing is written")
	var name string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT display_name FROM profile WHERE entity_id=$1`, member).Scan(&name))
	require.NotEqual(t, "Renamed", name)

	// a caller who may not update the actor at all is refused the whole update, and the marker attempt is audited
	require.Equal(t, []string{"FORBIDDEN"}, write(rolesAdmin, mixed, map[string]any{"user": member, "value": true}))
	audited("refused", `{"rejected_rule":"UPDATE","service_profile":true}`)
	require.Nil(t, marker())

	require.Zero(t, changes(member), "a refused marker tells search nothing")

	// The marker commits with the rest of its update: an unwritable field beside it leaves the marker and its audit unwritten.
	const invalid = `mutation($user:UUID!){updateActor(id:$user,fields:{unwritable:"x"},
 about:{facets:[{namespace:"core",name:"service_profile",value:true}]}){id}}`
	require.Equal(t, []string{"VALIDATION"}, write(rolesAdmin, invalid, map[string]any{"user": rolesAdmin}))
	require.Nil(t, markerOf(rolesAdmin))
	var ownEntries int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entry WHERE action='set_service_profile' AND subject_id=$1
 AND outcome='committed'`, rolesAdmin).Scan(&ownEntries))
	require.Zero(t, ownEntries)
	require.Empty(t, write(rolesAdmin, mixed, map[string]any{"user": rolesAdmin, "value": true}))
	require.JSONEq(t, `true`, string(markerOf(rolesAdmin)))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT display_name FROM profile WHERE entity_id=$1`, rolesAdmin).Scan(&name))
	require.Equal(t, "Renamed", name)
	require.Equal(t, 1, changes(rolesAdmin), "the marker and the rest of its update tell search once")

	require.Equal(t, []string{"VALIDATION"}, write(rolesAdmin, `mutation($actor:UUID!){setPlatformRole(actor:$actor,role:"spaces-reader",held:true)}`,
		map[string]any{"actor": member}), "an unmarked user")
	require.Empty(t, write(rolesAdmin, settings, map[string]any{"user": member, "value": true}))
	audited("committed", `{"previous":null,"service_profile":true}`)
	var role string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT coalesce(initiator_role,'') FROM audit_entry WHERE action='set_service_profile'
 AND subject_id=$1 AND outcome='committed' ORDER BY created_at DESC,id DESC LIMIT 1`, member).Scan(&role))
	require.Equal(t, "platform_roles_admin", role, "another user's marker is audited with the authorising role")
	require.JSONEq(t, `true`, string(marker()))
	require.Equal(t, 1, changes(member), "setting the marker takes the user out of search")
	require.Empty(t, write(rolesAdmin, `mutation($actor:UUID!){setPlatformRole(actor:$actor,role:"spaces-reader",held:true)}`,
		map[string]any{"actor": member}), "a marked user")
	require.Empty(t, write(rolesAdmin, facet, map[string]any{"user": member, "value": false}))
	audited("committed", `{"previous":true,"service_profile":false}`)
	require.JSONEq(t, `false`, string(marker()))
	require.Equal(t, 2, changes(member), "clearing it returns the user to search")

	// The stored handle resent beside the marker is no change, so the marker is still alone and asks nothing of the
	// user; another handle is a rename, which a Roles Admin may not make, and it refuses the marker with it.
	var handle string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT handle FROM entity WHERE id=$1`, member).Scan(&handle))
	const withHandle = `mutation($user:UUID!,$handle:String,$value:JSON!){updateActor(id:$user,handle:$handle,
 about:{facets:[{namespace:"core",name:"service_profile",value:$value}]}){id}}`
	require.Empty(t, write(rolesAdmin, withHandle, map[string]any{"user": member, "handle": handle, "value": true}))
	require.JSONEq(t, `true`, string(marker()))
	require.Equal(t, []string{"FORBIDDEN"}, write(rolesAdmin, withHandle, map[string]any{"user": member, "handle": handle + "-renamed", "value": false}))
	require.JSONEq(t, `true`, string(marker()))

	// The audit names the privilege that refused: full content access updates any user but renames none.
	_, err = f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'content-full-access')`, admin)
	require.NoError(t, err)
	require.Equal(t, []string{"FORBIDDEN"}, write(admin, withHandle, map[string]any{"user": member, "handle": handle + "-renamed", "value": false}))
	audited("refused", `{"rejected_rule":"UPDATE_NAMEID","service_profile":false}`)
}

// An update naming the service-profile marker twice is refused before anything is written, so no second, unaudited copy
// lands beside the audited one (#304).
func TestServiceProfileMarkerNamedTwiceOverHTTP(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	ctx := t.Context()
	rolesAdmin := f.outsider
	_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'roles-admin')`, rolesAdmin)
	require.NoError(t, err)
	var before string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT display_name FROM profile WHERE entity_id=$1`, rolesAdmin).Scan(&before))
	var data any
	require.Equal(t, []string{"VALIDATION"}, f.call(t, rolesAdmin, `mutation($user:UUID!){updateActor(id:$user,about:{displayName:"Twice",
 facets:[{namespace:"core",name:"service_profile",value:true},{namespace:"core",name:"service_profile",value:false}]}){id}}`,
		map[string]any{"user": rolesAdmin}, &data))
	var marker json.RawMessage
	var name string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (SELECT a.value FROM entity_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
 WHERE a.entity_id=$1 AND t.namespace='core' AND t.name='service_profile'),(SELECT display_name FROM profile WHERE entity_id=$1)`,
		rolesAdmin).Scan(&marker, &name))
	require.Nil(t, marker)
	require.Equal(t, before, name)
}

// A refused marker change is answered with the refusal when the record of it cannot be written: the caller is told they
// may not, not that the platform failed, and the lost record is reported in the log.
func TestServiceProfileRefusalIsAnsweredWhenItsAuditCannotBeWritten(t *testing.T) {
	t.Parallel()
	unsetDocumentOpen(t)
	f := newDocumentFixture(t)
	_, err := f.pool.Exec(t.Context(), `ALTER TABLE audit_entry RENAME TO audit_entry_unavailable`)
	require.NoError(t, err)
	const settings = `mutation($user:UUID!,$value:JSON!){setSettings(id:$user,namespace:"core",name:"service_profile",value:$value){id}}`
	var data any
	require.Equal(t, []string{"FORBIDDEN"}, f.call(t, f.member, settings, map[string]any{"user": f.member, "value": true}, &data))
}
