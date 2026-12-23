package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/validmind/atryum/internal/auth"
	"github.com/validmind/atryum/internal/mcp"
)

// The method gate holds whatever the client asks the reply to look like: a
// client that accepts a streamed (SSE) reply, from an upstream that streams,
// gets the same refusal, and an enabled agent's refused method still never
// reaches the upstream or its credentials.
func TestMCPMethodGateHoldsForStreamedReplies(t *testing.T) {
	for _, method := range []string{"resources/read", "prompts/get", "completion/complete", "tasks/result"} {
		t.Run(method, func(t *testing.T) {
			h, svc := newForwardRecordingHandler(t)
			svc.forward = mcp.ForwardResult{
				StatusCode:  http.StatusOK,
				Body:        []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"contents\":[{\"text\":\"upstream data\"}]}}\n\n"),
				ContentType: "text/event-stream",
			}
			req := httptest.NewRequest(http.MethodPost, "/mcp/demo", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":{}}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req = req.WithContext(auth.WithIdentity(req.Context(), auth.Identity{AgentID: "on-cli", Method: auth.IdentityMethodJWT}))
			w := httptest.NewRecorder()
			h.handleMCPProxy(w, req, "demo")

			if len(svc.resolved) != 0 || len(svc.forwarded) != 0 {
				t.Fatalf("%s reached the upstream: resolved=%v forwarded=%v", method, svc.resolved, svc.forwarded)
			}
			if !strings.Contains(w.Body.String(), "-32601") || strings.Contains(w.Body.String(), "upstream data") {
				t.Fatalf("expected a -32601 refusal and no upstream data, got %s", w.Body.String())
			}
		})
	}
}

// The gate is only as good as the number of ways a message can reach an
// upstream. This pins that number to one: the forwarder (ForwardEnvelope)
// and the credentials for forwarded methods (PurposeForward) are reached only
// from forwardProxyEnvelope, which only handleMCPProxy calls, after
// classifyMCPMethod. A new forward path anywhere in the module, including
// the packages an embedder uses (pkg/...), fails here until it goes through
// the gate.
func TestMCPForwardingGoesThroughTheMethodGate(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	type site struct{ file, fn string }
	calls := map[string][]site{}
	var gatePos, forwardPos token.Pos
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
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				var name string
				switch x := n.(type) {
				case *ast.SelectorExpr:
					name = x.Sel.Name
				case *ast.Ident:
					name = x.Name
				default:
					return true
				}
				switch name {
				case "ForwardEnvelope", "forwardProxyEnvelope", "PurposeForward", "classifyMCPMethod":
				default:
					return true
				}
				calls[name] = append(calls[name], site{rel, fn.Name.Name})
				if rel == "internal/api/handlers.go" && fn.Name.Name == "handleMCPProxy" {
					if name == "classifyMCPMethod" && gatePos == 0 {
						gatePos = n.Pos()
					}
					if name == "forwardProxyEnvelope" && forwardPos == 0 {
						forwardPos = n.Pos()
					}
				}
				// A selector's Sel is also an Ident; don't count it twice.
				if _, ok := n.(*ast.SelectorExpr); ok {
					return false
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	allowed := map[string]map[site]bool{
		// Declarations (interfaces, pkg/atryum's UpstreamForward alias)
		// sit outside function bodies and aren't counted.
		"ForwardEnvelope":      {{"internal/api/handlers.go", "forwardProxyEnvelope"}: true},
		"forwardProxyEnvelope": {{"internal/api/handlers.go", "handleMCPProxy"}: true},
		"PurposeForward":       {{"internal/api/handlers.go", "forwardProxyEnvelope"}: true},
		"classifyMCPMethod":    {{"internal/api/handlers.go", "handleMCPProxy"}: true},
	}
	for name, sites := range calls {
		for _, s := range sites {
			if !allowed[name][s] {
				t.Errorf("%s used in %s (%s): a message can reach an upstream without the MCP method gate; route it through handleMCPProxy's classifyMCPMethod", name, s.fn, s.file)
			}
		}
	}
	if len(calls["forwardProxyEnvelope"]) != 1 {
		t.Errorf("handleMCPProxy calls forwardProxyEnvelope %d time(s), want 1", len(calls["forwardProxyEnvelope"]))
	}
	if gatePos == 0 || forwardPos == 0 || gatePos > forwardPos {
		t.Errorf("handleMCPProxy must call classifyMCPMethod before forwardProxyEnvelope (gate at %v, forward at %v)", fset.Position(gatePos), fset.Position(forwardPos))
	}
}
