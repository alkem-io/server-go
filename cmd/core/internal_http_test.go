package main

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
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

func TestCoreBindFailureNeverLeavesTheOtherListenerOpen(t *testing.T) {
	// Serial: compares this process's listening sockets.
	// listening returns the inodes of the TCP sockets this process listens on: its descriptors name each socket's inode,
	// and the network's TCP table the listening ones (state 0A).
	listening := func() map[string]bool {
		t.Helper()
		descriptors, err := os.ReadDir("/proc/self/fd")
		require.NoError(t, err)
		own := map[string]bool{}
		for _, descriptor := range descriptors {
			target, err := os.Readlink("/proc/self/fd/" + descriptor.Name())
			if inode, ok := strings.CutPrefix(target, "socket:["); err == nil && ok {
				own[strings.TrimSuffix(inode, "]")] = true
			}
		}
		table, err := os.ReadFile("/proc/self/net/tcp")
		require.NoError(t, err)
		sockets := map[string]bool{}
		for _, line := range strings.Split(string(table), "\n") {
			if fields := strings.Fields(line); len(fields) > 9 && fields[3] == "0A" && own[fields[9]] {
				sockets[fields[9]] = true
			}
		}
		return sockets
	}
	for _, busySide := range []string{"public", "internal"} {
		t.Run(busySide, func(t *testing.T) {
			occupied, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer func() { require.NoError(t, occupied.Close()) }()
			// The other side binds port 0: a port probed and released first could be taken by another process (#440).
			publicAddress, internalAddress := "127.0.0.1:0", "127.0.0.1:0"
			if busySide == "public" {
				publicAddress = occupied.Addr().String()
			} else {
				internalAddress = occupied.Addr().String()
			}
			before := listening()
			public := &http.Server{Addr: publicAddress, Handler: http.NotFoundHandler(), ReadHeaderTimeout: time.Second}
			internal := buildInternalServer(internalAddress, http.NotFoundHandler())
			require.ErrorContains(t, serveCoreHTTP(context.Background(), public, internal, zap.NewNop()), busySide+" listener")
			for socket := range listening() {
				require.True(t, before[socket], "a failed bind must not leave the other listener serving")
			}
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
