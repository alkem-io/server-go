package testkit

import (
	"io"
	"net"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// Forwarder is a loopback port the test binds before any settings name it. It stands for a service whose address another
// service's settings need before that service has bound its own port 0 (#440): until To names the service, it closes
// every connection, as a port nobody listens on would refuse it; then it relays each connection to the service.
type Forwarder struct {
	// Address is the forwarder's host:port.
	Address string
	target  atomic.Pointer[string]
}

// Forward binds a forwarder on 127.0.0.1 port 0; it stops at cleanup.
func Forward(t *testing.T) *Forwarder {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	f := &Forwarder{Address: listener.Addr().String()}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go f.relay(conn)
		}
	}()
	return f
}

// To relays the connections that arrive from now on to target, a host:port.
func (f *Forwarder) To(target string) { f.target.Store(&target) }

func (f *Forwarder) relay(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	target := f.target.Load()
	if target == nil {
		return
	}
	upstream, err := net.Dial("tcp", *target)
	if err != nil {
		return
	}
	defer func() { _ = upstream.Close() }()
	go func() {
		_, _ = io.Copy(upstream, conn)
		_ = upstream.(*net.TCPConn).CloseWrite()
	}()
	// The service's side ending ends the connection: closing both ends the copy above.
	_, _ = io.Copy(conn, upstream)
}
