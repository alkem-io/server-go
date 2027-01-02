package push

import (
	"net"
	"net/http"
	"time"

	"github.com/alkem-io/server-go/internal/adapter/publicnet"
)

// PublicClient is the client for an address a person chose, a Matrix push gateway or a Web Push endpoint (the user's
// consent under S15, 2026-12-29, #450): it dials public unicast addresses only, checked on the address actually dialled
// after DNS, takes no proxy (whose address would be the one dialled) and follows no redirect, which would carry the call
// past the check. A refused dial or redirect is a failed send.
func PublicClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: publicnet.Control}).DialContext
	return &http.Client{Transport: transport, CheckRedirect: publicnet.RefuseRedirect}
}
