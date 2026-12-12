package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type mcpProxyRoute struct {
	target  *url.URL
	headers map[string]string
}

// mcpHeaderProxy is a loopback HTTP proxy that injects static headers (including
// Authorization: placeholder for Substrate atenet-egress ActorJWT replacement)
// and active W3C trace headers on outbound MCP requests from prime-agent.
type mcpHeaderProxy struct {
	listener net.Listener
	server   *http.Server
	address  string

	mu     sync.RWMutex
	routes map[string]*mcpProxyRoute

	trace atomic.Pointer[traceHeaders]
}

func newMCPHeaderProxy() (*mcpHeaderProxy, error) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen MCP proxy: %w", err)
	}
	p := &mcpHeaderProxy{
		listener: lis,
		address:  "http://" + lis.Addr().String(),
		routes:   make(map[string]*mcpProxyRoute),
	}
	p.server = &http.Server{
		Handler:           http.HandlerFunc(p.dispatch),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = p.server.Serve(lis)
	}()
	return p, nil
}

func (p *mcpHeaderProxy) URL(name string) string {
	return fmt.Sprintf("%s/%s", p.address, name)
}

func (p *mcpHeaderProxy) SetRoutes(routes map[string]*mcpProxyRoute) {
	p.mu.Lock()
	defer p.mu.Unlock()
	copied := make(map[string]*mcpProxyRoute, len(routes))
	for k, v := range routes {
		copied[k] = v
	}
	p.routes = copied
}

func (p *mcpHeaderProxy) SetTrace(th *traceHeaders) {
	if p == nil {
		return
	}
	p.trace.Store(th)
}

func (p *mcpHeaderProxy) ClearTrace(expected *traceHeaders) {
	if p == nil {
		return
	}
	p.trace.CompareAndSwap(expected, nil)
}

func (p *mcpHeaderProxy) Close(ctx context.Context) error {
	if p == nil || p.server == nil {
		return nil
	}
	return p.server.Shutdown(ctx)
}

func (p *mcpHeaderProxy) dispatch(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	name, subPath, hasSub := strings.Cut(trimmed, "/")

	p.mu.RLock()
	route := p.routes[name]
	p.mu.RUnlock()
	if route == nil {
		http.Error(w, "unknown MCP server", http.StatusNotFound)
		return
	}

	th := p.trace.Load()
	proxy := &httputil.ReverseProxy{
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = route.target.Scheme
			pr.Out.URL.Host = route.target.Host
			targetPath := route.target.Path
			if hasSub && subPath != "" {
				targetPath = strings.TrimRight(targetPath, "/") + "/" + subPath
			}
			pr.Out.URL.Path = targetPath
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = route.target.RawQuery
			if r.URL.RawQuery != "" {
				if pr.Out.URL.RawQuery != "" {
					pr.Out.URL.RawQuery += "&" + r.URL.RawQuery
				} else {
					pr.Out.URL.RawQuery = r.URL.RawQuery
				}
			}
			pr.Out.Host = route.target.Host

			hasAuth := false
			for key, value := range route.headers {
				if strings.EqualFold(key, "Authorization") {
					hasAuth = true
				}
				pr.Out.Header.Set(key, value)
			}
			if !hasAuth {
				pr.Out.Header.Set("Authorization", DefaultEgressAuthHeader)
			}
			if th != nil {
				if th.Traceparent != "" {
					pr.Out.Header.Set("traceparent", th.Traceparent)
				}
				if th.Tracestate != "" {
					pr.Out.Header.Set("tracestate", th.Tracestate)
				}
				if th.RunID != "" {
					pr.Out.Header.Set("X-Guild-Run-Id", th.RunID)
				}
			}
		},
	}
	proxy.ServeHTTP(w, r)
}
