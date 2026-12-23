// Package publicurl works out the address clients reach Atryum on, for the
// absolute URLs Atryum hands out: the protected-resource metadata and the
// WWW-Authenticate challenge that points at it, the OAuth redirect_uri of the
// operator console and of upstream connects, and whether a browser reached
// Atryum over HTTPS.
//
// The configured public_base_url wins. Without it, the URL comes from the
// request: its scheme (TLS or not) and Host. X-Forwarded-Proto and
// X-Forwarded-Host are read only when the request came straight from a
// trusted proxy ([server] trusted_proxies); from anyone else they are
// ignored, since any client can send them.
package publicurl

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

// Resolver answers for one deployment. A nil *Resolver has no public base
// URL and trusts no proxy.
type Resolver struct {
	base    string // public_base_url without a trailing slash; "" when unset
	https   bool   // base is https
	trusted []netip.Prefix
}

// New builds a Resolver from public_base_url and the trusted proxies
// (ParseTrustedProxies). A public base URL that isn't an absolute http or
// https URL with a host is ignored; Usable reports whether it was taken.
func New(publicBaseURL string, trusted []netip.Prefix) *Resolver {
	r := &Resolver{trusted: trusted}
	if base, ok := normalizeBase(publicBaseURL); ok {
		r.base = base
		r.https = strings.HasPrefix(base, "https://")
	}
	return r
}

// Usable reports whether publicBaseURL is a URL New takes as the public base:
// http or https, with a host, and no query or fragment.
func Usable(publicBaseURL string) bool {
	_, ok := normalizeBase(publicBaseURL)
	return ok
}

func normalizeBase(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	return scheme + "://" + u.Host + strings.TrimRight(u.EscapedPath(), "/"), true
}

// ParseTrustedProxies reads the trusted proxies: CIDRs ("10.0.0.0/8") or
// single addresses ("10.1.2.3"). Entries are trimmed and empty ones skipped;
// anything else fails.
func ParseTrustedProxies(entries []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, raw := range entries {
		for _, s := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' }) {
			if p, err := netip.ParsePrefix(s); err == nil {
				// Peers are compared unmapped (plain IPv4), so a range
				// written in IPv4-mapped form must be too.
				if p.Addr().Is4In6() {
					if p.Bits() < 96 {
						return nil, fmt.Errorf("%q: an IPv4-mapped range must be /96 or longer; write it as an IPv4 CIDR", s)
					}
					p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
				}
				out = append(out, p.Masked())
				continue
			}
			ip, err := netip.ParseAddr(s)
			if err != nil {
				return nil, fmt.Errorf("%q is not a CIDR or an IP address", s)
			}
			ip = ip.WithZone("").Unmap()
			out = append(out, netip.PrefixFrom(ip, ip.BitLen()))
		}
	}
	return out, nil
}

// PublicBase is the configured public base URL without a trailing slash, or
// "" when none is set.
func (p *Resolver) PublicBase() string {
	if p == nil {
		return ""
	}
	return p.base
}

// FromTrustedProxy reports whether r came straight from a trusted proxy, so
// its X-Forwarded-* headers are believed.
func (p *Resolver) FromTrustedProxy(r *http.Request) bool {
	if p == nil || len(p.trusted) == 0 {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.WithZone("").Unmap()
	for _, prefix := range p.trusted {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// BaseURL is the URL clients reach Atryum on, without a trailing slash: the
// public base URL when set, else scheme://host from the request.
func (p *Resolver) BaseURL(r *http.Request) string {
	if base := p.PublicBase(); base != "" {
		return base
	}
	scheme, host := p.requestOrigin(r)
	return scheme + "://" + host
}

// URL turns path into an absolute URL on BaseURL. An absolute path is
// returned as is, and "" stays "". With no public base URL and a request
// that names no host, path is returned relative.
func (p *Resolver) URL(r *http.Request, path string) string {
	if path == "" {
		return ""
	}
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if base := p.PublicBase(); base != "" {
		return base + path
	}
	scheme, host := p.requestOrigin(r)
	if host == "" {
		return path
	}
	return scheme + "://" + host + path
}

// IsHTTPS reports whether the client reached Atryum over HTTPS: TLS on the
// connection, an https public base URL, or "https" in the X-Forwarded-Proto
// of a trusted proxy.
func (p *Resolver) IsHTTPS(r *http.Request) bool {
	if r.TLS != nil || (p != nil && p.https) {
		return true
	}
	scheme, _ := p.requestOrigin(r)
	return scheme == "https"
}

// CookieSecure reports whether a cookie set in answer to r gets the Secure
// attribute: whenever IsHTTPS, and also when any X-Forwarded-Proto entry
// says the client-facing hop was https, whoever sent it. The header can
// only add Secure to the caller's own cookie, never take it away, so
// trusting it here costs nothing and keeps a TLS-terminating proxy that
// isn't listed in trusted_proxies from getting a cookie that would ride
// plain HTTP.
func (p *Resolver) CookieSecure(r *http.Request) bool {
	if p.IsHTTPS(r) {
		return true
	}
	first, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	return strings.EqualFold(strings.TrimSpace(first), "https")
}

// requestOrigin is the scheme and host from the request: TLS and Host,
// replaced by X-Forwarded-Proto and X-Forwarded-Host only from a trusted
// proxy. Of a list, the last entry counts: the one the proxy that connected
// to Atryum wrote, as earlier ones may have come from the client. A value
// that isn't a valid scheme or host is ignored.
func (p *Resolver) requestOrigin(r *http.Request) (scheme, host string) {
	scheme = "http"
	if r.TLS != nil {
		scheme = "https"
	}
	host = r.Host
	if !p.FromTrustedProxy(r) {
		return scheme, host
	}
	if proto := strings.ToLower(lastEntry(r.Header.Values("X-Forwarded-Proto"))); proto == "http" || proto == "https" {
		scheme = proto
	}
	if fh := lastEntry(r.Header.Values("X-Forwarded-Host")); validHost(fh) {
		host = fh
	}
	return scheme, host
}

func lastEntry(values []string) string {
	if len(values) == 0 {
		return ""
	}
	last := values[len(values)-1]
	if i := strings.LastIndex(last, ","); i >= 0 {
		last = last[i+1:]
	}
	return strings.TrimSpace(last)
}

// validHost accepts host or host:port and nothing else: no scheme, user,
// path, query or spaces.
func validHost(h string) bool {
	if h == "" || strings.ContainsAny(h, "/\\@?# \t") {
		return false
	}
	u, err := url.Parse("http://" + h)
	return err == nil && u.Host == h && u.Hostname() != ""
}
