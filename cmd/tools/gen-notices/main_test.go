package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The test binary is itself a Go binary with a recorded module list, testify among it.
func TestRunCopiesTheNoticesOfEveryModuleInTheBinary(t *testing.T) {
	binary, err := os.Executable()
	require.NoError(t, err)
	env, err := exec.CommandContext(t.Context(), "go", "env", "GOMODCACHE", "GOROOT").Output()
	require.NoError(t, err)
	dirs := strings.Fields(string(env))
	require.Len(t, dirs, 2)
	out := t.TempDir()

	require.NoError(t, run(binary, out, dirs[0], dirs[1], "../../.."))

	index, err := os.ReadFile(filepath.Join(out, "MODULES.txt"))
	require.NoError(t, err)
	require.Regexp(t, `(?m)^github\.com/stretchr/testify v\S+ LICENSE( |$)`, string(index))
	for _, file := range []string{"LICENSE", "go/LICENSE", "go/PATENTS", "github.com/stretchr/testify/LICENSE"} {
		copied, readErr := os.ReadFile(filepath.Join(out, file))
		require.NoError(t, readErr, file)
		require.NotEmpty(t, copied, file)
	}
	own, err := os.ReadFile("../../../LICENSE")
	require.NoError(t, err)
	shipped, err := os.ReadFile(filepath.Join(out, "LICENSE"))
	require.NoError(t, err)
	require.Equal(t, own, shipped)
}

func TestCopyNoticesKeepsNestedLicencesAndSkipsSourceAndTestData(t *testing.T) {
	module := t.TempDir()
	for _, file := range []string{"LICENSE.txt", "NOTICE", "internal/vendored/LICENSE", "types/license.go", "testdata/fixture/LICENSE", ".github/license.yml"} {
		require.NoError(t, os.MkdirAll(filepath.Join(module, filepath.Dir(file)), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(module, file), []byte(file), 0o600))
	}
	out := t.TempDir()

	copied, err := copyNotices(module, out)

	require.NoError(t, err)
	require.ElementsMatch(t, []string{"LICENSE.txt", "NOTICE", "internal/vendored/LICENSE"}, copied)
	require.NoFileExists(t, filepath.Join(out, "types/license.go"))
	require.NoFileExists(t, filepath.Join(out, "testdata/fixture/LICENSE"))
}

func TestCopyNoticesRefusesAModuleWithoutALicenceAtItsRoot(t *testing.T) {
	module := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(module, "sub"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(module, "NOTICE"), []byte("n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(module, "sub", "LICENSE"), []byte("l"), 0o600))

	_, err := copyNotices(module, t.TempDir())

	require.ErrorContains(t, err, "no licence file at the root")
}

func TestEscapeSpellsUpperCaseAsTheModuleCacheDoes(t *testing.T) {
	require.Equal(t, "github.com/!sher!clock!holmes/webpush-go", escape("github.com/SherClockHolmes/webpush-go"))
}
