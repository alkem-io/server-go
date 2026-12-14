package fileref

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestTextReferencesUseTheServingOrigin(t *testing.T) {
	id := uuid.MustParse("35f06d3a-3bfe-4ee0-918c-fbbec44e97a1")
	destination := uuid.MustParse("7ccaf09a-33d9-4add-8890-bda796772f0f")
	const origin = "https://example.test"
	path := "/api/files/" + id.String()
	local := origin + "/%61pi/files/" + strings.ToUpper(id.String()) + "?download=1#view"
	foreign := "https://external.test" + path
	source := local + " " + foreign + " " + id.String()
	ids := IDs(func(visit func(uuid.UUID) uuid.UUID) { Text(source, origin, visit) })
	if !slices.Equal(ids, []uuid.UUID{id}) {
		t.Fatalf("managed files = %v", ids)
	}
	want := origin + "/%61pi/files/" + destination.String() + "?download=1#view " + foreign + " " + id.String()
	if got := Text(source, origin, Mapped(map[uuid.UUID]uuid.UUID{id: destination})); got != want {
		t.Fatalf("rewritten text = %q, want %q", got, want)
	}
	key := `{"` + path + `": "keep the field name"}`
	if got := Text(key, origin, Mapped(map[uuid.UUID]uuid.UUID{id: destination})); got != key {
		t.Fatalf("JSON key was rewritten: %s", got)
	}
}
