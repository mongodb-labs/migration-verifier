package tasks

import (
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path"
	"slices"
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
	assert.ElementsMatch(t, findTypeConstants(t), AllTypes.ToSlice())
}

func TestWorkerTaskTypes(t *testing.T) {
	types := WorkerTaskTypes()

	assert.False(t, types.Contains(Primary), "workers never claim the primary task")
	assert.ElementsMatch(t, AllTypes.ToSlice(), append(types.ToSlice(), Primary))
	assert.Subset(t, types.ToSlice(), PriorityTypes)
}

// findTypeConstants returns the values of all package-level constants of type
// Type that this package’s non-test source files declare.
//
// It type-checks those files without their imports, which it replaces with
// empty packages. Code that uses an import thus fails to type-check, but
// Type’s declaration needs no imports, so every Type constant still
// type-checks, however its value is written.
func findTypeConstants(t *testing.T) []Type {
	entries, err := os.ReadDir(".")
	require.NoError(t, err)

	fset := token.NewFileSet()

	var files []*ast.File

	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}

		file, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err, "parsing %#q", name)

		files = append(files, file)
	}

	config := types.Config{
		Importer: emptyImporter{},

		// The empty imports cause errors. Setting an error handler makes the
		// type checker report every error rather than stopping at the first.
		Error: func(error) {},
	}

	pkg, _ := config.Check("tasks", fset, files, nil)

	scope := pkg.Scope()

	typeName := scope.Lookup("Type")
	require.IsType(t, &types.TypeName{}, typeName)

	var found []Type

	for _, name := range scope.Names() {
		constObj, ok := scope.Lookup(name).(*types.Const)
		if !ok || !types.Identical(constObj.Type(), typeName.Type()) {
			continue
		}

		value := constObj.Val()
		require.Equal(t, constant.String, value.Kind(), "%#q’s value should be a string", name)

		found = append(found, Type(constant.StringVal(value)))
	}

	require.NotEmpty(t, found, "should find Type constants")

	return found
}

// emptyImporter imports every package as an empty package.
type emptyImporter struct{}

var _ types.Importer = emptyImporter{}

func (emptyImporter) Import(importPath string) (*types.Package, error) {
	pkg := types.NewPackage(importPath, path.Base(importPath))
	pkg.MarkComplete()

	return pkg, nil
}
