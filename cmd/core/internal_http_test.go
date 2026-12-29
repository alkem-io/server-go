package main

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestCoreServesSeparateH2CInternalListenerAndStopsBothServers(t *testing.T) {
	t.Parallel()
	public := &http.Server{Addr: "127.0.0.1:0", Handler: http.NotFoundHandler(), ReadHeaderTimeout: time.Second}
	internal := buildInternalServer("127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 || r.TLS != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	internal.ErrorLog = log.New(io.Discard, "", 0)
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	clientTransport := &http.Transport{Protocols: protocols}
	defer clientTransport.CloseIdleConnections()
	client := &http.Client{Transport: clientTransport, Timeout: time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	logCore, logs := observer.New(zap.InfoLevel)
	go func() { done <- serveCoreHTTP(ctx, public, internal, zap.New(logCore)) }()
	t.Cleanup(func() { cancel(); _ = public.Close(); _ = internal.Close() })
	publicAddress, internalAddress := boundCoreAddress(t, logs, "http server listening"), boundCoreAddress(t, logs, "internal h2c server listening")
	require.Eventually(t, func() bool {
		response, err := client.Get("http://" + internalAddress + "/internal/probe")
		if err != nil {
			return false
		}
		_ = response.Body.Close()
		return response.StatusCode == http.StatusNoContent && response.ProtoMajor == 2
	}, 5*time.Second, 10*time.Millisecond)
	response, err := http.Get("http://" + publicAddress + "/internal/documents/00000000-0000-0000-0000-000000000001/snapshot")
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusNotFound, response.StatusCode)
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("listeners did not shut down")
	}
	response, err = client.Get("http://" + internalAddress + "/internal/probe")
	if response != nil {
		require.NoError(t, response.Body.Close())
	}
	require.Error(t, err)
	response, err = http.Get("http://" + publicAddress + "/healthz")
	if response != nil {
		require.NoError(t, response.Body.Close())
	}
	require.Error(t, err)
}

// boundCoreAddress waits for serveCoreHTTP's line for one listener and returns the address it bound: given port 0, the
// kernel picks the port at the bind, so no other process can take it first.
func boundCoreAddress(t *testing.T, logs *observer.ObservedLogs, message string) string {
	t.Helper()
	require.Eventually(t, func() bool { return logs.FilterMessage(message).Len() == 1 }, 5*time.Second, 10*time.Millisecond)
	address, ok := logs.FilterMessage(message).All()[0].ContextMap()["address"].(string)
	require.True(t, ok, "%s names no address", message)
	return address
}

func unusedCoreAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	return address
}

func TestCoreBindFailureNeverLeavesTheOtherListenerOpen(t *testing.T) {
	// Serial: reserves a local port.
	for _, busySide := range []string{"public", "internal"} {
		t.Run(busySide, func(t *testing.T) {
			occupied, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer func() { require.NoError(t, occupied.Close()) }()
			publicAddress, internalAddress := unusedCoreAddress(t), unusedCoreAddress(t)
			releasedAddress := internalAddress
			if busySide == "public" {
				publicAddress = occupied.Addr().String()
			} else {
				internalAddress = occupied.Addr().String()
				releasedAddress = publicAddress
			}
			public := &http.Server{Addr: publicAddress, Handler: http.NotFoundHandler(), ReadHeaderTimeout: time.Second}
			internal := buildInternalServer(internalAddress, http.NotFoundHandler())
			require.ErrorContains(t, serveCoreHTTP(context.Background(), public, internal, zap.NewNop()), busySide+" listener")
			released, err := net.Listen("tcp", releasedAddress)
			require.NoError(t, err, "a failed bind must not leave the other listener serving")
			require.NoError(t, released.Close())
		})
	}
}

func TestCancelledCoreDoesNotOpenListeners(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	public := &http.Server{Addr: "invalid address", ReadHeaderTimeout: time.Second}
	internal := &http.Server{Addr: "also invalid", ReadHeaderTimeout: time.Second}
	require.ErrorIs(t, serveCoreHTTP(ctx, public, internal, zap.NewNop()), context.Canceled)
}
