package http

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/cmd/file/wopi-service/internal/domain/port"
)

// RecheckMiddleware asks core, for the actor the token was issued to, before each change the editor makes: a save needs
// UPDATE_CONTENT on the document and a rename UPDATE;
// one required call each, fail closed. Reads are not re-checked.
func RecheckMiddleware(auth port.AuthService, logger *zap.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			privilege := changePrivilege(r)
			if privilege == "" {
				next.ServeHTTP(w, r)
				return
			}
			token := TokenFromContext(r.Context())
			if token == nil || auth == nil {
				http.Error(w, `{"error":"not authorized"}`, http.StatusForbidden)
				return
			}
			result, err := auth.CheckPrivilege(r.Context(), token.ActorID, privilege, token.FileID)
			if err != nil {
				logger.Warn("change re-check unavailable", zap.String("documentId", token.FileID), zap.String("privilege", privilege), zap.Error(err))
				http.Error(w, `{"error":"authorization unavailable"}`, http.StatusServiceUnavailable)
				return
			}
			if !result.Allowed {
				http.Error(w, `{"error":"not authorized"}`, http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r.WithContext(port.WithSaver(r.Context(), token.ActorID)))
		})
	}
}

func changePrivilege(r *http.Request) string {
	switch {
	case r.Method != http.MethodPost:
		return ""
	case strings.HasSuffix(r.URL.Path, "/contents"):
		return "update-content"
	case r.Header.Get("X-WOPI-Override") == "RENAME_FILE":
		return "update"
	}
	return ""
}

const tokenEditorModeKey contextKey = "tokenEditorMode"

// TokenIssueAuth lets the imported issuer use the trusted listener's admitted editor mode. Public token requests
// continue through the imported authorization port.
type TokenIssueAuth struct {
	port.AuthService
}

func (a TokenIssueAuth) CheckPrivilege(ctx context.Context, actor, privilege, file string) (*port.AuthResult, error) {
	if editable, ok := ctx.Value(tokenEditorModeKey).(bool); ok {
		return &port.AuthResult{Allowed: privilege == "read" || privilege == "update-content" && editable}, nil
	}
	return a.AuthService.CheckPrivilege(ctx, actor, privilege, file)
}

// StatedActorMiddleware reads the admitted actor and editor mode on the trusted internal token route.
func StatedActorMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		var stated struct {
			Actor    uuid.UUID `json:"actor"`
			Editable *bool     `json:"editable"`
		}
		if err != nil || json.Unmarshal(raw, &stated) != nil || stated.Actor == uuid.Nil || stated.Editable == nil {
			http.Error(w, `{"error":"actor and editor mode are required"}`, http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		ctx := context.WithValue(r.Context(), actorIDKey, stated.Actor.String())
		next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, tokenEditorModeKey, *stated.Editable)))
	})
}
