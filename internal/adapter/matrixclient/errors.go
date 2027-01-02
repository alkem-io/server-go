package matrixclient

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/fileref"
	"github.com/alkem-io/server-go/internal/logging"
)

// Error is a Matrix error response: the CS API errcode envelope plus its status.
type Error struct {
	Status     int
	Code       string
	Message    string
	SoftLogout *bool         // M_UNKNOWN_TOKEN only
	RetryAfter time.Duration // Retry-After header and retry_after_ms
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func Forbidden(msg string) *Error {
	return &Error{Status: http.StatusForbidden, Code: "M_FORBIDDEN", Message: msg}
}
func NotFound(msg string) *Error {
	return &Error{Status: http.StatusNotFound, Code: "M_NOT_FOUND", Message: msg}
}
func InvalidParam(msg string) *Error {
	return &Error{Status: http.StatusBadRequest, Code: "M_INVALID_PARAM", Message: msg}
}
func BadJSON(msg string) *Error {
	return &Error{Status: http.StatusBadRequest, Code: "M_BAD_JSON", Message: msg}
}
func MissingToken() *Error {
	return &Error{Status: http.StatusUnauthorized, Code: "M_MISSING_TOKEN", Message: "missing access token"}
}

// UnknownToken is the 401 for an invalid or revoked token; soft=false is the hard logout the fence ends in.
func UnknownToken(soft bool) *Error {
	return &Error{Status: http.StatusUnauthorized, Code: "M_UNKNOWN_TOKEN", Message: "unknown access token", SoftLogout: &soft}
}

// Unavailable is a retryable service error with no data (provider outage, fence still pending).
func Unavailable(retryAfter time.Duration) *Error {
	return &Error{Status: http.StatusServiceUnavailable, Code: "M_UNKNOWN", Message: "temporarily unavailable", RetryAfter: retryAfter}
}

// refusal answers a caller refused a room on a read route: an anonymous peek gets 404 M_NOT_FOUND,
// existence hiding under the no-discovery rule; an authenticated caller keeps the given answer (Element keys its
// preview and join dialogs on 403).
func refusal(sess Session, authenticated *Error) *Error {
	if sess.ActorID == entity.AnonymousActorID {
		return NotFound("not found")
	}
	return authenticated
}

// WriteError answers err as a Matrix error. Domain errors map to their Matrix codes; anything else is an opaque
// 500, which the caller logs. Routes that must not disclose existence collapse not-found into forbidden first.
func WriteError(w http.ResponseWriter, err error) {
	var me *Error
	var reference *fileref.UnavailableReference
	var guidance *app.ValidationError
	switch {
	case errors.As(err, &me):
	case errors.As(err, &reference):
		me = InvalidParam(reference.Error())
	case errors.As(err, &guidance) && errors.Is(err, domain.ErrInvalid):
		me = InvalidParam(guidance.Message)
	case errors.Is(err, domain.ErrForbidden):
		me = Forbidden("forbidden")
	case errors.Is(err, domain.ErrNotFound):
		me = NotFound("not found")
	case errors.Is(err, domain.ErrInvalid):
		me = InvalidParam("invalid request")
	default:
		me = &Error{Status: http.StatusInternalServerError, Code: "M_UNKNOWN", Message: "internal error"}
	}
	body := map[string]any{"errcode": me.Code, "error": me.Message}
	if me.SoftLogout != nil {
		body["soft_logout"] = *me.SoftLogout
	}
	if me.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int((me.RetryAfter+time.Second-1)/time.Second)))
		body["retry_after_ms"] = me.RetryAfter.Milliseconds()
	}
	logging.ErrorID(w, me.Code)
	WriteJSON(w, me.Status, body)
}

func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the status is committed; a failed write is the client's disconnect
}
