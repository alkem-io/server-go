// gen-migration renders the current schema's seed section and bootstrap catalogue from db/seed.
//
//	go run ./cmd/tools/gen-migration              # refresh the schema seed and bootstrap catalogue
//	go run ./cmd/tools/gen-migration -check       # exit 1 when stale
//	go run ./cmd/tools/gen-migration -seed-check  # print the schema check of the seeded rows (scripts/schema-check.sh)
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/alkem-io/server-go/cmd/tools/gen-migration/bootcatalog"
	"github.com/alkem-io/server-go/cmd/tools/gen-migration/seed"
)

const src = "db/schema.sql"

func main() {
	check := flag.Bool("check", false, "verify the generated seed section and bootstrap catalogue match their sources")
	seedCheck := flag.Bool("seed-check", false, "print the SQL comparing a migrated database with the seed rows")
	flag.Parse()
	section, checkSQL, err := seed.Render(".")
	if err != nil {
		fatal(err)
	}
	if *seedCheck {
		fmt.Print(checkSQL)
		return
	}
	if err := bootcatalog.Generate(".", *check); err != nil {
		fatal(err)
	}
	cur, err := os.ReadFile(src) //nolint:gosec // constant repo-relative path
	if err != nil {
		fatal(err)
	}
	body, err := splice(cur, section)
	if err != nil {
		fatal(err)
	}
	if *check {
		if !bytes.Equal(cur, body) {
			fmt.Fprintln(os.Stderr, src+" seed section is stale — run `make gen-migration`")
			os.Exit(1)
		}
		fmt.Println("gen-migration: up to date")
		return
	}
	if err := os.WriteFile(src, body, 0o600); err != nil { //nolint:gosec // constant repo-relative path
		fatal(err)
	}
	fmt.Printf("gen-migration: refreshed %s (%d bytes)\n", src, len(body))
}

// splice replaces the lines between the seed markers of the design file with the rendered section.
func splice(design []byte, section string) ([]byte, error) {
	b := bytes.Index(design, []byte(seed.Begin+"\n"))
	e := bytes.Index(design, []byte(seed.End+"\n"))
	if b < 0 || e < b || bytes.Count(design, []byte(seed.Begin)) != 1 || bytes.Count(design, []byte(seed.End)) != 1 {
		return nil, errors.New(src + ": exactly one seed section marker pair is required")
	}
	start := b + len(seed.Begin) + 1
	out := make([]byte, 0, len(design)+len(section))
	out = append(out, design[:start]...)
	out = append(out, section...)
	return append(out, design[e:]...), nil
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "gen-migration:", err)
	os.Exit(2)
}
