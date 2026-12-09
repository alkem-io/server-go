package main

import (
	"fmt"
	"go/ast"
	"go/types"
	"strings"

	"golang.org/x/tools/go/packages"
)

func inspectPoolReference(p *packages.Package, name string, obj types.Object) []string {
	if p.PkgPath != scopePackage {
		return nil
	}
	fn, ok := obj.(*types.Func)
	if !ok {
		return nil
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil || rawCapability(sig.Recv().Type()) != "github.com/jackc/pgx/v5/pgxpool.Pool" {
		return nil
	}
	if fn.Name() == "Config" || fn.Name() == "Stat" {
		return nil
	}
	if name == "internal/adapter/postgres/scope/pool_queries.go:poolQueries."+fn.Name() {
		return nil
	}
	if name == "internal/adapter/postgres/scope/pool_queries.go:poolQueries.acquireOperation" && fn.Name() == "Acquire" {
		return nil
	}
	return []string{name + ": pool acquisition outside guarded executor: " + fn.Name()}
}

func contextInterface(pkgs []*packages.Package) *types.Interface {
	for _, p := range pkgs {
		for _, imported := range p.Types.Imports() {
			if imported.Path() == "context" {
				return imported.Scope().Lookup("Context").Type().Underlying().(*types.Interface).Complete()
			}
		}
	}
	return nil
}
func contextType(t types.Type, target *types.Interface) bool {
	return t != nil && target != nil && types.Implements(types.Unalias(t), target)
}
func handwritten(p *packages.Package, i int) bool {
	path := p.CompiledGoFiles[i]
	return !strings.HasSuffix(path, "_test.go") && !strings.Contains(path, "/generated/") && !strings.Contains(path, "/sqlc/") && !ast.IsGenerated(p.Syntax[i])
}
func inspectContextCaptures(p *packages.Package, target *types.Interface) []string {
	var findings []string
	for i, file := range p.Syntax {
		if !strings.HasPrefix(p.PkgPath, module+"internal/app") && !strings.HasPrefix(p.PkgPath, module+"internal/adapter") || !handwritten(p, i) {
			continue
		}
		findings = append(findings, inspectContextLiterals(p, file, target)...)
	}
	for _, name := range p.Types.Scope().Names() {
		obj, ok := p.Types.Scope().Lookup(name).(*types.Var)
		if ok && contextType(obj.Type(), target) {
			findings = append(findings, p.PkgPath+": package-level context is forbidden: "+name)
		}
	}
	return findings
}

type contextOrigins struct {
	p                  *packages.Package
	lit                *ast.FuncLit
	roots              map[types.Object]bool
	requests           map[types.Object]bool
	target             *types.Interface
	assignments        map[types.Object][]ast.Expr
	requestAssignments map[types.Object][]ast.Expr
}

func (o *contextOrigins) visit(visit func(ast.Node) bool) {
	ast.Inspect(o.lit.Body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		return visit(n)
	})
}
func (o *contextOrigins) object(id *ast.Ident) types.Object {
	if obj := o.p.TypesInfo.Defs[id]; obj != nil {
		return obj
	}
	return o.p.TypesInfo.Uses[id]
}
func (o *contextOrigins) assign(id *ast.Ident, expr ast.Expr) {
	obj := o.object(id)
	if obj == nil {
		return
	}
	if contextType(obj.Type(), o.target) {
		o.assignments[obj] = append(o.assignments[obj], expr)
	}
	if o.requests[obj] {
		o.requestAssignments[obj] = append(o.requestAssignments[obj], expr)
	}
}
func (o *contextOrigins) collectAssignments() {
	o.visit(func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, left := range n.Lhs {
				id, ok := left.(*ast.Ident)
				if !ok {
					continue
				}
				var expr ast.Expr
				if len(n.Rhs) == len(n.Lhs) {
					expr = n.Rhs[i]
				} else if len(n.Rhs) == 1 {
					expr = n.Rhs[0]
				}
				o.assign(id, expr)
			}
		case *ast.ValueSpec:
			for i, id := range n.Names {
				var expr ast.Expr
				if len(n.Values) == len(n.Names) {
					expr = n.Values[i]
				} else if len(n.Values) == 1 {
					expr = n.Values[0]
				}
				o.assign(id, expr)
			}
		}
		return true
	})
}
func calledObject(p *packages.Package, expr ast.Expr) types.Object {
	switch e := expr.(type) {
	case *ast.Ident:
		return p.TypesInfo.Uses[e]
	case *ast.SelectorExpr:
		return p.TypesInfo.Uses[e.Sel]
	case *ast.ParenExpr:
		return calledObject(p, e.X)
	}
	return nil
}
func contextDerivation(obj types.Object) bool {
	if obj == nil || obj.Pkg() == nil {
		return false
	}
	if _, ok := contextDecorators[objectKey(obj)]; ok {
		return true
	}
	if obj.Pkg().Path() != "context" {
		return false
	}
	switch obj.Name() {
	case "WithCancel", "WithTimeout", "WithDeadline", "WithValue", "WithoutCancel", "WithCancelCause", "WithTimeoutCause", "WithDeadlineCause":
		return true
	}
	return false
}
func (o *contextOrigins) allowed(expr ast.Expr, visiting map[types.Object]bool) bool {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return o.allowed(e.X, visiting)
	case *ast.CallExpr:
		return o.requestContext(e) || contextDerivation(calledObject(o.p, e.Fun)) && len(e.Args) > 0 && o.allowed(e.Args[0], visiting)
	case *ast.Ident:
		obj := o.p.TypesInfo.Uses[e]
		if o.roots[obj] {
			return true
		}
		if obj == nil || obj.Pos() < o.lit.Pos() || obj.Pos() > o.lit.End() || visiting[obj] || len(o.assignments[obj]) == 0 {
			return false
		}
		visiting[obj] = true
		defer delete(visiting, obj)
		for _, value := range o.assignments[obj] {
			if !o.allowed(value, visiting) {
				return false
			}
		}
		return true
	}
	return false
}
func inspectLiteralContexts(p *packages.Package, lit *ast.FuncLit, sig *types.Signature, target *types.Interface) []string {
	origins := newContextOrigins(p, lit, sig, target)
	findings := inspectContextAssignments(&origins)
	return append(findings, inspectLiteralExpressions(&origins)...)
}

func newContextOrigins(p *packages.Package, lit *ast.FuncLit, sig *types.Signature, target *types.Interface) contextOrigins {
	origins := contextOrigins{p: p, lit: lit, roots: map[types.Object]bool{}, requests: map[types.Object]bool{}, target: target, assignments: map[types.Object][]ast.Expr{}, requestAssignments: map[types.Object][]ast.Expr{}}
	for i := 0; i < sig.Params().Len(); i++ {
		param := sig.Params().At(i)
		if contextType(param.Type(), target) {
			origins.roots[param] = true
		}
		if requestType(param.Type()) {
			origins.requests[param] = true
		}
	}
	origins.collectAssignments()
	return origins
}

func inspectLiteralExpressions(origins *contextOrigins) []string {
	var findings []string
	origins.visit(func(n ast.Node) bool {
		expr, ok := n.(ast.Expr)
		if ok {
			if finding := inspectLiteralExpression(origins, expr); finding != "" {
				findings = append(findings, finding)
			}
		}
		return true
	})
	return findings
}

func inspectLiteralExpression(origins *contextOrigins, expr ast.Expr) string {
	p := origins.p
	if isTypeName(p, expr) {
		return ""
	}
	if call, ok := expr.(*ast.CallExpr); ok {
		if nonCanonicalRequestCall(p, call) {
			return fmt.Sprintf("%s: non-canonical request context call; write r.Context() / r.WithContext(ctx)", p.Fset.Position(expr.Pos()))
		}
		if origins.invalidRequestWithContext(call) {
			return fmt.Sprintf("%s: request expression is not derived from its own parameter", p.Fset.Position(expr.Pos()))
		}
	}
	if p.TypesInfo.Types[expr].IsType() || !contextType(p.TypesInfo.TypeOf(expr), origins.target) || origins.allowed(expr, map[types.Object]bool{}) {
		return ""
	}
	return fmt.Sprintf("%s: %s", p.Fset.Position(expr.Pos()), contextReason(origins, expr))
}

func isTypeName(p *packages.Package, expr ast.Expr) bool {
	id, ok := expr.(*ast.Ident)
	if !ok {
		return false
	}
	_, typeName := p.TypesInfo.Uses[id].(*types.TypeName)
	return p.TypesInfo.Defs[id] != nil || typeName
}

func contextReason(origins *contextOrigins, expr ast.Expr) string {
	id, ok := expr.(*ast.Ident)
	if !ok {
		return "context expression is not derived from the bound callback"
	}
	obj := origins.p.TypesInfo.Uses[id]
	if obj == nil || obj.Pos() >= origins.lit.Pos() && obj.Pos() <= origins.lit.End() {
		return "context expression is not derived from the bound callback"
	}
	return "captured context outside bound callback: " + id.Name
}

func inspectContextAssignments(origins *contextOrigins) []string {
	var findings []string
	for obj, values := range origins.assignments {
		for _, value := range values {
			if !origins.allowed(value, map[types.Object]bool{}) {
				findings = append(findings, fmt.Sprintf("%s: context assignment is not derived from the bound callback: %s", origins.p.Fset.Position(obj.Pos()), obj.Name()))
			}
		}
	}
	for obj, values := range origins.requestAssignments {
		for _, value := range values {
			if !origins.requestDerivation(value) {
				findings = append(findings, fmt.Sprintf("%s: request assignment is not derived from its own parameter: %s", origins.p.Fset.Position(obj.Pos()), obj.Name()))
			}
		}
	}
	return findings
}
