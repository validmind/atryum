package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRefusal(t *testing.T) {
	cases := []struct {
		ip      string
		trusted bool
		refused bool
	}{
		{"127.0.0.1", false, true},
		{"::1", false, true},
		{"::ffff:127.0.0.1", false, true},
		{"10.1.2.3", false, true},
		{"172.16.0.1", false, true},
		{"192.168.1.1", false, true},
		{"169.254.10.10", false, true},
		{"fe80::1", false, true},
		{"fc00::1", false, true},
		{"fd12:3456::1", false, true},
		{"0.0.0.0", false, true},
		{"0.1.2.3", false, true},
		{"::", false, true},
		{"224.0.0.1", false, true},
		{"ff02::1", false, true},
		{"255.255.255.255", false, true},
		{"100.64.0.1", false, true},
		{"100.127.255.254", false, true},
		{"169.254.169.254", false, true},
		{"fd00:ec2::254", false, true},
		// The registered host is trusted on any address but metadata.
		{"127.0.0.1", true, false},
		{"10.1.2.3", true, false},
		{"169.254.169.254", true, true},
		{"::ffff:169.254.169.254", true, true},
		{"fd00:ec2::254", true, true},
		// Public addresses.
		{"93.184.216.34", false, false},
		{"100.128.0.1", false, false},
		{"2606:4700::1111", false, false},
	}
	for _, c := range cases {
		reason := refusal(net.ParseIP(c.ip), c.trusted)
		if (reason != "") != c.refused {
			t.Errorf("refusal(%s, trusted=%t) = %q, want refused=%t", c.ip, c.trusted, reason, c.refused)
		}
	}
}

// withFakeNet makes names resolve through dns, and dials of fake public
// addresses land on a local listener, so a "public" server can be tested
// without leaving the machine.
func withFakeNet(t *testing.T, dns map[string]string, routes map[string]string) *atomic.Int64 {
	t.Helper()
	var dials atomic.Int64
	prevLookup, prevDial := lookupIPAddr, dialContext
	lookupIPAddr = func(_ context.Context, host string) ([]net.IPAddr, error) {
		if ip, ok := dns[host]; ok {
			return []net.IPAddr{{IP: net.ParseIP(ip)}}, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		if to, ok := routes[addr]; ok {
			addr = to
		}
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, addr)
	}
	t.Cleanup(func() { lookupIPAddr, dialContext = prevLookup, prevDial })
	return &dials
}

func TestClientReachesAPublicHost(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer server.Close()
	local := strings.TrimPrefix(server.URL, "http://")
	_, port, _ := net.SplitHostPort(local)
	withFakeNet(t, map[string]string{"auth.example.com": "93.184.216.34"}, map[string]string{"93.184.216.34:" + port: local})

	resp, err := Client("mcp.example.net", 5*time.Second).Get("http://auth.example.com:" + port + "/.well-known/oauth-authorization-server")
	if err != nil {
		t.Fatalf("public host refused: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func TestClientRefusesANameThatResolvesToAPrivateAddress(t *testing.T) {
	dials := withFakeNet(t, map[string]string{"rebind.example.com": "10.0.0.5"}, nil)

	_, err := Client("mcp.example.net", 5*time.Second).Get("http://rebind.example.com/x")
	var refused *RefusedError
	if !errors.As(err, &refused) || refused.Reason != "private address" {
		t.Fatalf("want a private-address refusal, got %v", err)
	}
	if dials.Load() != 0 {
		t.Fatalf("dialed %d time(s), want 0", dials.Load())
	}
}

func TestClientTrustsTheRegisteredHostOnAnyPort(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer server.Close()
	resp, err := Client(HostOf("http://127.0.0.1:1/mcp"), 5*time.Second).Get(server.URL)
	if err != nil {
		t.Fatalf("registered host refused: %v", err)
	}
	resp.Body.Close()
}

func TestClientRefusesMetadataEvenAsTheRegisteredHost(t *testing.T) {
	dials := withFakeNet(t, nil, nil)
	_, err := Client("169.254.169.254", 5*time.Second).Get("http://169.254.169.254/latest/meta-data/")
	var refused *RefusedError
	if !errors.As(err, &refused) || refused.Reason != "cloud metadata address" {
		t.Fatalf("want a metadata refusal, got %v", err)
	}
	if dials.Load() != 0 {
		t.Fatalf("dialed %d time(s), want 0", dials.Load())
	}
}

func TestClientDoesNotFollowRedirects(t *testing.T) {
	var hits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer server.Close()

	resp, err := Client("127.0.0.1", 5*time.Second).Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || hits.Load() != 0 {
		t.Fatalf("status=%d target hits=%d, want 302 and 0", resp.StatusCode, hits.Load())
	}
}

func TestSameHostRedirects(t *testing.T) {
	req := func(raw string) *http.Request { u, _ := url.Parse(raw); return &http.Request{URL: u} }
	via := []*http.Request{req("https://MCP.example.com/mcp")}
	if err := SameHostRedirects(req("https://mcp.example.com:8443/mcp/"), via); err != nil {
		t.Fatalf("same host: %v", err)
	}
	if err := SameHostRedirects(req("http://169.254.169.254/"), via); err == nil {
		t.Fatal("another host: want an error")
	}
}
