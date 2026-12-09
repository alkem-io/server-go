// Package matrixclient is the inbound Matrix client-server adapter for native messaging: sync, timelines, send,
// hierarchy and profiles over the one native stream, for stock Element and client-web alike. It owns wire shapes,
// Matrix IDs, token envelopes and the error envelope; decisions live in internal/app.
package matrixclient

import (
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"
)

// RouteGroup is a set of Matrix client routes behind one authentication middleware: the strict bearer for sync and
// writes, the optional-anonymous variant for the read-only peek routes (cs-subset-design §2 signed-out parity).
type RouteGroup struct {
	Authenticate func(http.Handler) http.Handler
	Routes       func(chi.Router)
}

// Mount registers every group under /_matrix/client, each behind its own middleware; the composition root lists the
// groups explicitly, and no group leaks its middleware onto another or onto sibling pre-auth routes. The strict
// group's authentication also guards every request no route serves: missing or invalid credentials get the
// authentication error first, and an authenticated caller learns the request is unrecognized (cs-subset-design
// §4): 404 M_UNRECOGNIZED for an unknown endpoint, 405 M_UNRECOGNIZED for a known one called with another method.
func Mount(r chi.Router, strict RouteGroup, groups ...RouteGroup) {
	r.Route("/_matrix/client", func(r chi.Router) {
		for _, g := range append([]RouteGroup{strict}, groups...) {
			r.Group(func(r chi.Router) {
				r.Use(g.Authenticate)
				g.Routes(r)
			})
		}
		r.NotFound(strict.Authenticate(unrecognized(http.StatusNotFound)).ServeHTTP)
		r.MethodNotAllowed(strict.Authenticate(unrecognized(http.StatusMethodNotAllowed)).ServeHTTP)
	})
}

func unrecognized(status int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		WriteError(w, &Error{Status: status, Code: "M_UNRECOGNIZED", Message: "unrecognized request"})
	})
}

// PathParam is a decoded route parameter. Clients percent-encode IDs in paths (`!`, `:`, `@`, `$`), and the router
// yields the escaped segment whenever the request path carries escapes; an undecodable segment stays as sent and
// fails the strict codec.
func PathParam(r *http.Request, name string) string {
	v := chi.URLParam(r, name)
	if d, err := url.PathUnescape(v); err == nil {
		return d
	}
	return v
}
