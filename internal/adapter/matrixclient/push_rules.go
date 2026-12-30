package matrixclient

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
)

const pushRulesType = "m.push_rules"

type pushRulesContent struct {
	Global map[string][]kind.PushRule `json:"global"`
}

// pushRules is the reader's ruleset on the wire. The rooms are sorted, so the content is the same whatever order the
// tags were read in; the internal tags and settings never appear as such.
func (m MatrixIDs) pushRules(actor uuid.UUID, state app.ConversationSyncPage) (pushRulesContent, error) {
	global, err := state.PushSettings.Ruleset(m.User(actor), actor.String(), m.sortedRooms(state.MutedRooms),
		m.sortedRooms(state.MentionsOnlyRooms), m.sortedRooms(state.AllMessagesRooms), m.sortedRooms(state.QuietRooms))
	return pushRulesContent{Global: global}, err
}

func (m MatrixIDs) sortedRooms(rooms []uuid.UUID) []string {
	ids := make([]string, 0, len(rooms))
	for _, room := range slices.SortedFunc(slices.Values(rooms), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }) {
		ids = append(ids, m.Room(room))
	}
	return ids
}

func (s *SyncRoutes) pushRuleRoutes(r chi.Router) {
	const base = "/v3/pushrules"
	const rule = base + "/global/{kind}/{ruleId}"
	r.Get(base+"/", s.getPushRules)
	r.Get(base+"/global/", s.getPushRules)
	r.Get(rule, s.getPushRule)
	r.Get(rule+"/{attribute}", s.getPushRule)
	r.Put(base+"/global/override/{ruleId}", s.writeMuteRule)
	r.Delete(base+"/global/override/{ruleId}", s.writeMuteRule)
	r.Put(base+"/global/room/{ruleId}", s.writeMentionsRule)
	r.Delete(base+"/global/room/{ruleId}", s.writeMentionsRule)
	r.Put(base+"/global/content/{ruleId}", s.writeKeywordRule)
	r.Delete(base+"/global/content/{ruleId}", s.writeKeywordRule)
	r.Put(rule+"/{attribute}", s.changePushRule)
	unsupported := unrecognized(http.StatusMethodNotAllowed).ServeHTTP
	r.Put(base+"/*", unsupported)
	r.Delete(base+"/*", unsupported)
}

// readPushRules is the reader's global ruleset.
func (s *SyncRoutes) readPushRules(ctx context.Context, actor uuid.UUID) (map[string][]kind.PushRule, error) {
	state, err := s.RoomTags.ReadMatrixPushState(ctx)
	if err != nil {
		return nil, messageError(ctx, s.Logger, err)
	}
	rules, err := s.IDs.pushRules(actor, state)
	if err != nil {
		return nil, messageError(ctx, s.Logger, err)
	}
	return rules.Global, nil
}

func (s *SyncRoutes) getPushRules(w http.ResponseWriter, r *http.Request) {
	ctx, session, err := verifiedWriteContext(r.Context())
	if err == nil {
		var global map[string][]kind.PushRule
		if global, err = s.readPushRules(ctx, session.ActorID); err == nil {
			if strings.HasSuffix(r.URL.Path, "/global/") {
				WriteJSON(w, http.StatusOK, global)
			} else {
				WriteJSON(w, http.StatusOK, pushRulesContent{Global: global})
			}
			return
		}
	}
	WriteError(w, err)
}

// getPushRule answers one rule, or its enabled flag or actions.
func (s *SyncRoutes) getPushRule(w http.ResponseWriter, r *http.Request) {
	ctx, session, err := verifiedWriteContext(r.Context())
	if err != nil {
		WriteError(w, err)
		return
	}
	global, err := s.readPushRules(ctx, session.ActorID)
	if err != nil {
		WriteError(w, err)
		return
	}
	id := PathParam(r, "ruleId")
	i := slices.IndexFunc(global[PathParam(r, "kind")], func(rule kind.PushRule) bool { return rule.ID == id })
	if i < 0 {
		WriteError(w, NotFound("push rule not found"))
		return
	}
	rule := global[PathParam(r, "kind")][i]
	switch PathParam(r, "attribute") {
	case "":
		WriteJSON(w, http.StatusOK, rule)
	case "enabled":
		WriteJSON(w, http.StatusOK, map[string]bool{"enabled": rule.Enabled})
	case "actions":
		WriteJSON(w, http.StatusOK, map[string][]any{"actions": rule.Actions})
	default:
		WriteError(w, unrecognizedRule)
	}
}

// A person keeps at most 100 keyword rules, each pattern at most 255 characters (the user's consent under S15, 2026-12-30,
// #450). A PUT past either is refused as too large.
const keywordRules, keywordPatternChars = 100, 255

// writeKeywordRule keeps or removes the reader's keyword (content) rule (#375). Ids starting with "." are the server's.
func (s *SyncRoutes) writeKeywordRule(w http.ResponseWriter, r *http.Request) {
	ctx, _, err := verifiedWriteContext(r.Context())
	if err != nil {
		WriteError(w, err)
		return
	}
	id := PathParam(r, "ruleId")
	if id == "" || strings.HasPrefix(id, ".") {
		WriteError(w, InvalidParam("rule_id starting with . is reserved for server rules"))
		return
	}
	if strings.ContainsAny(id, `/\`) { // Matrix allows neither in a rule_id
		WriteError(w, InvalidParam("a rule_id holds no slash or backslash"))
		return
	}
	rule := kind.PushRule{ID: id, Enabled: true}
	if r.Method == http.MethodPut {
		raw, err := readSendBody(w, r, s.MaxRequestBytes)
		if err == nil {
			_, err = app.DecodeStrictJSON(raw, &rule, "pattern", "actions")
		}
		if err != nil || rule.Pattern == "" || !validActions(rule.Actions) {
			WriteError(w, BadJSON("a content rule takes a pattern and actions"))
			return
		}
		if utf8.RuneCountInString(rule.Pattern) > keywordPatternChars {
			WriteError(w, &Error{Status: http.StatusRequestEntityTooLarge, Code: "M_TOO_LARGE", Message: "a keyword pattern is at most 255 characters"})
			return
		}
	}
	before, after := r.URL.Query().Get("before"), r.URL.Query().Get("after")
	err = s.RoomTags.ChangeMatrixPushSettings(ctx, func(settings *kind.PushSettings) error {
		if r.Method == http.MethodDelete {
			return removeKeywordRule(settings, rule)
		}
		return putKeywordRule(settings, rule, before, after)
	})
	writePushRuleResult(ctx, w, s, err)
}

// putKeywordRule keeps the keyword rule in the order Matrix gives (#450): a new rule is the most important one unless
// before or after names the rule it goes next to (before wins when both do), and a changed rule keeps its place unless
// one of them moves it, and its enabled state always: a new rule is enabled. A new rule past the hundredth is refused, as
// is a before or after naming no keyword rule.
func putKeywordRule(settings *kind.PushSettings, rule kind.PushRule, before, after string) error {
	index := func(rules []kind.PushRule, id string) int {
		return slices.IndexFunc(rules, func(existing kind.PushRule) bool { return existing.ID == id })
	}
	i := index(settings.Content, rule.ID)
	if i >= 0 {
		rule.Enabled = settings.Content[i].Enabled
	}
	switch {
	case i < 0 && len(settings.Content) >= keywordRules:
		return &Error{Status: http.StatusRequestEntityTooLarge, Code: "M_TOO_LARGE", Message: "at most 100 keyword rules"}
	case i >= 0 && before == "" && after == "":
		settings.Content[i] = rule
		return nil
	}
	rules := slices.Clone(settings.Content)
	if i >= 0 {
		rules = slices.Delete(rules, i, i+1)
	}
	at := 0
	if anchor := cmp.Or(before, after); anchor != "" {
		if at = index(rules, anchor); at < 0 {
			return InvalidParam("before or after names no keyword rule of yours")
		}
		if before == "" {
			at++
		}
	}
	settings.Content = slices.Insert(rules, at, rule)
	return nil
}

func removeKeywordRule(settings *kind.PushSettings, rule kind.PushRule) error {
	i := slices.IndexFunc(settings.Content, func(existing kind.PushRule) bool { return existing.ID == rule.ID })
	if i < 0 {
		return domain.ErrNotFound
	}
	settings.Content = slices.Delete(settings.Content, i, i+1)
	return nil
}

// changePushRule sets a server rule's or a keyword rule's enabled flag or actions (#375). A muted room's override and a
// mentions-only room rule have no disabled form.
func (s *SyncRoutes) changePushRule(w http.ResponseWriter, r *http.Request) {
	ctx, _, err := verifiedWriteContext(r.Context())
	if err != nil {
		WriteError(w, err)
		return
	}
	ruleKind, id, attribute := PathParam(r, "kind"), PathParam(r, "ruleId"), PathParam(r, "attribute")
	raw, err := readSendBody(w, r, s.MaxRequestBytes)
	if err != nil {
		WriteError(w, err)
		return
	}
	if attribute != "enabled" && attribute != "actions" {
		WriteError(w, unrecognizedRule)
		return
	}
	body, err := decodeRuleAttribute(attribute, raw)
	if err != nil {
		WriteError(w, BadJSON("invalid "+attribute))
		return
	}
	_, server := kind.ServerPushRule(ruleKind, id)
	if !server && ruleKind != "content" {
		WriteError(w, unrecognizedRule)
		return
	}
	err = s.RoomTags.ChangeMatrixPushSettings(ctx, func(settings *kind.PushSettings) error {
		if server {
			key := ruleKind + "/" + id
			if body.Enabled != nil {
				settings.Enabled = setKey(settings.Enabled, key, *body.Enabled)
			} else {
				settings.Actions = setKey(settings.Actions, key, body.Actions)
			}
			return nil
		}
		i := slices.IndexFunc(settings.Content, func(rule kind.PushRule) bool { return rule.ID == id })
		switch {
		case i < 0:
			return domain.ErrNotFound
		case body.Enabled != nil:
			settings.Content[i].Enabled = *body.Enabled
		default:
			settings.Content[i].Actions = body.Actions
		}
		return nil
	})
	writePushRuleResult(ctx, w, s, err)
}

// ruleAttribute is a rule's enabled flag or actions, as PUT sets one.
type ruleAttribute struct {
	Enabled *bool `json:"enabled"`
	Actions []any `json:"actions"`
}

func decodeRuleAttribute(attribute string, raw []byte) (ruleAttribute, error) {
	var body ruleAttribute
	_, err := app.DecodeStrictJSON(raw, &body, attribute)
	if err == nil && (attribute == "enabled" && body.Enabled == nil || attribute == "actions" && !validActions(body.Actions)) {
		err = domain.ErrInvalid
	}
	return body, err
}

func setKey[V any](values map[string]V, key string, value V) map[string]V {
	if values == nil {
		values = map[string]V{}
	}
	values[key] = value
	return values
}

func writePushRuleResult(ctx context.Context, w http.ResponseWriter, s *SyncRoutes, err error) {
	switch {
	case err == nil:
		WriteJSON(w, http.StatusOK, struct{}{})
	case errors.Is(err, domain.ErrNotFound):
		WriteError(w, NotFound("push rule not found"))
	default:
		WriteError(w, messageError(ctx, s.Logger, err))
	}
}

// validActions is a rule's actions as the push rules define them: strings ("notify", the legacy "dont_notify" and
// "coalesce") and set_tweak objects.
func validActions(actions []any) bool {
	if actions == nil {
		return false
	}
	for _, action := range actions {
		switch action := action.(type) {
		case string:
		case map[string]any:
			if _, tweak := action["set_tweak"].(string); !tweak {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// unrecognizedRule is the answer to a rule body that has no stored form: nothing is stored silently.
var unrecognizedRule = &Error{Status: http.StatusMethodNotAllowed, Code: "M_UNRECOGNIZED", Message: "unrecognized request"}

func (s *SyncRoutes) writeMuteRule(w http.ResponseWriter, r *http.Request) {
	s.writeRoomRule(w, r, app.MatrixMutedTag, func(raw []byte, room string) (string, app.MatrixRoomTag, error) {
		return app.MatrixMutedTag, app.MatrixRoomTag{}, acceptMuteRule(raw, room)
	})
}

// writeMentionsRule keeps a room's one room rule: DELETE clears it in either form.
func (s *SyncRoutes) writeMentionsRule(w http.ResponseWriter, r *http.Request) {
	s.writeRoomRule(w, r, app.MatrixMentionsOnlyTag, acceptRoomRule)
}

// writeRoomRule stores a per-room push rule as the reader's private room tag: PUT sets the tag accept names for the
// body, DELETE clears tag, both under the room READ verdict of a tag write.
func (s *SyncRoutes) writeRoomRule(w http.ResponseWriter, r *http.Request, tag string, accept func(raw []byte, roomID string) (string, app.MatrixRoomTag, error)) {
	ctx, _, err := verifiedWriteContext(r.Context())
	if err != nil {
		WriteError(w, err)
		return
	}
	id := PathParam(r, "ruleId")
	if !strings.HasPrefix(id, "!") {
		WriteError(w, unrecognizedRule)
		return
	}
	room, err := s.IDs.ParseRoom(id)
	if err != nil {
		WriteError(w, InvalidParam("room ID"))
		return
	}
	var value *app.MatrixRoomTag
	if r.Method == http.MethodPut {
		raw, err := readSendBody(w, r, s.MaxRequestBytes)
		var accepted app.MatrixRoomTag
		if err == nil {
			tag, accepted, err = accept(raw, id)
		}
		if err != nil {
			WriteError(w, err)
			return
		}
		value = &accepted
	}
	if err := s.RoomTags.SetMatrixRoomTag(ctx, room, tag, value); err != nil {
		WriteError(w, messageError(ctx, s.Logger, err))
		return
	}
	WriteJSON(w, http.StatusOK, struct{}{})
}

// acceptMuteRule admits the mute: the override rule matching the room with no notify action.
func acceptMuteRule(raw []byte, room string) error {
	type condition struct {
		Kind, Key, Pattern string
	}
	var rule struct {
		Actions    []any       `json:"actions"`
		Conditions []condition `json:"conditions"`
	}
	if _, err := app.DecodeStrictJSON(raw, &rule, "actions", "conditions"); err != nil || rule.Actions == nil || rule.Conditions == nil {
		return BadJSON("invalid push rule")
	}
	roomMatch := condition{Kind: "event_match", Key: "room_id", Pattern: room}
	if len(rule.Conditions) != 1 || rule.Conditions[0] != roomMatch || !silent(rule.Actions) {
		return unrecognizedRule
	}
	return nil
}

// acceptRoomRule admits Element's per-room levels as their tag: "Mentions and keywords only", the room rule with no
// notify action (#375), and "All messages", the room rule that notifies, with the default sound or quiet (#450).
func acceptRoomRule(raw []byte, _ string) (string, app.MatrixRoomTag, error) {
	var rule struct {
		Actions []any `json:"actions"`
	}
	if _, err := app.DecodeStrictJSON(raw, &rule, "actions"); err != nil || rule.Actions == nil {
		return "", app.MatrixRoomTag{}, BadJSON("invalid push rule")
	}
	switch {
	case silent(rule.Actions):
		return app.MatrixMentionsOnlyTag, app.MatrixRoomTag{}, nil
	case len(rule.Actions) == 1 && rule.Actions[0] == "notify":
		return app.MatrixAllMessagesTag, app.MatrixRoomTag{Quiet: true}, nil
	case len(rule.Actions) == 2 && rule.Actions[0] == "notify" && defaultSound(rule.Actions[1]):
		return app.MatrixAllMessagesTag, app.MatrixRoomTag{}, nil
	}
	return "", app.MatrixRoomTag{}, unrecognizedRule
}

// defaultSound is whether an action is the tweak that plays the default sound.
func defaultSound(action any) bool {
	tweak, ok := action.(map[string]any)
	return ok && len(tweak) == 2 && tweak["set_tweak"] == "sound" && tweak["value"] == "default"
}

// silent is a rule's actions that notify nothing: none, or the legacy dont_notify.
func silent(actions []any) bool {
	return len(actions) == 0 || len(actions) == 1 && actions[0] == "dont_notify"
}
