package main

import (
	"bytes"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScanFindsStringUUIDShapes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fixture.go")
	const source = `package fixture
type request struct {
	ID string
	Actor *string ` + "`json:\"actor_id,omitempty\"`" + `
	Values []string ` + "`json:\"ids\"`" + `
}

func Load(userID string, plain string) {}
`
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	found, err := scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 4 {
		t.Fatalf("findings = %v, want four string UUID declarations", found)
	}
}

func TestScanFindsSubjectsAndDocumentedStringMapValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture.go")
	const source = `package fixture
type request struct {
	Subject string ` + "`json:\"subject\"`" + `
	Sub *string ` + "`json:\"sub\"`" + `
	// Assets maps a digest to its destination UUID.
	Assets map[string]string
	Labels map[string]string
}
`
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	found, err := scanFile(path)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(found, ",")
	for _, want := range []string{"request.Subject", "request.Sub", "request.Assets"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("findings=%v missing %q", found, want)
		}
	}
	if strings.Contains(joined, "request.Labels") {
		t.Fatalf("undocumented string map reported: %v", found)
	}
}

func TestScanFindsUUIDStringsAtMapAnySinks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture.go")
	const source = `package fixture
import "github.com/google/uuid"
func Claims(actor uuid.UUID) {
	claims := map[string]any{}
	claims["actor_id"] = actor.String()
	_ = map[string]any{"subject": actor.String()}
	_ = map[string]string{"actor_id": actor.String()}
}
`
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	found, err := scanFile(path)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(found, ",")
	for _, want := range []string{"Claims.claims_actor_id", "Claims.map_subject"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("findings=%v missing %q", found, want)
		}
	}
	if strings.Contains(joined, "map.actor_id") {
		t.Fatalf("map[string]string sink reported: %v", found)
	}
}

func TestScanFindsMapAnyParametersVariablesAndKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture.go")
	const source = `package fixture
import "github.com/google/uuid"
func FromParameter(claims map[string]interface{}, actor uuid.UUID) {
	claims[Key.Name] = actor.String()
}
func FromVariables(actor uuid.UUID, key string) {
	var claims map[string]any
	var ignored string
	const label = "id"
	claims["id"] = actor.String()
	claims = make(map[string]any)
	claims[key] = actor.String()
	claims[key+"_id"] = actor.String()
	claims["not_string"] = actor.String("unexpected")
	claims["not_call"] = actor
	claims = unknownMap()
	_ = map[string]any{key: actor.String(), Key.Name: actor.String(), key + "_id": actor.String()}
	_ = map[string]string{label: actor.String()}
}
`
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	found, err := scanFile(path)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(found, ",")
	for _, want := range []string{
		"FromParameter.claims_Name", "FromVariables.claims_id", "FromVariables.claims_key",
		"FromVariables.claims_value", "FromVariables.map_key", "FromVariables.map_Name", "FromVariables.map_value",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("findings=%v missing %q", found, want)
		}
	}
	if strings.Contains(joined, "not_string") || strings.Contains(joined, "not_call") || strings.Contains(joined, "label") {
		t.Fatalf("non-string call or non-any map reported: %v", found)
	}
}

func TestMapHelpersCoverDocumentedValuesAndEmptyInterface(t *testing.T) {
	field := &ast.Field{
		Names:   []*ast.Ident{ast.NewIdent("Values")},
		Type:    &ast.MapType{Key: ast.NewIdent("string"), Value: ast.NewIdent("string")},
		Comment: &ast.CommentGroup{List: []*ast.Comment{{Text: "// UUID values"}}},
	}
	if !mapValueNeedsUUID(field) || commentText(field) != "UUID values\n" {
		t.Fatalf("documented UUID map not found: %q", commentText(field))
	}
	field.Names = []*ast.Ident{ast.NewIdent("IDs")}
	field.Comment = nil
	if !mapValueNeedsUUID(field) {
		t.Fatal("ID-named map not found")
	}
	if !mapStringAnyType(&ast.MapType{Key: ast.NewIdent("string"), Value: &ast.InterfaceType{Methods: &ast.FieldList{}}}) {
		t.Fatal("empty interface map not found")
	}
	if mapStringAnyType(&ast.MapType{Key: ast.NewIdent("int"), Value: ast.NewIdent("any")}) {
		t.Fatal("non-string key treated as map[string]any")
	}
	if mapStringAnyExpression(&ast.BasicLit{}) {
		t.Fatal("non-map expression treated as map[string]any")
	}
	if uuidStringCall(&ast.CallExpr{Fun: ast.NewIdent("String")}) {
		t.Fatal("non-selector String call treated as UUID string")
	}
	if uuidStringCall(&ast.BasicLit{}) {
		t.Fatal("non-call treated as UUID string")
	}
	if got := stringFlowFindings("fixture.go", "NoBody", &ast.FuncDecl{}); got != nil {
		t.Fatalf("bodyless declaration findings=%v", got)
	}
}

func TestRunRejectsMissingInputsAndStaleException(t *testing.T) {
	root := t.TempDir()
	var stdout, stderr bytes.Buffer
	if got := run(root, &stdout, &stderr); got != 2 {
		t.Fatalf("missing allowlist exit=%d", got)
	}
	if err := os.MkdirAll(filepath.Join(root, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, allowlistFile), []byte("internal/missing.go:Fixture.OwnerID\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if got := run(root, &stdout, &stderr); got != 1 || !strings.Contains(stderr.String(), "exception") {
		t.Fatalf("stale exception exit=%d stderr=%q", got, stderr.String())
	}
	if err := os.MkdirAll(filepath.Join(root, "internal"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "internal", "broken.go"), []byte("package internal\nfunc {"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if got := run(root, &stdout, &stderr); got != 2 {
		t.Fatalf("invalid Go exit=%d stderr=%q", got, stderr.String())
	}
}

func TestScanFindsReceiverParametersAndIgnoresNonUUIDShapes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture.go")
	const source = `package fixture
type Request struct {
	Ignored string
	NumberID int
	ByTag string ` + "`json:\"owner_id,omitempty\"`" + `
}

type Alias string
var ignored = "value"
func (Request) Value(id string) {}
func (*Request) Pointer(ids []string) {}
func (map[string]Request) Map(ID *string) {}
func NoArguments() {}
`
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	found, err := scanFile(path)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(found, ",")
	for _, want := range []string{"Request.ByTag", "Request.Value.id", "Request.Pointer.ids", "Map.ID"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("findings=%v missing %q", found, want)
		}
	}
	if strings.Contains(joined, "NumberID") || strings.Contains(joined, "Ignored") {
		t.Fatalf("non-string or non-id field reported: %v", found)
	}
}

func TestHelpersIgnoreNonStringAndNonIDDeclarations(t *testing.T) {
	if got := parameterFindings("fixture.go", "NoParameters", &ast.FuncType{}); got != nil {
		t.Fatalf("nil parameters findings=%v", got)
	}
	if got := parameterFindings("fixture.go", "Number", &ast.FuncType{Params: &ast.FieldList{List: []*ast.Field{{Names: []*ast.Ident{ast.NewIdent("id")}, Type: ast.NewIdent("int")}}}}); got != nil {
		t.Fatalf("non-string parameter findings=%v", got)
	}
	field := &ast.Field{Names: []*ast.Ident{ast.NewIdent("name")}, Type: ast.NewIdent("string"), Tag: &ast.BasicLit{Kind: token.STRING, Value: "`xml:\"owner_id\"`"}}
	if fieldNeedsUUID(field) {
		t.Fatal("non-json tag treated as UUID")
	}
	if stringType(&ast.MapType{}) || stringType(&ast.ArrayType{Elt: ast.NewIdent("int")}) {
		t.Fatal("non-string type treated as UUID")
	}
}

func TestRunAcceptsCurrentAllowlistedDeclaration(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "internal"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "internal", "fixture.go"), []byte("package internal\ntype Fixture struct { ClientID string }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	found, err := scan(root)
	if err != nil || len(found) != 1 {
		t.Fatalf("found=%v err=%v", found, err)
	}
	if err := os.WriteFile(filepath.Join(root, "scripts", "uuid-string-allowlist.txt"), []byte(found[0]+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if got := run(root, &stdout, &stderr); got != 0 {
		t.Fatalf("allowlisted exit=%d stderr=%q", got, stderr.String())
	}
}

func TestScanExcludesOnlyNamedImportedPaths(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"cmd/file/imported", "cmd/file/imported-other", "cmd/file/new", "internal"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"cmd/file/imported/source.go", "cmd/file/imported-other/source.go", "cmd/file/new/source.go", "internal/source.go"} {
		writeTestFile(t, filepath.Join(root, path), []byte("package source\ntype Value struct { ActorID string }\n"))
	}
	found, err := scan(root, "cmd/file/imported")
	if err != nil || len(found) != 3 {
		t.Fatalf("found=%v err=%v", found, err)
	}
	for _, finding := range found {
		if strings.Contains(finding, "cmd/file/imported/") {
			t.Fatalf("fenced source scanned: %s", finding)
		}
	}
	found, err = scan(root)
	if err != nil || len(found) != 4 {
		t.Fatalf("lifted fence findings=%v err=%v", found, err)
	}
}

func writeTestFile(t *testing.T, path string, contents []byte) {
	t.Helper()
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
}
