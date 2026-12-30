package matrixclient

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/kind"
)

// Keyword rules keep Matrix's order (CodeRabbit on #450): a new rule is the most important, before and after place a rule
// next to another (before when both are given), a changed rule keeps its place unless one of them moves it, and a
// before or after naming no keyword rule of the reader's is refused.
func TestKeywordRulesKeepMatrixOrder(t *testing.T) {
	var settings kind.PushSettings
	put := func(id, before, after string) error {
		return putKeywordRule(&settings, kind.PushRule{ID: id, Enabled: true, Actions: []any{}, Pattern: id}, before, after)
	}
	order := func() []string {
		ids := make([]string, 0, len(settings.Content))
		for _, rule := range settings.Content {
			ids = append(ids, rule.ID)
		}
		return ids
	}
	require.NoError(t, put("old", "", ""))
	require.NoError(t, put("new", "", ""))
	require.Equal(t, []string{"new", "old"}, order(), "a new rule is the most important")
	require.NoError(t, put("last", "", "old"))
	require.NoError(t, put("middle", "old", ""))
	require.Equal(t, []string{"new", "middle", "old", "last"}, order(), "before and after place a new rule")
	require.NoError(t, put("both", "middle", "last"))
	require.Equal(t, []string{"new", "both", "middle", "old", "last"}, order(), "before wins when both are given")
	require.NoError(t, put("new", "", ""))
	require.Equal(t, []string{"new", "both", "middle", "old", "last"}, order(), "a changed rule keeps its place")
	require.NoError(t, put("new", "", "last"))
	require.Equal(t, []string{"both", "middle", "old", "last", "new"}, order(), "after moves a changed rule")
	var refused *Error
	require.ErrorAs(t, put("stray", ".m.rule.contains_user_name", ""), &refused)
	require.Equal(t, http.StatusBadRequest, refused.Status, "a server rule is no keyword rule of the reader's")
	require.ErrorAs(t, put("new", "new", ""), &refused, "a rule is not placed next to itself")
	require.Equal(t, []string{"both", "middle", "old", "last", "new"}, order())
}

// A PUT keeps an existing keyword rule's enabled state, whether it changes the rule or moves it; a new rule is enabled
// (CodeRabbit on #450).
func TestKeywordRulePutKeepsItsEnabledState(t *testing.T) {
	settings := kind.PushSettings{Content: []kind.PushRule{{ID: "quiet", Enabled: false, Pattern: "quiet", Actions: []any{}}}}
	put := func(id, after string) {
		require.NoError(t, putKeywordRule(&settings, kind.PushRule{ID: id, Enabled: true, Pattern: id + "s", Actions: []any{}}, "", after))
	}
	put("quiet", "")
	require.False(t, settings.Content[0].Enabled, "changing a disabled rule keeps it disabled")
	require.Equal(t, "quiets", settings.Content[0].Pattern)
	put("loud", "")
	put("quiet", "loud")
	require.Equal(t, []bool{true, false}, []bool{settings.Content[0].Enabled, settings.Content[1].Enabled},
		"a new rule is enabled, and moving a disabled rule keeps it disabled")
}
