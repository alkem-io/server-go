package kind

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

var notifyHighlight = json.RawMessage(`["notify",{"set_tweak":"highlight"}]`)

// A ring rings only whom it names, or everyone on a room mention from a sender allowed to make one (contract §3.3): a
// loud room rule or a master rule that notifies rings no one else.
func TestRingsRingOnlyTheirTargets(t *testing.T) {
	ring := PushEvent{Type: RingEventType, HasMentions: true}
	loud := PushRoom{Rule: json.RawMessage(`["notify",{"set_tweak":"sound","value":"default"}]`)}
	master := PushSettings{Enabled: map[string]bool{"override/.m.rule.master": true},
		Actions: map[string]json.RawMessage{"override/.m.rule.master": json.RawMessage(`["notify"]`)}}
	for name, rules := range map[string]PushRules{"defaults": NewPushRules(PushSettings{}, uuid.New(), ""), "master": NewPushRules(master, uuid.New(), "")} {
		require.False(t, rules.Outcome(ring, loud).Notify, "%s: a ring without targets rings no one", name)
		named := ring
		named.MentionsMe = true
		require.True(t, rules.Outcome(named, PushRoom{}).Notify, "%s: a ring rings whom it names", name)
		require.False(t, rules.Outcome(named, PushRoom{Muted: true}).Notify, "%s: unless the room is muted", name)
		room := ring
		room.RoomMention = true
		require.False(t, rules.Outcome(room, PushRoom{}).Notify, "%s: a room mention from a member rings no one", name)
		room.SenderNotifies = true
		require.True(t, rules.Outcome(room, PushRoom{}).Notify, "%s: from an admin it rings the room", name)
	}
}

// An incoming ring counts once, whatever its m.mentions and the ring rules: only a mute or a silencing master rule stops
// it (S29-PUSH-RINGS-COUNT-AS-USER-RULED).
func TestRingsCountUnderMuteAndMasterOnly(t *testing.T) {
	silentInvite := PushSettings{Actions: map[string]json.RawMessage{"override/.org.matrix.msc4075.rule.rtc.invite_for_me": json.RawMessage(`[]`)}}
	require.True(t, NewPushRules(silentInvite, uuid.New(), "").CountsRing(PushRoom{}), "a silenced ring rule keeps the missed call")
	require.False(t, NewPushRules(PushSettings{}, uuid.New(), "").CountsRing(PushRoom{Muted: true}))
	master := PushSettings{Enabled: map[string]bool{"override/.m.rule.master": true}}
	require.False(t, NewPushRules(master, uuid.New(), "").CountsRing(PushRoom{}), "an enabled silent master rule stops it")
	master.Actions = map[string]json.RawMessage{"override/.m.rule.master": json.RawMessage(`["notify"]`)}
	require.True(t, NewPushRules(master, uuid.New(), "").CountsRing(PushRoom{}), "a master rule that notifies counts it")
}

// Overlapping keywords are decided by their order: the first matching keyword rule wins, silent or loud.
// An event that names the reader in m.mentions, or an authorized room mention, is labelled a mention whichever rule
// notifies of it, as when a reader set the master rule to notify; a keyword alone is none (DESIGN-v3 D, #450).
func TestAMentionIsLabelledWhicheverRuleNotifies(t *testing.T) {
	loudMaster := PushSettings{Enabled: map[string]bool{"override/.m.rule.master": true},
		Actions: map[string]json.RawMessage{"override/.m.rule.master": json.RawMessage(`["notify"]`)},
		Content: []PushRule{{ID: "launch", Enabled: true, Pattern: "launch", Actions: notifyHighlight}}}
	rules := NewPushRules(loudMaster, uuid.New(), "")
	for what, event := range map[string]PushEvent{
		"named":        {Type: "m.room.message", HasMentions: true, MentionsMe: true},
		"room mention": {Type: "m.room.message", HasMentions: true, RoomMention: true, SenderNotifies: true},
	} {
		require.Equal(t, PushActions{Notify: true, Mention: true}, rules.Outcome(event, PushRoom{}), what)
	}
	for what, event := range map[string]PushEvent{
		"keyword":                   {Type: "m.room.message", HasMentions: true, Body: "the launch"},
		"unauthorized room mention": {Type: "m.room.message", HasMentions: true, RoomMention: true},
	} {
		require.Equal(t, PushActions{Notify: true}, rules.Outcome(event, PushRoom{}), what)
	}
}

func TestOverlappingKeywordsFollowTheirOrder(t *testing.T) {
	message := PushEvent{Type: "m.room.message", Body: "the launch is today", HasMentions: true}
	silent := PushRule{ID: "silent", Enabled: true, Pattern: "launch*", Actions: json.RawMessage(`[]`)}
	loud := PushRule{ID: "loud", Enabled: true, Pattern: "launch", Actions: notifyHighlight}
	require.False(t, NewPushRules(PushSettings{Content: []PushRule{silent, loud}}, uuid.New(), "").Outcome(message, PushRoom{}).Notify)
	require.Equal(t, PushActions{Notify: true, Highlight: true},
		NewPushRules(PushSettings{Content: []PushRule{loud, silent}}, uuid.New(), "").Outcome(message, PushRoom{}))
}

// A keyword is a whole word of the body, its boundaries Unicode (seed 2026-12-29): "foo" is no word of "éfoo".
func TestKeywordsMatchWholeWords(t *testing.T) {
	rules := NewPushRules(PushSettings{Content: []PushRule{{ID: "foo", Enabled: true, Pattern: "foo", Actions: notifyHighlight}}}, uuid.New(), "")
	for body, word := range map[string]bool{"a foo": true, "Foo!": true, "foo": true, "(foo)": true, "éfoo": false, "fooé": false, "xfoo": false, "foobar": false} {
		require.Equal(t, word, rules.Outcome(PushEvent{Type: "m.room.message", Body: body, HasMentions: true}, PushRoom{}).Highlight, body)
	}
}

// A keyword's wildcard matches within one line of the body, not across a line break, as in Synapse (CodeRabbit on #450).
func TestKeywordWildcardStaysOnOneLine(t *testing.T) {
	rules := NewPushRules(PushSettings{Content: []PushRule{{ID: "ab", Enabled: true, Pattern: "a*b", Actions: notifyHighlight}}}, uuid.New(), "")
	for body, match := range map[string]bool{"a to b": true, "a\nb": false} {
		require.Equal(t, match, rules.Outcome(PushEvent{Type: "m.room.message", Body: body, HasMentions: true}, PushRoom{}).Highlight, body)
	}
}

// Only the actions the decision reads are stored: anything else is refused.
func TestUnknownPushActionsAreRefused(t *testing.T) {
	for _, refused := range []string{`["coalesce"]`, `[{"set_tweak":"volume","value":3}]`, `[{"set_tweak":"sound","value":1}]`, `{}`, `null`} {
		_, err := ParsePushActions(json.RawMessage(refused))
		require.ErrorIs(t, err, ErrPushActions, refused)
	}
	actions, err := ParsePushActions(json.RawMessage(`["dont_notify",{"set_tweak":"highlight","value":false}]`))
	require.NoError(t, err)
	require.Equal(t, PushActions{}, actions)
}

// The reader's user name stands in for __localpart__ in the server's own rule only: a keyword whose pattern is that
// text renders and matches as the person wrote it.
func TestLocalpartPlaceholderIsTheServersOnly(t *testing.T) {
	reader := uuid.New()
	keyword := PushRule{ID: "placeholder", Enabled: true, Pattern: "__localpart__", Actions: notifyHighlight}
	settings := PushSettings{Content: []PushRule{keyword}}
	content := settings.Ruleset("@"+reader.String()+":alkemio.test", reader.String(), nil, nil)["content"]
	require.Equal(t, "__localpart__", content[0].Pattern, "the keyword renders as saved")
	require.Equal(t, reader.String(), content[1].Pattern, "the server's user name rule names the reader")
	rules := NewPushRules(settings, reader, "")
	literal := PushEvent{Type: "m.room.message", Body: "say __localpart__ here", HasMentions: true}
	require.Equal(t, PushActions{Notify: true, Highlight: true}, rules.Outcome(literal, PushRoom{}), "the literal text matches the keyword")
	named := PushEvent{Type: "m.room.message", Body: "hello " + reader.String(), HasMentions: true}
	require.False(t, rules.Outcome(named, PushRoom{}).Highlight, "the reader's id does not match the keyword")
}
