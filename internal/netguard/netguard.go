// Package netguard builds the HTTP client Atryum uses for URLs an upstream
// MCP server chose rather than the admin: OAuth discovery, dynamic client
// registration and token requests. An upstream that advertises an internal
// address (loopback, a private network, link-local, cloud metadata) must not
// be able to make Atryum fetch it.
//
// The rule: the host the admin registered is trusted, whatever it resolves
// to, because internal MCP servers are legitimate. Any other host must
// resolve to a public address. The cloud metadata address is refused even
// when it is the registered host. The check runs when the connection is
// dialed, on the exact IP being dialed, so a DNS answer that changes between
// a check and the connection (DNS rebinding) can't get around it.
//
// That rule is RegisteredHost, Atryum's default. An embedding program that
// lets people it doesn't trust register upstreams (a hosted service) asks
// for PublicOnly instead: no host is trusted, so the registered upstream
// itself must resolve to a public address too, and every connection Atryum
// makes for that upstream's MCP traffic goes through the same check.
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// RefusedError is returned when a guarded client won't connect to an address.
type RefusedError struct {
	Host   string
	IP     string
	Reason string
	rule   Rule
}

func (e *RefusedError) Error() string {
	if e.rule == PublicOnly {
		// No address, not even one embedded in the reason: a hosted user
		// learns the host was refused and why, nothing about the network.
		reason, _, _ := strings.Cut(e.Reason, " (embedded in ")
		return fmt.Sprintf("refused to contact %s (%s): only public addresses are reached", e.Host, reason)
	}
	return fmt.Sprintf("refused to contact %s (%s, %s): only the server's own host and public addresses are reached", e.Host, e.IP, e.Reason)
}

// Rule says which addresses a guarded connection may reach.
type Rule int

const (
	// RegisteredHost trusts the host the admin registered on any address
	// but cloud metadata, and reaches any other host only on a public
	// address. MCP traffic to the registered upstream isn't guarded at all.
	// It is Atryum's default.
	RegisteredHost Rule = iota
	// PublicOnly trusts no host: every connection, to the registered
	// upstream included, must go to a public address, and MCP traffic to
	// the upstream is guarded too.
	PublicOnly
)

// TransportError is what a caller of a guarded client returns when Do fails.
// A refusal passes through as is: it names only the host and address the
// guard checked. Any other transport error is replaced with "could not reach
// <what>", because Go's transport quotes part of a reply that isn't HTTP in
// its error text, and the endpoint may be an internal port on the registered
// host. Log the original error before calling this.
func TransportError(err error, what string) error {
	var refused *RefusedError
	if errors.As(err, &refused) {
		return err
	}
	return fmt.Errorf("could not reach %s", what)
}

// Seams for tests: resolve names and dial the checked IP.
var (
	lookupIPAddr = net.DefaultResolver.LookupIPAddr
	dialContext  = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
)

// OverrideNetForTest makes guarded connections resolve names with lookup and
// dial checked addresses with dial, so a test in another package can stand a
// local server in for a public one. It returns a function that restores the
// real network. Tests only; not safe to call while connections are made.
func OverrideNetForTest(lookup func(ctx context.Context, host string) ([]net.IPAddr, error), dial func(ctx context.Context, network, addr string) (net.Conn, error)) (restore func()) {
	prevLookup, prevDial := lookupIPAddr, dialContext
	lookupIPAddr, dialContext = lookup, dial
	return func() { lookupIPAddr, dialContext = prevLookup, prevDial }
}

// HostOf returns rawURL's hostname, lowercased, or "" when it has none.
func HostOf(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return normalizeHost(u.Hostname())
}

func normalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

// Client returns an HTTP client for URLs taken from upstream-controlled
// metadata. trustedHost is the hostname of the upstream the admin registered
// (HostOf(upstream.BaseURL)); it is compared by name, so the same host on
// another port is trusted too. The client never follows redirects (a 3xx is
// returned as is) and connects directly, without a proxy, because the guard
// has to see the address it connects to.
func Client(trustedHost string, timeout time.Duration) *http.Client {
	return RegisteredHost.Client(trustedHost, timeout)
}

// Client is the package Client under rule r: under PublicOnly, trustedHost
// is ignored and only public addresses are reached.
func (r Rule) Client(trustedHost string, timeout time.Duration) *http.Client {
	g := guard{trusted: normalizeHost(trustedHost), rule: r}
	if r == PublicOnly {
		g.trusted = ""
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         g.dial,
			ForceAttemptHTTP2:   true,
			TLSHandshakeTimeout: 10 * time.Second,
			DisableKeepAlives:   true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// SameHostRedirects is an http.Client CheckRedirect that follows redirects
// only within the host of the first request, and never from https to http
// (the call and its auth headers would travel in clear text).
func SameHostRedirects(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	from := normalizeHost(via[0].URL.Hostname())
	if to := normalizeHost(req.URL.Hostname()); to != from {
		return fmt.Errorf("refused redirect from %s to another host (%s)", from, to)
	}
	for _, prev := range via {
		if strings.EqualFold(prev.URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
			return fmt.Errorf("refused redirect from https to %s on %s", req.URL.Scheme, from)
		}
	}
	return nil
}

// UpstreamTransport returns the transport for MCP traffic to the upstream
// the admin registered: nil under RegisteredHost (http.DefaultTransport, as
// before), and under PublicOnly a transport whose every connection is
// checked when it is dialed and that ignores proxy settings (the guard has
// to see the address it connects to). Connections are kept alive: each was
// checked when it was made, so reusing it reaches the same address.
func (r Rule) UpstreamTransport() http.RoundTripper {
	if r != PublicOnly {
		return nil
	}
	// http.DefaultTransport's settings, built afresh: an embedding program
	// may have replaced or wrapped DefaultTransport.
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           guard{rule: r}.dial,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

type guard struct {
	trusted string
	rule    Rule
}

func (g guard) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	host = normalizeHost(host)
	if host == "" {
		// A URL with a port and no host (http://:8080/) dials ":port", which
		// connects to the local machine. Refuse it here rather than rely on
		// the resolver failing for "".
		return nil, &RefusedError{Host: addr, IP: "none", Reason: "no host", rule: g.rule}
	}
	trusted := g.rule != PublicOnly && g.trusted != "" && host == g.trusted
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		addrs, err := lookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		for _, a := range addrs {
			ips = append(ips, a.IP)
		}
	}
	// A real dial error names the cause better than a refusal of another
	// address the name resolved to, so it wins.
	var dialErr, refusedErr error
	for _, ip := range ips {
		if reason := refusal(ip, trusted); reason != "" {
			if refusedErr == nil {
				refusedErr = &RefusedError{Host: host, IP: ip.String(), Reason: reason, rule: g.rule}
			}
			continue
		}
		conn, err := dialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		if dialErr == nil {
			dialErr = err
		}
	}
	if dialErr != nil {
		return nil, dialErr
	}
	if refusedErr != nil {
		return nil, refusedErr
	}
	return nil, &net.AddrError{Err: "no addresses", Addr: host}
}

var (
	// Cloud metadata, and Azure's WireServer (168.63.129.16), which hands out
	// VM configuration and is reachable from any Azure VM. Refused even for
	// a trusted host.
	metadataIPs = []net.IP{net.ParseIP("169.254.169.254"), net.ParseIP("fd00:ec2::254"), net.ParseIP("168.63.129.16")}
	cgnat       = mustCIDR("100.64.0.0/10")
	thisNetwork = mustCIDR("0.0.0.0/8")
	reserved    = []*net.IPNet{
		mustCIDR("192.0.0.0/24"),  // IETF protocol assignments
		mustCIDR("198.18.0.0/15"), // benchmarking
		mustCIDR("240.0.0.0/4"),   // reserved (and broadcast)
		mustCIDR("fec0::/10"),     // deprecated site-local
	}
	// Prefixes whose addresses carry an IPv4 address, and where it sits.
	nat64      = mustCIDR("64:ff9b::/96")
	nat64Local = mustCIDR("64:ff9b:1::/48")
	sixToFour  = mustCIDR("2002::/16")
)

func mustCIDR(s string) *net.IPNet {
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	return n
}

// embeddedIPv4 returns the IPv4 address a NAT64 or 6to4 address carries, or
// nil. A NAT64 gateway or 6to4 relay would deliver to that IPv4 address.
func embeddedIPv4(ip net.IP) net.IP {
	if ip.To4() != nil || len(ip) != net.IPv6len {
		return nil
	}
	switch {
	case nat64.Contains(ip), nat64Local.Contains(ip):
		return net.IPv4(ip[12], ip[13], ip[14], ip[15])
	case sixToFour.Contains(ip):
		return net.IPv4(ip[2], ip[3], ip[4], ip[5])
	}
	return nil
}

// refusal says why ip may not be dialed, or "" when it may.
func refusal(ip net.IP, trusted bool) string {
	if v4 := embeddedIPv4(ip); v4 != nil {
		if reason := refusal(v4, trusted); reason != "" {
			return reason + " (embedded in " + ip.String() + ")"
		}
		return ""
	}
	for _, m := range metadataIPs {
		if ip.Equal(m) {
			return "cloud metadata address"
		}
	}
	if trusted {
		return ""
	}
	switch {
	case ip.IsLoopback():
		return "loopback address"
	case ip.IsPrivate():
		return "private address"
	case ip.IsLinkLocalUnicast(), ip.IsLinkLocalMulticast():
		return "link-local address"
	case ip.IsUnspecified(), thisNetwork.Contains(ip):
		return "unspecified address"
	case ip.IsMulticast(), ip.IsInterfaceLocalMulticast(), ip.Equal(net.IPv4bcast):
		return "multicast or broadcast address"
	case cgnat.Contains(ip):
		return "shared address space (100.64.0.0/10)"
	}
	for _, n := range reserved {
		if n.Contains(ip) {
			return "reserved address"
		}
	}
	return ""
}
