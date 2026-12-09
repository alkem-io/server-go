// check-go-literals emits literal strings and compile-time string concatenations
// from the Go files named on its command line.
package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"strconv"
)

type literal struct {
	Path  string `json:"path"`
	Value string `json:"value"`
	Unit  string `json:"unit"`
	Line  int    `json:"line"`
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(paths []string, stdout, stderr io.Writer) int {
	encoder := json.NewEncoder(stdout)
	for _, path := range paths {
		if err := scan(path, encoder); err != nil {
			_, _ = fmt.Fprintln(stderr, "check-go-literals:", err)
			return 2
		}
	}
	return 0
}

func scan(path string, encoder *json.Encoder) error {
	positions := token.NewFileSet()
	file, err := parser.ParseFile(positions, path, nil, 0)
	if err != nil {
		return err
	}
	return walk(file, positions, path, encoder)
}

func walk(file *ast.File, positions *token.FileSet, path string, encoder *json.Encoder) error {
	emit := func(expression ast.Expr, value string) error {
		return encoder.Encode(literal{Path: path, Value: value, Unit: declaration(file, expression.Pos()), Line: positions.Position(expression.Pos()).Line})
	}
	var emitErr error
	ast.Inspect(file, func(node ast.Node) bool {
		if emitErr != nil {
			return false
		}
		switch expression := node.(type) {
		case *ast.BinaryExpr:
			if expression.Op == token.ADD {
				if value, ok := stringValue(expression); ok {
					emitErr = emit(expression, value)
					return false
				}
			}
		case *ast.BasicLit:
			if expression.Kind == token.STRING {
				value, _ := strconv.Unquote(expression.Value) // ParseFile has already validated string tokens.
				emitErr = emit(expression, value)
			}
		}
		return true
	})
	return emitErr
}

func stringValue(expression ast.Expr) (string, bool) {
	switch expression := expression.(type) {
	case *ast.ParenExpr:
		return stringValue(expression.X)
	case *ast.BasicLit:
		if expression.Kind != token.STRING {
			return "", false
		}
		value, err := strconv.Unquote(expression.Value)
		return value, err == nil
	case *ast.BinaryExpr:
		if expression.Op != token.ADD {
			return "", false
		}
		left, leftOK := stringValue(expression.X)
		right, rightOK := stringValue(expression.Y)
		return left + right, leftOK && rightOK
	default:
		return "", false
	}
}

func declaration(file *ast.File, pos token.Pos) string {
	for _, decl := range file.Decls {
		if pos < decl.Pos() || pos > decl.End() {
			continue
		}
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			return decl.Name.Name
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				if pos < spec.Pos() || pos > spec.End() {
					continue
				}
				switch spec := spec.(type) {
				case *ast.ValueSpec:
					return spec.Names[0].Name
				case *ast.TypeSpec:
					return spec.Name.Name
				}
			}
		}
	}
	return "<package>"
}
