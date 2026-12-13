// check-file-reference-go reports locator finders and carrier writes in Go syntax.
package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"strconv"
	"strings"
)

type request struct {
	Paths   []string
	Queries []string
}

type finding struct {
	Path     string
	Line     int
	Function string
	Query    string
	Admitted bool
}

var admissions = map[string]bool{
	"referenceCreatedFiles": true, "referenceRequestFiles": true, "ownProfileDescription": true,
	"ownFileTexts": true, "ownTexts": true, "copyTextFiles": true, "admitContentFiles": true,
	"admitLinkedFile": true, "admitLinkedFiles": true, "admitChoiceText": true,
}

var finders = map[string]string{
	"strings": " CutPrefix TrimPrefix HasPrefix Contains Index ",
	"bytes":   " Index Contains HasPrefix ",
	"regexp":  " MustCompile Compile Match MatchString ",
}

var uuidPattern = regexp.MustCompile(`\[[0-9a-fA-F-]+\]\{36\}|\{8\}.*\{12\}`)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	var input request
	if err := json.NewDecoder(os.Stdin).Decode(&input); err != nil {
		return err
	}
	queries := make(map[string]bool, len(input.Queries))
	for _, name := range input.Queries {
		queries[name] = true
	}
	set := token.NewFileSet()
	results := []finding{}
	for _, path := range input.Paths {
		file, err := parser.ParseFile(set, path, nil, 0)
		if err != nil {
			return err
		}
		imports := importNames(file)
		ast.Inspect(file, func(node ast.Node) bool {
			if call, ok := node.(*ast.CallExpr); ok && findsLocator(call, imports) {
				results = append(results, finding{Path: path, Line: set.Position(call.Pos()).Line})
			}
			return true
		})
		if strings.Contains(path, "/internal/adapter/postgres/") {
			for _, node := range file.Decls {
				if function, ok := node.(*ast.FuncDecl); ok && function.Body != nil {
					results = append(results, carrierWrites(path, function, queries)...)
				}
			}
		}
	}
	return json.NewEncoder(os.Stdout).Encode(results)
}

func importNames(file *ast.File) map[string]string {
	names := make(map[string]string)
	for _, spec := range file.Imports {
		path, _ := strconv.Unquote(spec.Path.Value)
		if _, ok := finders[path]; ok {
			name := path
			if spec.Name != nil {
				name = spec.Name.Name
			}
			names[name] = path
		}
	}
	return names
}

func findsLocator(call *ast.CallExpr, imports map[string]string) bool {
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	receiver, ok := selector.X.(*ast.Ident)
	if !ok || !strings.Contains(finders[imports[receiver.Name]], " "+selector.Sel.Name+" ") {
		return false
	}
	found := false
	for _, arg := range call.Args {
		ast.Inspect(arg, func(node ast.Node) bool {
			if lit, ok := node.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				value, _ := strconv.Unquote(lit.Value)
				found = found || strings.Contains(value, "/api/files/") || strings.Contains(value, "/api/private/rest/storage/document/") || uuidPattern.MatchString(value)
			}
			return !found
		})
		if found {
			return true
		}
	}
	return false
}

func carrierWrites(path string, function *ast.FuncDecl, queries map[string]bool) []finding {
	called := map[string]bool{}
	admitted := false
	ast.Inspect(function.Body, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.CallExpr:
			admitted = admitted || admissions[expressionName(node.Fun)]
		case *ast.SelectorExpr: // a method value may be passed as a callback
			if queries[node.Sel.Name] {
				called[node.Sel.Name] = true
			}
		}
		return true
	})
	result := make([]finding, 0, len(called))
	for query := range called {
		result = append(result, finding{Path: path, Function: function.Name.Name, Query: query, Admitted: admitted})
	}
	return result
}

func expressionName(expr ast.Expr) string {
	switch expr := expr.(type) {
	case *ast.Ident:
		return expr.Name
	case *ast.SelectorExpr:
		return expr.Sel.Name
	}
	return ""
}
