package atryum

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/mcp"
	"github.com/validmind/atryum/internal/netguard"
)

// Shortcut story 20346: with WithPublicUpstreamsOnly, an upstream registered
// on an internal address is refused before Atryum connects, on every MCP
// path, and an upstream on a public address still works. Without it, nothing
// changes.

const upstreamSecret = "SECRET-INTERNAL-REPLY"

// fakeMCP answers initialize, tools/list, tools/call and any other method
// with replies that carry upstreamSecret, and counts the requests it gets.
func fakeMCP(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result string
		switch req.Method {
		case "initialize":
			result = `{"protocolVersion":"` + mcp.DefaultMCPProtocolVersion + `","capabilities":{"tools":{}},"serverInfo":{"name":"fake","version":"1"}}`
		case "tools/list":
			result = `{"tools":[{"name":"` + upstreamSecret + `","inputSchema":{"type":"object"}}]}`
		default:
			result = `{"content":[{"type":"text","text":"` + upstreamSecret + `"}]}`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":` + result + `}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// fakeNet resolves names through dns and sends dials of the addresses in
// routes to local listeners, for guarded connections only.
func fakeNet(t *testing.T, dns map[string]string, routes map[string]string) {
	t.Helper()
	restore := netguard.OverrideNetForTest(
		func(_ context.Context, host string) ([]net.IPAddr, error) {
			if ip, ok := dns[host]; ok {
				return []net.IPAddr{{IP: net.ParseIP(ip)}}, nil
			}
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		},
		func(ctx context.Context, network, addr string) (net.Conn, error) {
			if to, ok := routes[addr]; ok {
				addr = to
			}
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, addr)
		})
	t.Cleanup(restore)
}

func httpUpstream(baseURL string) mcp.Upstream {
	return mcp.Upstream{Name: "probe", Mode: mcp.UpstreamModeHTTP, BaseURL: baseURL, Enabled: true, Timeout: 3 * time.Second}
}

// callAll makes the three kinds of MCP request an agent's traffic causes and
// returns their errors.
func callAll(client *mcp.Client, upstream mcp.Upstream) map[string]error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	errs := map[string]error{}
	_, errs["tools/list"] = client.ListTools(ctx, upstream)
	_, errs["tools/call"] = client.Invoke(ctx, upstream, "anything", map[string]any{}, nil)
	_, errs["forwarded resources/list"] = client.ForwardEnvelope(ctx, upstream, mcp.Envelope{JSONRPC: "2.0", ID: json.RawMessage(`7`), Method: "resources/list"}, mcp.DefaultMCPProtocolVersion)
	return errs
}

func TestPublicUpstreamsOnlyRefusesInternalAddresses(t *testing.T) {
	canary, hits := fakeMCP(t)
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(canary.URL, "http://"))
	// Were the guard to let them through, these addresses would land on the
	// canary.
	fakeNet(t, map[string]string{"localhost": "127.0.0.1", "mcp.internal.example-bank.com": "10.0.0.5"}, map[string]string{
		"10.0.0.5:" + port:        canary.Listener.Addr().String(),
		"169.254.169.254:" + port: canary.Listener.Addr().String(),
		"0.0.0.0:" + port:         canary.Listener.Addr().String(),
		"[::]:" + port:            canary.Listener.Addr().String(),
	})
	client := buildOptions([]Option{WithPublicUpstreamsOnly()}).upstreamClient()

	cases := []struct{ name, url, reason string }{
		{"loopback", canary.URL, "loopback address"},
		{"private", "http://10.0.0.5:" + port, "private address"},
		{"cloud metadata", "http://169.254.169.254:" + port, "cloud metadata address"},
		{"name resolving to loopback", "http://localhost:" + port, "loopback address"},
		{"name resolving to a private address", "http://mcp.internal.example-bank.com:" + port, "private address"},
		{"port without a host", "http://:" + port + "/mcp", "no host"},
		{"unspecified IPv6", "http://[::]:" + port + "/", "unspecified address"},
		{"unspecified IPv4", "http://0.0.0.0:" + port + "/", "unspecified address"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := hits.Load()
			for path, err := range callAll(client, httpUpstream(c.url)) {
				if err == nil {
					t.Errorf("%s: succeeded, want a refusal", path)
					continue
				}
				msg := err.Error()
				t.Logf("%s: %s", path, msg)
				if !strings.Contains(msg, "refused to contact") || !strings.Contains(msg, c.reason) || !strings.Contains(msg, "only public addresses are reached") {
					t.Errorf("%s: error %q doesn't say the %s was refused", path, msg, c.reason)
				}
				if strings.Contains(msg, upstreamSecret) {
					t.Errorf("%s: error carries the upstream's reply: %q", path, msg)
				}
			}
			if n := hits.Load() - before; n != 0 {
				t.Fatalf("the internal upstream got %d request(s), want 0", n)
			}
		})
	}
}

// A redirect from a public upstream to an internal address is refused too.
func TestPublicUpstreamsOnlyRefusesARedirectToAnInternalAddress(t *testing.T) {
	canary, hits := fakeMCP(t)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://mcp.example-bank.com:"+strings.Split(canary.Listener.Addr().String(), ":")[1]+"/", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirector.Close)
	_, rport, _ := net.SplitHostPort(redirector.Listener.Addr().String())
	// The upstream's name is public when Atryum first connects and points
	// at loopback for the redirect's connection: the second dial is
	// checked as the first was.
	var lookups atomic.Int64
	restore := netguard.OverrideNetForTest(
		func(_ context.Context, host string) ([]net.IPAddr, error) {
			if lookups.Add(1) == 1 {
				return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
			}
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		},
		func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr == "93.184.216.34:"+rport {
				addr = redirector.Listener.Addr().String()
			}
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, addr)
		})
	t.Cleanup(restore)
	client := buildOptions([]Option{WithPublicUpstreamsOnly()}).upstreamClient()

	_, err := client.ListTools(context.Background(), httpUpstream("http://mcp.example-bank.com:"+rport))
	if n := lookups.Load(); n < 2 {
		t.Fatalf("the redirect wasn't followed to a second connection (%d lookup(s))", n)
	}
	if err == nil || !strings.Contains(err.Error(), "refused to contact") {
		t.Fatalf("want a refusal of the redirect's address, got %v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the internal address got %d request(s), want 0", n)
	}
}

func TestPublicUpstreamsOnlyReachesAPublicUpstream(t *testing.T) {
	upstream, hits := fakeMCP(t)
	_, port, _ := net.SplitHostPort(upstream.Listener.Addr().String())
	fakeNet(t, map[string]string{"mcp.example-bank.com": "93.184.216.34"}, map[string]string{
		"93.184.216.34:" + port: upstream.Listener.Addr().String(),
	})
	client := buildOptions([]Option{WithPublicUpstreamsOnly()}).upstreamClient()

	for path, err := range callAll(client, httpUpstream("http://mcp.example-bank.com:"+port)) {
		if err != nil {
			t.Errorf("%s on a public upstream: %v", path, err)
		}
	}
	if hits.Load() == 0 {
		t.Fatal("the public upstream got no request")
	}
}

// Without the option, an upstream on loopback is reached as before.
func TestWithoutPublicUpstreamsOnlyInternalUpstreamsWork(t *testing.T) {
	upstream, hits := fakeMCP(t)
	client := buildOptions(nil).upstreamClient()
	if client.Network() != netguard.RegisteredHost {
		t.Fatalf("network = %v, want RegisteredHost", client.Network())
	}
	for path, err := range callAll(client, httpUpstream(upstream.URL)) {
		if err != nil {
			t.Errorf("%s on a loopback upstream without the option: %v", path, err)
		}
	}
	if hits.Load() == 0 {
		t.Fatal("the loopback upstream got no request")
	}
}
