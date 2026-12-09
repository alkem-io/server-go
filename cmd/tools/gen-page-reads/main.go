package main

import (
	"bytes"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"text/template"
)

func main() {
	if err := generate(); err != nil {
		log.Fatal(err)
	}
}

func generate() error {
	const adapter = "internal/adapter/postgres"
	sources := os.DirFS(filepath.Join(adapter, "page_queries"))
	texts, err := template.ParseFS(sources, "*.sql.in", "*.sql.tmpl")
	if err != nil {
		return err
	}
	entries, err := fs.Glob(sources, "*.sql.in")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		var query bytes.Buffer
		if err := texts.ExecuteTemplate(&query, entry, nil); err != nil {
			return err
		}
		output := filepath.Join(adapter, "queries", strings.TrimSuffix(entry, ".in"))
		if err := os.WriteFile(output, query.Bytes(), 0o600); err != nil {
			return err
		}
	}
	return nil
}
