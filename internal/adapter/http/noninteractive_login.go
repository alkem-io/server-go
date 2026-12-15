package http

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/devtoken"
)

// NonInteractiveLogin serves the legacy development password-to-bearer endpoint.
func NonInteractiveLogin(cfg config.NonInteractive,
	login func(context.Context, string, string) (uuid.UUID, int, error),
	linked func(context.Context, uuid.UUID) (uuid.UUID, error), logger *zap.Logger) http.Handler {
	key := devtoken.DecodeEncodedKey(cfg.SigningKey)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Email, Password string }
		w.Header().Set("Cache-Control", "no-store")
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
		if err != nil || json.Unmarshal(body, &input) != nil || input.Email == "" || input.Password == "" {
			nonInteractiveError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		sum := sha256.Sum256([]byte(strings.ToLower(input.Email)))
		audit := logger.With(zap.String("email_hash", hex.EncodeToString(sum[:8])), zap.Bool("non_interactive_login", true))
		id, status, err := login(r.Context(), input.Email, input.Password)
		if status != http.StatusOK || err != nil || id == uuid.Nil {
			nonInteractiveProviderError(w, status, audit)
			return
		}
		actor, err := linked(r.Context(), id)
		if err != nil || actor == uuid.Nil {
			audit.Info("non_interactive_login.actor_id_missing")
			nonInteractiveError(w, http.StatusUnprocessableEntity, "actor_id_missing")
			return
		}
		now := time.Now()
		exp := now.Add(time.Duration(cfg.TokenTTLS) * time.Second)
		token, err := devtoken.MintForIdentity(actor, id, key, now, exp)
		if err != nil {
			nonInteractiveError(w, http.StatusInternalServerError, "internal")
			return
		}
		audit.Info("non_interactive_login.token_minted", zap.Stringer("sub", id), zap.Stringer("alkemio_actor_id", actor))
		writeJSON(w, http.StatusCreated, map[string]any{"api_token": token, "expires_at": exp.Unix(), "token_type": "Bearer"})
	})
}

func nonInteractiveProviderError(w http.ResponseWriter, status int, audit *zap.Logger) {
	switch {
	case status == http.StatusTooManyRequests:
		audit.Info("non_interactive_login.rate_limited")
		nonInteractiveError(w, status, "rate_limited")
	case status >= http.StatusBadRequest && status < http.StatusInternalServerError:
		audit.Info("non_interactive_login.credentials_rejected")
		nonInteractiveError(w, http.StatusUnauthorized, "invalid_credentials")
	default:
		audit.Info("non_interactive_login.kratos_unreachable")
		nonInteractiveError(w, http.StatusServiceUnavailable, "kratos_unavailable")
	}
}

func nonInteractiveError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{
		"statusCode": status,
		"message":    message,
		"timestamp":  time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
	})
}
