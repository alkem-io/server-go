package publicnet_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/publicnet"
	"github.com/alkem-io/server-go/internal/domain"
)

// An address a person chose is dialled only when public: loopback, private, link-local (the cloud metadata address
// included), carrier-grade NAT, unique-local, unspecified, multicast, 0.0.0.0/8 and 240.0.0.0/4 are refused, and so are
// their IPv4-mapped forms. A redirect is never followed.
func TestControlDialsOnlyPublicAddresses(t *testing.T) {
	for _, address := range []string{"93.184.216.34:443", "8.8.8.8:443", "[2606:4700::1111]:443", "[2001:4860:4860::8888]:443",
		"[::ffff:8.8.8.8]:443", "100.63.255.255:443", "100.128.0.0:443", "172.32.0.1:443"} {
		require.NoError(t, publicnet.Control("tcp", address, nil), address)
	}
	for _, address := range []string{"not-an-address", "0.1.2.3:443", "127.0.0.1:443", "[::1]:443", "10.1.2.3:443",
		"172.16.0.1:443", "192.168.1.1:443", "169.254.169.254:80", "[fe80::1]:443", "100.64.0.1:443", "100.127.255.255:443",
		"[fc00::1]:443", "[fd00::1]:443", "0.0.0.0:443", "[::]:443", "224.0.0.1:443", "[ff02::1]:443", "240.0.0.1:443",
		"255.255.255.255:443", "[::ffff:127.0.0.1]:443", "[::ffff:10.0.0.1]:443", "[::ffff:169.254.169.254]:80",
		"[::ffff:100.64.0.1]:443"} {
		err := publicnet.Control("tcp", address, nil)
		require.ErrorIs(t, err, publicnet.ErrNotPublic, address)
		require.ErrorIs(t, err, domain.ErrInvalid, address)
	}
	require.ErrorIs(t, publicnet.RefuseRedirect(nil, nil), http.ErrUseLastResponse)
}
