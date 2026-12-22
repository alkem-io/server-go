package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// The file container serves with the broker unreachable; its access-change consumer keeps trying in the background.
func TestFileServesWhileTheBrokerIsUnreachable(t *testing.T) {
	pool := testkitPool(t)
	port := fileContainerEnv(t, pool, t.TempDir(), t.TempDir())
	t.Setenv("WOPI_COLLABORA_URL", "http://127.0.0.1:1")
	t.Setenv("WOPI_BASE_URL", "https://editor.example.test")
	t.Setenv("WOPI_TOKEN_SECRET", "no-broker-fixture")
	t.Setenv("WOPI_PROOF_VALIDATION", "false")
	t.Setenv("NATS_URL", "nats://127.0.0.1:1")
	core, logs := observer.New(zap.WarnLevel)
	serveFileTestContainerLogged(t, port, zap.New(core))
	require.Eventually(t, func() bool {
		return len(logs.FilterMessage("WOPI access change consumer unavailable, retrying").All()) > 0
	}, 10*time.Second, 50*time.Millisecond)
}
