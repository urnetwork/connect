package connect

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// The browser build logs a failed fetch to the console with println, outside
// the Logger. It printed the request's url whole, with the space's EnvSecret
// path and the query, where every other request line names only the scheme
// and host (logRequestUrl). The js file does not build here, so this reads it:
// no log call in it may take request.URL whole.
func TestJsFetchLogLinesNameNoPathOrQuery(t *testing.T) {
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, "net_http_platform_js.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	// request.URL, or a call on it such as request.URL.String()
	wholeUrl := func(expr ast.Expr) bool {
		if call, ok := expr.(*ast.CallExpr); ok {
			if selector, ok := call.Fun.(*ast.SelectorExpr); ok {
				expr = selector.X
			}
		}
		selector, ok := expr.(*ast.SelectorExpr)
		if !ok || selector.Sel.Name != "URL" {
			return false
		}
		ident, ok := selector.X.(*ast.Ident)
		return ok && ident.Name == "request"
	}
	logCalls := 0
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		name := ""
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			name = fun.Name
		case *ast.SelectorExpr:
			name = fun.Sel.Name
		}
		switch name {
		case "println", "print", "Infof", "Warningf", "Errorf", "Info", "Warning", "Error":
		default:
			return true
		}
		logCalls += 1
		for _, arg := range call.Args {
			if wholeUrl(arg) {
				t.Errorf("%s: a log line takes the request's url whole", fileSet.Position(arg.Pos()))
			}
		}
		return true
	})
	if logCalls == 0 {
		t.Fatal("found no log call in net_http_platform_js.go")
	}
}
