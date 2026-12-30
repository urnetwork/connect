package connect

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// A deprecated setting stays so that a program written against an earlier
// release still builds. Its comment says that it has no effect, so nothing in
// the package may set or read it.
func TestDeprecatedSettingsHaveNoReader(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fileSet := token.NewFileSet()
	files := []*ast.File{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fileSet, name, nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}

	deprecated := map[string]bool{}
	for _, file := range files {
		ast.Inspect(file, func(node ast.Node) bool {
			field, ok := node.(*ast.Field)
			if ok && strings.HasPrefix(field.Doc.Text(), "Deprecated: has no effect") {
				for _, name := range field.Names {
					deprecated[name.Name] = true
				}
			}
			return true
		})
	}
	if !deprecated["SendPeerAudits"] {
		t.Fatal("the deprecated settings were not found by their comment")
	}

	for _, file := range files {
		ast.Inspect(file, func(node ast.Node) bool {
			var name *ast.Ident
			switch node := node.(type) {
			case *ast.SelectorExpr:
				name = node.Sel
			case *ast.KeyValueExpr:
				name, _ = node.Key.(*ast.Ident)
			}
			if name != nil && deprecated[name.Name] {
				t.Errorf("%s uses the deprecated setting %s", fileSet.Position(name.Pos()), name.Name)
			}
			return true
		})
	}
}
