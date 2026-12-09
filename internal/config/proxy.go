package config

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github.com/alkem-io/server-go/internal/logging"
)

// Proxy names the reverse proxies whose forwarded client address core believes. With no trusted proxy configured the
// forwarded headers are ignored entirely and the client is the TCP peer (fail closed).
type Proxy struct {
	// TrustedCIDRs are the networks of the proxies in front of core (TRUSTED_PROXY_CIDRS, comma-separated CIDRs or bare
	// addresses). A request is only believed when its TCP peer is inside one of them.
	TrustedCIDRs []netip.Prefix
	// MaxHops is the most trusted proxies that can sit between the client and core, the TCP peer included
	// (TRUSTED_PROXY_MAX_HOPS). It bounds how many forwarded entries are examined from the right; it is required whenever
	// trusted networks are configured and has no default.
	MaxHops int
}

func loadProxy(inputs *Inputs) (Proxy, error) {
	var p Proxy
	for _, part := range strings.Split(inputs.Get("TRUSTED_PROXY_CIDRS"), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		prefix, err := trustedPrefix(part)
		if err != nil {
			return Proxy{}, logging.Diagnostic("TRUSTED_PROXY_CIDRS contains an invalid proxy network").Annotate(fmt.Errorf("TRUSTED_PROXY_CIDRS: %q: %w", part, err))
		}
		p.TrustedCIDRs = append(p.TrustedCIDRs, prefix)
	}
	hops := inputs.Get("TRUSTED_PROXY_MAX_HOPS")
	if len(p.TrustedCIDRs) == 0 {
		if hops != "" {
			return Proxy{}, logging.Diagnostic("TRUSTED_PROXY_MAX_HOPS is set but TRUSTED_PROXY_CIDRS names no proxy")
		}
		return p, nil
	}
	n, err := strconv.Atoi(hops)
	if err != nil || n < 1 {
		return Proxy{}, logging.Diagnostic("TRUSTED_PROXY_MAX_HOPS is required with TRUSTED_PROXY_CIDRS: a positive number of proxies in front of core")
	}
	p.MaxHops = n
	return p, nil
}

// trustedPrefix parses one trusted network (a CIDR or a bare address) into the form the resolver compares against.
// Peers and forwarded entries are compared unmapped, so a mapped network is stored as the IPv4 network it is. A network
// that would trust a whole address family, or an address the comparison could never match, is refused at startup: it
// would make every peer a believed proxy (or no peer one) instead of failing closed.
func trustedPrefix(part string) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(part)
	if err != nil {
		addr, addrErr := netip.ParseAddr(part)
		if addrErr != nil {
			return netip.Prefix{}, logging.Diagnostic("neither a CIDR nor an address")
		}
		if addr.Zone() != "" {
			return netip.Prefix{}, logging.Diagnostic("a zoned address cannot name a proxy network")
		}
		addr = addr.Unmap()
		prefix = netip.PrefixFrom(addr, addr.BitLen())
	}
	if prefix.Addr().Is4In6() {
		if prefix.Bits() < 96 {
			return netip.Prefix{}, logging.Diagnostic("an IPv4-mapped network needs at least 96 prefix bits")
		}
		prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
	}
	// checked after unmapping: ::ffff:0:0/96 is the whole IPv4 family
	if prefix.Bits() == 0 {
		return netip.Prefix{}, logging.Diagnostic("a /0 network would trust every proxy of the family")
	}
	return prefix.Masked(), nil
}
