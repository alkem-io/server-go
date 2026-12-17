package graphql_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

// updateClassification and removeClassification need UPDATE on the space that owns the entry. A caller who reads the
// space without it, and an anonymous caller, are refused FORBIDDEN and the entry stays as the owner left it.
func TestClassificationWritesRefuseACallerWithoutUpdate(t *testing.T) {
	t.Parallel()
	f := newTemplatesFixture(t)
	var template uuid.UUID
	err := f.pool.QueryRow(t.Context(), `WITH e AS (
 SELECT create_entity_with_profile('template',$1,NULL,'Classification template',NULL,NULL,$2) AS id
), t AS (
 INSERT INTO template(id,kind) SELECT id,'classification' FROM e RETURNING id
), cs AS (
 INSERT INTO choice_set(owner_entity_id,attribute_type_id,settings)
 SELECT t.id,a.id,'{"display_label":"Original","selection":"one","visible":true}'
 FROM t JOIN attribute_type a ON a.namespace='core' AND a.name='classification' RETURNING id,owner_entity_id
), c AS (
 INSERT INTO choice(choice_set_id,value) SELECT cs.id,'A value' FROM cs RETURNING id
)
SELECT cs.owner_entity_id FROM cs CROSS JOIN c`, f.root, f.owner.Effective).Scan(&template)
	require.NoError(t, err)

	type entry struct {
		ID       uuid.UUID
		Label    string
		Values   []struct{ ID uuid.UUID }
		Selected []struct{ ID uuid.UUID }
	}
	result := f.request(t, f.owner, `mutation($space: UUID!, $template: UUID!) {
 addClassification(space:$space,template:$template,label:"Project areas"){
  node { ... on Space { classifications { id label values { id } selected { id } } } }
 }
}`, map[string]any{"space": f.root, "template": template})
	require.Empty(t, result.Errors)
	var added struct {
		Node struct{ Classifications []entry }
	}
	require.NoError(t, json.Unmarshal(result.Data["addClassification"], &added))
	require.Len(t, added.Node.Classifications, 1)
	before := added.Node.Classifications[0]
	require.Len(t, before.Values, 1)

	edit := `mutation($id: UUID!, $value: UUID!) { updateClassification(id:$id,label:"Taken over",selected:[$value]) { id } }`
	remove := `mutation($id: UUID!) { removeClassification(id:$id) { id } }`
	for _, caller := range []struct {
		name  string
		actor app.ActorContext
	}{
		{"reader without UPDATE", f.stranger},
		{"anonymous", app.ActorContext{Anonymous: true}},
	} {
		for _, write := range []struct {
			name, document string
			variables      map[string]any
		}{
			{"updateClassification", edit, map[string]any{"id": before.ID, "value": before.Values[0].ID}},
			{"removeClassification", remove, map[string]any{"id": before.ID}},
		} {
			refused := f.request(t, caller.actor, write.document, write.variables)
			require.Len(t, refused.Errors, 1, "%s by %s", write.name, caller.name)
			require.Equal(t, "FORBIDDEN", refused.Errors[0].Extensions.Code, "%s by %s", write.name, caller.name)
		}
	}

	result = f.request(t, f.owner, `query($id: UUID!) { node(id:$id) { ... on Space { classifications { id label values { id } selected { id } } } } }`,
		map[string]any{"id": f.root})
	require.Empty(t, result.Errors)
	var after struct{ Classifications []entry }
	require.NoError(t, json.Unmarshal(result.Data["node"], &after))
	require.Equal(t, []entry{before}, after.Classifications, "a refused write changes nothing")
}

// enablePush has no privilege: the device's owner is the gate. Another signed-in user is told the device is absent, an
// anonymous caller is refused, and the device stays disabled.
func TestEnablePushRefusesAnotherUsersDeviceAndAnAnonymousCaller(t *testing.T) {
	t.Parallel()
	f := newNotificationHTTPFixture(t)
	owner, other := f.user(t), f.user(t)
	// The RFC 8291 example receiver's public subscription keys.
	device := f.subscribe(t, owner, "webpush", "https://push.example.test/refusal", app.WebPushKeys{
		Auth:   "BTBZMqHH6r4Tts7J_aSIgg",
		P256DH: "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4",
	})
	args := map[string]any{"id": device.ID}
	var changed bool
	f.request(t, owner, disablePushMutation, args).read(t, "unsubscribePush", &changed)
	require.True(t, changed)

	for _, refusal := range []struct {
		name, code string
		actor      uuid.UUID
	}{
		{"another user", "NOT_FOUND", other},
		{"anonymous", "FORBIDDEN", uuid.Nil},
	} {
		refused := f.request(t, refusal.actor, enablePushMutation, args)
		require.Len(t, refused.Errors, 1, refusal.name)
		require.Equal(t, refusal.code, refused.Errors[0].Extensions.Code, refusal.name)
	}
	devices := f.devices(t, owner)
	require.Len(t, devices, 1)
	require.Equal(t, "disabled", devices[0].Status, "a refused enable changes nothing")
	require.Empty(t, f.devices(t, other))
}
