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

// TestPostServesContentDocument pins the two post kinds that hold a content document.
func TestPostServesContentDocument(t *testing.T) {
	for _, pk := range PostKinds {
		want := pk.Kind == "document" || pk.Kind == "task_board"
		if got := PostServesContentDocument(pk.Kind); got != want {
			t.Errorf("PostServesContentDocument(%q) = %v, want %v", pk.Kind, got, want)
		}
	}
}
