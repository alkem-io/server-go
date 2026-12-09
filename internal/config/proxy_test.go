package config

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProxyConfiguration(t *testing.T) {
	load := func(cidrs, hops string) (Proxy, error) {
		t.Setenv("TRUSTED_PROXY_CIDRS", cidrs)
		t.Setenv("TRUSTED_PROXY_MAX_HOPS", hops)
		return loadProxy(&Inputs{})
	}

	// no proxy configured: nothing is trusted, which is the fail-closed default
	p, err := load("", "")
	require.NoError(t, err)
	require.Empty(t, p.TrustedCIDRs)

	p, err = load("10.0.0.0/8, 192.0.2.10 ,fd00::/8", "2")
	require.NoError(t, err)
	require.Equal(t, []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("192.0.2.10/32"), netip.MustParsePrefix("fd00::/8")}, p.TrustedCIDRs)
	require.Equal(t, 2, p.MaxHops)

	for name, args := range map[string][2]string{
		"hops are required with trusted networks": {"10.0.0.0/8", ""},
		"zero hops":                            {"10.0.0.0/8", "0"},
		"negative hops":                        {"10.0.0.0/8", "-1"},
		"hops are not a number":                {"10.0.0.0/8", "two"},
		"hops without any trusted network":     {"", "2"},
		"not a CIDR":                           {"10.0.0.0/33", "1"},
		"not an address":                       {"proxy.example", "1"},
		"an IPv4 /0 trusts every IPv4 peer":    {"0.0.0.0/0", "1"},
		"an IPv6 /0 trusts every IPv6 peer":    {"::/0", "1"},
		"a /0 hidden behind another valid one": {"10.0.0.0/8, 0.0.0.0/0", "1"},
		"a mapped network that is all of IPv4": {"::ffff:0:0/96", "1"},
		"a mapped network under 96 bits":       {"::ffff:10.0.0.0/64", "1"},
		"a zoned bare address never matches":   {"fe80::1%eth0", "1"},
	} {
		_, err := load(args[0], args[1])
		require.Error(t, err, name)
	}
}

// A network is stored in the form the resolver compares: peers and forwarded entries are unmapped, so a mapped network is
// stored as the IPv4 network it is, and a mapped bare address as its IPv4 host.
func TestProxyNetworksAreStoredUnmapped(t *testing.T) {
	t.Setenv("TRUSTED_PROXY_MAX_HOPS", "1")
	t.Setenv("TRUSTED_PROXY_CIDRS", "::ffff:10.0.0.0/104, ::ffff:192.0.2.1, 10.1.2.3/8, fd00::5/8")
	p, err := loadProxy(&Inputs{})
	require.NoError(t, err)
	require.Equal(t, []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("192.0.2.1/32"),
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("fd00::/8"),
	}, p.TrustedCIDRs)
}
