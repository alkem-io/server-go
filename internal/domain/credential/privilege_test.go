package credential_test

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

// A caller in another package type-checks against the real credential package: it can read a generated privilege but
// cannot reassign one, so no package can change what a privilege means for every other caller.
func TestCallerCannotReassignAGeneratedPrivilege(t *testing.T) {
	loaded, err := packages.Load(&packages.Config{Mode: packages.NeedName | packages.NeedTypes},
		"github.com/alkem-io/server-go/internal/domain/credential")
	require.NoError(t, err)
	require.Len(t, loaded, 1)
	require.Empty(t, loaded[0].Errors)
	credential := loaded[0].Types

	// check returns every type error the caller's body produces.
	check := func(body string) error {
		fset := token.NewFileSet()
		src := "package caller\n\nimport \"github.com/alkem-io/server-go/internal/domain/credential\"\n\nfunc f() {\n" + body + "\n}\n"
		file, err := parser.ParseFile(fset, "caller.go", src, 0)
		require.NoError(t, err)
		var errs []error
		conf := types.Config{
			Error:    func(err error) { errs = append(errs, err) },
			Importer: importerFunc(func(string) (*types.Package, error) { return credential, nil }),
		}
		_, _ = conf.Check("caller", fset, []*ast.File{file}, nil)
		return errors.Join(errs...)
	}

	require.NoError(t, check("_ = credential.PrivilegeRead()"))
	err = check("credential.PrivilegeRead = credential.PrivilegeUpdate")
	require.ErrorContains(t, err, "cannot assign to credential.PrivilegeRead")
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }
