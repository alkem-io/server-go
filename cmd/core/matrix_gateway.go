package main

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

const matrixForwardAuthPath = "/internal/forward-auth/matrix"

type matrixRuntime struct {
	search       *app.MessageSearch
	gateway      *matrixclient.Gateway
	routes, peek func(chi.Router)
	public       func(chi.Router)
}

func matrixDiscovery(cfg *config.Config, calling matrixclient.CallProtocol, ids matrixclient.MatrixIDs) func(chi.Router) {
	if cfg.Matrix.ServerName == "" {
		return nil
	}
	return func(r chi.Router) {
		r.Group(func(r chi.Router) {
			r.Use(matrixclient.BearerBoundary())
			r.Get("/.well-known/matrix/client", func(w http.ResponseWriter, _ *http.Request) {
				discovery := map[string]any{
					"m.homeserver":    map[string]string{"base_url": cfg.Matrix.PublicHomeserverURL},
					"io.element.e2ee": map[string]bool{"force_disable": true},
				}
				if calling.LiveKitServiceURL != "" {
					discovery["org.matrix.msc4143.rtc_foci"] = calling.LiveKitTransports()
				}
				matrixclient.WriteJSON(w, http.StatusOK, discovery)
			})
			matrixclient.PublicProtocolRoutes(r, true, calling.LiveKitServiceURL != "")
		})
		calling.PublicRoutes(r, ids)
	}
}

func (m *matrixRuntime) mountPublic(r chi.Router) {
	if m != nil {
		m.public(r)
		r.With(matrixclient.SessionInstanceBoundary).Delete("/api/auth/matrix/instance", m.gateway.ReleaseInstance)
	}
}

func (m *matrixRuntime) mount(r chi.Router, logger *zap.Logger) {
	r.Group(func(r chi.Router) {
		r.Use(m.gateway.Boundary)
		r.Method(http.MethodGet, matrixForwardAuthPath, m.forwardAuth(logger))
		preflight := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }
		r.Options("/_matrix/client/v1/media/*", preflight)
		r.Options("/_matrix/media/v3/upload", preflight)
		matrixclient.Mount(r, matrixclient.RouteGroup{
			Authenticate: func(next http.Handler) http.Handler {
				return middleware.ForwardedActor(m.gateway.Forwarded(next, false))
			},
			Routes: m.routes,
		}, matrixclient.RouteGroup{
			Authenticate: func(next http.Handler) http.Handler {
				return middleware.ForwardedActor(m.gateway.Forwarded(next, true))
			},
			Routes: m.peek,
		})
	})
}

func (m *matrixRuntime) forwardAuth(logger *zap.Logger) http.Handler {
	admit := m.gateway.Admit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := matrixclient.WriteGatewayIdentity(w, r); err != nil {
			matrixclient.WriteError(w, err)
			return
		}
		middleware.WriteForwardedActor(w, r, logger)
	}), true)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		u, err := url.ParseRequestURI(r.Header.Get("X-Forwarded-Uri"))
		if err != nil {
			matrixclient.WriteError(w, matrixclient.InvalidParam("invalid forwarded Matrix URI"))
			return
		}
		if strings.HasPrefix(u.Path, "/_matrix/client/v1/media/") || u.Path == "/_matrix/media/v3/upload" {
			query, err := url.ParseQuery(u.RawQuery)
			if err != nil || query.Has("access_token") {
				// Traefik can remove the Authorization header, but forwards the query verbatim to File.
				matrixclient.WriteError(w, matrixclient.InvalidParam("media credentials must use the Authorization header"))
				return
			}
		}
		r.URL.RawQuery = u.RawQuery
		admit.ServeHTTP(w, r)
	})
}
