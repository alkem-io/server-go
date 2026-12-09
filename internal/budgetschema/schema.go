package budgetschema

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
)

const ServedDirectory = "internal/adapter/graphql/schema"

func Load(directory string) (*ast.Schema, error) {
	var sources []*ast.Source
	err := filepath.WalkDir(directory, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".graphql") {
			return nil
		}
		body, err := os.ReadFile(path) //nolint:gosec // repository SDL directory, or a test fixture
		if err != nil {
			return err
		}
		sources = append(sources, &ast.Source{Name: path, Input: string(body)})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("no SDL files in %q", directory)
	}
	return gqlparser.LoadSchema(sources...)
}

func Fields(schema *ast.Schema, operation ast.Operation) []string {
	var root *ast.Definition
	switch operation {
	case ast.Query:
		root = schema.Query
	case ast.Mutation:
		root = schema.Mutation
	}
	if root == nil {
		return nil
	}
	fields := make([]string, 0, len(root.Fields))
	for _, field := range root.Fields {
		if !strings.HasPrefix(field.Name, "__") {
			fields = append(fields, field.Name)
		}
	}
	slices.Sort(fields)
	return fields
}
