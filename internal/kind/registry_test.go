package kind

import "testing"

// TestDefaultsForUnhandledKinds pins that kinds without a handler get the
// no-op default rather than a nil interface.
func TestDefaultsForUnhandledKinds(t *testing.T) {
	for _, pk := range PostKinds {
		if pk.Handler == "" && Post(pk.Kind) == nil {
			t.Errorf("post kind %s: nil handler", pk.Kind)
		}
	}
	if Post("no-such-kind") == nil {
		t.Error("unknown kind must fall back to Default")
	}
}

func TestPostContentDocumentSlot(t *testing.T) {
	cardinality := map[string]ContentDocumentSlot{"document": RequiredContentDocument, "task_board": OptionalContentDocument}
	for _, pk := range PostKinds {
		if got, want := PostContentDocumentSlot(pk.Kind), cardinality[pk.Kind]; got != want {
			t.Errorf("PostContentDocumentSlot(%q) = %v, want %v", pk.Kind, got, want)
		}
	}
}
