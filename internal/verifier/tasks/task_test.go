package tasks

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Workers claim priority tasks via a query that sorts on type, so the
// priority order must match lexicographical order.
func TestPriorityTypes_Sorted(t *testing.T) {
	assert.True(
		t,
		slices.IsSorted(PriorityTypes),
		"priority types (%v) must be in lexicographical order",
		PriorityTypes,
	)

	assert.NotContains(t, PriorityTypes, Primary, "workers never claim the primary task")
}

// AllTypes must list every Type constant in this package’s source, so that
// code that iterates over it covers every task type.
func TestAllTypes_Complete(t *testing.T) {
	assert.ElementsMatch(t, findTypeConstants(t), AllTypes)
}

func TestWorkerTypes(t *testing.T) {
	workerTypes := WorkerTypes()

	assert.NotContains(t, workerTypes, Primary, "workers never claim the primary task")
	assert.ElementsMatch(t, AllTypes.ToSlice(), append(slices.Clone(workerTypes.ToSlice()), Primary))
	assert.Subset(t, workerTypes, PriorityTypes)
}

// findTypeConstants returns the values of all constants that this package’s
// non-test source files declare with type Type.
func findTypeConstants(t *testing.T) []Type {
	entries, err := os.ReadDir(".")
	require.NoError(t, err)

	fset := token.NewFileSet()

	var found []Type

	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}

		file, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err, "parsing %#q", name)

		for _, decl := range file.Decls {
			genDecl, ok := decl.(*ast.GenDecl)
			if !ok || genDecl.Tok != token.CONST {
				continue
			}

			for _, spec := range genDecl.Specs {
				valueSpec := spec.(*ast.ValueSpec)

				typeIdent, ok := valueSpec.Type.(*ast.Ident)
				if !ok || typeIdent.Name != "Type" {
					continue
				}

				require.Len(
					t,
					valueSpec.Values,
					len(valueSpec.Names),
					"each %v constant should have an explicit value",
					valueSpec.Names,
				)

				for _, value := range valueSpec.Values {
					require.IsType(t, &ast.BasicLit{}, value, "%#q: Type constants should be string literals", name)

					str, err := strconv.Unquote(value.(*ast.BasicLit).Value)
					require.NoError(t, err)

					found = append(found, Type(str))
				}
			}
		}
	}

	require.NotEmpty(t, found, "should find Type constants")

	return found
}
