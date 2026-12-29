package testkit

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// StartFileServer starts the File binary's command with both listeners on port 0 and returns the public and the
// internal address it bound, from the port each "file server listening" line reports. The kernel picks each port at the
// bind, so no other process can take it first, as one could between a probe listener's close and the server's bind
// (#440). The server stops at cleanup; its output is logged when the test failed.
func StartFileServer(t *testing.T, command *exec.Cmd) (public, internal string) {
	t.Helper()
	command.Env = append(command.Env, "FILE_PORT=0", "FILE_INTERNAL_ADDRESS=127.0.0.1:0", "LOG_FORMAT=json", "LOG_LEVEL=info")
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	command.Stdout, command.Stderr = writer, writer
	require.NoError(t, command.Start())
	require.NoError(t, writer.Close()) // the child keeps its own copy, so the reader ends when the process does
	var output strings.Builder
	bound, done := make(chan map[string]int, 1), make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = reader.Close() }()
		ports := map[string]int{}
		sent := false
		lines := bufio.NewReader(reader)
		for {
			text, err := lines.ReadBytes('\n')
			output.Write(text)
			var line struct {
				Message, Listener string
				Port              int
			}
			if !sent && json.Unmarshal(text, &line) == nil && line.Message == "file server listening" {
				ports[line.Listener] = line.Port
			}
			if !sent && (len(ports) == 2 || err != nil) {
				bound <- ports
				sent = true
			}
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = command.Process.Signal(syscall.SIGTERM)
		_ = command.Wait()
		<-done
		if t.Failed() {
			t.Log(output.String())
		}
	})
	var ports map[string]int
	select {
	case ports = <-bound:
	case <-time.After(15 * time.Second):
		t.Fatal("the File server did not report its listeners")
	}
	require.NotZero(t, ports["public"], "public listener: %v (the File server exited before it listened?)", ports)
	require.NotZero(t, ports["internal"], "internal listener: %v", ports)
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(ports["public"])), net.JoinHostPort("127.0.0.1", strconv.Itoa(ports["internal"]))
}
