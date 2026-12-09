package reporting

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func jsonFields(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func TestAuthorFields(t *testing.T) {
	id := uuid.New()
	for _, tc := range []struct {
		name  string
		actor *Actor
		want  map[string]any
	}{
		{"alkemio user", &Actor{EntityType: "user", Alkemio: true},
			map[string]any{"author": id.String(), "authorType": "user", "anonymous": false, "guest": false, "alkemio": true}},
		{"alkemio user in capitals", &Actor{EntityType: "user", Alkemio: true},
			map[string]any{"author": id.String(), "authorType": "user", "anonymous": false, "guest": false, "alkemio": true}},
		{"look-alike domain", &Actor{EntityType: "user"},
			map[string]any{"author": id.String(), "authorType": "user", "anonymous": false, "guest": false, "alkemio": false}},
		{"organization", &Actor{EntityType: "organization"},
			map[string]any{"author": id.String(), "authorType": "organization", "anonymous": false, "guest": false, "alkemio": false}},
		{"virtual contributor", &Actor{EntityType: "virtual_contributor"},
			map[string]any{"author": id.String(), "authorType": "virtual-contributor", "anonymous": false, "guest": false, "alkemio": false}},
		{"space", &Actor{EntityType: "space"},
			map[string]any{"author": id.String(), "authorType": "space", "anonymous": false, "guest": false, "alkemio": false}},
		{"account", &Actor{EntityType: "account"},
			map[string]any{"author": id.String(), "authorType": "account", "anonymous": false, "guest": false, "alkemio": false}},
		{"service actor", &Actor{EntityType: "service_actor"},
			map[string]any{"author": id.String(), "authorType": "unknown", "anonymous": false, "guest": false, "alkemio": false}},
		{"parked actor", &Actor{EntityType: "parked_actor"},
			map[string]any{"author": id.String(), "authorType": "unknown", "anonymous": false, "guest": false, "alkemio": false}},
		{"guest", &Actor{EntityType: "guest", GuestName: "Visiting Guest"},
			map[string]any{"authorType": "unknown", "anonymous": false, "guest": true, "guestName": "Visiting Guest", "alkemio": false}},
		{"anonymous actor", &Actor{EntityType: "anonymous"},
			map[string]any{"authorType": "unknown", "anonymous": true, "guest": false, "alkemio": false}},
		{"actor row missing", nil, map[string]any{"authorType": "unknown", "anonymous": true, "guest": false, "alkemio": false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			actors := map[uuid.UUID]Actor{}
			if tc.actor != nil {
				tc.actor.ID = id
				actors[id] = *tc.actor
			}
			body := map[string]any{}
			authorFields(body, id, actors)
			require.Equal(t, tc.want, jsonFields(t, body))
			raw, _ := json.Marshal(body)
			require.NotContains(t, string(raw), "@", "the e-mail address never leaves the process")
		})
	}
}

func TestOfficeActorGroups(t *testing.T) {
	alice, bob, vc, guest, gone := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	actors := map[uuid.UUID]Actor{
		alice: {ID: alice, EntityType: "user", Alkemio: true}, bob: {ID: bob, EntityType: "user", Alkemio: true},
		vc: {ID: vc, EntityType: "virtual_contributor"}, guest: {ID: guest, EntityType: "guest", GuestName: "G"},
	}
	for _, tc := range []struct {
		name            string
		write, readonly []uuid.UUID
		want            map[string]any
	}{
		{"users and a virtual contributor", []uuid.UUID{alice, vc}, []uuid.UUID{bob}, map[string]any{
			"writeActors":    map[string]any{"user": []any{alice.String()}, "virtual-contributor": []any{vc.String()}},
			"readonlyActors": map[string]any{"user": []any{bob.String()}}, "alkemio": true}},
		{"only alkemio users", []uuid.UUID{alice, bob}, nil, map[string]any{
			"writeActors": map[string]any{"user": []any{alice.String(), bob.String()}}, "readonlyActors": map[string]any{}, "alkemio": true}},
		{"a guest is unknown", []uuid.UUID{alice}, []uuid.UUID{guest}, map[string]any{
			"writeActors": map[string]any{"user": []any{alice.String()}}, "readonlyActors": map[string]any{"unknown": []any{guest.String()}}, "alkemio": false}},
		{"a missing actor is unknown", []uuid.UUID{alice, gone}, nil, map[string]any{
			"writeActors": map[string]any{"user": []any{alice.String()}, "unknown": []any{gone.String()}}, "readonlyActors": map[string]any{}, "alkemio": false}},
		{"no user", []uuid.UUID{vc}, nil, map[string]any{
			"writeActors": map[string]any{"virtual-contributor": []any{vc.String()}}, "readonlyActors": map[string]any{}, "alkemio": false}},
		{"no actors", nil, nil, map[string]any{"writeActors": map[string]any{}, "readonlyActors": map[string]any{}, "alkemio": false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{}
			officeFields(body, tc.write, tc.readonly, actors)
			require.Equal(t, tc.want, jsonFields(t, body))
			raw, _ := json.Marshal(body)
			require.NotContains(t, string(raw), "@")
		})
	}
}
