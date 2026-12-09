package http

import (
	"strings"
	"testing"
)

// The returnTo rule set is a security boundary — table-driven over
// the upstream rejection choice_set.
func TestValidateReturnTo(t *testing.T) {
	cases := []struct {
		name   string
		in     string
		want   string
		reason string // "" = accepted
	}{
		{"plain path", "/spaces/foo", "/spaces/foo", ""},
		{"root", "/", "/", ""},
		{"path with query", "/welcome?tab=1", "/welcome?tab=1", ""},
		{"empty", "", "/", "empty"},
		{"too long", "/" + strings.Repeat("a", 2048), "/", "too-long"},
		{"control char", "/foo\nbar", "/", "control-char"},
		{"newline encoded raw", "/foo\x00", "/", "control-char"},
		{"absolute url", "https://evil.test/x", "/", "has-scheme"},
		{"javascript scheme", "javascript:alert(1)", "/", "has-scheme"},
		{"relative path", "foo/bar", "/", "not-absolute-path"},
		{"protocol relative", "//evil.test/x", "/", "protocol-relative"},
		{"backslash protocol relative", "/\\evil.test", "/", "protocol-relative"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := validateReturnTo(tc.in)
			if got.Value != tc.want {
				t.Fatalf("value: got %q want %q", got.Value, tc.want)
			}
			if (tc.reason == "") == got.Rejected {
				t.Fatalf("rejected=%v reason=%q, want reason %q", got.Rejected, got.Reason, tc.reason)
			}
			if tc.reason != "" && got.Reason != tc.reason {
				t.Fatalf("reason: got %q want %q", got.Reason, tc.reason)
			}
		})
	}
}
