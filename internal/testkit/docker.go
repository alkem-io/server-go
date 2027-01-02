package testkit

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/config"
)

var dockerHostnameMount = regexp.MustCompile(`/containers/([0-9a-f]{64})/hostname`)

func DockerPlacement(t *testing.T) []string {
	t.Helper()
	if config.IntegrationDockerHostNetwork() {
		return []string{"--network", "host"}
	}
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	require.NoError(t, err)
	match := dockerHostnameMount.FindSubmatch(mounts)
	if match == nil {
		_, err := os.Stat("/.dockerenv")
		require.ErrorIs(t, err, os.ErrNotExist, "container has no identifiable Docker job; refusing host networking")
		return []string{"--network", "host"}
	}
	job := string(match[1])
	output, err := exec.CommandContext(t.Context(), "docker", "inspect", "--format",
		"{{range $name, $_ := .NetworkSettings.Networks}}{{$name}}{{end}}", job).CombinedOutput() // #nosec G204 -- fixed inspection of the current Docker job.
	require.NoError(t, err, "job network: %s", output)
	require.NotEmpty(t, strings.TrimSpace(string(output)), "Docker job has no reported network")
	return []string{"--network", "container:" + job, "--pid", "container:" + job}
}

func StartDockerFixture(t *testing.T, name, directory, destination string, args ...string) {
	t.Helper()
	placement := DockerPlacement(t)
	create := make([]string, 0, 6+len(placement)+len(args))
	create = append(create, "create", "--rm", "--name", name, "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()))
	create = append(create, placement...)
	create = append(create, args...)
	output, err := exec.CommandContext(t.Context(), "docker", create...).CombinedOutput() // #nosec G204 -- pinned fixture image and caller's fixed arguments, without a shell.
	require.NoError(t, err, "fixture create: %s", output)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 90*time.Second)
		defer cancel()
		output, err := exec.CommandContext(ctx, "docker", "rm", "-fv", name).CombinedOutput() // #nosec G204 -- removes only the fixture created above.
		require.NoError(t, err, "fixture stop: %s", output)
	})
	output, err = exec.CommandContext(t.Context(), "docker", "cp", "-a", directory, name+":"+destination).CombinedOutput() // #nosec G204 -- private fixture directory copied with its UID/GID.
	require.NoError(t, err, "fixture configuration: %s", output)
	output, err = exec.CommandContext(t.Context(), "docker", "start", name).CombinedOutput() // #nosec G204 -- starts only the fixture created above.
	require.NoError(t, err, "fixture start: %s", output)
}

// FixtureLogMatch waits for the fixture's log to match pattern and returns the submatches. A fixture given port 0 names
// the port it bound in its log; reading it there leaves no window in which another process could take a probed port
// before the fixture binds it (#440).
func FixtureLogMatch(t *testing.T, name string, pattern *regexp.Regexp) []string {
	t.Helper()
	var match []string
	require.Eventually(t, func() bool {
		output, err := exec.CommandContext(t.Context(), "docker", "logs", name).CombinedOutput() // #nosec G204 -- reads only the named fixture's log.
		match = pattern.FindStringSubmatch(string(output))
		return err == nil && match != nil
	}, 30*time.Second, 100*time.Millisecond)
	return match
}
