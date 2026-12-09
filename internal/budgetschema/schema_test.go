package budgetschema

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vektah/gqlparser/v2/ast"
)

func TestRootQueryFieldsUseGraphQLSyntaxInsteadOfLineBoundaries(t *testing.T) {
	directory := t.TempDir()
	schemas := map[string]string{
		"public.graphql": `extend type Query { config: Config! }
   type Config { platformId: ID! languages: [String!]! }
   """A description containing type Query { invented: String }"""
   type Described { fake: String }
   extend type Query { node(id: ID!, filter: JSON = {note:"braces } # are data"}): Node }`,
		"viewer.graphql": `type Query {
    spaces(first: Int = 20): SpaceConnection!
   }
   extend type Query { viewer: Viewer! }
   type Viewer { id: ID! settings: JSON }
 scalar JSON
 type Node {id: ID!}
 type SpaceConnection {totalCount: Int!}`,
	}
	for name, source := range schemas {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
	}
	schema, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	fields := Fields(schema, ast.Query)
	if strings.Join(fields, ",") != "config,node,spaces,viewer" {
		t.Fatalf("root fields=%v", fields)
	}
}

func TestRootQueryFieldsUsesSchemaQueryAliasAcrossNestedDirectories(t *testing.T) {
	directory := t.TempDir()
	nested := filepath.Join(directory, "nested")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "schema.graphql"), []byte(`schema { query: Root } type Query { ignored: String }`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "root.graphql"), []byte(`extend type Root { actual: String } type Root { first: String }`), 0o600); err != nil {
		t.Fatal(err)
	}
	schema, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	fields := Fields(schema, ast.Query)
	if strings.Join(fields, ",") != "actual,first" {
		t.Fatalf("root fields=%v", fields)
	}
}

func TestRootQueryFieldsRejectInvalidSources(t *testing.T) {
	if _, err := Load("\x00"); err == nil {
		t.Fatal("invalid SDL root accepted")
	}
	if _, err := Load(t.TempDir()); err == nil {
		t.Fatal("absent SDL accepted")
	}
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "broken.graphql"), []byte("type Query {"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(directory); err == nil {
		t.Fatal("invalid SDL accepted")
	}
	if err := os.Remove(filepath.Join(directory, "broken.graphql")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(directory, "missing.graphql"), filepath.Join(directory, "missing-target.graphql")); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(directory); err == nil {
		t.Fatal("unreadable SDL accepted")
	}
}

func TestFieldsExcludeIntrospectionAndUnservedOperations(t *testing.T) {
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "query.graphql"), []byte(`type Query {viewer: String}`), 0o600); err != nil {
		t.Fatal(err)
	}
	schema, err := Load(directory)
	if err != nil {
		t.Fatal(err)
	}
	if got := Fields(schema, ast.Query); strings.Join(got, ",") != "viewer" {
		t.Fatalf("query fields=%v", got)
	}
	if len(Fields(schema, ast.Mutation)) != 0 || len(Fields(schema, ast.Subscription)) != 0 {
		t.Fatal("unserved operation has fields")
	}
}
