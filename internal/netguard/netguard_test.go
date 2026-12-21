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
		// Azure's WireServer is refused like metadata, even when trusted.
		{"168.63.129.16", false, true},
		{"168.63.129.16", true, true},
		{"::ffff:168.63.129.16", true, true},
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

// Addresses that embed an IPv4 address (NAT64, 6to4) are judged by the
// embedded address, and a few more reserved IPv4/IPv6 ranges are refused.
func TestRefusalOfEmbeddedAndReservedRanges(t *testing.T) {
	cases := []struct {
		ip      string
		refused bool
	}{
		{"64:ff9b::a9fe:a9fe", true},  // NAT64 of 169.254.169.254
		{"64:ff9b::a00:1", true},      // NAT64 of 10.0.0.1
		{"64:ff9b:1::a00:1", true},    // local-use NAT64 of 10.0.0.1
		{"2002:a00:1::1", true},       // 6to4 of 10.0.0.1
		{"2002:a9fe:a9fe::1", true},   // 6to4 of 169.254.169.254
		{"198.18.0.1", true},          // benchmarking
		{"240.0.0.1", true},           // reserved
		{"192.0.0.8", true},           // IETF protocol assignments
		{"fec0::1", true},             // site-local
		{"64:ff9b::5db8:d822", false}, // NAT64 of 93.184.216.34 (public)
		{"2002:5db8:d822::1", false},  // 6to4 of 93.184.216.34 (public)
	}
	for _, c := range cases {
		reason := refusal(net.ParseIP(c.ip), false)
		if (reason != "") != c.refused {
			t.Errorf("refusal(%s) = %q, want refused=%t", c.ip, reason, c.refused)
		}
	}
	if reason := refusal(net.ParseIP("64:ff9b::a9fe:a9fe"), true); !strings.HasPrefix(reason, "cloud metadata address") {
		t.Errorf("NAT64 metadata on the trusted host: got %q, want cloud metadata address", reason)
	}
}

// A real dial error isn't hidden by a later refusal of another address.
func TestDialErrorIsNotHiddenByALaterRefusal(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	ln.Close() // nothing listens: the dial fails with connection refused
	withFakeNet(t, map[string]string{}, map[string]string{"93.184.216.34:" + port: "127.0.0.1:" + port})
	prev := lookupIPAddr
	lookupIPAddr = func(context.Context, string) ([]net.IPAddr, error) { // withFakeNet restores it
		return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}, {IP: net.ParseIP("10.0.0.1")}}, nil
	}
	defer func() { lookupIPAddr = prev }()

	_, err = Client("mcp.example.net", 5*time.Second).Get("http://mixed.example.com:" + port + "/")
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("want the real dial error named, got %v", err)
	}
}

// A redirect on the same host may not drop from https to http: the call and
// its auth headers would then travel in clear text.
func TestSameHostRedirectsRefusesHTTPSDowngrade(t *testing.T) {
	req := func(raw string) *http.Request { u, _ := url.Parse(raw); return &http.Request{URL: u} }
	if err := SameHostRedirects(req("http://mcp.example.com/mcp/"), []*http.Request{req("https://mcp.example.com/mcp")}); err == nil {
		t.Fatal("https -> http on the same host: want an error")
	}
	if err := SameHostRedirects(req("https://mcp.example.com/mcp/"), []*http.Request{req("http://mcp.example.com/mcp")}); err != nil {
		t.Fatalf("http -> https upgrade: %v", err)
	}
}

func TestTransportErrorKeepsRefusalsAndHidesTheRest(t *testing.T) {
	refused := &url.Error{Op: "Post", URL: "http://internal.test/token", Err: &RefusedError{Host: "internal.test", IP: "10.0.0.5", Reason: "private"}}
	if got := TransportError(refused, "the token endpoint"); got != error(refused) {
		t.Fatalf("refusal must pass through, got %v", got)
	}
	broken := &url.Error{Op: "Post", URL: "http://127.0.0.1:6379/token", Err: errors.New(`malformed HTTP status code "SECRET"`)}
	got := TransportError(broken, "the token endpoint")
	if got.Error() != "could not reach the token endpoint" {
		t.Fatalf("want a fixed message, got %v", got)
	}
}

// PublicOnly trusts no host: the registered one is refused on loopback, and
// the refusal says only public addresses are reached.
func TestPublicOnlyClientIgnoresTheRegisteredHost(t *testing.T) {
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer server.Close()
	_, err := PublicOnly.Client(HostOf(server.URL), 5*time.Second).Get(server.URL)
	var refused *RefusedError
	if !errors.As(err, &refused) || refused.Reason != "loopback address" || !strings.Contains(err.Error(), "only public addresses are reached") {
		t.Fatalf("want a public-only loopback refusal, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("server got %d request(s), want 0", hits.Load())
	}
}

func TestUpstreamTransport(t *testing.T) {
	if RegisteredHost.UpstreamTransport() != nil {
		t.Fatal("RegisteredHost must keep the default transport")
	}
	tr, ok := PublicOnly.UpstreamTransport().(*http.Transport)
	if !ok || tr.Proxy != nil || tr.DialContext == nil {
		t.Fatalf("PublicOnly transport = %#v, want a guarded dialer and no proxy", tr)
	}
	// A name that resolves to a public address and then to a private one
	// (DNS rebinding) is refused on the second connection.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer server.Close()
	local := strings.TrimPrefix(server.URL, "http://")
	_, port, _ := net.SplitHostPort(local)
	answers := []string{"93.184.216.34", "10.0.0.5"}
	var n atomic.Int64
	withFakeNet(t, nil, map[string]string{"93.184.216.34:" + port: local, "10.0.0.5:" + port: local})
	lookupIPAddr = func(context.Context, string) ([]net.IPAddr, error) { // withFakeNet restores it
		return []net.IPAddr{{IP: net.ParseIP(answers[min(int(n.Add(1))-1, 1)])}}, nil
	}
	tr.DisableKeepAlives = true
	client := &http.Client{Transport: tr}
	resp, err := client.Get("http://rebind.example.com:" + port)
	if err != nil {
		t.Fatalf("first connection, public answer: %v", err)
	}
	resp.Body.Close()
	_, err = client.Get("http://rebind.example.com:" + port)
	var refused *RefusedError
	if !errors.As(err, &refused) || refused.Reason != "private address" {
		t.Fatalf("second connection, private answer: want a refusal, got %v", err)
	}
}

// A URL with a port and no host (http://:8080/) dials ":8080", which the
// system would connect to on the local machine. It is refused by rule, not
// left to the resolver: here a resolver that answers for "" with a public
// address still doesn't get it dialed.
func TestEmptyHostIsRefused(t *testing.T) {
	dials := withFakeNet(t, map[string]string{"": "93.184.216.34"}, map[string]string{"93.184.216.34:8080": "127.0.0.1:1"})
	for _, c := range []*http.Client{PublicOnly.Client("", 5*time.Second), {Transport: PublicOnly.UpstreamTransport()}, Client("", 5*time.Second)} {
		_, err := c.Get("http://:8080/mcp")
		var refused *RefusedError
		if !errors.As(err, &refused) || refused.Reason != "no host" {
			t.Fatalf("want a no-host refusal, got %v", err)
		}
	}
	if dials.Load() != 0 {
		t.Fatalf("dialed %d time(s), want 0", dials.Load())
	}
}

// Under PublicOnly the refusal names the host and the reason but not the
// address it resolved to, so a hosted user learns nothing about the network.
func TestPublicOnlyRefusalHidesTheAddress(t *testing.T) {
	for _, e := range []*RefusedError{
		{Host: "internal.example", IP: "10.1.2.3", Reason: "private address", rule: PublicOnly},
		{Host: "internal.example", IP: "64:ff9b::a01:203", Reason: "private address (embedded in 64:ff9b::a01:203)", rule: PublicOnly},
	} {
		msg := e.Error()
		if strings.Contains(msg, "10.1.2.3") || strings.Contains(msg, "64:ff9b") || !strings.Contains(msg, "internal.example") || !strings.Contains(msg, "private address") {
			t.Fatalf("public-only refusal = %q, want host and reason without the address", msg)
		}
	}
	registered := &RefusedError{Host: "internal.example", IP: "10.1.2.3", Reason: "private address", rule: RegisteredHost}
	if !strings.Contains(registered.Error(), "10.1.2.3") {
		t.Fatalf("default refusal = %q, want the address kept", registered.Error())
	}
}
