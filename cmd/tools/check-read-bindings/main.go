package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
)

func main() {
	os.Exit(run(".", os.Args[1:], os.Stdout, os.Stderr))
}

func run(root string, args []string, stdout, stderr io.Writer) int {
	options, status := parseOptions(args, stderr)
	if status != 0 {
		return status
	}
	pkgs, status := loadPackages(root, stderr)
	if status != 0 {
		return status
	}
	return runChecks(options, pkgs, stdout, stderr)
}

type options struct {
	rootCensus bool
	census     bool
}

func parseOptions(args []string, stderr io.Writer) (options, int) {
	flags := flag.NewFlagSet("check-read-bindings", flag.ContinueOnError)
	flags.SetOutput(stderr)
	rootCensus := flags.Bool("context-roots", false, "print fresh context root inventory")
	census := flags.Bool("census", false, "print current unbound call inventory")
	if err := flags.Parse(args); err != nil {
		return options{}, 2
	}
	return options{rootCensus: *rootCensus, census: *census}, 0
}

func loadPackages(root string, stderr io.Writer) ([]*packages.Package, int) {
	pkgs, err := packages.Load(&packages.Config{Dir: root, Mode: packages.NeedName | packages.NeedTypes | packages.NeedTypesInfo | packages.NeedSyntax | packages.NeedCompiledGoFiles}, "./...")
	if err != nil {
		return nil, reportError(stderr, err)
	}
	if packages.PrintErrors(pkgs) > 0 {
		return nil, 1
	}
	return pkgs, 0
}

func runChecks(options options, pkgs []*packages.Package, stdout, stderr io.Writer) int {
	if options.rootCensus {
		observed, _ := inspectContextRoots(pkgs)
		if err := writeJSON(stdout, observed); err != nil {
			return reportError(stderr, err)
		}
		return 0
	}
	observed, findings := inspect(pkgs)
	if options.census {
		if err := writeJSON(stdout, observed); err != nil {
			return reportError(stderr, err)
		}
		return 0
	}
	slices.Sort(findings)
	for _, finding := range findings {
		if err := writeLine(stderr, finding); err != nil {
			return 1
		}
	}
	if len(findings) > 0 {
		return 1
	}
	if _, err := fmt.Fprintf(stdout, "read query boundaries: %d explicit non-verdict callers; bound Store queries only\n", len(observed)); err != nil {
		return reportError(stderr, err)
	}
	return 0
}

func reportError(stderr io.Writer, err error) int {
	if writeErr := writeLine(stderr, err.Error()); writeErr != nil {
		return 1
	}
	return 1
}

func writeLine(writer io.Writer, value string) error {
	_, err := fmt.Fprintln(writer, value)
	return err
}

func writeJSON(stdout io.Writer, value any) error {
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

const module = "github.com/alkem-io/server-go/"
const scopePackage = module + "internal/adapter/postgres/scope"
const postgresPackage = module + "internal/adapter/postgres"

func inspect(pkgs []*packages.Package) (map[string][]string, []string) {
	observed := map[string][]string{}
	var findings []string
	target := contextInterface(pkgs)
	_, rootFindings := inspectContextRoots(pkgs)
	findings = append(findings, rootFindings...)
	for _, p := range pkgs {
		findings = append(findings, inspectContextCaptures(p, target)...)
		if !readBoundaryPackage(p.PkgPath) || strings.HasSuffix(p.PkgPath, "/sqlc") {
			continue
		}
		for i, file := range p.Syntax {
			path := p.CompiledGoFiles[i]
			display := filepath.Base(path)
			if p.PkgPath != postgresPackage {
				display = strings.TrimPrefix(p.PkgPath, module) + "/" + display
			}
			for _, decl := range file.Decls {
				name := display
				if fn, ok := decl.(*ast.FuncDecl); ok {
					name = functionName(p, display, fn)
				}
				findings = append(findings, inspectDeclaration(p, name, decl, observed)...)
			}
		}
		if p.PkgPath == postgresPackage {
			findings = append(findings, checkStore(p)...)
		}
		if p.PkgPath == scopePackage {
			findings = append(findings, checkScopeExports(p)...)
		}
	}
	for name, methods := range observed {
		slices.Sort(methods)
		observed[name] = slices.Compact(methods)
	}
	slices.Sort(findings)
	return observed, slices.Compact(findings)
}

// Type identity closes aliases, method values and returned connection escapes together.
func rawCapability(t types.Type) string {
	if t == nil {
		return ""
	}
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		return rawCapability(ptr.Elem())
	}
	if n, ok := t.(*types.Named); ok && n.Obj().Pkg() != nil {
		path := n.Obj().Pkg().Path()
		if path == "github.com/jackc/pgx/v5/pgxpool" && (n.Obj().Name() == "Pool" || n.Obj().Name() == "Conn") {
			return path + "." + n.Obj().Name()
		}
		if path == "github.com/jackc/pgx/v5" && (n.Obj().Name() == "Conn" || n.Obj().Name() == "Tx") {
			return path + "." + n.Obj().Name()
		}
	}
	return ""
}

func rawAllowed(pkg, name, raw string) bool {
	if pkg == module+"cmd/collaboration/internal/app" && name == "cmd/collaboration/internal/app/app.go:buildMetadata" {
		return true
	}
	if slices.Contains([]string{scopePackage, module + "cmd/core", module + "cmd/file", module + "cmd/tools/migrate", module + "migrations", module + "internal/testkit", module + "internal/config"}, pkg) {
		return true
	}
	// identity-capture.md: this limited-role source accesses only the separate Kratos database.
	if pkg == module+"internal/adapter/kratoscapture" && slices.Contains([]string{
		"internal/adapter/kratoscapture/source.go",
		"internal/adapter/kratoscapture/source.go:Open",
		"internal/adapter/kratoscapture/source.go:Source.Close",
		"internal/adapter/kratoscapture/source.go:Source.Check",
		"internal/adapter/kratoscapture/source.go:Source.Next",
		"internal/adapter/kratoscapture/source.go:Source.secondFactorTransitions",
		"internal/adapter/kratoscapture/source.go:Source.Ack",
		"internal/adapter/kratoscapture/source.go:Source.Wait",
	}, name) {
		return raw == "github.com/jackc/pgx/v5.Conn" || raw == "github.com/jackc/pgx/v5/pgxpool.Pool"
	}
	return pkg == postgresPackage && raw == "github.com/jackc/pgx/v5.Conn" && slices.Contains([]string{"tracer.go:SQLTracer.TraceQueryStart", "tracer.go:SQLTracer.TraceQueryEnd",
		"tracer.go:SQLTracer.TraceBatchStart", "tracer.go:SQLTracer.TraceBatchQuery", "tracer.go:SQLTracer.TraceBatchEnd"}, name)
}

func functionName(p *packages.Package, path string, fn *ast.FuncDecl) string {
	name := path + ":" + fn.Name.Name
	if fn.Recv == nil {
		return name
	}
	t := p.TypesInfo.TypeOf(fn.Recv.List[0].Type)
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	if n, ok := t.(*types.Named); ok {
		name = path + ":" + n.Obj().Name() + "." + fn.Name.Name
	}
	return name
}

func checkStore(p *packages.Package) []string {
	obj := p.Types.Scope().Lookup("Store")
	if obj == nil {
		return []string{"Store declaration missing"}
	}
	st, ok := obj.Type().Underlying().(*types.Struct)
	if !ok {
		return []string{"Store is not a struct"}
	}
	var findings []string
	for i := 0; i < st.NumFields(); i++ {
		field := st.Field(i)
		t := typeName(field.Type())
		if field.Name() == "q" || field.Name() == "db" || strings.Contains(t, "postgres/sqlc.Queries") || strings.Contains(t, "postgres/sqlc.DBTX") {
			findings = append(findings, "Store exposes root query access through "+field.Name())
		}
	}
	return findings
}

func typeName(t types.Type) string {
	return types.TypeString(t, func(p *types.Package) string { return p.Path() })
}

func checkScopeExports(p *packages.Package) []string {
	var findings []string
	for _, file := range p.Syntax {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || !fn.Name.IsExported() {
				continue
			}
			obj := p.TypesInfo.Defs[fn.Name].(*types.Func)
			sig := obj.Type().(*types.Signature)
			if provenNilRowsConnection(p, fn, sig) {
				continue
			}
			if !declaredScopeAPI(sig, fn.Name.Name) {
				findings = append(findings, "scope."+fn.Name.Name+": undeclared exported capability")
			}
			for i := 0; i < sig.Results().Len(); i++ {
				if exportedEscape(sig.Results().At(i).Type()) {
					findings = append(findings, "scope."+fn.Name.Name+": exported raw database capability")
				}
			}
		}
	}
	return findings
}
func provenNilRowsConnection(p *packages.Package, fn *ast.FuncDecl, sig *types.Signature) bool {
	if sig.Recv() == nil || typeName(sig.Recv().Type()) != "*"+scopePackage+".boundedRows" || fn.Name.Name != "Conn" || sig.Params().Len() != 0 || sig.Results().Len() != 1 || typeName(sig.Results().At(0).Type()) != "*github.com/jackc/pgx/v5.Conn" || fn.Body == nil || len(fn.Body.List) != 1 {
		return false
	}
	statement, ok := fn.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(statement.Results) != 1 {
		return false
	}
	identifier, ok := statement.Results[0].(*ast.Ident)
	return ok && identifier.Name == "nil" && p.TypesInfo.Uses[identifier] == types.Universe.Lookup("nil")
}

func declaredScopeAPI(sig *types.Signature, name string) bool {
	if sig.Recv() == nil {
		return slices.Contains([]string{"New", "NewIdentityQueries", "SetActorContext", "CheckIdentity", "StatementName", "PrepareConnection", "PrepareAuthorizationPool"}, name)
	}
	receiver := strings.TrimPrefix(typeName(sig.Recv().Type()), "*")
	switch receiver {
	case scopePackage + ".Source":
		return slices.Contains([]string{"Same", "MaxConns", "TransactionBound", "Unbound", "Read", "QueryOperation", "Write", "PlatformWrite", "WithSession", "Listen", "WithTrustedFileDeletion", "FileOccurrence"}, name)
	case scopePackage + ".Session":
		return slices.Contains([]string{"Unbound", "Write"}, name)
	case scopePackage + ".View":
		return slices.Contains([]string{"Exec", "Query", "QueryRow", "Use", "WithSavepoint", "EvaluateAuthorization", "AfterCommit"}, name)
	case scopePackage + ".IdentityQueries":
		return slices.Contains([]string{"LookupUserByEmail", "LookupUserByKratosID"}, name)
	case scopePackage + ".Unbound":
		return true // Every exposed operation is checked against the reasoned caller inventory.
	case scopePackage + ".TrustedFileDeletionQueries":
		return slices.Contains([]string{"TrustedDeletableFile", "DetachFileReferences", "MarkRoomChanges", "DeleteFileRows"}, name)
	default:
		return true // Unexported result implementations expose only their declared pgx interface.
	}
}
func exportedEscape(t types.Type) bool {
	if rawCapability(t) != "" {
		return true
	}
	switch v := types.Unalias(t).(type) {
	case *types.Pointer:
		return exportedEscape(v.Elem())
	case *types.Signature:
		return true
	case *types.Named:
		return v.Obj().Pkg() != nil && v.Obj().Pkg().Path() == module+"internal/adapter/postgres/sqlc" && (v.Obj().Name() == "Queries" || v.Obj().Name() == "DBTX")
	}
	return false
}

func inspectDeclaration(p *packages.Package, name string, decl ast.Decl, observed map[string][]string) []string {
	var findings []string
	discardedParameter := discardedTracerParameter(p, name, decl)
	ast.Inspect(decl, func(n ast.Node) bool {
		expr, ok := n.(ast.Expr)
		if !ok {
			return true
		}
		if raw := forbiddenRawCapability(p, name, expr, discardedParameter); raw != "" {
			findings = append(findings, name+": raw database capability outside scope: "+raw)
		}
		if uncheckedQueryConstructor(p, n) {
			findings = append(findings, name+": query constructor requires the checked bound view")
		}
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		obj := p.TypesInfo.Uses[id]
		if obj == nil || obj.Pkg() == nil {
			return true
		}
		findings = append(findings, inspectPoolReference(p, name, obj)...)
		origin := obj.Pkg().Path()
		if isDownloadReference(obj) && !postVerdictDownloadCallers[name] {
			findings = append(findings, name+": file metadata read outside the post-verdict caller")
		}

		if origin == module+"internal/adapter/postgres/sqlc" && obj.Name() == "New" && p.PkgPath != scopePackage && name != "transaction.go:Store.BindView" {
			findings = append(findings, name+": query construction outside bound scope")
		}
		if origin == scopePackage {
			findings = append(findings, inspectScopeReference(p, name, obj, observed)...)
		}
		return true
	})
	return findings
}

func forbiddenRawCapability(p *packages.Package, name string, expr ast.Expr, discarded *ast.Field) string {
	raw := rawCapability(p.TypesInfo.TypeOf(expr))
	if raw == "" || rawAllowed(p.PkgPath, name, raw) {
		return ""
	}
	if discarded != nil && discarded.Pos() <= expr.Pos() && expr.End() <= discarded.End() {
		return ""
	}
	return raw
}

func uncheckedQueryConstructor(p *packages.Package, n ast.Node) bool {
	call, ok := n.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 || p.PkgPath != postgresPackage {
		return false
	}
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	constructor, ok := p.TypesInfo.Uses[selector.Sel].(*types.Func)
	return ok && constructor.Pkg() != nil && constructor.Pkg().Path() == postgresPackage+"/sqlc" && constructor.Name() == "New" && typeName(p.TypesInfo.TypeOf(call.Args[0])) != "*"+scopePackage+".View"
}

// pgx requires these signatures. A blank argument is unavailable to the callback body.
func discardedTracerParameter(p *packages.Package, name string, decl ast.Decl) *ast.Field {
	fn, ok := decl.(*ast.FuncDecl)
	if !ok || p.PkgPath != postgresPackage {
		return nil
	}
	var raw string
	switch name {
	case "tracer.go:timingTracer.TraceAcquireStart", "tracer.go:timingTracer.TraceAcquireEnd":
		raw = "github.com/jackc/pgx/v5/pgxpool.Pool"
	case "tracer.go:timingTracer.TracePrepareStart", "tracer.go:timingTracer.TracePrepareEnd":
		raw = "github.com/jackc/pgx/v5.Conn"
	default:
		return nil
	}
	for _, param := range fn.Type.Params.List {
		if len(param.Names) == 1 && param.Names[0].Name == "_" && rawCapability(p.TypesInfo.TypeOf(param.Type)) == raw {
			return param
		}
	}
	return nil
}

var restrictedScopeCallers = map[string]struct {
	callers []string
	problem string
}{
	"AfterCommit": {[]string{"document_create.go:documentCreationRepository.AfterCommit", "live_signal.go:BoundStore.SignalAfterCommit"},
		"after-commit callback outside document preview publication and live signals"},
	"DownloadFile":            {[]string{"file_download.go:Store.DownloadFile"}, "post-verdict metadata query outside file download"},
	"WithTrustedFileDeletion": {[]string{"file_delete.go:Store.DeleteTrustedFile"}, "actor-free file eviction outside trusted deletion"},
	"FileOccurrence":          {[]string{"document_files.go:Store.FileOccurrenceAccess"}, "one-trip file verdict outside the file verdict path"},
	"CurrentActorLifecycleIntent": {[]string{"actor_lifecycle.go:Store.IsCurrentLifecycleCommand"},
		"actor-free lifecycle intent read outside the provider command consumer"},
	"ReadActorAdmission": {[]string{"credential_repo.go:Store.AdmitActor", "credential_repo.go:Store.ReadSecondFactorSettings"},
		"actor admission read outside the signed-session admission and status paths"},
	"ReadLinkedAdmission": {[]string{"credential_repo.go:Store.AdmitLinkedActor"}, "actor admission read outside the sign-in admission path"},
}

func inspectScopeReference(p *packages.Package, name string, obj types.Object, observed map[string][]string) []string {
	var findings []string
	if restriction, restricted := restrictedScopeCallers[obj.Name()]; restricted && p.PkgPath != scopePackage && !slices.Contains(restriction.callers, name) {
		findings = append(findings, name+": "+restriction.problem)
	}
	switch obj.Name() {
	case "New", "NewIdentityQueries":
		if !scopeConstructionAllowed(p.PkgPath, obj.Name()) {
			findings = append(findings, name+": scope construction outside composition root")
		}
	case "Bind":
		if p.PkgPath != scopePackage {
			findings = append(findings, name+": raw transaction binding outside scope")
		}
	}
	if fn, ok := obj.(*types.Func); ok {
		receiver := fn.Signature().Recv()
		if receiver != nil && typeName(receiver.Type()) == scopePackage+".Unbound" && p.PkgPath != scopePackage {
			observed[name] = append(observed[name], obj.Name())
		}
	}
	return findings
}

// postVerdictDownloadCallers are the only callers of the file download read, by exact name. Open answers a user after core's
// verdict. readContent serves the internal content-batch route: the imported file service's
// internal route for its trusted server moves as is, the cluster's services are trusted and carry no authentication between
// them, and the route has no end user to give a verdict for. Any core caller of that route that hands
// the bytes on to a user must itself sit after a verdict; there is none today, and a new one is a review finding.
var postVerdictDownloadCallers = map[string]bool{
	"internal/app/file_download.go:FileDownloadService.Open":        true,
	"internal/app/file_download.go:FileDownloadService.readContent": true,
}

func isDownloadReference(obj types.Object) bool {
	return obj.Name() == "DownloadFile" && (obj.Pkg().Path() == module+"internal/app" || obj.Pkg().Path() == postgresPackage)
}
func scopeConstructionAllowed(pkg, constructor string) bool {
	return pkg == scopePackage || pkg == module+"cmd/core" || constructor == "New" && (pkg == module+"cmd/file" || pkg == module+"cmd/collaboration/internal/app")
}

func readBoundaryPackage(path string) bool {
	return strings.HasPrefix(path, module+"internal/") || strings.HasPrefix(path, module+"cmd/collaboration/") || path == module+"cmd/core" || path == module+"cmd/file" || path == module+"cmd/tools/migrate" || path == module+"migrations"
}
