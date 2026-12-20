package main

import (
	"bytes"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/logging"
)

// lockedBuffer is a log sink the test reads while the server still writes to it.
type lockedBuffer struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.String()
}

// A refused broker at startup is logged with the step that failed, not only the error's type.
func TestFileLogsTheNATSStepWhenTheBrokerRefuses(t *testing.T) {
	pool := testkitPool(t)
	port := fileContainerEnv(t, pool, t.TempDir(), t.TempDir())
	t.Setenv("WOPI_COLLABORA_URL", "http://127.0.0.1:1")
	t.Setenv("WOPI_BASE_URL", "https://editor.example.test")
	t.Setenv("WOPI_TOKEN_SECRET", "no-broker-fixture")
	t.Setenv("WOPI_PROOF_VALIDATION", "false")
	t.Setenv("NATS_URL", "nats://127.0.0.1:1")
	var output lockedBuffer
	serveFileTestContainerLogged(t, port, logging.New(&output, "file", logging.Settings{}))
	require.Eventually(t, func() bool {
		return strings.Contains(output.String(), `"errorMessage":"NATS connection`)
	}, 10*time.Second, 50*time.Millisecond, output.String())
}

// captureFileStartupOutput runs the file service's command and returns what it printed to standard output.
func captureFileStartupOutput(t *testing.T) string {
	t.Helper()
	output, err := os.CreateTemp(t.TempDir(), "file-stdout")
	require.NoError(t, err)
	original, standard := os.Stdout, log.Writer()
	os.Stdout = output
	t.Cleanup(func() {
		os.Stdout = original
		log.SetOutput(standard)
		require.NoError(t, output.Close())
	})
	require.Equal(t, 1, realMain(t.Context()))
	data, err := os.ReadFile(output.Name())
	require.NoError(t, err)
	return string(data)
}

// A startup failure is logged with its step name and a recognised cause, and never the connection values.
func TestFileStartupLogsTheDatabaseStepWithoutConnectionValues(t *testing.T) {
	pool := testkitPool(t)
	fileContainerEnv(t, pool, t.TempDir(), t.TempDir())
	t.Setenv("DATABASE_URL", "postgres://file:private-password@127.0.0.1:1/private-db")
	data := captureFileStartupOutput(t)
	require.Contains(t, data, `"message":"file server exited with error"`)
	require.Contains(t, data, `"errorMessage":"database: connection refused`)
	require.NotContains(t, data, "private-password")
	require.NotContains(t, data, "private-db")
}

// A bad setting and a bad storage target name themselves in the log, without any value.
func TestFileStartupNamesTheSettingAndTheStorageTargetThatStopIt(t *testing.T) {
	pool := testkitPool(t)
	fileContainerEnv(t, pool, t.TempDir(), t.TempDir())
	t.Run("a setting", func(t *testing.T) {
		t.Setenv("FILE_REPLICA_INTERVAL", "0s")
		require.Contains(t, captureFileStartupOutput(t),
			`"errorMessage":"file configuration: FILE_REPLICA_INTERVAL is required: a positive duration such as 10s"`)
	})
	t.Run("a storage target", func(t *testing.T) {
		_, err := pool.Exec(t.Context(), `INSERT INTO storage_target(name,kind,endpoint,priority) VALUES('aaa-broken','fs','relative/private-path',-1)`)
		require.NoError(t, err)
		data := captureFileStartupOutput(t)
		require.Contains(t, data, `"errorMessage":"storage target aaa-broken: storage target aaa-broken (fs) needs an absolute filesystem endpoint"`)
		require.NotContains(t, data, "private-path")
	})
}
