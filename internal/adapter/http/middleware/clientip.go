package middleware

import (
	"net/http"
	"net/netip"
	"strings"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

// ClientIP derives the client address of a request. It is the only code that reads the peer address or X-Forwarded-For:
// every consumer (rate limiter, request log, audit) takes the result from the request context.
//
// With no trusted proxy configured the forwarded headers are ignored and the client is the TCP peer. With trusted proxies
// the forwarded chain is believed only when the TCP peer itself is trusted, and then only from the right: each proxy
// appends the address of its own peer, so entries a client wrote sit on the left and are never read. Forwarded and
// X-Real-IP are not consulted.
type ClientIP struct {
	trusted []netip.Prefix
	maxHops int
}

func NewClientIP(p config.Proxy) *ClientIP {
	return &ClientIP{trusted: p.TrustedCIDRs, maxHops: p.MaxHops}
}

// Resolve returns the client address, or the zero Addr when the peer address cannot be parsed (consumers treat that as
// unknown and fail closed).
func (c *ClientIP) Resolve(r *http.Request) netip.Addr {
	peer, ok := peerAddr(r.RemoteAddr)
	if !ok {
		return netip.Addr{}
	}
	if !c.trusts(peer) {
		return peer
	}
	var entries []string
	for _, line := range r.Header.Values("X-Forwarded-For") {
		entries = append(entries, strings.Split(line, ",")...)
	}
	examined := 0
	for i := len(entries) - 1; i >= 0; i-- {
		if examined == c.maxHops {
			return peer // a longer chain than the operator declared: refuse to guess
		}
		examined++
		addr, err := netip.ParseAddr(strings.TrimSpace(entries[i]))
		if err != nil || addr.Zone() != "" {
			return peer // a malformed entry rejects the whole chain
		}
		if addr = addr.Unmap(); !c.trusts(addr) {
			return addr
		}
	}
	return peer // every entry is a trusted proxy, or there is none
}

func (c *ClientIP) trusts(addr netip.Addr) bool {
	for _, prefix := range c.trusted {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// peerAddr parses the TCP peer. Unmap does not drop an IPv6 zone, and a zone is a property of the local interface, not of
// the client: it is removed here, the one source, so no consumer (limiter, log, audit) ever sees "fe80::1%eth0".
func peerAddr(remote string) (netip.Addr, bool) {
	if ap, err := netip.ParseAddrPort(remote); err == nil {
		return ap.Addr().Unmap().WithZone(""), true
	}
	if addr, err := netip.ParseAddr(remote); err == nil {
		return addr.Unmap().WithZone(""), true
	}
	return netip.Addr{}, false
}

// Middleware stores the derived address in the request context for everything below it.
func (c *ClientIP) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(app.WithClientIP(r.Context(), c.Resolve(r))))
	})
}
