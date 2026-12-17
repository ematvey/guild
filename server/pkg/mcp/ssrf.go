package mcp

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// URLPolicy controls SSRF validation for user-configured MCP endpoints.
type URLPolicy struct {
	AllowedHosts []string
	AllowPrivate bool
	// LookupHost overrides DNS resolution in tests. Defaults to net.DefaultResolver.LookupNetIP.
	LookupHost func(ctx context.Context, host string) ([]netip.Addr, error)
}

// IsNonPublicIP reports whether addr falls in a loopback, private, link-local,
// CGNAT, multicast, unspecified, or reserved non-public address range.
func IsNonPublicIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		addr.IsInterfaceLocalMulticast() {
		return true
	}
	if addr.Is4() {
		b := addr.As4()
		// 0.0.0.0/8 ("this" network)
		if b[0] == 0 {
			return true
		}
		// 100.64.0.0/10 (RFC 6598 shared/CGNAT)
		if b[0] == 100 && (b[1]&0xc0) == 64 {
			return true
		}
		// 192.0.0.0/24, 192.0.2.0/24, 198.18.0.0/15, 198.51.100.0/24, 203.0.113.0/24, 240.0.0.0/4
		if b[0] == 192 && b[1] == 0 && (b[2] == 0 || b[2] == 2) {
			return true
		}
		if b[0] == 198 && (b[1] == 18 || b[1] == 19) {
			return true
		}
		if b[0] == 198 && b[1] == 51 && b[2] == 100 {
			return true
		}
		if b[0] == 203 && b[1] == 0 && b[2] == 113 {
			return true
		}
		if b[0] >= 240 {
			return true
		}
	}
	return false
}

func (p URLPolicy) isAllowedHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	for _, allowed := range p.AllowedHosts {
		if strings.ToLower(strings.TrimSuffix(strings.TrimSpace(allowed), ".")) == h {
			return true
		}
	}
	return false
}

func isReservedDocHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	return strings.HasSuffix(h, ".test") || strings.HasSuffix(h, ".example") || strings.HasSuffix(h, ".invalid")
}

func (p URLPolicy) lookupIPs(ctx context.Context, host string) ([]netip.Addr, error) {
	if p.LookupHost != nil {
		return p.LookupHost(ctx, host)
	}
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// ValidateURL validates that raw is an absolute http(s) URL permitted under policy.
// Loopback, private, link-local, and non-public IP literals or DNS targets are blocked
// unless allowed by policy.AllowPrivate or policy.AllowedHosts.
func ValidateURL(ctx context.Context, raw string, policy URLPolicy) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" {
		return nil, errBadRequest("url must be an absolute http(s) URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errBadRequest("url must be http(s)")
	}
	host := u.Hostname()
	if host == "" {
		return nil, errBadRequest("url must carry a host")
	}
	if policy.AllowPrivate {
		return u, nil
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if IsNonPublicIP(addr) {
			return nil, errBadRequest("private and loopback addresses are not allowed")
		}
		return u, nil
	}
	if policy.isAllowedHost(host) {
		return u, nil
	}
	if isReservedDocHost(host) {
		return u, nil
	}
	addrs, err := policy.lookupIPs(ctx, host)
	if err != nil || len(addrs) == 0 {
		return nil, errBadRequest("url host does not resolve")
	}
	for _, addr := range addrs {
		if IsNonPublicIP(addr) {
			return nil, errBadRequest("private and loopback addresses are not allowed")
		}
	}
	return u, nil
}

var safeHTTPURLPattern = regexp.MustCompile(`^https?://[^\x00-\x20\x7f@/#?]+(?:/[^\x00-\x20\x7f#]*)?(?:\?[^\x00-\x20\x7f#]*)?$`)

// cleanValidatedURL constructs a normalized URL string from an already SSRF-validated
// URL with an explicit http/https scheme allowlist, no embedded userinfo or fragment,
// and strict RFC 3986 syntax validation.
func cleanValidatedURL(u *url.URL) (string, error) {
	if u == nil {
		return "", errBadRequest("url is required")
	}
	var scheme string
	switch u.Scheme {
	case "http":
		scheme = "http"
	case "https":
		scheme = "https"
	default:
		return "", errBadRequest("url must be http(s)")
	}
	host := u.Hostname()
	if host == "" {
		return "", errBadRequest("url must carry a host")
	}
	if port := u.Port(); port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	clean := &url.URL{
		Scheme:   scheme,
		Host:     host,
		Path:     u.Path,
		RawPath:  u.RawPath,
		RawQuery: u.RawQuery,
	}
	target := clean.String()
	if !safeHTTPURLPattern.MatchString(target) {
		return "", errBadRequest("invalid MCP endpoint URL")
	}
	return target, nil
}

// ValidateOAuthURL validates an OAuth discovery/authorization/token endpoint URL.
// OAuth endpoints must use HTTPS (unless policy.AllowPrivate is enabled) and carry no
// embedded userinfo or URL fragments.
func ValidateOAuthURL(ctx context.Context, raw string, policy URLPolicy) (*url.URL, error) {
	u, err := ValidateURL(ctx, raw, policy)
	if err != nil {
		return nil, err
	}
	if (!policy.AllowPrivate && u.Scheme != "https") || u.User != nil || u.Fragment != "" {
		return nil, errBadRequest("MCP OAuth requires HTTPS URLs without credentials or fragments")
	}
	return u, nil
}

// SafeHTTPClient returns an http.Client whose dialer enforces policy on every connection,
// preventing DNS-rebinding bypasses after initial URL validation.
func SafeHTTPClient(policy URLPolicy, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if policy.AllowPrivate || policy.isAllowedHost(host) {
				return dialer.DialContext(ctx, network, addr)
			}
			if ip, err := netip.ParseAddr(host); err == nil {
				if IsNonPublicIP(ip) {
					return nil, fmt.Errorf("blocked non-public address %s", ip)
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			ips, err := policy.lookupIPs(ctx, host)
			if err != nil || len(ips) == 0 {
				return nil, fmt.Errorf("resolve host %q: %w", host, err)
			}
			var chosen netip.Addr
			for _, ip := range ips {
				if IsNonPublicIP(ip) {
					return nil, fmt.Errorf("blocked non-public address %s for host %s", ip, host)
				}
				if !chosen.IsValid() {
					chosen = ip
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(chosen.String(), port))
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: userAgentTransport{base: transport},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

const mcpUserAgent = "guild-mcp/1.0"

type userAgentTransport struct {
	base http.RoundTripper
}

func (t userAgentTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("User-Agent") == "" {
		req = req.Clone(req.Context())
		req.Header.Set("User-Agent", mcpUserAgent)
	}
	return t.base.RoundTrip(req)
}
