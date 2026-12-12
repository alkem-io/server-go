// gen-notices: the third-party notices of one built binary.
//
// Reads the module list the Go linker recorded in the binary and copies each module's licence, notice and patent
// files from the module cache into one directory per module, with the Go distribution's own and this repository's
// LICENSE beside them. A module without a licence file fails the run, so an image never ships a binary whose notices
// are incomplete. No image build calls it yet (docs/third-party-licences.md). Run from the module root:
//
//	go run ./cmd/tools/gen-notices -binary /out/alkemio-server -out /out/licenses \
//	    -modcache "$(go env GOMODCACHE)" -goroot "$(go env GOROOT)"
package main

import (
	"debug/buildinfo"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// noticeFile matches the file names licences and their companions are published under: LICENSE, LICENCE.txt,
// COPYING, NOTICE, PATENTS, UNLICENSE, THIRD_PARTY_NOTICES.md, LICENSE-UNICODE, LICENSE.Golang, LICENSE_list.
var noticeFile = regexp.MustCompile(`(?i)^(licen[sc]e|copying|notice|patents|unlicense|third[-_]party[-_]notices)([-._][a-z0-9]+)*$`)

// licenceFile is the subset of noticeFile that grants the licence itself.
var licenceFile = regexp.MustCompile(`(?i)^(licen[sc]e|copying|unlicense)`)

// A source or data file can carry a licence-like name (license.go, license.yml); these extensions are never a notice.
var notNotice = map[string]bool{".go": true, ".yml": true, ".yaml": true, ".json": true, ".prototext": true, ".tmpl": true}

func main() {
	binary := flag.String("binary", "", "the built binary to read the module list from")
	out := flag.String("out", "", "the directory to write the notices into")
	modcache := flag.String("modcache", "", "the Go module cache (go env GOMODCACHE)")
	goroot := flag.String("goroot", "", "the Go distribution that built the binary (go env GOROOT)")
	flag.Parse()
	if *binary == "" || *out == "" || *modcache == "" || *goroot == "" {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*binary, *out, *modcache, *goroot, "."); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "gen-notices:", err)
		os.Exit(1)
	}
}

func run(binary, out, modcache, goroot, mainDir string) error {
	info, err := buildinfo.ReadFile(binary)
	if err != nil {
		return err
	}
	index := []string{
		"Third-party software in " + filepath.Base(binary) + ", one directory per Go module with its licence files.",
		"The source of each module is published at its module path, at the version named here.",
		"",
	}
	if err := copyFile(filepath.Join(mainDir, "LICENSE"), filepath.Join(out, "LICENSE")); err != nil {
		return err
	}
	for _, name := range []string{"LICENSE", "PATENTS"} {
		if err := copyFile(filepath.Join(goroot, name), filepath.Join(out, "go", name)); err != nil {
			return err
		}
	}
	index = append(index, "go "+info.GoVersion)
	for _, dep := range info.Deps {
		if dep.Replace != nil {
			dep = dep.Replace
		}
		copied, err := copyNotices(filepath.Join(modcache, escape(dep.Path)+"@"+escape(dep.Version)), filepath.Join(out, dep.Path))
		if err != nil {
			return fmt.Errorf("%s %s: %w", dep.Path, dep.Version, err)
		}
		index = append(index, dep.Path+" "+dep.Version+" "+strings.Join(copied, " "))
	}
	return os.WriteFile(filepath.Join(out, "MODULES.txt"), []byte(strings.Join(index, "\n")+"\n"), 0o644) //nolint:gosec // G306: a notice is public
}

// copyNotices copies the notice files of the module at dir into dst, keeping their paths, and returns those paths.
// Test data is skipped: it is not compiled into a binary.
func copyNotices(dir, dst string) ([]string, error) {
	var copied []string
	licensed := false
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != dir && (name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !noticeFile.MatchString(name) || notNotice[strings.ToLower(filepath.Ext(name))] {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		licensed = licensed || (rel == name && licenceFile.MatchString(name))
		copied = append(copied, filepath.ToSlash(rel))
		return copyFile(path, filepath.Join(dst, rel))
	})
	if err != nil {
		return nil, err
	}
	if !licensed {
		return nil, fmt.Errorf("no licence file at the root of %s", dir)
	}
	return copied, nil
}

func copyFile(src, dst string) error {
	data, err := os.ReadFile(src) //nolint:gosec // G304: the paths are the module cache and the Go distribution
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil { //nolint:gosec // G301: a notice is public
		return err
	}
	return os.WriteFile(dst, data, 0o644) //nolint:gosec // G306: a notice is public
}

// escape is the module cache's spelling of a module path or version: an upper-case letter is "!" and its lower case.
func escape(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('!')
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}
