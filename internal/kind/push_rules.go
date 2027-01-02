package kind

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

//go:embed default_push_rules.json
var defaultPushRules []byte

// defaultRules is the server's default ruleset as Matrix clients read it, with __user__ and __localpart__ standing for
// the reader (#375), parsed once; defaultConditions is each default rule's conditions, compiled once.
var defaultRules, defaultConditions = func() (map[string][]PushRule, map[string]pushRule) {
	var rules struct{ Global map[string][]PushRule }
	if err := json.Unmarshal(defaultPushRules, &rules); err != nil {
		panic(err) // embedded at build time
	}
	conditions := map[string]pushRule{}
	for kind, list := range rules.Global {
		for _, rule := range list {
			compiled, err := compileConditions(rule)
			if err != nil {
				panic(err)
			}
			conditions[kind+"/"+rule.ID] = compiled
		}
	}
	return rules.Global, conditions
}()

// IsDefaultPushRule is whether the server has a default rule of that kind and id.
func IsDefaultPushRule(kind, id string) bool {
	_, found := defaultConditions[kind+"/"+id]
	return found
}

// PushRule is one Matrix push rule on the wire. Conditions stay as written, so a rule renders as it was declared.
type PushRule struct {
	ID         string          `json:"rule_id"`
	Default    bool            `json:"default"`
	Enabled    bool            `json:"enabled"`
	Actions    json.RawMessage `json:"actions"`
	Conditions json.RawMessage `json:"conditions,omitempty"`
	Pattern    string          `json:"pattern,omitempty"`
}

// PushSettings is a person's account push rules, never on the wire as stored: their keyword (content) rules in order and
// their changes to the default rules, keyed "<kind>/<rule_id>".
type PushSettings struct {
	Content []PushRule                 `json:"content,omitempty"`
	Enabled map[string]bool            `json:"enabled,omitempty"`
	Actions map[string]json.RawMessage `json:"actions,omitempty"`
}

// PushActions is what a rule's actions say, and whether the event is a mention (it names the reader or is an authorized
// room mention, whichever rule notifies, or a legacy body mention rule decided), which labels the event's push.
type PushActions struct {
	Notify, Highlight, Mention bool
	Sound                      string
}

var ErrPushActions = errors.New("invalid push rule actions")

// ParsePushActions reads a rule's actions: notify, dont_notify (or none) and the sound and highlight tweaks. Anything
// else is refused, so a stored rule always means what the decision reads.
func ParsePushActions(raw json.RawMessage) (PushActions, error) {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil || items == nil {
		return PushActions{}, ErrPushActions
	}
	var actions PushActions
	for _, item := range items {
		var name string
		if json.Unmarshal(item, &name) == nil && (name == "notify" || name == "dont_notify") {
			actions.Notify = actions.Notify || name == "notify"
		} else if !actions.tweak(item) {
			return PushActions{}, ErrPushActions
		}
	}
	return actions, nil
}

// tweak reads a sound or highlight tweak into the actions; false for anything else.
func (a *PushActions) tweak(item json.RawMessage) bool {
	var tweak struct {
		Tweak string          `json:"set_tweak"`
		Value json.RawMessage `json:"value"`
	}
	switch {
	case json.Unmarshal(item, &tweak) != nil:
		return false
	case tweak.Tweak == "sound":
		return json.Unmarshal(tweak.Value, &a.Sound) == nil && a.Sound != ""
	case tweak.Tweak == "highlight" && tweak.Value == nil:
		a.Highlight = true
		return true
	}
	return tweak.Tweak == "highlight" && json.Unmarshal(tweak.Value, &a.Highlight) == nil
}

// PushEvent is what the rules test of one event.
type PushEvent struct {
	Type        string // Matrix event type; a ring is org.matrix.msc4075.rtc.notification
	Notice      bool   // content.msgtype m.notice
	Edit        bool   // an m.replace relation
	Body        string // content.body
	HasMentions bool   // it carries m.mentions, which turns the legacy mention rules off
	MentionsMe  bool   // m.mentions.user_ids names the reader
	RoomMention bool   // m.mentions.room is true
	// SenderNotifies: the sender's power level reaches the room's notifications.room level.
	SenderNotifies bool
	OneToOne       bool // the room has two joined members (room_member_count == 2)
}

// AsksRoom is whether the event asks to notify the whole room, so its sender's permission is read: an m.mentions room
// mention, or @room in the body of an event without m.mentions (the legacy .m.rule.roomnotif).
func (e PushEvent) AsksRoom() bool {
	return e.RoomMention || !e.HasMentions && strings.Contains(strings.ToLower(e.Body), "@room")
}

// PushRoom is the reader's level of one room: muted, or the actions of their room rule.
type PushRoom struct {
	Muted bool
	Rule  json.RawMessage
}

// PushRules is a reader's enabled rules in Matrix order, the room rule going between content and underride.
type PushRules struct {
	head, tail  []pushRule
	master      *PushActions // the master rule's actions while it is enabled
	displayName *regexp.Regexp
}

type pushRule struct {
	conditions []pushCondition
	pattern    *regexp.Regexp // a content rule's, against the body
	actions    PushActions
	legacy     bool // a body mention rule, skipped when the event carries m.mentions
	mention    bool // a mention rule
}

type pushCondition struct {
	Kind, Key, Is string
	Pattern       *string
	Value         any
	glob          *regexp.Regexp
}

// mentionRules is the default mention rules, true for a legacy body rule.
var mentionRules = map[string]bool{".m.rule.is_user_mention": false, ".m.rule.is_room_mention": false,
	".m.rule.contains_display_name": true, ".m.rule.contains_user_name": true, ".m.rule.roomnotif": true}

// ordered is the person's global ruleset before the room rules go in: the defaults with their changes and the reader's
// user name, and their keywords before the default content rule. Rendering and the decision both start from it.
func (s PushSettings) ordered(localpart string) map[string][]PushRule {
	global := make(map[string][]PushRule, len(defaultRules))
	for kind, list := range defaultRules {
		global[kind] = make([]PushRule, len(list))
		for i, rule := range list {
			if enabled, changed := s.Enabled[kind+"/"+rule.ID]; changed {
				rule.Enabled = enabled
			}
			if actions, changed := s.Actions[kind+"/"+rule.ID]; changed {
				rule.Actions = actions
			}
			rule.Pattern = strings.ReplaceAll(rule.Pattern, "__localpart__", localpart)
			global[kind][i] = rule
		}
	}
	global["content"] = append(append([]PushRule{}, s.Content...), global["content"]...)
	return global
}

// Ruleset is the reader's rules as Matrix clients read them, the mute overrides right after the master rule.
func (s PushSettings) Ruleset(user, localpart string, mutes, rooms []PushRule) map[string][]PushRule {
	userID, _ := json.Marshal(user)
	global := s.ordered(localpart)
	for _, list := range global {
		for i := range list {
			list[i].Conditions = bytes.ReplaceAll(list[i].Conditions, []byte(`"__user__"`), userID)
		}
	}
	global["override"] = append(append(global["override"][:1:1], mutes...), global["override"][1:]...)
	global["room"] = append([]PushRule{}, rooms...)
	return global
}

// NewPushRules compiles a reader's enabled rules; only the keyword and user name patterns and the display name are
// compiled per reader. A rule whose stored actions or pattern do not parse matches nothing.
func NewPushRules(settings PushSettings, reader uuid.UUID, displayName string) PushRules {
	compiled := PushRules{}
	if displayName != "" {
		compiled.displayName = regexp.MustCompile(wordGlob(regexp.QuoteMeta(displayName)))
	}
	global := settings.ordered(reader.String())
	for _, kind := range []string{"override", "content", "underride"} {
		for _, rule := range global[kind] {
			c, found := defaultConditions[kind+"/"+rule.ID]
			actions, err := ParsePushActions(rule.Actions)
			if rule.Pattern != "" {
				c.pattern, err = regexp.Compile(wordGlob(globText(rule.Pattern)))
			}
			if !rule.Enabled || err != nil || !found && rule.Pattern == "" {
				continue
			}
			c.actions = actions
			if rule.ID == ".m.rule.master" {
				compiled.master = &c.actions
			}
			if kind == "underride" {
				compiled.tail = append(compiled.tail, c)
			} else {
				compiled.head = append(compiled.head, c)
			}
		}
	}
	return compiled
}

func compileConditions(rule PushRule) (pushRule, error) {
	c := pushRule{legacy: mentionRules[rule.ID]}
	_, c.mention = mentionRules[rule.ID]
	if len(rule.Conditions) == 0 {
		return c, nil
	}
	if err := json.Unmarshal(rule.Conditions, &c.conditions); err != nil {
		return c, err
	}
	for i, condition := range c.conditions {
		if condition.Pattern == nil {
			continue
		}
		text := "(?i)^" + globText(*condition.Pattern) + "$"
		if condition.Key == "content.body" {
			text = wordGlob(globText(*condition.Pattern))
		}
		var err error
		if c.conditions[i].glob, err = regexp.Compile(text); err != nil {
			return c, err
		}
	}
	return c, nil
}

// Outcome is what the reader's rules say of the event in the room. A mute stops it before any rule, and a ring rings
// only whom it names, or everyone on a room mention from a sender who may make one (contract §3.3); then the first
// enabled rule that matches decides. Highlight and sound count only with notify.
func (r PushRules) Outcome(event PushEvent, room PushRoom) PushActions {
	targeted := event.MentionsMe || event.RoomMention && event.SenderNotifies
	if room.Muted || event.Type == RingEventType && !targeted {
		return PushActions{}
	}
	actions, found := r.first(r.head, event)
	if !found {
		var err error
		if actions, err = ParsePushActions(room.Rule); err != nil { // the room rule goes before underride
			actions, _ = r.first(r.tail, event)
		}
	}
	if !actions.Notify {
		return PushActions{}
	}
	actions.Mention = actions.Mention || targeted // named in m.mentions or an authorized room mention, whichever rule notifies
	return actions
}

func (r PushRules) first(rules []pushRule, event PushEvent) (PushActions, bool) {
	for _, rule := range rules {
		if r.matches(rule, event) {
			actions := rule.actions
			actions.Mention = rule.mention
			return actions, true
		}
	}
	return PushActions{}, false
}

// CountsRing is whether an incoming ring counts in the room: once, whatever its m.mentions, unless the room is muted
// or an enabled master rule silences everything (S29-PUSH-RINGS-COUNT-AS-USER-RULED).
func (r PushRules) CountsRing(room PushRoom) bool {
	return !room.Muted && (r.master == nil || r.master.Notify)
}

func (r PushRules) matches(rule pushRule, event PushEvent) bool {
	if rule.legacy && event.HasMentions {
		return false
	}
	if rule.pattern != nil {
		return event.Type == "m.room.message" && rule.pattern.MatchString(event.Body)
	}
	for _, condition := range rule.conditions {
		if !r.holds(condition, event) {
			return false
		}
	}
	return true
}

func (r PushRules) holds(condition pushCondition, event PushEvent) bool {
	value, present := event.property(condition.Key)
	switch condition.Kind {
	case "event_match":
		text, isText := value.(string)
		return present && isText && condition.glob.MatchString(text)
	case "event_property_is":
		return present && value == condition.Value
	case "event_property_contains": // the only list a default rule reads: m.mentions.user_ids holding the reader
		return condition.Key == `content.m\.mentions.user_ids` && condition.Value == "__user__" && event.MentionsMe
	case "contains_display_name":
		return r.displayName != nil && event.Type == "m.room.message" && r.displayName.MatchString(event.Body)
	case "room_member_count":
		return condition.Is == "2" && event.OneToOne
	case "sender_notification_permission":
		return event.SenderNotifies
	}
	return false
}

// property is an event field a default rule's condition reads; false for a field the event lacks.
func (e PushEvent) property(key string) (any, bool) {
	switch key {
	case "type":
		return e.Type, true
	case "content.msgtype":
		if e.Notice {
			return "m.notice", true
		}
		return "m.text", e.Type == "m.room.message"
	case "content.body":
		return e.Body, e.Type == "m.room.message"
	case `content.m\.mentions.room`:
		return true, e.RoomMention
	case `content.m\.relates_to.rel_type`:
		return "m.replace", e.Edit
	}
	return nil, false
}

// globText is a Matrix glob as a regular expression: * any run, ? one character, everything else itself.
func globText(glob string) string {
	var text strings.Builder
	for _, r := range glob {
		switch r {
		case '*':
			text.WriteString(".*?")
		case '?':
			text.WriteString(".")
		default:
			text.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	return text.String()
}

// wordGlob matches the text as a whole word of the body, case-insensitively, as Synapse matches content.body. Its word
// characters are Unicode letters and digits, as Synapse's are: Go's \b and \W are ASCII, so "foo" would be a word of "éfoo".
// A wildcard does not cross a line break: Synapse's glob compiler (rust/src/push/utils.rs glob_to_regex) sets case
// insensitivity only, not dot-all.
func wordGlob(text string) string {
	return `(?i)(?:^|[^\pL\pN_])` + text + `(?:[^\pL\pN_]|$)`
}
