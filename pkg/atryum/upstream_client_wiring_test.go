package atryum

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Shortcut story 20346: WithPublicUpstreamsOnly holds only if every upstream
// connection goes through the one client options.upstreamClient builds.
// This fails if the server stops using it, or if any other code in the
// module builds an MCP client of its own.
func TestServerUsesTheOptionsUpstreamClient(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	upstreamClientCalls := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "node_modules", ".git", "ui", "website":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				switch name := sel.Sel.Name; {
				case name == "NewHTTPClient" || name == "NewGuardedHTTPClient":
					// Only the option's builder makes the client; mcp's own
					// NewHTTPClient wraps NewGuardedHTTPClient.
					allowed := (rel == "pkg/atryum/options.go" && fn.Name.Name == "upstreamClient") ||
						(rel == "internal/mcp/client.go" && fn.Name.Name == "NewHTTPClient")
					if !allowed {
						t.Errorf("%s: %s builds an MCP client outside options.upstreamClient, which WithPublicUpstreamsOnly can't guard", fset.Position(call.Pos()), name)
					}
				case name == "upstreamClient" && rel == "pkg/atryum/atryum.go" && fn.Name.Name == "runServer":
					upstreamClientCalls++
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if upstreamClientCalls != 1 {
		t.Fatalf("runServer calls o.upstreamClient() %d time(s), want 1", upstreamClientCalls)
	}
}
