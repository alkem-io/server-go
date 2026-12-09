package http

import (
	"encoding/json"
	"errors"
	"io"
	stdhttp "net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

const OfferExchangeRoute = "/api/auth/offers/exchange"

func OfferExchangeHandler(s *app.OfferService, cfg middleware.AuthConfig, logger *zap.Logger) stdhttp.Handler {
	resolver := middleware.NewSessionResolver(cfg)
	return stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		w.Header().Set("Cache-Control", "no-store")
		media, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
		if !strings.EqualFold(strings.TrimSpace(media), "application/json") {
			writeError(w, stdhttp.StatusUnsupportedMediaType, "invalid_content_type")
			return
		}
		body := json.NewDecoder(stdhttp.MaxBytesReader(w, r.Body, 2048))
		body.DisallowUnknownFields()
		var input struct {
			Token      string    `json:"token"`
			Whiteboard uuid.UUID `json:"whiteboard"`
		}
		if err := body.Decode(&input); err != nil || body.Decode(new(any)) != io.EOF {
			writeError(w, stdhttp.StatusBadRequest, "invalid_offer")
			return
		}
		resolution := resolver.Resolve(r.Context(), r)
		if resolution.State == app.SessionUnavailable {
			w.Header().Set("Retry-After", middleware.SessionRetryAfter)
			writeError(w, stdhttp.StatusServiceUnavailable, "session_unavailable")
			return
		}
		if resolution.State == app.SessionSecondFactorRequired {
			writeError(w, stdhttp.StatusForbidden, "second_factor_required")
			return
		}
		if resolution.State == app.SessionInvalid || (resolution.State == app.SessionAbsent && len(r.CookiesNamed(cfg.Session.CookieName)) != 0) {
			stdhttp.SetCookie(w, cfg.Session.ClearSessionCookie())
			writeError(w, stdhttp.StatusUnauthorized, "session_ended")
			return
		}

		actor := app.ActorContext{Anonymous: true}
		if resolution.State == app.SessionValid {
			actor = resolution.Actor
		}
		received, err := s.Exchange(app.WithActor(r.Context(), actor), input.Token, input.Whiteboard)
		switch {
		case errors.Is(err, domain.ErrInvalid):
			writeError(w, stdhttp.StatusBadRequest, "invalid_offer")
		case errors.Is(err, domain.ErrNotFound), errors.Is(err, domain.ErrForbidden), errors.Is(err, domain.ErrConflict):
			writeError(w, stdhttp.StatusNotFound, "offer_unavailable")
		case err != nil:
			logger.Warn("offer exchange failed", zap.Error(err))
			writeError(w, stdhttp.StatusServiceUnavailable, "exchange_unavailable")
		default:
			if received.NewSession != "" {
				maxAge := int(min(cfg.Session.GuestIdleTTL, cfg.Session.GuestAbsoluteTTL) / time.Second)
				stdhttp.SetCookie(w, cfg.Session.SessionCookie(middleware.SignSession(received.NewSession, cfg.Session.Key), maxAge))
			} else if resolution.Renewal != nil {
				resolver.ApplyRenewal(w, *resolution.Renewal)
			}
			writeJSON(w, stdhttp.StatusOK, struct {
				Actor  uuid.UUID `json:"actorId"`
				Target uuid.UUID `json:"targetId"`
			}{received.Actor, received.Target})
		}
	})
}
