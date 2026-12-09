package bootcatalog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func catalogFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.CopyFS(filepath.Join(root, spec), os.DirFS("testdata/input")))
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, output)), 0o750))
	return root
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- checked-in golden files and files created in t.TempDir.
	require.NoError(t, err)
	return data
}

func TestGenerateCatalog(t *testing.T) {
	root := catalogFixture(t)
	path := filepath.Join(root, output)
	want := readTestFile(t, "testdata/catalog.golden")

	require.NoError(t, Generate(root, false))
	require.Equal(t, string(want), string(readTestFile(t, path)))
	require.NoError(t, Generate(root, true))

	require.NoError(t, Generate(root, false))
	require.Equal(t, want, readTestFile(t, path))
}

func TestCheckCatalogDoesNotWrite(t *testing.T) {
	root := catalogFixture(t)
	path := filepath.Join(root, output)
	require.ErrorIs(t, Generate(root, true), os.ErrNotExist)
	_, err := os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)

	stale := []byte("package bootstrap\n")
	require.NoError(t, os.WriteFile(path, stale, 0o600))
	require.ErrorContains(t, Generate(root, true), "catalog.gen.go is stale")
	require.Equal(t, stale, readTestFile(t, path))
}

func TestGenerateRejectsInvalidCatalog(t *testing.T) {
	tests := []struct {
		name, file, old, replacement, message string
	}{
		{"users header", "users.tsv", "email\t", "name\t", "users.tsv: unexpected header"},
		{"truncated user", "users.tsv", "\t{}\ttest\n", "\t{}\n", "users.tsv:3: got 6 columns, want 7"},
		{"service flag", "users.tsv", "\tfalse\t", "\tsometimes\t", "service_profile"},
		{"platform roles", "users.tsv", "{users-admin,roles-admin}", "users-admin", "platform_roles: invalid array"},
		{"SDG order", "classification_value.tsv", "\t4\ttest", "\tfour\ttest", "sort_order"},
		{"missing plans", "license_plan.tsv", "", "", "no such file"},
		{"invalid pricing", "license_plan.tsv", `{"amount":250}`, `{"amount":}`, "invalid order, flags, assignment targets or pricing"},
		{"invalid quantity", "plan_entitlement.tsv", "\t25\t", "\tmany\t", "quantity"},
		{"unknown plan", "plan_entitlement.tsv", "SPACE_BASE\tseats", "MISSING\tseats", "refers to a plan absent"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := catalogFixture(t)
			path := filepath.Join(root, spec, tt.file)
			if tt.old == "" {
				require.NoError(t, os.Remove(path))
			} else {
				data := string(readTestFile(t, path))
				require.Contains(t, data, tt.old)
				changed := strings.Replace(data, tt.old, tt.replacement, 1)
				require.NoError(t, os.WriteFile(path, []byte(changed), 0o600)) // #nosec G703 -- fixture path is fixed beneath t.TempDir.
			}
			require.ErrorContains(t, Generate(root, false), tt.message)
			_, err := os.Stat(filepath.Join(root, output))
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}
