package kind

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/google/uuid"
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
// default content rule, each muted room an override after the master rule, each mentions-only room a silent room rule
// and each all-messages room a room rule that notifies, with the default sound unless the room is among quiet
// (S17-MATRIX-MUTE-ROOM-TAG, #375, #450). The rooms are Matrix room ids in the order given.
func (s PushSettings) Ruleset(user, localpart string, muted, mentionsOnly, allMessages, quiet []string) (map[string][]PushRule, error) {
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
	rooms := make([]PushRule, 0, len(mentionsOnly)+len(allMessages))
	for _, room := range mentionsOnly {
		rooms = append(rooms, PushRule{ID: room, Enabled: true, Actions: []any{}})
	}
	for _, room := range allMessages {
		actions := roomNotify
		if slices.Contains(quiet, room) {
			actions = roomNotify[:1]
		}
		rooms = append(rooms, PushRule{ID: room, Enabled: true, Actions: actions})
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

// PushEvent is what Core's evaluation reads of an event, for one reader: the facts the default rules' conditions test.
type PushEvent struct {
	Notice, Ring, CallInvite, Edit, Member, Reaction bool
	// The room has two joined members (room_member_count == 2), as Synapse counts them: a direct room, or a group down to
	// two.
	OneToOne bool
	// Its intentional mentions (m.mentions): whether it carries them, names the reader, mentions the room.
	HasMentions, MentionsMe, RoomMention bool
	// The sender's power level reaches the room's notifications.room level (sender_notification_permission).
	SenderNotifies bool
	// A message's body, which Evaluate matches against the body rules. A count passes "" for a body its read ruled out:
	// only a pattern of wildcards alone matches "", and that pattern lets every body through the read.
	Body string
	// What Evaluate found in the body: 1 + the position of the first enabled content rule matching it (0 for none),
	// the reader's display name, @room.
	content             int
	displayName, atRoom bool
	// The reader's notification level of the event's room: muted, or its room rule silent (mentions only) or notifying
	// (all messages), Quiet when that rule plays no sound.
	Muted, MentionsOnly, AllMessages, Quiet bool
}

// roomNotify is the actions of a room rule that notifies, as Element sets "All messages" on a room.
var roomNotify = []any{"notify", map[string]any{"set_tweak": "sound", "value": "default"}}

// PushOutcome is what the first matching rule's actions say.
type PushOutcome struct {
	Notify, Highlight bool
	Sound             string
}

// PushRules evaluates a person's ruleset on an event: every server default rule by its conditions, their keyword rules,
// a room's mute and its mentions-only room rule (#375). An event type this server never carries (invites, polls,
// encrypted events, tombstones, server ACLs) matches no rule, as there is no such event.
type PushRules struct {
	settings PushSettings
	content  []PushRule // the enabled content rules in order: the person's keywords, then .m.rule.contains_user_name
	compiled []*regexp.Regexp
	named    *regexp.Regexp // the reader's display name, nil without one
	cores    []string       // every body rule's text without its word boundaries, for a count read to narrow by
}

// NewPushRules is the reader's rules: their settings, their localpart (the user name rule's pattern) and their display
// name. A rule whose pattern cannot compile matches nothing.
func NewPushRules(settings PushSettings, reader uuid.UUID, displayName string) PushRules {
	rules := PushRules{settings: settings}
	for _, rule := range append(append([]PushRule{}, settings.Content...), serverPushRules["content"]...) {
		if rule.Default {
			rule.Enabled, rule.Actions = settings.enabled("content", rule), settings.actions("content", rule)
			rule.Pattern = strings.ReplaceAll(rule.Pattern, "__localpart__", reader.String())
		}
		if compiled, err := globRegexp(rule.Pattern); rule.Enabled && err == nil {
			rules.content, rules.compiled = append(rules.content, rule), append(rules.compiled, compiled)
			rules.cores = append(rules.cores, prefilter(rule.Pattern))
		}
	}
	if displayName != "" { // a name is text, not a pattern: its * and ? are themselves (the prefilter's wildcards only widen)
		rules.named = regexp.MustCompile(wordPattern(regexp.QuoteMeta(displayName)))
		rules.cores = append(rules.cores, prefilter(displayName))
	}
	rules.cores = append(rules.cores, AtRoomCore)
	return rules
}

// contentRule is 1 + the position of the first enabled content rule matching the body, 0 for none.
func (r PushRules) contentRule(body string) int {
	for i, compiled := range r.compiled {
		if compiled.MatchString(body) {
			return i + 1
		}
	}
	return 0
}

// Cores are what a count read narrows by, as case-insensitive PostgreSQL patterns: a body none of them matches can match
// no body rule. Evaluate decides on the bodies that pass, so a count and a push decide alike.
func (r PushRules) Cores() []string {
	return r.cores
}

const atRoomGlob = "@room" // .m.rule.roomnotif's content.body pattern

// AtRoomCore narrows a count read to the events whose body may say @room.
var AtRoomCore = prefilter(atRoomGlob)

var atRoom, _ = globRegexp(atRoomGlob)

// MentionsRoom is whether an event's room mention or body asks to notify the whole room, so its sender's power level
// decides a rule.
func MentionsRoom(roomMention bool, body string) bool {
	return roomMention || atRoom.MatchString(body)
}

// globRegexp is a Matrix glob matched as event_match matches content.body (and content rules do; contains_display_name
// matches the literal name the same way): case-insensitively, on a substring that starts and ends at a word boundary (the body's start or end, or a
// character other than a letter, digit or underscore), `*` and `?` standing for any characters on one line.
func globRegexp(glob string) (*regexp.Regexp, error) {
	return regexp.Compile(wordPattern(globCore(glob)))
}

// wordPattern is a pattern core matched between word boundaries, case-insensitively.
func wordPattern(core string) string {
	return `(?i)(?:^|[^\pL\pN_])(?:` + core + `)(?:[^\pL\pN_]|$)`
}

// prefilter is the glob's text as a PostgreSQL pattern that matches at least what globRegexp matches, whatever the
// database's locale: no word boundaries, and each letter the class of every rune Go's case folding equates with it.
func prefilter(glob string) string {
	var b strings.Builder
	for _, r := range glob {
		switch {
		case r == '*':
			b.WriteString(".*")
		case r == '?':
			b.WriteString(".")
		case unicode.SimpleFold(r) != r:
			b.WriteString("[" + string(r))
			for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
				b.WriteRune(f)
			}
			b.WriteByte(']')
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	return b.String()
}

// globCore is the glob's text as a regular expression, without its word boundaries.
func globCore(glob string) string {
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
	return b.String()
}

// message is an m.room.message event: a message, a notice or an edit.
func message(e PushEvent) bool { return !e.Ring && !e.CallInvite && !e.Member && !e.Reaction }

func never(PushEvent) bool { return false }

// pushRuleMatches is each server default rule's conditions over the event's facts. The legacy mention rules skip an
// event that carries intentional mentions (MSC3952), as Matrix servers do.
var pushRuleMatches = map[string]func(PushEvent) bool{
	".m.rule.master":                               func(PushEvent) bool { return true },
	".m.rule.suppress_notices":                     func(e PushEvent) bool { return e.Notice },
	".m.rule.member_event":                         func(e PushEvent) bool { return e.Member },
	".org.matrix.msc4075.rule.rtc.invite_for_me":   func(e PushEvent) bool { return e.Ring && e.MentionsMe },
	".org.matrix.msc4075.rule.rtc.invite_for_room": func(e PushEvent) bool { return e.Ring && e.RoomMention && e.SenderNotifies },
	".m.rule.is_user_mention":                      func(e PushEvent) bool { return e.MentionsMe },
	".m.rule.contains_display_name":                func(e PushEvent) bool { return message(e) && !e.HasMentions && e.displayName },
	".m.rule.is_room_mention":                      func(e PushEvent) bool { return e.RoomMention && e.SenderNotifies },
	".m.rule.roomnotif":                            func(e PushEvent) bool { return message(e) && !e.HasMentions && e.atRoom && e.SenderNotifies },
	".m.rule.reaction":                             func(e PushEvent) bool { return e.Reaction },
	".m.rule.suppress_edits":                       func(e PushEvent) bool { return e.Edit },
	".m.rule.call":                                 func(e PushEvent) bool { return e.CallInvite },
	".m.rule.room_one_to_one":                      func(e PushEvent) bool { return e.OneToOne && message(e) },
	".m.rule.message":                              message,
	// Event types this server never carries: no invite membership, poll, encrypted event, tombstone or server ACL exists.
	".m.rule.invite_for_me":                          never,
	".m.rule.tombstone":                              never,
	".m.rule.room.server_acl":                        never,
	".org.matrix.msc3930.rule.poll_response":         never,
	".m.rule.encrypted_room_one_to_one":              never,
	".m.rule.encrypted":                              never,
	".org.matrix.msc3930.rule.poll_start_one_to_one": never,
	".org.matrix.msc3930.rule.poll_start":            never,
	".org.matrix.msc3930.rule.poll_end_one_to_one":   never,
	".org.matrix.msc3930.rule.poll_end":              never,
}

// Evaluate is the outcome of the first enabled rule that matches, in the server's order; none matching notifies nothing.
func (r PushRules) Evaluate(e PushEvent) PushOutcome {
	if message(e) { // an empty body too: a pattern of wildcards alone matches it, as Matrix globs do
		e.content, e.displayName, e.atRoom = r.contentRule(e.Body), r.named != nil && r.named.MatchString(e.Body), atRoom.MatchString(e.Body)
	}
	for _, kind := range PushRuleKinds {
		if outcome, decided := r.evaluateKind(kind, e); decided {
			return outcome
		}
	}
	return PushOutcome{}
}

// evaluateKind is the outcome of the first enabled rule of the kind that matches, if one does.
func (r PushRules) evaluateKind(kind string, e PushEvent) (PushOutcome, bool) {
	switch kind {
	case "content": // the server content rule is among r.content
		if e.content > 0 && (!e.HasMentions || r.content[e.content-1].ID != ".m.rule.contains_user_name") {
			return pushOutcome(r.content[e.content-1].Actions), true
		}
		return PushOutcome{}, false
	case "room":
		return roomRuleOutcome(e)
	}
	for i, rule := range serverPushRules[kind] {
		if kind == "override" && i == 1 && e.Muted { // the room's mute follows the master rule
			return PushOutcome{}, true
		}
		if r.settings.enabled(kind, rule) && pushRuleMatches[rule.ID](e) {
			return pushOutcome(r.settings.actions(kind, rule)), true
		}
	}
	return PushOutcome{}, false
}

// roomRuleOutcome is what the reader's room rule says of the event, if the room has one: all messages notifies, with the
// default sound unless the rule is quiet. A ring rings only whom its own rules reach (FR-009), whatever the room's rule.
func roomRuleOutcome(e PushEvent) (PushOutcome, bool) {
	if !e.AllMessages || e.Ring {
		return PushOutcome{}, e.MentionsOnly || e.AllMessages
	}
	if e.Quiet {
		return pushOutcome(roomNotify[:1]), true
	}
	return pushOutcome(roomNotify), true
}

// Count is n events like e counted under the rules: their notifications and highlights.
func (r PushRules) Count(e PushEvent, n int64) (notifications, highlights int64) {
	// An incoming ring or call invite counts once, without a highlight, whatever its m.mentions say: the user's ruling on
	// missed calls in the unread count (S03-REPIN-TRIAGE-RULINGS (5)). The master rule still silences it unless its actions
	// notify, as the push does; whom it rings stays with the ring rules.
	if e.Ring || e.CallInvite {
		master := serverPushRules["override"][0]
		if r.settings.enabled("override", master) && !pushOutcome(r.settings.actions("override", master)).Notify {
			return 0, 0
		}
		return n, 0
	}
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
