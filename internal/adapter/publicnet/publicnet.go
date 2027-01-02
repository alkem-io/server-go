package publicnet

import (
	"fmt"
	"net/http"
	"net/netip"
	"syscall"

	"github.com/alkem-io/server-go/internal/domain"
)

// ErrNotPublic is a dial refused because the address is not a public one.
var ErrNotPublic = fmt.Errorf("%w: address is not public", domain.ErrInvalid)

var carrierNAT = netip.MustParsePrefix("100.64.0.0/10")

// Control is the dialer hook for an address a person chose (an avatar URL, a Matrix push gateway, a Web Push endpoint).
// It sees the resolved peer before the dial, including when DNS returned a private address, and refuses all but public
// unicast. That leaves out loopback, private, link-local, carrier-grade NAT, unspecified, multicast, 0.0.0.0/8 and
// 240.0.0.0/4, and their IPv4-mapped forms.
func Control(_, address string, _ syscall.RawConn) error {
	endpoint, err := netip.ParseAddrPort(address)
	ip := endpoint.Addr().Unmap()
	nonPublic := ip.Is4() && (ip.As4()[0] == 0 || ip.As4()[0] >= 240 || carrierNAT.Contains(ip))
	if err != nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || nonPublic {
		return fmt.Errorf("%w: %s", ErrNotPublic, address)
	}
	return nil
}

// RefuseRedirect is the CheckRedirect of a client calling such an address. A redirect would carry the call past the
// address's checks, so the 3xx is the answer.
func RefuseRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
