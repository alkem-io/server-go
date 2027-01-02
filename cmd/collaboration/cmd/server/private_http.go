package main

import (
	"net/http"
)

// newPrivateHTTPServer serves the in-cluster private routes. It sets no read,
// write, idle or header limits of its own: each request is bounded by its
// caller, whose cancellation reaches the handler's context over h2c.
func newPrivateHTTPServer(addr string, handler http.Handler) *http.Server {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Server{ //nolint:gosec // G112: in-cluster listener, never publicly routed; callers bound each request.
		Protocols: protocols,
		Addr:      addr,
		Handler:   handler,
	}
}
