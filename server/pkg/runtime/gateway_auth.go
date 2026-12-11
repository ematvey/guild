package runtime

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"guild.dev/server/pkg/gateway"
)

func normalizedHostPort(u *url.URL) string {
	if u == nil {
		return ""
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	if port == "" {
		return host
	}
	return net.JoinHostPort(host, port)
}

func urlMatchesGateway(targetURL string, gatewayURLs ...string) bool {
	target, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil || target.Scheme == "" || target.Hostname() == "" {
		return false
	}
	targetScheme := strings.ToLower(target.Scheme)
	targetHost := normalizedHostPort(target)
	for _, rawGW := range gatewayURLs {
		rawGW = strings.TrimSpace(rawGW)
		if rawGW == "" {
			continue
		}
		gw, err := url.Parse(rawGW)
		if err != nil || gw.Scheme == "" || gw.Hostname() == "" {
			continue
		}
		if strings.ToLower(gw.Scheme) == targetScheme && normalizedHostPort(gw) == targetHost {
			return true
		}
	}
	return false
}

type gatewayAuthRoundTripper struct {
	base        http.RoundTripper
	internalKey string
	gatewayURLs []string
	caller      gateway.CallerIdentity
}

func (rt *gatewayAuthRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	if rt.internalKey != "" && req != nil && req.URL != nil && urlMatchesGateway(req.URL.String(), rt.gatewayURLs...) {
		cloned := req.Clone(req.Context())
		gateway.StampCallerHeaders(cloned.Header, rt.internalKey, rt.caller)
		return base.RoundTrip(cloned)
	}
	return base.RoundTrip(req)
}

// NewGatewayAuthHTTPClient returns an HTTP client that attaches signed internal Guild Gateway
// caller headers whenever requests target one of gatewayURLs and internalKey is configured.
// If internalKey is empty or targetURL does not target Guild Gateway, base is returned unchanged.
func NewGatewayAuthHTTPClient(
	base *http.Client,
	targetURL string,
	timeout time.Duration,
	disallowRedirects bool,
	internalKey string,
	gatewayURLs []string,
	caller gateway.CallerIdentity,
) *http.Client {
	if strings.TrimSpace(internalKey) == "" || !urlMatchesGateway(targetURL, gatewayURLs...) {
		return base
	}
	var out http.Client
	if base != nil {
		out = *base
	} else {
		out.Timeout = timeout
		if disallowRedirects {
			out.CheckRedirect = func(*http.Request, []*http.Request) error {
				return errors.New("approval judge redirect disallowed")
			}
		}
	}
	out.Transport = &gatewayAuthRoundTripper{
		base:        out.Transport,
		internalKey: internalKey,
		gatewayURLs: append([]string(nil), gatewayURLs...),
		caller:      caller,
	}
	return &out
}
