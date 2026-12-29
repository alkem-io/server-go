package matrixclient

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
)

const pushRulesType = "m.push_rules"

//go:embed default_push_rules.json
var defaultPushRules []byte

// pushRuleID is the Matrix wire key for a default rule or room override.
type pushRuleID string

type pushRule struct {
	ID         pushRuleID        `json:"rule_id"`
	Default    bool              `json:"default"`
	Enabled    bool              `json:"enabled"`
	Actions    []any             `json:"actions"`
	Conditions *[]map[string]any `json:"conditions,omitempty"`
	Pattern    string            `json:"pattern,omitempty"`
}

type pushRulesContent struct {
	Global map[string][]pushRule `json:"global"`
}

func (m MatrixIDs) pushRules(actor uuid.UUID, muted, mentionsOnly []uuid.UUID) (pushRulesContent, error) {
	user, _ := json.Marshal(m.User(actor))
	localpart, _ := json.Marshal(actor.String())
	var rules pushRulesContent
	raw := bytes.ReplaceAll(defaultPushRules, []byte(`"__user__"`), user)
	raw = bytes.ReplaceAll(raw, []byte(`"__localpart__"`), localpart)
	if err := json.Unmarshal(raw, &rules); err != nil {
		return pushRulesContent{}, err
	}
	defaults := rules.Global["override"]
	overrides := make([]pushRule, 0, len(defaults)+len(muted))
	overrides = append(overrides, defaults[0]) // The master rule is first, before user overrides.
	// Sorted, so the rules are the same content whatever order the tags were read in.
	byID := func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }
	for _, room := range slices.SortedFunc(slices.Values(muted), byID) {
		id := m.Room(room)
		overrides = append(overrides, pushRule{ID: pushRuleID(id), Enabled: true, Actions: []any{},
			Conditions: &[]map[string]any{{"kind": "event_match", "key": "room_id", "pattern": id}}})
	}
	rules.Global["override"] = append(overrides, defaults[1:]...)
	rooms := make([]pushRule, 0, len(mentionsOnly))
	for _, room := range slices.SortedFunc(slices.Values(mentionsOnly), byID) {
		rooms = append(rooms, pushRule{ID: pushRuleID(m.Room(room)), Enabled: true, Actions: []any{}})
	}
	rules.Global["room"] = rooms
	return rules, nil
}

func (s *SyncRoutes) pushRuleRoutes(r chi.Router) {
	const base = "/v3/pushrules"
	const mute = base + "/global/override/{ruleId}"
	const mentions = base + "/global/room/{ruleId}"
	r.Get(base+"/", s.getPushRules)
	r.Put(mute, s.writeMuteRule)
	r.Delete(mute, s.writeMuteRule)
	r.Put(mentions, s.writeMentionsRule)
	r.Delete(mentions, s.writeMentionsRule)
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
	muted, mentionsOnly, err := s.RoomTags.ReadMatrixRoomLevels(ctx)
	if err != nil {
		WriteError(w, messageError(ctx, s.Logger, err))
		return
	}
	rules, err := s.IDs.pushRules(session.ActorID, muted, mentionsOnly)
	if err != nil {
		WriteError(w, messageError(ctx, s.Logger, err))
		return
	}
	WriteJSON(w, http.StatusOK, rules)
}

// unrecognizedRule is the answer to a rule body that has no stored form: nothing is stored silently.
var unrecognizedRule = &Error{Status: http.StatusMethodNotAllowed, Code: "M_UNRECOGNIZED", Message: "unrecognized request"}

func (s *SyncRoutes) writeMuteRule(w http.ResponseWriter, r *http.Request) {
	s.writeRoomRule(w, r, app.MatrixMutedTag, acceptMuteRule)
}

func (s *SyncRoutes) writeMentionsRule(w http.ResponseWriter, r *http.Request) {
	s.writeRoomRule(w, r, app.MatrixMentionsOnlyTag, acceptMentionsRule)
}

// writeRoomRule stores a per-room push rule as the reader's private room tag: PUT sets the tag when accept admits the
// body, DELETE clears it, both under the room READ verdict of a tag write.
func (s *SyncRoutes) writeRoomRule(w http.ResponseWriter, r *http.Request, tag string, accept func(raw []byte, roomID string) error) {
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
		if err == nil {
			err = accept(raw, id)
		}
		if err != nil {
			WriteError(w, err)
			return
		}
		value = &app.MatrixRoomTag{}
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

// acceptMentionsRule admits Element's per-room "Mentions and keywords only": the room rule with no notify action (#375).
// A room rule that notifies has no stored form.
func acceptMentionsRule(raw []byte, _ string) error {
	var rule struct {
		Actions []any `json:"actions"`
	}
	if _, err := app.DecodeStrictJSON(raw, &rule, "actions"); err != nil || rule.Actions == nil {
		return BadJSON("invalid push rule")
	}
	if !silent(rule.Actions) {
		return unrecognizedRule
	}
	return nil
}

// silent is a rule's actions that notify nothing: none, or the legacy dont_notify.
func silent(actions []any) bool {
	return len(actions) == 0 || len(actions) == 1 && actions[0] == "dont_notify"
}
