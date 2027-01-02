// Command guild-eval-docker exposes Docker exec and copy for one active
// Terminal-Bench trial pair. Harbor uses the original daemon socket.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"regexp"
	"strings"
)

var version = regexp.MustCompile(`^/v[0-9]+\.[0-9]+/`)
var id = regexp.MustCompile(`^[a-f0-9]{12,64}$`)

type container struct {
	ID     string
	Labels map[string]string
}

func get(ctx context.Context, client *http.Client, path string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", "http://docker"+path, nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return errors.New("docker lookup failed")
	}
	return json.NewDecoder(res.Body).Decode(dst)
}

func allowed(r *http.Request, client *http.Client) bool {
	path := version.ReplaceAllString(r.URL.Path, "/")
	if path == "/_ping" && (r.Method == "HEAD" || r.Method == "GET") || path == "/version" && r.Method == "GET" {
		return true
	}
	parts := strings.Split(path, "/")
	if len(parts) != 4 || parts[0] != "" || !id.MatchString(parts[2]) {
		return false
	}
	target := parts[2]
	switch parts[1] {
	case "containers":
		switch r.Method + " " + parts[3] {
		case "GET json", "GET archive", "HEAD archive", "PUT archive", "POST exec":
		default:
			return false
		}
	case "exec":
		switch r.Method + " " + parts[3] {
		case "GET json", "POST start", "POST resize":
		default:
			return false
		}
		var exec struct{ ContainerID string }
		if get(r.Context(), client, "/exec/"+target+"/json", &exec) != nil || !id.MatchString(exec.ContainerID) {
			return false
		}
		target = exec.ContainerID
	default:
		return false
	}
	var running []container
	if get(r.Context(), client, "/containers/json", &running) != nil {
		return false
	}
	var pair []string
	for _, c := range running {
		if primary := c.Labels["guild.verifies"]; id.MatchString(primary) {
			pair = append(pair, c.ID, primary)
		}
	}
	if len(pair) != 2 {
		return false
	}
	for _, c := range running {
		if strings.HasPrefix(c.ID, target) && (c.ID == pair[0] || strings.HasPrefix(c.ID, pair[1])) {
			return true
		}
	}
	return false
}

func main() {
	path := flag.String("socket", "", "private socket path for the eval runner")
	flag.Parse()
	if *path == "" {
		log.Fatal("missing -socket")
	}
	listener, err := net.Listen("unix", *path)
	if err != nil {
		log.Fatal(err)
	}
	defer listener.Close()
	if err = os.Chmod(*path, 0600); err != nil {
		log.Fatal(err)
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", "/run/docker.sock")
	}}
	client := &http.Client{Transport: transport}
	proxy := &httputil.ReverseProxy{Transport: transport, Rewrite: func(r *httputil.ProxyRequest) {
		r.Out.URL.Scheme = "http"
		r.Out.URL.Host = "docker"
		r.Out.URL.RawPath = ""
	}}
	log.Fatal(http.Serve(listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowed(r, client) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "Use docker exec or docker cp with the assigned trial or verification container ID only."})
			return
		}
		proxy.ServeHTTP(w, r)
	})))
}
