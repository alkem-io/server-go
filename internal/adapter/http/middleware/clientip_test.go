package middleware

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
)

func proxies(maxHops int, cidrs ...string) *ClientIP {
	p := config.Proxy{MaxHops: maxHops}
	for _, cidr := range cidrs {
		p.TrustedCIDRs = append(p.TrustedCIDRs, netip.MustParsePrefix(cidr))
	}
	return NewClientIP(p)
}

func request(peer string, forwarded ...string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = peer
	for _, line := range forwarded {
		r.Header.Add("X-Forwarded-For", line)
	}
	return r
}

// The client address comes from the right of the forwarded chain and only when the TCP peer is a trusted proxy. The
// left-most entry is whatever the client wrote and is never read.
func TestClientIPDerivation(t *testing.T) {
	tests := []struct {
		name string
		c    *ClientIP
		r    *http.Request
		want string
	}{
		{"append: the proxy adds the real client behind a spoofed entry", proxies(1, "10.0.0.0/8"), request("10.0.0.1:443", "spoofed, 203.0.113.9"), "203.0.113.9"},
		{"append: a spoofed address-shaped entry is still left of the real one", proxies(1, "10.0.0.0/8"), request("10.0.0.1:443", "1.1.1.1, 203.0.113.9"), "203.0.113.9"},
		{"overwrite: the proxy replaces the header with the client", proxies(1, "10.0.0.0/8"), request("10.0.0.1:443", "203.0.113.9"), "203.0.113.9"},
		{"multi-hop: two trusted proxies, the client is the first untrusted from the right", proxies(3, "10.0.0.0/8", "172.16.0.0/12"), request("10.0.0.1:443", "198.51.100.5, 203.0.113.9, 172.16.0.4"), "203.0.113.9"},
		{"multi-hop: a spoofed entry left of the real client is not read", proxies(3, "10.0.0.0/8", "172.16.0.0/12"), request("10.0.0.1:443", "6.6.6.6, 203.0.113.9, 172.16.0.4"), "203.0.113.9"},
		{"untrusted peer: the header is ignored", proxies(1, "10.0.0.0/8"), request("198.51.100.7:5000", "203.0.113.9"), "198.51.100.7"},
		{"no trusted proxy configured: the header is ignored", NewClientIP(config.Proxy{}), request("10.0.0.1:443", "203.0.113.9"), "10.0.0.1"},
		{"every entry trusted: the peer is the client", proxies(3, "10.0.0.0/8"), request("10.0.0.1:443", "10.0.0.2, 10.0.0.3"), "10.0.0.1"},
		{"no forwarded header from a trusted peer: the peer", proxies(1, "10.0.0.0/8"), request("10.0.0.1:443"), "10.0.0.1"},
		{"malformed entry rejects the chain", proxies(2, "10.0.0.0/8"), request("10.0.0.1:443", "203.0.113.9, not-an-ip"), "10.0.0.1"},
		{"empty entry rejects the chain", proxies(3, "10.0.0.0/8"), request("10.0.0.1:443", "203.0.113.9,,10.0.0.2"), "10.0.0.1"},
		{"zoned address rejects the chain", proxies(2, "10.0.0.0/8"), request("10.0.0.1:443", "fe80::1%eth0"), "10.0.0.1"},
		{"a longer chain than the declared hops is not guessed at", proxies(2, "10.0.0.0/8"), request("10.0.0.1:443", "203.0.113.9, 10.0.0.2, 10.0.0.3"), "10.0.0.1"},
		{"the hop bound is inclusive: the client may be the last examined entry", proxies(2, "10.0.0.0/8"), request("10.0.0.1:443", "203.0.113.9, 10.0.0.2"), "203.0.113.9"},
		{"several header lines read as one chain, right to left", proxies(2, "10.0.0.0/8"), request("10.0.0.1:443", "6.6.6.6", "203.0.113.9, 10.0.0.2"), "203.0.113.9"},
		{"IPv6 client behind an IPv6 proxy", proxies(1, "fd00::/8"), request("[fd00::1]:443", "2001:db8::7"), "2001:db8::7"},
		{"an IPv4-mapped peer matches an IPv4 trusted network", proxies(1, "10.0.0.0/8"), request("[::ffff:10.0.0.1]:443", "203.0.113.9"), "203.0.113.9"},
		{"an IPv4-mapped forwarded client is unmapped", proxies(1, "10.0.0.0/8"), request("10.0.0.1:443", "::ffff:198.51.100.7"), "198.51.100.7"},
		{"an IPv4-mapped trusted proxy entry is skipped as the IPv4 proxy it is", proxies(2, "10.0.0.0/8"), request("10.0.0.1:443", "203.0.113.9, ::ffff:10.0.0.2"), "203.0.113.9"},
		{"an entry carrying a port is malformed and rejects the chain", proxies(2, "10.0.0.0/8"), request("10.0.0.1:443", "203.0.113.9:4000"), "10.0.0.1"},
		{"a bracketed IPv6 entry with a port is malformed and rejects the chain", proxies(2, "10.0.0.0/8"), request("10.0.0.1:443", "[2001:db8::7]:443"), "10.0.0.1"},
		{"a token that is not an address rejects the chain", proxies(2, "10.0.0.0/8"), request("10.0.0.1:443", "unknown"), "10.0.0.1"},
		{"a trusted proxy may vouch for a client of the other family (dual-stack ingress)", proxies(1, "10.0.0.0/8"), request("10.0.0.1:443", "2001:db8::7"), "2001:db8::7"},
		{"a zoned peer loses its zone: the zone belongs to the local interface, not to the client", NewClientIP(config.Proxy{}), request("[fe80::1%eth0]:443"), "fe80::1"},
		{"a zoned bare peer address loses its zone too", NewClientIP(config.Proxy{}), request("fe80::1%eth0"), "fe80::1"},
		{"a zoned peer is matched against the trusted networks without its zone", proxies(1, "fe80::/10"), request("[fe80::1%eth0]:443", "2001:db8::7"), "2001:db8::7"},
		{"a zoned peer that is not a trusted proxy keeps the header out and loses its zone", proxies(1, "10.0.0.0/8"), request("[fe80::1%eth0]:443", "2001:db8::7"), "fe80::1"},
		{"a zoned forwarded entry rejects the chain and the answer is the zone-less peer", proxies(2, "fe80::/10"), request("[fe80::1%eth0]:443", "fe80::2%eth0"), "fe80::1"},
		{"Forwarded and X-Real-IP are not consulted", proxies(1, "10.0.0.0/8"), func() *http.Request {
			r := request("10.0.0.1:443")
			r.Header.Set("Forwarded", "for=203.0.113.9")
			r.Header.Set("X-Real-IP", "203.0.113.9")
			return r
		}(), "10.0.0.1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.c.Resolve(tc.r)
			require.Equal(t, netip.MustParseAddr(tc.want), got)
			require.Empty(t, got.Zone(), "no consumer ever sees a zone")
		})
	}
}

func TestClientIPWithAnUnparsablePeerIsUnknown(t *testing.T) {
	got := proxies(1, "10.0.0.0/8").Resolve(request("pipe", "203.0.113.9"))
	require.False(t, got.IsValid(), "no peer address, no client address: consumers fail closed")
}

func TestClientIPMiddlewareKeepsTheAddressInContext(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	var seen netip.Addr
	handler := proxies(1, "10.0.0.0/8").Middleware(RequestID(zap.New(core), http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen = app.ClientIPFrom(r.Context())
	})))
	handler.ServeHTTP(httptest.NewRecorder(), request("10.0.0.1:443", "spoofed, 203.0.113.9"))

	require.Equal(t, netip.MustParseAddr("203.0.113.9"), seen)
	require.Equal(t, 1, logs.Len())
	require.Equal(t, "request completed", logs.All()[0].Message)
	require.NotContains(t, logs.All()[0].ContextMap(), "clientIP")
	require.NotContains(t, logs.All()[0].ContextMap(), "remoteAddr")
}
