package main

import (
	"bufio"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	allowlistFile = "scripts/uuid-string-allowlist.txt"
)

var idName = regexp.MustCompile(`(?i)(?:^|_)(?:id|ids)$|(?:ID|Id|IDs|Ids)$`)
var jsonID = regexp.MustCompile(`(?i)(?:^|_)(?:id|ids)$`)
var subjectName = regexp.MustCompile(`(?i)^(?:subject|sub)$`)
var jsonSubject = regexp.MustCompile(`(?i)^(?:subject|sub)$`)
var uuidMapValue = regexp.MustCompile(`(?i)\b(?:uuid|uuids?|ids?)\b`)

func main() {
	flag.Parse()
	os.Exit(run(".", os.Stdout, os.Stderr, "cmd/file/file-service", "cmd/file/wopi-service", "cmd/file/replication",
		"cmd/file/trust-gateway/internal", "cmd/file/trust-gateway/e2e"))
}

func run(root string, stdout, stderr io.Writer, fenced ...string) int {
	allow, err := readEntries(filepath.Join(root, allowlistFile))
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "check-uuid-types:", err)
		return 2
	}
	found, err := scan(root, fenced...)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "check-uuid-types:", err)
		return 2
	}
	missing, stale := validate(found, allow)
	if len(missing) > 0 {
		_, _ = fmt.Fprintln(stderr, "UUID string declarations require typed UUIDs:", strings.Join(missing, ", "))
	}
	if len(stale) > 0 {
		_, _ = fmt.Fprintln(stderr, "UUID exception entries must name current declarations:", strings.Join(stale, ", "))
	}
	if len(missing)+len(stale) > 0 {
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "check-uuid-types: %d current declarations with exceptions\n", len(found))
	return 0
}

func validate(found []string, allow map[string]bool) (missing, stale []string) {
	current := map[string]bool{}
	for _, finding := range found {
		current[finding] = true
		if !allow[finding] {
			missing = append(missing, finding)
		}
	}
	for finding := range allow {
		if !current[finding] {
			stale = append(stale, finding)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	return missing, stale
}

func readEntries(path string) (map[string]bool, error) {
	f, err := os.Open(path) //nolint:gosec // committed allowlist path
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	out := map[string]bool{}
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			out[line] = true
		}
	}
	return out, s.Err()
}

func scan(root string, fenced ...string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		for _, excluded := range fenced {
			if d.IsDir() && filepath.Clean(path) == filepath.Join(root, excluded) {
				return filepath.SkipDir
			}
		}
		if !handwrittenGo(path, d) {
			return nil
		}
		findings, err := scanFile(path)
		if err != nil {
			return err
		}
		out = append(out, findings...)
		return nil
	})
	sort.Strings(out)
	return out, err
}

func handwrittenGo(path string, entry os.DirEntry) bool {
	return !entry.IsDir() && strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") && !strings.Contains(path, "/generated/") && !strings.Contains(path, "/sqlc/") && !strings.HasSuffix(path, "models_gen.go") && !strings.Contains(path, ".gen.")
}

func scanFile(path string) ([]string, error) {
	source, err := os.ReadFile(path) //nolint:gosec // path comes from the committed tree walk
	if err != nil {
		return nil, err
	}
	return scanSource(path, source)
}

func scanSource(path string, source []byte) ([]string, error) {
	files := token.NewFileSet()
	f, err := parser.ParseFile(files, path, source, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, declaration := range f.Decls {
		switch declaration := declaration.(type) {
		case *ast.GenDecl:
			for _, specification := range declaration.Specs {
				typeSpec, ok := specification.(*ast.TypeSpec)
				if !ok {
					continue
				}
				structType, ok := typeSpec.Type.(*ast.StructType)
				if ok {
					out = append(out, structFindings(path, typeSpec.Name.Name, structType)...)
				}
			}
		case *ast.FuncDecl:
			name := functionName(declaration)
			out = append(out, parameterFindings(path, name, declaration.Type)...)
			out = append(out, stringFlowFindings(path, name, declaration)...)
		}
	}
	return out, nil
}

func functionName(declaration *ast.FuncDecl) string {
	if declaration.Recv == nil || len(declaration.Recv.List) != 1 {
		return declaration.Name.Name
	}
	receiver, ok := declaration.Recv.List[0].Type.(*ast.Ident)
	if ok {
		return receiver.Name + "." + declaration.Name.Name
	}
	if pointer, ok := declaration.Recv.List[0].Type.(*ast.StarExpr); ok {
		if receiver, ok := pointer.X.(*ast.Ident); ok {
			return receiver.Name + "." + declaration.Name.Name
		}
	}
	return declaration.Name.Name
}

func structFindings(path, typeName string, structType *ast.StructType) []string {
	var out []string
	for _, field := range structType.Fields.List {
		if stringType(field.Type) && fieldNeedsUUID(field) {
			for _, name := range field.Names {
				out = append(out, fingerprint(path, typeName, name.Name))
			}
			continue
		}
		if !mapStringStringType(field.Type) || !mapValueNeedsUUID(field) {
			continue
		}
		for _, name := range field.Names {
			out = append(out, fingerprint(path, typeName, name.Name))
		}
	}
	return out
}

func parameterFindings(path, functionName string, function *ast.FuncType) []string {
	if function.Params == nil {
		return nil
	}
	var out []string
	for _, field := range function.Params.List {
		if !stringType(field.Type) {
			continue
		}
		for _, name := range field.Names {
			if idName.MatchString(name.Name) {
				out = append(out, fingerprint(path, functionName, name.Name))
			}
		}
	}
	return out
}

func fingerprint(path, owner, name string) string {
	return fmt.Sprintf("%s:%s.%s", filepath.ToSlash(path), owner, name)
}

func fieldNeedsUUID(field *ast.Field) bool {
	for _, name := range field.Names {
		if idName.MatchString(name.Name) || subjectName.MatchString(name.Name) {
			return true
		}
	}
	if field.Tag != nil {
		tag := strings.Trim(field.Tag.Value, "`")
		for _, part := range strings.Fields(tag) {
			if !strings.HasPrefix(part, "json:") {
				continue
			}
			jsonName := strings.Trim(strings.TrimPrefix(part, "json:"), `"`)
			jsonName = strings.Split(jsonName, ",")[0]
			if jsonID.MatchString(jsonName) || jsonSubject.MatchString(jsonName) {
				return true
			}
		}
	}
	return false
}

func mapValueNeedsUUID(field *ast.Field) bool {
	for _, name := range field.Names {
		if idName.MatchString(name.Name) || subjectName.MatchString(name.Name) {
			return true
		}
	}
	return uuidMapValue.MatchString(commentText(field))
}

func commentText(field *ast.Field) string {
	var comments []string
	if field.Doc != nil {
		comments = append(comments, field.Doc.Text())
	}
	if field.Comment != nil {
		comments = append(comments, field.Comment.Text())
	}
	return strings.Join(comments, "\n")
}

func stringType(expr ast.Expr) bool {
	switch x := expr.(type) {
	case *ast.Ident:
		return x.Name == "string"
	case *ast.StarExpr:
		return stringType(x.X)
	case *ast.ArrayType:
		return stringType(x.Elt)
	}
	return false
}

func mapStringStringType(expr ast.Expr) bool {
	m, ok := expr.(*ast.MapType)
	return ok && stringType(m.Key) && stringType(m.Value)
}

// stringFlowFindings covers the remaining narrow boundary: direct String calls
// written to a map[string]any claims payload. Other string formatting is outside
// this syntactic checker and remains owned by its boundary type.
func stringFlowFindings(path, name string, declaration *ast.FuncDecl) []string {
	if declaration.Body == nil {
		return nil
	}
	maps := stringAnyMaps(declaration)
	var out []string
	ast.Inspect(declaration.Body, func(node ast.Node) bool {
		out = append(out, stringMapAssignmentFlows(path, name, node, maps)...)
		out = append(out, stringMapLiteralFlows(path, name, node)...)
		return true
	})
	return out
}

func stringAnyMaps(declaration *ast.FuncDecl) map[string]bool {
	maps := map[string]bool{}
	if declaration.Type.Params != nil {
		for _, field := range declaration.Type.Params.List {
			addStringAnyMapNames(maps, field.Names, field.Type)
		}
	}
	ast.Inspect(declaration.Body, func(node ast.Node) bool {
		collectStringAnyMaps(maps, node)
		return true
	})
	return maps
}

func collectStringAnyMaps(maps map[string]bool, node ast.Node) {
	switch node := node.(type) {
	case *ast.DeclStmt:
		decl, ok := node.Decl.(*ast.GenDecl)
		if !ok || decl.Tok != token.VAR {
			return
		}
		for _, spec := range decl.Specs {
			values, ok := spec.(*ast.ValueSpec)
			if ok {
				addStringAnyMapNames(maps, values.Names, values.Type)
			}
		}
	case *ast.AssignStmt:
		for index, left := range node.Lhs {
			ident, ok := left.(*ast.Ident)
			if ok && index < len(node.Rhs) && mapStringAnyExpression(node.Rhs[index]) {
				maps[ident.Name] = true
			}
		}
	}
}

func addStringAnyMapNames(maps map[string]bool, names []*ast.Ident, expr ast.Expr) {
	if !mapStringAnyType(expr) {
		return
	}
	for _, name := range names {
		maps[name.Name] = true
	}
}

func stringMapAssignmentFlows(path, name string, node ast.Node, maps map[string]bool) []string {
	assignment, ok := node.(*ast.AssignStmt)
	if !ok {
		return nil
	}
	var out []string
	for index, left := range assignment.Lhs {
		entry, ok := left.(*ast.IndexExpr)
		if !ok || index >= len(assignment.Rhs) || !uuidStringCall(assignment.Rhs[index]) {
			continue
		}
		ident, ok := entry.X.(*ast.Ident)
		if ok && maps[ident.Name] {
			out = append(out, fingerprint(path, name, ident.Name+"_"+mapKey(entry.Index)))
		}
	}
	return out
}

func stringMapLiteralFlows(path, name string, node ast.Node) []string {
	literal, ok := node.(*ast.CompositeLit)
	if !ok || !mapStringAnyType(literal.Type) {
		return nil
	}
	var out []string
	for _, element := range literal.Elts {
		entry, ok := element.(*ast.KeyValueExpr)
		if ok && uuidStringCall(entry.Value) {
			out = append(out, fingerprint(path, name, "map_"+mapKey(entry.Key)))
		}
	}
	return out
}

func mapStringAnyType(expr ast.Expr) bool {
	m, ok := expr.(*ast.MapType)
	return ok && stringType(m.Key) && anyType(m.Value)
}

func anyType(expr ast.Expr) bool {
	if ident, ok := expr.(*ast.Ident); ok {
		return ident.Name == "any"
	}
	interfaceType, ok := expr.(*ast.InterfaceType)
	return ok && interfaceType.Methods != nil && len(interfaceType.Methods.List) == 0
}

func mapStringAnyExpression(expr ast.Expr) bool {
	switch value := expr.(type) {
	case *ast.CompositeLit:
		return mapStringAnyType(value.Type)
	case *ast.CallExpr:
		if ident, ok := value.Fun.(*ast.Ident); !ok || ident.Name != "make" || len(value.Args) == 0 {
			return false
		}
		return mapStringAnyType(value.Args[0])
	}
	return false
}

func uuidStringCall(expr ast.Expr) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return false
	}
	selector, ok := call.Fun.(*ast.SelectorExpr)
	return ok && selector.Sel.Name == "String"
}

func mapKey(expr ast.Expr) string {
	switch key := expr.(type) {
	case *ast.BasicLit:
		return strings.Trim(key.Value, "\"")
	case *ast.Ident:
		return key.Name
	case *ast.SelectorExpr:
		return key.Sel.Name
	}
	return "value"
}
