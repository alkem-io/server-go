package matrixclient

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"net/http"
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

func (ids MatrixIDs) pushRules(actor uuid.UUID, muted []uuid.UUID) (pushRulesContent, error) {
	user, _ := json.Marshal(ids.User(actor))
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
	for _, room := range muted {
		id := ids.Room(room)
		overrides = append(overrides, pushRule{ID: pushRuleID(id), Enabled: true, Actions: []any{},
			Conditions: &[]map[string]any{{"kind": "event_match", "key": "room_id", "pattern": id}}})
	}
	rules.Global["override"] = append(overrides, defaults[1:]...)
	return rules, nil
}

func (s *SyncRoutes) pushRuleRoutes(r chi.Router) {
	const base = "/v3/pushrules"
	const mute = base + "/global/override/{ruleId}"
	r.Get(base+"/", s.getPushRules)
	r.Put(mute, s.writeRoomMuteRule)
	r.Delete(mute, s.writeRoomMuteRule)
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
	muted, err := s.RoomTags.ReadMatrixMutedRooms(ctx)
	if err != nil {
		WriteError(w, messageError(ctx, s.Logger, err))
		return
	}
	rules, err := s.IDs.pushRules(session.ActorID, muted)
	if err != nil {
		WriteError(w, messageError(ctx, s.Logger, err))
		return
	}
	WriteJSON(w, http.StatusOK, rules)
}

func (s *SyncRoutes) writeRoomMuteRule(w http.ResponseWriter, r *http.Request) {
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
	var tag *app.MatrixRoomTag
	if r.Method == http.MethodPut {
		raw, err := readSendBody(w, r, s.MaxRequestBytes)
		if err != nil {
			WriteError(w, err)
			return
		}
		var rule struct {
			Actions    []any `json:"actions"`
			Conditions []struct {
				Kind, Key, Pattern string
			} `json:"conditions"`
		}
		if _, err := app.DecodeStrictJSON(raw, &rule, "actions", "conditions"); err != nil || rule.Actions == nil || rule.Conditions == nil {
			WriteError(w, BadJSON("invalid push rule"))
			return
		}
		if len(rule.Conditions) != 1 || rule.Conditions[0].Kind != "event_match" || rule.Conditions[0].Key != "room_id" ||
			rule.Conditions[0].Pattern != id || len(rule.Actions) > 1 ||
			(len(rule.Actions) == 1 && rule.Actions[0] != "dont_notify") {
			unrecognized(http.StatusMethodNotAllowed).ServeHTTP(w, r)
			return
		}
		tag = &app.MatrixRoomTag{}
	}
	if err := s.RoomTags.SetMatrixRoomTag(ctx, room, app.MatrixMutedTag, tag); err != nil {
		WriteError(w, messageError(ctx, s.Logger, err))
		return
	}
	WriteJSON(w, http.StatusOK, struct{}{})
}
