package push

import (
	"net"
	"net/http"
	"time"

	"github.com/alkem-io/server-go/internal/adapter/publicnet"
)

// PublicClient is the client for the addresses a person chose, a Matrix push gateway and a Web Push endpoint. It dials
// public unicast addresses only, by the ranges publicnet.Control refuses (the user's consent under S15, 2026-12-29, #450).
// The check runs on the address actually dialled, after DNS, so a public name that resolves to a private address is
// refused too. A refused dial is a failed send. The client takes no proxy, because with one the dialled address would be
// the proxy's. Its dialer keeps http.DefaultTransport's settings.
func PublicClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: publicnet.Control}).DialContext
	return &http.Client{Transport: transport}
}
