package api

import (
	"context"
	"database/sql"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/mcp"
	"github.com/validmind/atryum/internal/netguard"
	"github.com/validmind/atryum/internal/store"
)

// Shortcut story 20346: the operator service follows its client's network
// rule. With a PublicOnly client (pkg/atryum's WithPublicUpstreamsOnly), a
// server registered on loopback gets no request from saving it (OAuth
// discovery), Check Connection, or Connect (OAuth discovery again).

// loopbackUpstream answers as an MCP server, its own OAuth server when
// oauth is set, and counts the requests it gets.
func loopbackUpstream(t *testing.T, oauth bool) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	var srv *httptest.Server
	mux := http.NewServeMux()
	if oauth {
		addOAuth(mux, func() string { return srv.URL })
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"` + mcp.DefaultMCPProtocolVersion + `","capabilities":{},"serverInfo":{"name":"x","version":"1"}}}`))
	})
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); mux.ServeHTTP(w, r) }))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func addOAuth(mux *http.ServeMux, base func() string) {
	mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"resource":"x","authorization_servers":["` + base() + `"]}`))
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"authorization_endpoint":"` + base() + `/auth","token_endpoint":"` + base() + `/token","registration_endpoint":"` + base() + `/register"}`))
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"client_id":"registered","token_endpoint_auth_method":"none"}`))
	})
}

// operatorFlowHits runs two operator flows on loopback upstreams through an
// operator service whose client is client: save and Check Connection for a
// server without OAuth, save and Connect for one that is its own OAuth
// server. It returns the requests each step made to its upstream.
func operatorFlowHits(t *testing.T, client *mcp.Client) map[string]int64 {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := store.InitDB(db); err != nil {
		t.Fatal(err)
	}
	svc := NewServerOperatorService(store.NewServerRepo(db), store.NewOAuthRepo(db), client, 5*time.Second, "")
	ctx := context.Background()
	steps := map[string]int64{}
	for _, oauth := range []bool{false, true} {
		upstream, hits := loopbackUpstream(t, oauth)
		name := map[bool]string{false: "plain", true: "oauth"}[oauth]
		last := int64(0)
		step := func(what string) {
			now := hits.Load()
			steps[name+" "+what] = now - last
			last = now
		}
		if _, err := svc.Upsert(ctx, name, OperatorServerUpsertRequest{Mode: "http", BaseURL: upstream.URL}); err != nil {
			t.Fatalf("Upsert: %v", err)
		}
		step("save")
		if oauth {
			_, _ = svc.StartConnect(ctx, name, "http://atryum.test/")
			step("connect")
		} else {
			_, _ = svc.Test(ctx, name)
			step("check connection")
		}
	}
	return steps
}

func TestOperatorServiceFollowsAPublicOnlyClient(t *testing.T) {
	for step, n := range operatorFlowHits(t, mcp.NewGuardedHTTPClient(netguard.PublicOnly)) {
		if n != 0 {
			t.Errorf("%s: the loopback upstream got %d request(s), want 0", step, n)
		}
	}
	// The same flow with the default client reaches the upstream at every
	// step, so the zeros above are the guard's doing.
	for step, n := range operatorFlowHits(t, mcp.NewHTTPClient()) {
		if n == 0 {
			t.Errorf("%s with the default client: no request reached the upstream", step)
		}
	}
}

// Every OAuth registry the operator handlers build follows the client's
// rule: a call to authprovider.NewRegistry() (the default rule) in this
// package's code would let discovery and client registration skip the guard,
// in a flow (the OAuth callback) the test above doesn't reach.
func TestOperatorHandlersBuildRegistriesForTheClientsRule(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "authprovider" && sel.Sel.Name == "NewRegistry" {
				t.Errorf("%s: authprovider.NewRegistry() ignores the client's network rule; use NewRegistryFor(s.client.Network())", fset.Position(call.Pos()))
			}
			return true
		})
	}
}
