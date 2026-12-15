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
}

func (e *RefusedError) Error() string {
	return fmt.Sprintf("refused to contact %s (%s, %s): only the server's own host and public addresses are reached", e.Host, e.IP, e.Reason)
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
	g := guard{trusted: normalizeHost(trustedHost)}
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
// only within the host of the first request.
func SameHostRedirects(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	from := normalizeHost(via[0].URL.Hostname())
	if to := normalizeHost(req.URL.Hostname()); to != from {
		return fmt.Errorf("refused redirect from %s to another host (%s)", from, to)
	}
	return nil
}

type guard struct {
	trusted string
}

func (g guard) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	host = normalizeHost(host)
	trusted := g.trusted != "" && host == g.trusted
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
	var lastErr error = &net.AddrError{Err: "no addresses", Addr: host}
	for _, ip := range ips {
		if reason := refusal(ip, trusted); reason != "" {
			lastErr = &RefusedError{Host: host, IP: ip.String(), Reason: reason}
			continue
		}
		conn, err := dialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

var (
	metadataIPs = []net.IP{net.ParseIP("169.254.169.254"), net.ParseIP("fd00:ec2::254")}
	cgnat       = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}
	thisNetwork = &net.IPNet{IP: net.IPv4(0, 0, 0, 0), Mask: net.CIDRMask(8, 32)}
)

// refusal says why ip may not be dialed, or "" when it may.
func refusal(ip net.IP, trusted bool) string {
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
	return ""
}
