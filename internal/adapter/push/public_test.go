package push

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"

	webpush "github.com/SherClockHolmes/webpush-go"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
)

// A Matrix push gateway and a Web Push endpoint are addresses a person chose, so they are dialled only when public
// (the user's consent under S15, 2026-12-29, #450). The address actually dialled is checked, so a public name that
// resolves to a private address is refused too. A refused address is a failed send, never an unknown outcome.
func TestPublicClientDialsOnlyPublicAddresses(t *testing.T) {
	for _, address := range []string{"8.8.8.8:443", "[2001:4860:4860::8888]:443", "[::ffff:8.8.8.8]:443", "100.63.255.255:443",
		"100.128.0.0:443", "172.32.0.1:443"} {
		require.NoError(t, dialPublic("tcp", address, nil), address)
	}
	for _, address := range []string{"127.0.0.1:443", "[::1]:443", "10.1.2.3:443", "172.16.0.1:443", "192.168.1.1:443",
		"169.254.169.254:80", "[fe80::1]:443", "100.64.0.1:443", "100.127.255.255:443", "[fd00::1]:443", "0.0.0.0:443",
		"[::]:443", "224.0.0.1:443", "[ff02::1]:443", "[::ffff:127.0.0.1]:443", "[::ffff:10.0.0.1]:443",
		"[::ffff:169.254.169.254]:80", "[::ffff:100.64.0.1]:443"} {
		require.ErrorIs(t, dialPublic("tcp", address, nil), errNotPublic, address)
	}

	var reached atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	var lookups atomic.Int32
	previous := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: resolvingTo(t, netip.MustParseAddr("127.0.0.1"), &lookups)}
	t.Cleanup(func() { net.DefaultResolver = previous })

	public := PublicClient()
	require.Nil(t, public.Transport.(*http.Transport).Proxy, "a proxy would be the address dialled, so the client takes none")
	room, event := uuid.New(), uuid.New()
	message, err := json.Marshal(app.PushMessage{Room: &room, Event: &event, Counts: &app.MatrixPushCounts{Unread: 1}})
	require.NoError(t, err)
	gateway := MatrixGateway{Client: public, Matrix: matrixclient.MatrixIDs{Server: "alkemio.test"}}
	privateKey, publicKey, err := webpush.GenerateVAPIDKeys()
	require.NoError(t, err)
	receiver, err := ecdh.P256().GenerateKey(rand.Reader)
	require.NoError(t, err)
	keys, err := json.Marshal(app.WebPushKeys{Auth: base64.RawURLEncoding.EncodeToString(make([]byte, 16)),
		P256DH: base64.RawURLEncoding.EncodeToString(receiver.PublicKey().Bytes())})
	require.NoError(t, err)
	sender := WebPush{Client: public, Subscriber: "push@example.test", PublicKey: publicKey, PrivateKey: privateKey}
	for _, host := range []string{"127.0.0.1", "gateway.example.com"} {
		origin := "https://" + net.JoinHostPort(host, port)
		pusher, err := json.Marshal(app.MatrixPusher{AppID: "io.element.fixture", PushKey: "PUSHKEY", Kind: "http",
			Data: map[string]any{"url": origin + app.MatrixPushGatewayPath, "format": app.MatrixPushEventIDOnly}})
		require.NoError(t, err)
		err = gateway.Send(t.Context(), "", "", pusher, message)
		require.ErrorIs(t, err, errNotPublic, host)
		require.NotErrorIs(t, err, app.ErrNotificationSendUnknown, "a refused gateway is a failed send")
		err = sender.Send(t.Context(), origin+"/subscription", "", keys, json.RawMessage(`{"title":"t"}`))
		require.ErrorIs(t, err, errNotPublic, host)
		require.NotErrorIs(t, err, app.ErrNotificationSendUnknown, "a refused Web Push endpoint is a failed send")
	}
	require.NotZero(t, lookups.Load(), "the public name was resolved, and the address it gave was refused")
	require.Zero(t, reached.Load(), "no private address is dialled")
}

// resolvingTo is a DNS server answering every A query with the address, for the Go resolver's Dial.
func resolvingTo(t *testing.T, address netip.Addr, lookups *atomic.Int32) func(context.Context, string, string) (net.Conn, error) {
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		buffer := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFrom(buffer)
			if err != nil {
				return
			}
			var parser dnsmessage.Parser
			header, err := parser.Start(buffer[:n])
			if err != nil {
				continue
			}
			question, err := parser.Question()
			if err != nil {
				continue
			}
			lookups.Add(1)
			reply := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: header.ID, Response: true, Authoritative: true, RecursionAvailable: true})
			_ = reply.StartQuestions()
			_ = reply.Question(question)
			_ = reply.StartAnswers()
			if question.Type == dnsmessage.TypeA {
				_ = reply.AResource(dnsmessage.ResourceHeader{Name: question.Name, Class: dnsmessage.ClassINET, TTL: 60},
					dnsmessage.AResource{A: address.As4()})
			}
			if raw, err := reply.Finish(); err == nil {
				_, _ = conn.WriteTo(raw, from)
			}
		}
	}()
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "udp", conn.LocalAddr().String())
	}
}
