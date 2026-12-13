package fileref

import (
	"slices"
	"testing"

	yjs "github.com/antst/go-yjs/crdt"
	"github.com/google/uuid"
)

func TestSnapshotCopiesOnlyLiveLocatorFieldsInBothCodecs(t *testing.T) {
	id := uuid.MustParse("35f06d3a-3bfe-4ee0-918c-fbbec44e97a1")
	destination := uuid.MustParse("7ccaf09a-33d9-4add-8890-bda796772f0f")
	for _, codec := range []struct {
		name   string
		encode func(*yjs.Doc, []byte) ([]byte, error)
		decode func(*yjs.Doc, []byte, any) error
	}{
		{"v1", yjs.EncodeStateAsUpdate, yjs.ApplyUpdate},
		{"v2", yjs.EncodeStateAsUpdateV2, yjs.ApplyUpdateV2},
	} {
		t.Run(codec.name, func(t *testing.T) {
			source := yjs.NewDoc("source")
			defer source.Destroy()
			source.GetMap("files").Set("image", id.String())
			source.GetMap("elements").Set("label", yjs.NewYMap(map[string]any{"text": id.String()}))
			raw, err := codec.encode(source, nil)
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := OpenSnapshot(raw, "excalidraw", "")
			if err != nil {
				t.Fatal(err)
			}
			defer snapshot.Close()
			if ids := snapshot.Files(); !slices.Equal(ids, []uuid.UUID{id}) {
				t.Fatalf("managed files = %v", ids)
			}
			result, err := snapshot.Rewrite(map[uuid.UUID]uuid.UUID{id: destination})
			if err != nil {
				t.Fatal(err)
			}
			saved := yjs.NewDoc("saved")
			defer saved.Destroy()
			if err := codec.decode(saved, result, nil); err != nil {
				t.Fatal(err)
			}
			if got := saved.GetMap("files").Get("image"); got != destination.String() {
				t.Fatalf("saved reference = %v", got)
			}
			if got := saved.GetMap("elements").Get("label").(*yjs.YMap).Get("text"); got != id.String() {
				t.Fatalf("ordinary UUID text = %v", got)
			}
		})
	}
}
