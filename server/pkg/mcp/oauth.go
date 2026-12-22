package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// OAuthMetadata holds discovered RFC 9728 / RFC 8414 OAuth endpoints for a personal MCP server.
type OAuthMetadata struct {
	Issuer                string
	Resource              string
	AuthorizationEndpoint string
	TokenEndpoint         string
	RegistrationEndpoint  string
	Scope                 string
}

var (
	reResourceMeta = regexp.MustCompile(`(?i)\bresource_metadata="([^"]+)"`)
	reAuthScope    = regexp.MustCompile(`(?i)\bscope="([^"]+)"`)
)

// DiscoverOAuth probes rawURL via MCP initialize and, when HTTP 401 is returned,
// discovers protected-resource and authorization-server OAuth metadata.
// Returns (nil, nil) when the MCP server accepts unauthenticated initialize.
func DiscoverOAuth(ctx context.Context, rawURL string, client *Client, policy URLPolicy) (*OAuthMetadata, error) {
	resourceURL, err := ValidateOAuthURL(ctx, rawURL, policy)
	if err != nil {
		return nil, err
	}
	_, _, err = client.Initialize(ctx, resourceURL.String(), nil)
	if err == nil {
		return nil, nil
	}
	var statusErr *HTTPStatusError
	if !errors.As(err, &statusErr) {
		return nil, err
	}
	if statusErr.StatusCode != http.StatusUnauthorized {
		return nil, fmt.Errorf("MCP initialization returned HTTP %d", statusErr.StatusCode)
	}

	httpClient := client.httpClient()
	resourcePath := resourceURL.Path
	if resourcePath == "/" {
		resourcePath = ""
	}
	origin := resourceURL.Scheme + "://" + resourceURL.Host
	var candidates []string
	if m := reResourceMeta.FindStringSubmatch(statusErr.WWWAuth); len(m) == 2 {
		candidates = append(candidates, m[1])
	}
	candidates = append(candidates,
		origin+"/.well-known/oauth-protected-resource"+resourcePath,
		origin+"/.well-known/oauth-protected-resource",
	)

	var resMeta map[string]any
	seen := make(map[string]struct{})
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		if _, dup := seen[cand]; dup {
			continue
		}
		seen[cand] = struct{}{}
		doc, err := fetchOAuthMetadata(ctx, cand, httpClient, policy)
		if err == nil && doc != nil {
			resMeta = doc
			break
		}
	}
	var advertisedRes string
	var issuerRaw string
	if resMeta != nil {
		advertisedRes, _ = resMeta["resource"].(string)
		if !protectedResourceMatches(advertisedRes, resourceURL) {
			return nil, errors.New("MCP server did not publish matching protected resource metadata")
		}
		rawServers, _ := resMeta["authorization_servers"].([]any)
		if len(rawServers) == 0 {
			return nil, errors.New("MCP server did not publish authorization servers")
		}
		issuerRaw, _ = rawServers[0].(string)
		if issuerRaw == "" {
			return nil, errors.New("invalid OAuth issuer")
		}
	} else {
		// MCP 2025-03-26 fallback: servers such as Atlassian publish RFC 8414
		// authorization server metadata directly at the resource origin without
		// RFC 9728 protected-resource metadata.
		issuerRaw = origin
	}
	issuerURL, err := ValidateOAuthURL(ctx, issuerRaw, policy)
	if err != nil || issuerURL.RawQuery != "" {
		return nil, errors.New("invalid OAuth issuer")
	}
	issuerOrigin := issuerURL.Scheme + "://" + issuerURL.Host
	issuerPath := strings.TrimRight(issuerURL.Path, "/")
	authCandidates := []string{
		issuerOrigin + "/.well-known/oauth-authorization-server" + issuerPath,
		issuerOrigin + "/.well-known/openid-configuration" + issuerPath,
		issuerOrigin + issuerPath + "/.well-known/openid-configuration",
	}

	seenAuth := make(map[string]struct{})
	for _, cand := range authCandidates {
		if _, dup := seenAuth[cand]; dup {
			continue
		}
		seenAuth[cand] = struct{}{}
		doc, err := fetchOAuthMetadata(ctx, cand, httpClient, policy)
		if err != nil || doc == nil {
			continue
		}
		if docIssuer, _ := doc["issuer"].(string); strings.TrimRight(docIssuer, "/") != strings.TrimRight(issuerRaw, "/") {
			return nil, errors.New("OAuth metadata issuer does not match")
		}
		authEP, _ := doc["authorization_endpoint"].(string)
		tokenEP, _ := doc["token_endpoint"].(string)
		if authEP == "" || tokenEP == "" {
			return nil, errors.New("OAuth metadata is missing authorization or token endpoint")
		}
		methods, _ := doc["code_challenge_methods_supported"].([]any)
		hasS256 := false
		for _, m := range methods {
			if s, ok := m.(string); ok && s == "S256" {
				hasS256 = true
				break
			}
		}
		if !hasS256 {
			return nil, errors.New("OAuth server does not advertise S256 PKCE")
		}
		validAuthEP, err := ValidateOAuthURL(ctx, authEP, policy)
		if err != nil {
			return nil, err
		}
		validTokenEP, err := ValidateOAuthURL(ctx, tokenEP, policy)
		if err != nil {
			return nil, err
		}
		var validRegEP string
		if regEP, ok := doc["registration_endpoint"].(string); ok && regEP != "" {
			u, err := ValidateOAuthURL(ctx, regEP, policy)
			if err != nil {
				return nil, err
			}
			validRegEP = u.String()
		}
		scope := ""
		if m := reAuthScope.FindStringSubmatch(statusErr.WWWAuth); len(m) == 2 {
			scope = m[1]
		} else if resMeta != nil {
			if ss, ok := resMeta["scopes_supported"].([]any); ok {
				var parts []string
				for _, item := range ss {
					if s, ok := item.(string); ok && s != "" {
						parts = append(parts, s)
					}
				}
				scope = strings.Join(parts, " ")
			}
		}
		return &OAuthMetadata{
			Issuer:                issuerRaw,
			Resource:              advertisedRes,
			AuthorizationEndpoint: validAuthEP.String(),
			TokenEndpoint:         validTokenEP.String(),
			RegistrationEndpoint:  validRegEP,
			Scope:                 scope,
		}, nil
	}
	if resMeta == nil {
		return nil, errors.New("MCP server did not publish OAuth protected resource or authorization server metadata")
	}
	return nil, errors.New("MCP authorization server did not publish OAuth metadata")
}

// OAuthDiscoveryReason returns a bounded label for a discovery error. The label
// is safe for logs and never includes error text, URLs, or response content.
func OAuthDiscoveryReason(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return "request_failed"
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "matching protected resource metadata"):
		return "protected_resource_mismatch"
	case strings.Contains(msg, "did not publish authorization servers"):
		return "missing_authorization_servers"
	case strings.Contains(msg, "did not publish OAuth protected resource or authorization server metadata"):
		return "missing_oauth_metadata"
	case strings.Contains(msg, "MCP authorization server did not publish OAuth metadata"):
		return "missing_authorization_server_metadata"
	case strings.Contains(msg, "OAuth metadata issuer does not match"):
		return "issuer_mismatch"
	case strings.Contains(msg, "OAuth metadata is missing authorization or token endpoint"):
		return "missing_authorization_endpoints"
	case strings.Contains(msg, "does not advertise S256 PKCE"):
		return "missing_pkce_s256"
	case strings.Contains(msg, "invalid OAuth issuer"):
		return "invalid_issuer"
	case strings.Contains(msg, "MCP initialization returned HTTP"):
		return "initialize_http_status"
	case strings.Contains(msg, "url must") || strings.Contains(msg, "url host") ||
		strings.Contains(msg, "MCP OAuth requires HTTPS") ||
		strings.Contains(msg, "invalid MCP endpoint URL") ||
		strings.Contains(msg, "private and loopback"):
		return "invalid_url"
	default:
		return "other"
	}
}

// protectedResourceMatches reports whether the server's advertised protected
// resource identifies the requested MCP endpoint. It accepts the exact endpoint
// URL and the origin of the endpoint, because some MCP servers publish an
// origin-level resource while serving metadata and MCP at a path such as /mcp/.
func protectedResourceMatches(advertised string, requested *url.URL) bool {
	if advertised == "" || requested == nil {
		return false
	}
	parsed, err := url.Parse(advertised)
	if err != nil {
		return false
	}
	normalized := strings.TrimRight(parsed.String(), "/")
	if normalized == strings.TrimRight(requested.String(), "/") {
		return true
	}
	origin := requested.Scheme + "://" + requested.Host
	return parsed.Scheme == requested.Scheme && parsed.Host == requested.Host && normalized == origin
}

func fetchOAuthMetadata(ctx context.Context, rawURL string, httpClient *http.Client, policy URLPolicy) (map[string]any, error) {
	if httpClient == nil {
		httpClient = SafeHTTPClient(policy, 20*time.Second)
	}
	u, err := ValidateOAuthURL(ctx, rawURL, policy)
	if err != nil {
		return nil, err
	}
	targetURL, err := cleanValidatedURL(u)
	if err != nil {
		return nil, err
	}
	if !safeHTTPURLPattern.MatchString(targetURL) {
		return nil, errBadRequest("invalid MCP endpoint URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, nil
	}
	var doc map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&doc); err != nil {
		return nil, nil
	}
	return doc, nil
}

// OAuthPostJSON sends an SSRF-validated JSON POST request to an OAuth registration endpoint.
func OAuthPostJSON(ctx context.Context, rawURL string, payload any, httpClient *http.Client, policy URLPolicy) (map[string]any, error) {
	if httpClient == nil {
		httpClient = SafeHTTPClient(policy, 20*time.Second)
	}
	u, err := ValidateOAuthURL(ctx, rawURL, policy)
	if err != nil {
		return nil, err
	}
	targetURL, err := cleanValidatedURL(u)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return oauthPostRaw(ctx, targetURL, "application/json", b, httpClient)
}

// OAuthPostForm sends an SSRF-validated form-encoded POST request to an OAuth token endpoint.
func OAuthPostForm(ctx context.Context, rawURL string, form url.Values, httpClient *http.Client, policy URLPolicy) (map[string]any, error) {
	if httpClient == nil {
		httpClient = SafeHTTPClient(policy, 20*time.Second)
	}
	u, err := ValidateOAuthURL(ctx, rawURL, policy)
	if err != nil {
		return nil, err
	}
	targetURL, err := cleanValidatedURL(u)
	if err != nil {
		return nil, err
	}
	return oauthPostRaw(ctx, targetURL, "application/x-www-form-urlencoded", []byte(form.Encode()), httpClient)
}

// OAuthHTTPError reports a non-2xx HTTP response from an OAuth token/registration endpoint,
// preserving HTTP status and any RFC 6749 "error" code without embedding secret values.
type OAuthHTTPError struct {
	StatusCode       int
	OAuthError       string
	ErrorDescription string
}

func (e *OAuthHTTPError) Error() string {
	switch {
	case e.OAuthError != "" && e.ErrorDescription != "":
		return fmt.Sprintf("MCP OAuth endpoint returned HTTP %d (%s: %s)", e.StatusCode, e.OAuthError, e.ErrorDescription)
	case e.OAuthError != "":
		return fmt.Sprintf("MCP OAuth endpoint returned HTTP %d (%s)", e.StatusCode, e.OAuthError)
	case e.ErrorDescription != "":
		return fmt.Sprintf("MCP OAuth endpoint returned HTTP %d (%s)", e.StatusCode, e.ErrorDescription)
	default:
		return fmt.Sprintf("MCP OAuth endpoint returned HTTP %d", e.StatusCode)
	}
}

func oauthPostRaw(ctx context.Context, targetURL, contentType string, body []byte, httpClient *http.Client) (map[string]any, error) {
	if !safeHTTPURLPattern.MatchString(targetURL) {
		return nil, errBadRequest("invalid MCP endpoint URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", contentType)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var errDoc struct {
			Error            string `json:"error"`
			ErrorDescription string `json:"error_description"`
		}
		_ = json.Unmarshal(rawErr, &errDoc)
		oauthCode := strings.TrimSpace(errDoc.Error)
		if len(oauthCode) > 64 {
			oauthCode = oauthCode[:64]
		}
		errDesc := strings.Join(strings.Fields(errDoc.ErrorDescription), " ")
		if runes := []rune(errDesc); len(runes) > 200 {
			errDesc = string(runes[:200])
		}
		return nil, &OAuthHTTPError{
			StatusCode:       resp.StatusCode,
			OAuthError:       oauthCode,
			ErrorDescription: errDesc,
		}
	}
	var out map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode MCP OAuth response: %w", err)
	}
	// Some OAuth 2.0 servers (including Bitrix24 edge cases) return HTTP 200 with an
	// error payload and no access_token. Surface it as an OAuthHTTPError so callers
	// never treat an error body as a successful grant or refresh.
	if errCode, _ := out["error"].(string); strings.TrimSpace(errCode) != "" {
		if at, _ := out["access_token"].(string); strings.TrimSpace(at) == "" {
			oauthCode := strings.TrimSpace(errCode)
			if len(oauthCode) > 64 {
				oauthCode = oauthCode[:64]
			}
			rawDesc, _ := out["error_description"].(string)
			errDesc := strings.Join(strings.Fields(rawDesc), " ")
			if runes := []rune(errDesc); len(runes) > 200 {
				errDesc = string(runes[:200])
			}
			return nil, &OAuthHTTPError{
				StatusCode:       http.StatusBadRequest,
				OAuthError:       oauthCode,
				ErrorDescription: errDesc,
			}
		}
	}
	return out, nil
}
