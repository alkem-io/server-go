package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestChunksCoverEveryTestFile holds chunks.tsv to the package: every test file that declares a Test function is in
// exactly one chunk, and every tests row still names a file. CI selects and shards the package by this file, so a test
// file left out of it would not run.
func TestChunksCoverEveryTestFile(t *testing.T) {
	manifest, err := os.ReadFile("chunks.tsv")
	require.NoError(t, err)
	chunks := map[string][]string{}
	for number, line := range strings.Split(string(manifest), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		row := strings.Split(line, "\t")
		require.Len(t, row, 3, "chunks.tsv line %d", number+1)
		require.Contains(t, []string{"tests", "inputs", "services", "seconds"}, row[1], "chunks.tsv line %d", number+1)
		if row[1] != "tests" {
			continue
		}
		files, err := filepath.Glob(filepath.Join("..", "..", row[2]))
		require.NoError(t, err)
		require.NotEmpty(t, files, "chunks.tsv line %d names no file: %s", number+1, row[2])
		for _, file := range files {
			chunks[filepath.Base(file)] = append(chunks[filepath.Base(file)], row[0])
		}
	}
	// read through a file system rooted at the package, so no path built from a variable reaches os
	directory := os.DirFS(".")
	files, err := fs.Glob(directory, "*_test.go")
	require.NoError(t, err)
	declaresTest := regexp.MustCompile(`(?m)^func Test\w*\(\w+ \*testing\.T\)`)
	for _, file := range files {
		source, err := fs.ReadFile(directory, file)
		require.NoError(t, err)
		if declaresTest.Match(source) {
			require.Len(t, chunks[file], 1, "%s must be in exactly one chunk of chunks.tsv", file)
		}
	}
}
