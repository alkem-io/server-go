package oidcruntime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	legacy "github.com/alkem-io/oidc-service"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/logging"
)

func Routes(cfg config.OIDCService, provider *app.OIDCProvider, logger *zap.Logger, audit io.Writer) (http.Handler, error) {
	return legacy.New(legacy.Options{
		HydraAdminURL: cfg.HydraAdminURL, KratosAdminURL: cfg.KratosAdminURL, KratosPublicURL: cfg.KratosPublicURL,
		KratosBrowserURL: cfg.KratosBrowserURL, LoginReturnURL: cfg.BrowserBaseURL + "/oidc/login", SessionCookie: cfg.SessionCookie,
		ReadinessTimeout: cfg.ReadinessTimeout, Maintenance: cfg.Maintenance, RetryAfter: cfg.RetryAfter,
		Logger: logger, Audit: audit,
		Resolve: func(ctx context.Context, raw string) (string, error) {
			id, err := uuid.Parse(raw)
			if err != nil {
				return "", err
			}
			actor, err := provider.Identity.Linked(ctx, id)
			switch {
			case errors.Is(err, domain.ErrNotFound):
				return "", nil
			case err != nil:
				return "", err
			default:
				return actor.String(), nil
			}
		},
		Login: func(ctx context.Context, challenge, cookie string) (legacy.Login, error) {
			prepared, err := provider.PrepareLogin(ctx, challenge, cookie)
			if err != nil {
				redirect, err := challengeFailure(err, cfg.PlatformBaseURL, logger)
				return legacy.Login{Redirect: redirect}, err
			}
			result := legacy.Login{Subject: prepared.Accept.Subject.String(), Redirect: prepared.Redirect,
				Skip: prepared.Skip, AMR: prepared.Accept.AMR, ACR: prepared.Accept.ACR}
			if prepared.Accept.Context != nil {
				result.AuthenticatedAt = prepared.Accept.Context.AuthenticatedAt
			}
			return result, nil
		},
		Consent: func(ctx context.Context, challenge string) (legacy.Consent, error) {
			prepared, err := provider.PrepareConsent(ctx, challenge)
			if err != nil {
				redirect, err := challengeFailure(err, cfg.PlatformBaseURL, logger)
				return legacy.Consent{Redirect: redirect}, err
			}
			return legacy.Consent{Subject: prepared.Subject.String(), Redirect: prepared.Redirect,
				Scope: prepared.Accept.GrantScope, Audience: prepared.Accept.GrantAudience,
				IDToken: prepared.Accept.Session.IDToken, AccessToken: prepared.Accept.Session.AccessToken,
				Accepted: func(ctx context.Context) error { return provider.PromoteAccepted(ctx, prepared.Device) }}, nil
		},
		TokenHook: tokenHook(provider, logger),
	})
}

func challengeFailure(err error, platformBase string, logger *zap.Logger) (string, error) {
	switch {
	case errors.Is(err, app.ErrChallengeGone):
		return platformBase + "/login?app_signin=failed", nil
	case errors.Is(err, domain.ErrNotFound):
		return "", legacy.NativeFailure(http.StatusBadRequest, "invalid_challenge")
	default:
		logger.Error("oidc challenge failed", zap.Error(err))
		return "", legacy.NativeFailure(http.StatusServiceUnavailable, "temporarily_unavailable")
	}
}

// tokenHook adapts Hydra v26's hook envelope to the existing native admission and refresh policy.
func tokenHook(provider *app.OIDCProvider, logger *zap.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in app.HydraHookRequest
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			hookJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request", "errorId": logging.ErrorID(w, "invalid_request")})
			return
		}
		out, err := provider.Hook(app.WithServiceCaller(r.Context()), &in)
		switch {
		case err == nil && out == nil:
			w.WriteHeader(http.StatusNoContent)
		case err == nil:
			hookJSON(w, http.StatusOK, struct {
				Session *app.HydraSessionIn `json:"session"`
			}{Session: out})
		case errors.Is(err, app.ErrTokenDenied):
			hookJSON(w, http.StatusForbidden, map[string]any{"error": "access_denied", "errorId": logging.ErrorID(w, "access_denied")})
		default:
			logger.Error("token hook failed", zap.Error(err))
			hookJSON(w, http.StatusInternalServerError, map[string]any{"error": "server_error", "errorId": logging.ErrorID(w, "server_error")})
		}
	}
}

func hookJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
