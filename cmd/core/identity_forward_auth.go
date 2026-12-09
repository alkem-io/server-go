package main

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/config"
)

const (
	actorForwardAuthPath       = "/internal/forward-auth"
	applicationForwardAuthPath = "/internal/forward-auth/app"
	forwardedGraphQLPath       = "/internal/app/graphql"
)

func mountApplicationGateway(r chi.Router, cfg *config.Config, auth middleware.AuthConfig, graphql http.Handler, logger *zap.Logger) {
	boundary := entryCORS(cfg.Identity)
	gateway := r.With(middleware.NewClientIP(cfg.Proxy).Middleware, boundary)
	gateway.Method(http.MethodGet, actorForwardAuthPath, middleware.ForwardAuthActor(auth, logger))
	gateway.Method(http.MethodGet, applicationForwardAuthPath, middleware.ForwardAuth(auth, logger))
	gateway.Handle(forwardedGraphQLPath, middleware.ForwardedActor(graphql))
}
