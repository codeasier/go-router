package dispatcher

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// Keep the M1.3 no-bypass contract executable. Transport implementations (the
// strict proxy and first-party Codex sender), asset fetches, OAuth and controller
// I/O are not protocol adapters. Injected send/exchange callbacks must be called
// inside the dispatcher's one-shot boundary, too.
func TestProviderAdaptersUseDispatcher(t *testing.T) {
	root := ".."
	files := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		pkg := filepath.Base(filepath.Dir(path))
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") ||
			(!strings.HasSuffix(pkg, "flight") && pkg != "singlepilot" && pkg != "syntheticchat" && pkg != "antigravityimage" && pkg != "openaichat") || pkg == "singlepilot" && entry.Name() == "proxy.go" {
			return nil
		}
		file, err := parser.ParseFile(files, path, nil, 0)
		if err != nil {
			return err
		}
		var walk func(ast.Node, bool)
		walk = func(node ast.Node, inside bool) {
			if node == nil {
				return
			}
			if call, ok := node.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					receiver, _ := sel.X.(*ast.Ident)
					boundary := receiver != nil && receiver.Name == "attempt"
					if sel.Sel.Name == "RoundTrip" && !boundary {
						t.Errorf("direct adapter transport at %s", files.Position(call.Pos()))
					}
					if sel.Sel.Name == "Do" {
						t.Errorf("adapter client/loop bypass at %s", files.Position(call.Pos()))
					}
					if sel.Sel.Name == "send" && receiver != nil && (receiver.Name == "h" || receiver.Name == "b") && !inside {
						t.Errorf("unfenced injected sender at %s", files.Position(call.Pos()))
					}
					if boundary && (sel.Sel.Name == "Send" || sel.Sel.Name == "Exchange") {
						inside = true
					}
				}
				if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "exchange" && !inside {
					t.Errorf("unfenced exchange at %s", files.Position(call.Pos()))
				}
			}
			ast.Inspect(node, func(child ast.Node) bool {
				if child == node {
					return true
				}
				walk(child, inside)
				return false
			})
		}
		walk(file, false)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
