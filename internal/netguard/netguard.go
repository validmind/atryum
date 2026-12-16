// Package netguard builds the HTTP client Atryum uses for URLs an upstream
// MCP server chose rather than the admin: OAuth discovery, dynamic client
// registration and token requests. An upstream that advertises an internal
// address (loopback, a private network, link-local, cloud metadata) must not
// be able to make Atryum fetch it.
//
// The rule: the host the admin registered is trusted, whatever it resolves
// to, because internal MCP servers are legitimate, and so are the login
// (authorization server) hosts the deployment lists ([server]
// trusted_login_hosts), for a login server on another internal host. Any
// other host must resolve to a public address. The cloud metadata address is
// refused even when it is the registered host or a listed one. The check runs when the connection is
// dialed, on the exact IP being dialed, so a DNS answer that changes between
// a check and the connection (DNS rebinding) can't get around it.
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"golang.org/x/net/idna"
)

// RefusedError is returned when a guarded client won't connect to an address.
type RefusedError struct {
	Host   string
	IP     string
	Reason string
}

func (e *RefusedError) Error() string {
	return fmt.Sprintf("refused to contact %s (%s, %s): only the server's own host, trusted login hosts and public addresses are reached", e.Host, e.IP, e.Reason)
}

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

// HostOf returns rawURL's hostname, lowercased, or "" when it has none.
func HostOf(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return normalizeHost(u.Hostname())
}

// normalizeHost is host as the transport dials it: lowercased, without a
// trailing dot, and in ASCII (an IDN's punycode form, which net/http
// converts to), so a registered mcp.bücher.example matches the dial of
// mcp.xn--bcher-kva.example. A name IDNA refuses stays lowercased.
func normalizeHost(host string) string {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if a, err := idna.Lookup.ToASCII(h); err == nil {
		return a
	}
	return h
}

// trustedLoginHosts is the deployment's list, as ParseHosts returned it.
var trustedLoginHosts atomic.Pointer[[]string]

// SetTrustedLoginHosts sets the login hosts every client made afterwards
// trusts as it trusts the registered host. Atryum calls it once at start
// with [server] trusted_login_hosts; nil trusts none.
func SetTrustedLoginHosts(hosts []string) {
	h := append([]string(nil), hosts...)
	trustedLoginHosts.Store(&h)
}

// ParseHosts reads a list of trusted login hosts: host names or IP
// addresses separated by commas or spaces, normalized as the transport dials
// them. An entry is a bare host: a scheme, port, path, user or wildcard is
// an error, since a host is trusted on any port and only by its exact name.
func ParseHosts(v string) ([]string, error) {
	var hosts []string
	for _, e := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
		h := e
		if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
			// Only an IPv6 address may be bracketed, as in a URL.
			inner := h[1 : len(h)-1]
			ip := net.ParseIP(inner)
			if ip == nil || !strings.Contains(inner, ":") {
				return nil, fmt.Errorf("%q isn't a host name: only an IPv6 address goes in brackets", e)
			}
			hosts = append(hosts, ip.String())
			continue
		}
		if ip := net.ParseIP(h); ip != nil {
			hosts = append(hosts, ip.String())
			continue
		}
		if strings.ContainsAny(h, ":/@*?#[]%\\") {
			return nil, fmt.Errorf("%q isn't a host name: give the host alone, like sso.internal.example-bank.com, without a scheme, port, path or wildcard", e)
		}
		h = normalizeHost(h)
		if h == "" || strings.HasPrefix(h, ".") || strings.Contains(h, "..") {
			return nil, fmt.Errorf("%q isn't a host name", e)
		}
		hosts = append(hosts, h)
	}
	return hosts, nil
}

// Client returns an HTTP client for URLs taken from upstream-controlled
// metadata. trustedHost is the hostname of the upstream the admin registered
// (HostOf(upstream.BaseURL)); it is compared by name, so the same host on
// another port is trusted too. So are the deployment's trusted login hosts
// (SetTrustedLoginHosts), as they were when the client was made. The client never follows redirects (a 3xx is
// returned as is) and connects directly, without a proxy, because the guard
// has to see the address it connects to.
func Client(trustedHost string, timeout time.Duration) *http.Client {
	g := guard{trusted: normalizeHost(trustedHost)}
	if h := trustedLoginHosts.Load(); h != nil {
		g.listed = *h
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

type guard struct {
	trusted string
	listed  []string // trusted login hosts, normalized
}

// isListed says host, normalized, is a trusted login host. An IP address
// matches in any of its spellings.
func (g guard) isListed(host string) bool {
	ip := net.ParseIP(host)
	for _, h := range g.listed {
		h = strings.Trim(h, "[]")
		if ip != nil {
			if l := net.ParseIP(h); l != nil && l.Equal(ip) {
				return true
			}
			continue
		}
		if n := normalizeHost(h); n != "" && n == host {
			return true
		}
	}
	return false
}

func (g guard) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	host = normalizeHost(host)
	trusted := (g.trusted != "" && host == g.trusted) || g.isListed(host)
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
				refusedErr = &RefusedError{Host: host, IP: ip.String(), Reason: reason}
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
	metadataIPs = []net.IP{net.ParseIP("169.254.169.254"), net.ParseIP("fd00:ec2::254")}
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
