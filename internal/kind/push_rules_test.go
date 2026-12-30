package kind

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// A keyword of wildcards alone matches an empty body too, as a Matrix glob does: the empty substring starts and ends at
// a word boundary (CodeRabbit on #450).
func TestWildcardKeywordMatchesAnEmptyBody(t *testing.T) {
	wildcard := PushRule{ID: "everything", Enabled: true, Pattern: "*", Actions: []any{"notify", map[string]any{"set_tweak": "highlight"}}}
	rules := NewPushRules(PushSettings{Content: []PushRule{wildcard}}, uuid.New(), "")
	require.Equal(t, PushOutcome{Notify: true, Highlight: true}, rules.Evaluate(PushEvent{MentionsOnly: true}),
		"an empty text body in a mentions-only room matches the keyword")
	require.Equal(t, PushOutcome{}, NewPushRules(PushSettings{}, uuid.New(), "").Evaluate(PushEvent{MentionsOnly: true}),
		"without the keyword nothing matches it")
}

// The master rule silences an incoming ring's count only while its actions notify nothing, as the push follows the same
// actions (CodeRabbit on #450).
func TestMasterRuleCountsARingWhenItsActionsNotify(t *testing.T) {
	ring := PushEvent{Ring: true}
	count := func(settings PushSettings) [2]int64 {
		n, h := NewPushRules(settings, uuid.New(), "").Count(ring, 1)
		return [2]int64{n, h}
	}
	master := "override/.m.rule.master"
	require.Equal(t, [2]int64{1, 0}, count(PushSettings{}), "the default master rule is off")
	require.Equal(t, [2]int64{0, 0}, count(PushSettings{Enabled: map[string]bool{master: true}}), "the enabled master rule silences")
	require.Equal(t, [2]int64{1, 0}, count(PushSettings{Enabled: map[string]bool{master: true}, Actions: map[string][]any{master: {"notify"}}}),
		"an enabled master rule that notifies counts the ring, without a highlight")
}
