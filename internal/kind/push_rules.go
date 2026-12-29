package kind

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"regexp"
	"strings"
)

//go:embed default_push_rules.json
var defaultPushRules []byte

// PushRule is one Matrix push rule as clients read it (client-server API, push rules).
type PushRule struct {
	ID         string            `json:"rule_id"`
	Default    bool              `json:"default"`
	Enabled    bool              `json:"enabled"`
	Actions    []any             `json:"actions"`
	Conditions *[]map[string]any `json:"conditions,omitempty"`
	Pattern    string            `json:"pattern,omitempty"`
}

// PushRuleKinds are the rule kinds in the order a server checks them.
var PushRuleKinds = []string{"override", "content", "room", "sender", "underride"}

// PushSettings is a person's account-level push rules as Core stores them, never on the wire (#375): their keyword
// (content) rules and their changes to the server default rules, keyed "<kind>/<rule_id>".
type PushSettings struct {
	Content []PushRule       `json:"content,omitempty"`
	Enabled map[string]bool  `json:"enabled,omitempty"`
	Actions map[string][]any `json:"actions,omitempty"`
}

var serverPushRules = func() map[string][]PushRule {
	var rules struct{ Global map[string][]PushRule }
	if err := json.Unmarshal(defaultPushRules, &rules); err != nil {
		panic(err) // embedded at build time
	}
	return rules.Global
}()

// ServerPushRule is the server default rule of that kind and rule_id, if there is one.
func ServerPushRule(kind, name string) (PushRule, bool) {
	for _, rule := range serverPushRules[kind] {
		if rule.ID == name {
			return rule, true
		}
	}
	return PushRule{}, false
}

// Ruleset is the person's global ruleset: the server defaults with their changes, their keyword rules before the
// default content rule, each muted room an override after the master rule and each mentions-only room a room rule
// (S17-MATRIX-MUTE-ROOM-TAG, #375). The rooms are Matrix room ids in the order given.
func (s PushSettings) Ruleset(user, localpart string, muted, mentionsOnly []string) (map[string][]PushRule, error) {
	userID, _ := json.Marshal(user)
	local, _ := json.Marshal(localpart)
	raw := bytes.ReplaceAll(defaultPushRules, []byte(`"__user__"`), userID)
	raw = bytes.ReplaceAll(raw, []byte(`"__localpart__"`), local)
	var rules struct{ Global map[string][]PushRule }
	if err := json.Unmarshal(raw, &rules); err != nil {
		return nil, err
	}
	global := rules.Global
	for kind, list := range global {
		for i := range list {
			list[i].Enabled, list[i].Actions = s.enabled(kind, list[i]), s.actions(kind, list[i])
		}
	}
	defaults := global["override"]
	overrides := append(make([]PushRule, 0, len(defaults)+len(muted)), defaults[0]) // the master rule comes first
	for _, room := range muted {
		overrides = append(overrides, PushRule{ID: room, Enabled: true, Actions: []any{},
			Conditions: &[]map[string]any{{"kind": "event_match", "key": "room_id", "pattern": room}}})
	}
	global["override"] = append(overrides, defaults[1:]...)
	global["content"] = append(append([]PushRule{}, s.Content...), global["content"]...)
	rooms := make([]PushRule, 0, len(mentionsOnly))
	for _, room := range mentionsOnly {
		rooms = append(rooms, PushRule{ID: room, Enabled: true, Actions: []any{}})
	}
	global["room"] = rooms
	return global, nil
}

func (s PushSettings) enabled(kind string, rule PushRule) bool {
	if enabled, changed := s.Enabled[kind+"/"+rule.ID]; changed {
		return enabled
	}
	return rule.Enabled
}

func (s PushSettings) actions(kind string, rule PushRule) []any {
	if actions, changed := s.Actions[kind+"/"+rule.ID]; changed {
		return actions
	}
	return rule.Actions
}

// PushEvent is what Core's evaluation reads of a chat event, for one reader.
type PushEvent struct {
	Direct, Notice, Ring, CallInvite, MentionsMe bool
	// Keyword marks an event already known to match the reader's keyword rules (a count); else Body is matched.
	Keyword bool
	Body    string
	// The reader's notification level of the event's room.
	Muted, MentionsOnly bool
}

// PushOutcome is what the first matching rule's actions say.
type PushOutcome struct {
	Notify, Highlight bool
	Sound             string
}

// PushRules evaluates a person's ruleset on the chat events Core notifies of: messages, rings and call invites. It
// matches the server default rules whose conditions those events decide, the person's keyword rules, a room's mute and
// its mentions-only room rule; a default rule whose condition Core does not evaluate never matches (#375).
type PushRules struct {
	settings PushSettings
	keywords []*regexp.Regexp // one per keyword rule, nil for a pattern that cannot compile
}

func NewPushRules(settings PushSettings) PushRules {
	rules := PushRules{settings: settings, keywords: make([]*regexp.Regexp, len(settings.Content))}
	for i, rule := range settings.Content {
		rules.keywords[i], _ = regexp.Compile("(?i)" + keywordPattern(rule.Pattern))
	}
	return rules
}

// KeywordPattern is one case-insensitive pattern matching any enabled keyword rule, "" without one; a count read
// matches bodies with it.
func (r PushRules) KeywordPattern() string {
	var patterns []string
	for i, rule := range r.settings.Content {
		if rule.Enabled && r.keywords[i] != nil {
			patterns = append(patterns, keywordPattern(rule.Pattern))
		}
	}
	return strings.Join(patterns, "|")
}

// keywordPattern is a content rule's glob as a regular expression: it matches a substring of the body that starts and
// ends at a word boundary, the body's start or end or a character outside [A-Za-z0-9_] (Matrix glob-style matching).
func keywordPattern(glob string) string {
	var b strings.Builder
	for _, r := range glob {
		switch r {
		case '*':
			b.WriteString(".*?")
		case '?':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	return `(^|\W)(` + b.String() + `)(\W|$)`
}

var pushRuleMatches = map[string]func(PushEvent) bool{
	".m.rule.master":                               func(PushEvent) bool { return true },
	".m.rule.suppress_notices":                     func(e PushEvent) bool { return e.Notice },
	".org.matrix.msc4075.rule.rtc.invite_for_me":   func(e PushEvent) bool { return e.Ring && e.MentionsMe },
	".org.matrix.msc4075.rule.rtc.invite_for_room": func(e PushEvent) bool { return e.Ring },
	".m.rule.is_user_mention":                      func(e PushEvent) bool { return e.MentionsMe },
	".m.rule.call":                                 func(e PushEvent) bool { return e.CallInvite },
	".m.rule.room_one_to_one":                      func(e PushEvent) bool { return e.Direct && !e.Ring && !e.CallInvite },
	".m.rule.message":                              func(e PushEvent) bool { return !e.Ring && !e.CallInvite },
}

// Evaluate is the outcome of the first enabled rule that matches, in the server's order; none matching notifies nothing.
func (r PushRules) Evaluate(e PushEvent) PushOutcome {
	for _, kind := range PushRuleKinds {
		switch {
		case kind == "content":
			if outcome, matched := r.keyword(e); matched {
				return outcome
			}
		case kind == "room" && e.MentionsOnly:
			return PushOutcome{}
		}
		for i, rule := range serverPushRules[kind] {
			if kind == "override" && i == 1 && e.Muted { // the room's mute follows the master rule
				return PushOutcome{}
			}
			if match := pushRuleMatches[rule.ID]; match != nil && r.settings.enabled(kind, rule) && match(e) {
				return pushOutcome(r.settings.actions(kind, rule))
			}
		}
	}
	return PushOutcome{}
}

func (r PushRules) keyword(e PushEvent) (PushOutcome, bool) {
	for i, rule := range r.settings.Content {
		if rule.Enabled && r.keywords[i] != nil && (e.Keyword || r.keywords[i].MatchString(e.Body)) {
			return pushOutcome(rule.Actions), true
		}
	}
	return PushOutcome{}, false
}

// Count is n events like e counted under the rules: their notifications and highlights.
func (r PushRules) Count(e PushEvent, n int64) (notifications, highlights int64) {
	outcome := r.Evaluate(e)
	if !outcome.Notify {
		return 0, 0
	}
	if outcome.Highlight {
		return n, n
	}
	return n, 0
}

func pushOutcome(actions []any) PushOutcome {
	var outcome PushOutcome
	for _, action := range actions {
		switch action := action.(type) {
		case string:
			outcome.Notify = outcome.Notify || action == "notify"
		case map[string]any:
			switch action["set_tweak"] {
			case "highlight":
				value, set := action["value"].(bool)
				outcome.Highlight = value || !set && action["value"] == nil
			case "sound":
				outcome.Sound, _ = action["value"].(string)
			}
		}
	}
	return outcome
}
