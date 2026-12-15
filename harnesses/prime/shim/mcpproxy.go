// Header-injecting MCP proxy. kagent's MCP tool config can carry static
// headers and a token passthrough flag, but prime-agent's MCP client cannot.
// The proxy adds both on the wire.
package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
)

const proxyAddr = "127.0.0.1:7802"

type proxyRoute struct {
	target      *url.URL
	headers     map[string]string
	passthrough bool
	token       atomic.Value // string
}

var (
	routesMu sync.RWMutex
	routes   = map[string]*proxyRoute{}
)

// registerProxy adds one MCP server to the proxy table.
func registerProxy(name, rawURL string, headers map[string]string, passthrough bool) {
	target, err := url.Parse(rawURL)
	if err != nil {
		slog.Error("invalid MCP server URL", "name", name, "url", rawURL, "error", err)
		return
	}
	routesMu.Lock()
	defer routesMu.Unlock()
	routes[name] = &proxyRoute{target: target, headers: headers, passthrough: passthrough}
}

// proxyURL is the local URL prime-agent uses for a proxied MCP server.
func proxyURL(name string) string {
	return fmt.Sprintf("http://%s/%s", proxyAddr, name)
}

// setTaskToken records the A2A bearer token of the current turn so
// token-passthrough MCP servers can forward it.
func setTaskToken(token string) {
	routesMu.RLock()
	defer routesMu.RUnlock()
	for _, route := range routes {
		if route.passthrough {
			route.token.Store(token)
		}
	}
}

// serveProxy starts the MCP proxy listener in the background.
func serveProxy() {
	mux := http.NewServeMux()
	mux.HandleFunc("/", dispatch)
	go func() {
		if err := http.ListenAndServe(proxyAddr, mux); err != nil {
			slog.Error("MCP proxy stopped", "error", err)
		}
	}()
}

func dispatch(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	routesMu.RLock()
	route := routes[name]
	routesMu.RUnlock()
	if route == nil {
		http.Error(w, "unknown MCP server", http.StatusNotFound)
		return
	}
	var token string
	if route.passthrough {
		token, _ = route.token.Load().(string)
		if token == "" {
			http.Error(w, "MCP caller credential unavailable", http.StatusUnauthorized)
			return
		}
	}
	proxy := &httputil.ReverseProxy{
		FlushInterval: -1,
		Director: func(out *http.Request) {
			out.URL.Scheme = route.target.Scheme
			out.URL.Host = route.target.Host
			out.URL.Path = route.target.Path
			out.URL.RawPath = route.target.RawPath
			out.URL.RawQuery = route.target.RawQuery
			out.Host = route.target.Host
			for key, value := range route.headers {
				out.Header.Set(key, value)
			}
			if route.passthrough {
				out.Header.Set("Authorization", "Bearer "+token)
			}
		},
	}
	proxy.ServeHTTP(w, r)
}
