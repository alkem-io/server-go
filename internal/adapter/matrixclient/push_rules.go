package matrixclient

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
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

// pushRules is the reader's ruleset as clients read it: each muted room an override after the master rule, each room
// rule as written, the rooms in a fixed order whatever order they were read in.
func (m MatrixIDs) pushRules(actor uuid.UUID, stored app.MatrixPushRules) pushRulesContent {
	var mutes, roomRules []kind.PushRule
	for _, room := range slices.SortedFunc(maps.Keys(stored.Rooms), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }) {
		id, level := m.Room(room), stored.Rooms[room]
		if level.Muted {
			conditions, _ := json.Marshal([]map[string]string{{"kind": "event_match", "key": "room_id", "pattern": id}})
			mutes = append(mutes, kind.PushRule{ID: id, Enabled: true, Actions: json.RawMessage(`[]`), Conditions: conditions})
		}
		if level.Rule != nil {
			roomRules = append(roomRules, kind.PushRule{ID: id, Enabled: true, Actions: level.Rule})
		}
	}
	return pushRulesContent{Global: stored.Settings.Ruleset(m.User(actor), actor.String(), mutes, roomRules)}
}

func (s *SyncRoutes) pushRuleRoutes(r chi.Router) {
	const base = "/v3/pushrules"
	r.Get(base+"/", s.getPushRules)
	r.Get(base+"/global/{kind}/{ruleId}", s.getPushRules)
	r.Get(base+"/global/{kind}/{ruleId}/{attribute}", s.getPushRules)
	r.Put(base+"/global/override/{ruleId}", s.writeRoomMuteRule)
	r.Delete(base+"/global/override/{ruleId}", s.writeRoomMuteRule)
	r.Put(base+"/global/room/{ruleId}", s.writeRoomRule)
	r.Delete(base+"/global/room/{ruleId}", s.writeRoomRule)
	r.Put(base+"/global/content/{ruleId}", s.writeKeywordRule)
	r.Delete(base+"/global/content/{ruleId}", s.writeKeywordRule)
	r.Put(base+"/global/{kind}/{ruleId}/{attribute}", s.changePushRule)
	unsupported := unrecognized(http.StatusMethodNotAllowed).ServeHTTP
	r.Put(base+"/*", unsupported)
	r.Delete(base+"/*", unsupported)
}

func (s *SyncRoutes) getPushRules(w http.ResponseWriter, r *http.Request) {
	ctx, session, err := verifiedWriteContext(r.Context())
	if err != nil {
		WriteError(w, err)
		return
	}
	stored, err := s.RoomTags.ReadMatrixPushRules(ctx)
	if err != nil {
		WriteError(w, messageError(ctx, s.Logger, err))
		return
	}
	rules := s.IDs.pushRules(session.ActorID, stored)
	id := PathParam(r, "ruleId")
	if id == "" {
		WriteJSON(w, http.StatusOK, rules)
		return
	}
	list := rules.Global[PathParam(r, "kind")]
	i := slices.IndexFunc(list, func(rule kind.PushRule) bool { return rule.ID == id })
	if i < 0 {
		WriteError(w, NotFound("push rule not found"))
		return
	}
	switch PathParam(r, "attribute") {
	case "":
		WriteJSON(w, http.StatusOK, list[i])
	case "enabled":
		WriteJSON(w, http.StatusOK, map[string]bool{"enabled": list[i].Enabled})
	case "actions":
		WriteJSON(w, http.StatusOK, map[string]json.RawMessage{"actions": list[i].Actions})
	default:
		WriteError(w, NotFound("push rule attribute not found"))
	}
}

// writeRoomMuteRule keeps a room's mute, the override rule Element writes: its room's condition and actions that do not
// notify, read by the one action parser. Any other override has no stored form.
func (s *SyncRoutes) writeRoomMuteRule(w http.ResponseWriter, r *http.Request) {
	s.writeRoomLevel(w, r, app.MatrixMutedTag, func(raw []byte, id string) (*app.MatrixRoomTag, *Error) {
		type condition struct {
			Kind, Key, Pattern string
		}
		var rule struct {
			Actions    json.RawMessage `json:"actions"`
			Conditions []condition     `json:"conditions"`
		}
		_, err := app.DecodeStrictJSON(raw, &rule, "actions", "conditions")
		var actions kind.PushActions
		if err == nil {
			actions, err = kind.ParsePushActions(rule.Actions)
		}
		if err != nil || rule.Conditions == nil {
			return nil, BadJSON("invalid push rule")
		}
		roomMatch := condition{Kind: "event_match", Key: "room_id", Pattern: id}
		if len(rule.Conditions) != 1 || rule.Conditions[0] != roomMatch || actions.Notify {
			return nil, &Error{Status: http.StatusMethodNotAllowed, Code: "M_UNRECOGNIZED", Message: "unrecognized request"} // no stored form
		}
		return &app.MatrixRoomTag{}, nil
	})
}

// writeRoomRule keeps a room's room rule with its actions as written (#375). Its body holds its actions only: a room rule
// that named conditions or a pattern would be refused rather than kept without them.
func (s *SyncRoutes) writeRoomRule(w http.ResponseWriter, r *http.Request) {
	s.writeRoomLevel(w, r, app.MatrixRoomRuleTag, func(raw []byte, _ string) (*app.MatrixRoomTag, *Error) {
		var rule struct {
			Actions json.RawMessage `json:"actions"`
		}
		_, err := app.DecodeStrictJSON(raw, &rule, "actions") // a room rule's condition is its room, and it has no pattern
		if err == nil {
			_, err = kind.ParsePushActions(rule.Actions)
		}
		if err != nil {
			return nil, BadJSON("invalid push rule")
		}
		return &app.MatrixRoomTag{Actions: rule.Actions}, nil
	})
}

// writeRoomLevel keeps or ends one level of the room a rule id names: PUT stores what accept reads of the body.
func (s *SyncRoutes) writeRoomLevel(w http.ResponseWriter, r *http.Request, tag string, accept func([]byte, string) (*app.MatrixRoomTag, *Error)) {
	ctx, _, err := verifiedWriteContext(r.Context())
	if err != nil {
		WriteError(w, err)
		return
	}
	id := PathParam(r, "ruleId")
	if !strings.HasPrefix(id, "!") {
		unrecognized(http.StatusMethodNotAllowed).ServeHTTP(w, r)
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
		if err != nil {
			WriteError(w, err)
			return
		}
		var refused *Error
		if value, refused = accept(raw, id); refused != nil {
			WriteError(w, refused)
			return
		}
	}
	writePushRuleResult(ctx, w, s, s.RoomTags.SetMatrixRoomTag(ctx, room, tag, value))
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
	if strings.HasPrefix(id, ".") || strings.ContainsAny(id, `/\`) {
		WriteError(w, InvalidParam("a rule_id of yours neither starts with . nor holds a slash"))
		return
	}
	rule := kind.PushRule{ID: id, Enabled: true}
	if r.Method == http.MethodPut {
		raw, err := readSendBody(w, r, s.MaxRequestBytes)
		if err == nil {
			_, err = app.DecodeStrictJSON(raw, &rule, "pattern", "actions")
		}
		if err == nil {
			_, err = kind.ParsePushActions(rule.Actions)
		}
		if err != nil || rule.Pattern == "" {
			WriteError(w, BadJSON("a content rule takes a pattern and actions"))
			return
		}
		if utf8.RuneCountInString(rule.Pattern) > keywordPatternChars {
			WriteError(w, &Error{Status: http.StatusRequestEntityTooLarge, Code: "M_TOO_LARGE", Message: "a keyword pattern is at most 255 characters"})
			return
		}
	}
	before, after := r.URL.Query().Get("before"), r.URL.Query().Get("after")
	writePushRuleResult(ctx, w, s, s.RoomTags.UpdateMatrixPushSettings(ctx, func(settings *kind.PushSettings) error {
		i := slices.IndexFunc(settings.Content, func(existing kind.PushRule) bool { return existing.ID == id })
		switch {
		case r.Method == http.MethodDelete && i < 0:
			return domain.ErrNotFound
		case r.Method == http.MethodDelete:
			settings.Content = slices.Delete(settings.Content, i, i+1)
			return nil
		}
		return putKeywordRule(settings, i, rule, before, after)
	}))
}

// putKeywordRule keeps the keyword rule in Matrix's order: a new rule comes first unless before or after names the rule
// it goes next to, and a changed rule keeps its place and its enabled state unless one of them moves it. A new rule past
// the hundredth is refused.
func putKeywordRule(settings *kind.PushSettings, i int, rule kind.PushRule, before, after string) error {
	if i >= 0 {
		rule.Enabled = settings.Content[i].Enabled
	}
	switch {
	case i < 0 && len(settings.Content) >= keywordRules:
		return &Error{Status: http.StatusRequestEntityTooLarge, Code: "M_TOO_LARGE", Message: "at most 100 keyword rules"}
	case i >= 0 && before == "" && after == "":
		settings.Content[i] = rule
		return nil
	case i >= 0:
		settings.Content = slices.Delete(settings.Content, i, i+1)
	}
	at := 0
	if anchor := cmp.Or(before, after); anchor != "" {
		if at = slices.IndexFunc(settings.Content, func(existing kind.PushRule) bool { return existing.ID == anchor }); at < 0 {
			return domain.ErrNotFound
		}
		if before == "" {
			at++
		}
	}
	settings.Content = slices.Insert(settings.Content, at, rule)
	return nil
}

// changePushRule sets a default rule's or a keyword rule's enabled flag or actions (#375).
func (s *SyncRoutes) changePushRule(w http.ResponseWriter, r *http.Request) {
	ctx, _, err := verifiedWriteContext(r.Context())
	if err != nil {
		WriteError(w, err)
		return
	}
	ruleKind, id, attribute := PathParam(r, "kind"), PathParam(r, "ruleId"), PathParam(r, "attribute")
	server := strings.HasPrefix(id, ".")
	if attribute != "enabled" && attribute != "actions" || !server && ruleKind != "content" {
		unrecognized(http.StatusMethodNotAllowed).ServeHTTP(w, r)
		return
	}
	body, err := readRuleAttribute(w, r, s.MaxRequestBytes, attribute)
	if err != nil {
		WriteError(w, err)
		return
	}
	if server && !kind.IsDefaultPushRule(ruleKind, id) {
		WriteError(w, NotFound("push rule not found"))
		return
	}
	writePushRuleResult(ctx, w, s, s.RoomTags.UpdateMatrixPushSettings(ctx, func(settings *kind.PushSettings) error {
		key := ruleKind + "/" + id
		i := slices.IndexFunc(settings.Content, func(rule kind.PushRule) bool { return rule.ID == id })
		switch {
		case server && body.Enabled != nil:
			settings.Enabled = setKey(settings.Enabled, key, *body.Enabled)
		case server:
			settings.Actions = setKey(settings.Actions, key, body.Actions)
		case i < 0:
			return domain.ErrNotFound
		case body.Enabled != nil:
			settings.Content[i].Enabled = *body.Enabled
		default:
			settings.Content[i].Actions = body.Actions
		}
		return nil
	}))
}

// ruleAttribute is a rule's enabled flag or its actions, as a PUT of that attribute sets it.
type ruleAttribute struct {
	Enabled *bool           `json:"enabled"`
	Actions json.RawMessage `json:"actions"`
}

func readRuleAttribute(w http.ResponseWriter, r *http.Request, maxBytes int64, attribute string) (ruleAttribute, error) {
	var body ruleAttribute
	raw, err := readSendBody(w, r, maxBytes)
	if err != nil {
		return body, err
	}
	_, err = app.DecodeStrictJSON(raw, &body, attribute)
	if err == nil && attribute == "actions" {
		_, err = kind.ParsePushActions(body.Actions)
	}
	if err != nil || attribute == "enabled" && body.Enabled == nil {
		return body, BadJSON("invalid " + attribute)
	}
	return body, nil
}

func setKey[V any](values map[string]V, key string, value V) map[string]V {
	if values == nil {
		values = map[string]V{}
	}
	values[key] = value
	return values
}

func writePushRuleResult(ctx context.Context, w http.ResponseWriter, s *SyncRoutes, err error) {
	var matrixErr *Error
	switch {
	case err == nil:
		WriteJSON(w, http.StatusOK, struct{}{})
	case errors.Is(err, domain.ErrNotFound):
		WriteError(w, NotFound("push rule not found"))
	case errors.As(err, &matrixErr):
		WriteError(w, matrixErr)
	default:
		WriteError(w, messageError(ctx, s.Logger, err))
	}
}
