package push

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// errNotPublic is a dial refused because the address a person chose is a private or internal one.
var errNotPublic = errors.New("address is not public")

// carrierNAT is the shared address space of carrier-grade NAT (RFC 6598), which netip counts as neither private nor
// loopback.
var carrierNAT = netip.MustParsePrefix("100.64.0.0/10")

// PublicClient is the client for the addresses a person chose, a Matrix push gateway and a Web Push endpoint. It dials
// public addresses only, as Synapse's outbound IP blacklist does (the user's consent under S15, 2026-12-29, #450). The
// check runs on the address actually dialled, after DNS, so a public name that resolves to a private address is refused
// too. A refused dial is a failed send. The client takes no proxy, because with one the dialled address would be the
// proxy's. Its dialer keeps http.DefaultTransport's settings.
func PublicClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: dialPublic}).DialContext
	return &http.Client{Transport: transport}
}

// dialPublic refuses loopback, private (RFC 1918, fc00::/7), link-local, carrier-grade NAT, unspecified and multicast
// addresses, and their IPv4-mapped forms.
func dialPublic(_, address string, _ syscall.RawConn) error {
	dialled, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	ip := dialled.Addr().Unmap()
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast() || carrierNAT.Contains(ip) {
		return fmt.Errorf("%w: %s", errNotPublic, ip)
	}
	return nil
}
