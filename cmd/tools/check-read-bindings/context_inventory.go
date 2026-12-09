package main

import (
	"fmt"
	"go/ast"
	"go/types"
	"path/filepath"

	"golang.org/x/tools/go/packages"
)

// These existing decorators preserve the first argument's scope; their results
// are allowed only when that argument already has permitted provenance.
var contextDecorators = map[string]string{
	module + "internal/app.WithBootFields":        "Validated operation lookahead hints without a new context root.",
	module + "internal/app.WithActor":             "Explicit authenticated, anonymous or service pair binding.",
	module + "internal/app.WithSessionResolution": "Canonical cookie-session resolution attached by Auth without a new context root.",
	module + "internal/app.WithClientIP":          "Canonical client address attached by inbound middleware.",
	module + "internal/app.WithServiceCaller":     "Authenticated internal-service marker attached at its inbound boundary.",
	module + "internal/app.WithVerdictCache":      "Request-local verdict cache without a new context root.",
	module + "internal/app.WithRequestLogger":     "Contextual request logger without a new context root.",

	"github.com/99designs/gqlgen/graphql.WithPathContext": "Attaches a GraphQL error path to the supplied context.",
}

const cacheLauncher = "golang.org/x/sync/singleflight.Group.DoChan"

// DoChan requires func() (any,error); this sole cache-fill entry detaches caller
// cancellation with a bounded lifetime. It is never allowed within a callback.
const cacheLauncherSite = module + "internal/adapter/storage/cache.go:Cache.cachedFill"

func objectKey(obj types.Object) string {
	if obj == nil || obj.Pkg() == nil {
		return ""
	}
	key := obj.Pkg().Path() + "."
	if sig, ok := obj.Type().(*types.Signature); ok && sig.Recv() != nil {
		t := types.Unalias(sig.Recv().Type())
		if ptr, ok := t.(*types.Pointer); ok {
			t = types.Unalias(ptr.Elem())
		}
		if named, ok := t.(*types.Named); ok {
			key += named.Obj().Name() + "."
		}
	}
	return key + obj.Name()
}

func requestType(t types.Type) bool {
	ptr, ok := types.Unalias(t).(*types.Pointer)
	if !ok {
		return false
	}
	named, ok := types.Unalias(ptr.Elem()).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "net/http" && named.Obj().Name() == "Request"
}

func (o *contextOrigins) requestContext(call *ast.CallExpr) bool {
	if objectKey(calledObject(o.p, call.Fun)) != "net/http.Request.Context" {
		return false
	}
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	receiver, ok := selector.X.(*ast.Ident)
	return ok && o.requests[o.p.TypesInfo.Uses[receiver]]
}

func hasContextParameter(p *packages.Package, lit *ast.FuncLit, target *types.Interface) bool {
	sig := p.TypesInfo.TypeOf(lit).(*types.Signature)
	for i := 0; i < sig.Params().Len(); i++ {
		if contextType(sig.Params().At(i).Type(), target) {
			return true
		}
	}
	return false
}

func contextLiteralAncestors(p *packages.Package, stack []ast.Node, target *types.Interface) bool {
	for _, node := range stack {
		if lit, ok := node.(*ast.FuncLit); ok && hasContextParameter(p, lit, target) {
			return true
		}
	}
	return false
}

func allowedLauncher(p *packages.Package, file *ast.File, stack []ast.Node, target *types.Interface) bool {
	if len(stack) == 0 || contextLiteralAncestors(p, stack, target) {
		return false
	}
	call, ok := stack[len(stack)-1].(*ast.CallExpr)
	if !ok || objectKey(calledObject(p, call.Fun)) != cacheLauncher {
		return false
	}
	for _, node := range stack {
		if fn, ok := node.(*ast.FuncDecl); ok {
			path := p.PkgPath + "/" + filepath.Base(p.Fset.Position(file.Pos()).Filename)
			return functionName(p, path, fn) == cacheLauncherSite
		}
	}
	return false
}

func inspectContextLiterals(p *packages.Package, file *ast.File, target *types.Interface) []string {
	var findings []string
	var stack []ast.Node
	ast.Inspect(file, func(node ast.Node) bool {
		if node == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		if call, ok := node.(*ast.CallExpr); ok && objectKey(calledObject(p, call.Fun)) == cacheLauncher && contextLiteralAncestors(p, stack, target) {
			findings = append(findings, fmt.Sprintf("%s: contextless launcher inside context-scoped callback", p.Fset.Position(call.Pos())))
		}
		if lit, ok := node.(*ast.FuncLit); ok && !allowedLauncher(p, file, stack, target) {
			findings = append(findings, inspectLiteralContexts(p, lit, p.TypesInfo.TypeOf(lit).(*types.Signature), target)...)
		}
		stack = append(stack, node)
		return true
	})
	return findings
}

func (o *contextOrigins) requestDerivation(expr ast.Expr) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok || objectKey(calledObject(o.p, call.Fun)) != "net/http.Request.WithContext" || len(call.Args) != 1 {
		return false
	}
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	receiver, ok := selector.X.(*ast.Ident)
	return ok && o.requests[o.p.TypesInfo.Uses[receiver]] && o.allowed(call.Args[0], map[types.Object]bool{})
}

func nonCanonicalRequestCall(p *packages.Package, call *ast.CallExpr) bool {
	key := objectKey(calledObject(p, call.Fun))
	if key != "net/http.Request.Context" && key != "net/http.Request.WithContext" {
		return false
	}
	_, canonical := call.Fun.(*ast.SelectorExpr)
	return !canonical
}

func (o *contextOrigins) invalidRequestWithContext(call *ast.CallExpr) bool {
	if objectKey(calledObject(o.p, call.Fun)) != "net/http.Request.WithContext" {
		return false
	}
	selector := call.Fun.(*ast.SelectorExpr)
	receiver, ok := selector.X.(*ast.Ident)
	return !ok || !o.requests[o.p.TypesInfo.Uses[receiver]] || len(call.Args) != 1 || !o.allowed(call.Args[0], map[types.Object]bool{})
}
