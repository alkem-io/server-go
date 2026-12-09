package matrixclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
)

const (
	directAccountDataType = "m.direct"
	recentEmojiAlias      = "io.element.recent_emoji"
	deviceSettingsPrefix  = "org.matrix.msc3890.local_notification_settings."
)

type MatrixPreferences interface {
	ReadMatrixPreferences(context.Context) (map[string]json.RawMessage, error)
	SetMatrixPreference(context.Context, string, json.RawMessage) error
}

type preferenceBinding struct {
	name string
	wire string
}

var preferenceBindings = [...]preferenceBinding{
	{"breadcrumbs", "im.vector.setting.breadcrumbs"},
	{"web_settings", "im.vector.web.settings"},
	{"chat_presence", "io.alkemio.chat.presence"},
	{"recent_emoji", "m.recent_emoji"},
	{"device_notifications", deviceSettingsPrefix},
}

func (binding preferenceBinding) wireType(device string) string {
	if binding.wire == deviceSettingsPrefix {
		return binding.wire + device
	}
	return binding.wire
}

func preferenceName(typ, device string) string {
	if typ == recentEmojiAlias {
		return "recent_emoji"
	}
	for _, binding := range preferenceBindings {
		if typ == binding.wireType(device) {
			return binding.name
		}
	}
	return ""
}

func verifiedAccountOwner(r *http.Request, ids MatrixIDs) (context.Context, Session, error) {
	ctx, session, err := verifiedWriteContext(r.Context())
	if err != nil {
		return nil, Session{}, err
	}
	actor, err := ids.ParseUser(PathParam(r, "userId"))
	if err != nil || actor != session.ActorID {
		return nil, Session{}, Forbidden("account owner differs from authenticated actor")
	}
	return ctx, session, nil
}

func (h *StateHandler) ownerContext(r *http.Request) (context.Context, Session, error) {
	return verifiedAccountOwner(r, h.IDs)
}

func (h *StateHandler) putAccountData(w http.ResponseWriter, r *http.Request) {
	putAccountData(w, r, h.IDs, h.MaxRequestBytes, h.Preferences, h.Logger)
}

func putAccountData(w http.ResponseWriter, r *http.Request, ids MatrixIDs, maxBytes int64, preferences MatrixPreferences, logger *zap.Logger) {
	ctx, session, err := verifiedAccountOwner(r, ids)
	if err != nil {
		WriteError(w, err)
		return
	}
	typ := PathParam(r, "type")
	if typ == "m.fully_read" {
		WriteError(w, InvalidParam("fully read markers require read_markers"))
		return
	}
	name := preferenceName(typ, session.DeviceID)
	if PathParam(r, "roomId") != "" || (typ != directAccountDataType && (name == "" || preferences == nil)) {
		WriteError(w, NotFound("unknown account data type"))
		return
	}
	body, err := readSendBody(w, r, maxBytes)
	if err != nil {
		WriteError(w, err)
		return
	}
	if typ == directAccountDataType {
		if err := directAccountDataObject(body); err != nil {
			WriteError(w, err)
			return
		}
		// A client can save an outdated copy. The authoritative map comes from projected conversations.
	} else {
		value, err := preferenceValue(typ, body)
		if err != nil {
			WriteError(w, BadJSON("invalid account data"))
			return
		}
		if err := preferences.SetMatrixPreference(ctx, name, value); err != nil {
			WriteError(w, messageError(ctx, logger, err))
			return
		}
	}
	WriteJSON(w, http.StatusOK, struct{}{})
}

type recentEmoji struct {
	Emoji json.RawMessage `json:"emoji"`
	Total json.RawMessage `json:"total"`
}

func preferenceValue(typ string, body []byte) (json.RawMessage, error) {
	if typ == recentEmojiAlias {
		var tuples struct {
			RecentEmoji [][]json.RawMessage `json:"recent_emoji"`
		}
		if _, err := app.DecodeStrictJSON(body, &tuples, "recent_emoji"); err != nil {
			return nil, err
		}
		if tuples.RecentEmoji == nil {
			return nil, errors.New("recent_emoji list required")
		}
		values := make([]recentEmoji, 0, len(tuples.RecentEmoji))
		for _, tuple := range tuples.RecentEmoji {
			if len(tuple) != 2 {
				return nil, errors.New("emoji and count required")
			}
			values = append(values, recentEmoji{Emoji: tuple[0], Total: tuple[1]})
		}
		return json.Marshal(map[string][]recentEmoji{"recent_emoji": values})
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return nil, errors.New("account data object required")
	}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	_, err := app.DecodeStrictJSON(body, &fields, keys...)
	return body, err
}

func recentEmojiTupleContent(content json.RawMessage) (json.RawMessage, error) {
	var canonical struct {
		RecentEmoji []recentEmoji `json:"recent_emoji"`
	}
	if err := json.Unmarshal(content, &canonical); err != nil {
		return nil, err
	}
	if canonical.RecentEmoji == nil {
		return nil, errors.New("recent_emoji list required")
	}
	tuples := make([][2]json.RawMessage, 0, len(canonical.RecentEmoji))
	for _, item := range canonical.RecentEmoji {
		tuples = append(tuples, [2]json.RawMessage{item.Emoji, item.Total})
	}
	return json.Marshal(map[string][][2]json.RawMessage{"recent_emoji": tuples})
}

func directAccountDataObject(body []byte) error {
	var direct map[string][]*string
	if err := json.Unmarshal(body, &direct); err != nil || direct == nil {
		return BadJSON("m.direct must map users to room lists")
	}
	keys := make([]string, 0, len(direct))
	for key, rooms := range direct {
		keys = append(keys, key)
		if rooms == nil {
			return BadJSON("m.direct must map users to room lists")
		}
		for _, room := range rooms {
			if room == nil {
				return BadJSON("m.direct must map users to room lists")
			}
		}
	}
	if _, err := app.DecodeStrictJSON(body, &direct, keys...); err != nil {
		return BadJSON("invalid m.direct account data")
	}
	return nil
}
