package http

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMCPToolSchemasMatchDecoderKeys(t *testing.T) {
	for _, tool := range mcpTools {
		t.Run(tool.Name, func(t *testing.T) {
			var schema struct{ Properties map[string]json.RawMessage }
			require.NoError(t, json.Unmarshal(tool.InputSchema, &schema))
			keys := mcpDecoderKeys(t, tool)
			require.NotEmpty(t, keys)
			require.ElementsMatch(t, slices.Collect(maps.Keys(schema.Properties)), keys)
		})
	}
}

func mcpDecoderKeys(t *testing.T, tool mcpTool) []string {
	t.Helper()
	function := runtime.FuncForPC(reflect.ValueOf(tool.call).Pointer())
	path, start := function.FileLine(function.Entry())
	files := token.NewFileSet()
	source, err := parser.ParseFile(files, filepath.Base(path), nil, 0)
	require.NoError(t, err)
	var decoder ast.Node
	ast.Inspect(source, func(node ast.Node) bool {
		switch node.(type) {
		case *ast.FuncDecl, *ast.FuncLit:
			if files.Position(node.Pos()).Line == start {
				decoder = node
			}
		}
		return decoder == nil
	})
	require.NotNil(t, decoder, "find tool decoder at %s:%d", path, start)
	var keys []string
	ast.Inspect(decoder, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok || len(keys) != 0 || len(call.Args) < 3 {
			return keys == nil
		}
		name, ok := call.Fun.(*ast.SelectorExpr)
		arguments, raw := call.Args[0].(*ast.Ident)
		if !ok || !raw || name.Sel.Name != "DecodeStrictJSON" || arguments.Name != "arguments" {
			return true
		}
		for _, arg := range call.Args[2:] {
			field, ok := arg.(*ast.BasicLit)
			require.True(t, ok, "decoder key must be a literal")
			key, err := strconv.Unquote(field.Value)
			require.NoError(t, err)
			keys = append(keys, key)
		}
		return false
	})
	return keys
}
