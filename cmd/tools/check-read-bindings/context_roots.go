package main

import (
	"go/ast"
	"go/types"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/packages"
)

func inspectContextRoots(pkgs []*packages.Package) (map[string][]string, []string) {
	observed := map[string][]string{}
	var findings []string
	for _, p := range pkgs {
		for i, file := range p.Syntax {
			if !handwritten(p, i) {
				continue
			}
			display := filepath.Base(p.CompiledGoFiles[i])
			if p.PkgPath != postgresPackage {
				display = strings.TrimPrefix(p.PkgPath, module) + "/" + display
			}
			for _, decl := range file.Decls {
				name := display
				entry := false
				if fn, ok := decl.(*ast.FuncDecl); ok {
					name = functionName(p, display, fn)
					entry = p.Name == "main" && fn.Recv == nil && fn.Name.Name == "main"
				}
				ast.Inspect(decl, func(n ast.Node) bool {
					id, ok := n.(*ast.Ident)
					if !ok {
						return true
					}
					obj := p.TypesInfo.Uses[id]
					if freshContextRoot(obj) {
						observed[name] = append(observed[name], obj.Name())
						if !entry {
							findings = append(findings, p.Fset.Position(id.Pos()).String()+": fresh root context outside main: "+name)
						}
					}
					return true
				})
			}
		}
	}
	return observed, findings
}

func freshContextRoot(obj types.Object) bool {
	_, ok := obj.(*types.Func)
	return ok && obj.Pkg() != nil && obj.Pkg().Path() == "context" && (obj.Name() == "Background" || obj.Name() == "TODO")
}
