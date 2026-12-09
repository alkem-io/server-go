package main

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func cliCheckerModule(t *testing.T, scopeDeclarations string) string {
	t.Helper()
	root := boundaryFixtureRoot(t, "", scopeDeclarations)
	writeBoundaryFile(t, root, "internal/adapter/postgres/store.go", "package postgres\ntype Store struct{}\n")
	writeBoundaryFile(t, root, "internal/adapter/postgres/read.go", "package postgres\n")
	return root
}

func TestCheckerCLIRejectsExportedCapabilities(t *testing.T) {
	for _, trial := range []struct{ name, declaration, diagnostic string }{
		{"undeclared API", `func Surprise(){}`, "scope.Surprise: undeclared exported capability"},
		{"raw pool", `func(s *Source)Escape()*pgxpool.Pool{return s.pool}`, "scope.Escape: exported raw database capability"},
		{"query factory", `func QueryEscape()*sqlc.Queries{return nil}`, "scope.QueryEscape: exported raw database capability"},
		{"returned binder", `func Bind()func(){return func(){}}`, "scope.Bind: exported raw database capability"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			root := cliCheckerModule(t, ";"+trial.declaration)
			status, stdout, stderr := checkerRun(t, root)
			require.Equal(t, 1, status, stderr)
			require.Empty(t, stdout, "a refused capability must not emit a success summary")
			require.Contains(t, stderr, trial.diagnostic)
			require.NotContains(t, stderr, "undefined:", "the module must compile before capability inspection")
		})
	}
}

func TestCheckerCLIRefusesBinderAndMetadataReaderEscapes(t *testing.T) {
	root := cliCheckerModule(t, ";func Bind(){};func(s *Source)Unbound()Unbound{return Unbound{}};func(Unbound)DownloadFile(){}")
	writeBoundaryFile(t, root, "internal/adapter/postgres/read.go", `package postgres
import "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
func(s *Store)Read(source *scope.Source){bind:=scope.Bind;bind();read:=source.Unbound().DownloadFile;read()}
`)
	status, stdout, stderr := checkerRun(t, root)
	require.Equal(t, 1, status, stderr)
	require.Empty(t, stdout)
	require.Contains(t, stderr, "raw transaction binding outside scope")
	require.Contains(t, stderr, "post-verdict metadata query outside file download")
	scopeSource := readBoundaryFile(t, root, "internal/adapter/postgres/scope/source.go")
	writeBoundaryFile(t, root, "internal/adapter/postgres/scope/source.go", strings.Replace(scopeSource, ";func Bind(){}", "", 1))
	writeBoundaryFile(t, root, "internal/adapter/postgres/read.go", "package postgres\n")
	writeBoundaryFile(t, root, "internal/adapter/postgres/file_download.go", `package postgres
import "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
func(s *Store)DownloadFile(source *scope.Source){source.Unbound().DownloadFile()}
`)
	status, stdout, stderr = checkerRun(t, root)
	require.Zero(t, status, stderr)
	require.Empty(t, stderr)
	require.Contains(t, stdout, "bound Store queries only")
}

func TestCheckerCLIRejectsNoncanonicalContextOrigins(t *testing.T) {
	for _, trial := range []struct{ name, source, diagnostic string }{
		{"inline context factory", `func Read(ctx context.Context){func(inner context.Context){_=func(own context.Context)context.Context{return own}(inner)}(ctx)}`, "context expression is not derived from the bound callback"},
		{"parenthesized request context assignment", `func Read(){handler:=func(_ http.ResponseWriter,r *http.Request){own:=(r.Context)();_=own};_=handler}`, "context assignment is not derived from the bound callback"},
		{"parenthesized request reassignment", `func Read(){handler:=func(_ http.ResponseWriter,r *http.Request){r=(r.WithContext)(r.Context())};_=handler}`, "request assignment is not derived from its own parameter"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			root := cliCheckerModule(t, "")
			writeBoundaryFile(t, root, "internal/app/read.go", "package app\nimport \"context\";import \"net/http\"\nvar _ context.Context;var _ *http.Request\n"+trial.source)
			status, stdout, stderr := checkerRun(t, root)
			require.Equal(t, 1, status, stderr)
			require.Empty(t, stdout)
			require.Contains(t, stderr, trial.diagnostic)
		})
	}
}

func TestCheckerCLIRejectsPackageLevelCacheLauncher(t *testing.T) {
	root := cliCheckerModule(t, "")
	writeBoundaryFile(t, root, "internal/app/launch.go", `package app
import "context"
import "golang.org/x/sync/singleflight"
var group singleflight.Group
var result=group.DoChan("key",func()(any,error){ctx:=context.Background();return ctx,nil})
`)
	status, stdout, stderr := checkerRun(t, root)
	require.Equal(t, 1, status, stderr)
	require.Empty(t, stdout)
	require.Contains(t, stderr, "fresh root context outside main: internal/app/launch.go")
	require.Contains(t, stderr, "context assignment is not derived from the bound callback")
}

func TestCheckerCLIClosedFindingPipeFails(t *testing.T) {
	root := cliCheckerModule(t, ";func Surprise(){}")
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	var stdout bytes.Buffer
	require.Equal(t, 1, run(root, nil, &stdout, writer))
	require.Empty(t, stdout.String(), "failed diagnostic delivery cannot produce a success summary")
}

func TestCheckerCLICompilerAndToolFailuresRefuse(t *testing.T) {
	t.Run("invalid Go input", func(t *testing.T) {
		root := cliCheckerModule(t, "")
		writeBoundaryFile(t, root, "internal/app/invalid.go", "package app\nvar Broken = MissingDeclaration\n")
		status, stdout, _ := checkerRun(t, root)
		require.Equal(t, 1, status, "a real type-checking failure cannot pass the checker")
		require.Empty(t, stdout)
	})
	t.Run("missing compiler dependency", func(t *testing.T) {
		root := cliCheckerModule(t, "")
		t.Setenv("PATH", t.TempDir())
		status, stdout, stderr := checkerRun(t, root)
		require.Equal(t, 1, status, stderr)
		require.Empty(t, stdout)
		require.Contains(t, stderr, "go")
	})
}
