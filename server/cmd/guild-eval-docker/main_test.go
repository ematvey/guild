package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type stub func(*http.Request) (*http.Response, error)

func (f stub) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestScope(t *testing.T) {
	a, b, c := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	fleet := fmt.Sprintf(`[{"Id":%q},{"Id":%q,"Labels":{"guild.verifies":%q}},{"Id":%q}]`, a, b, a[:12], c)
	client := &http.Client{Transport: stub(func(r *http.Request) (*http.Response, error) {
		var data string
		switch r.URL.Path {
		case "/containers/json":
			data = fleet
		case "/exec/" + a + "/json":
			data = fmt.Sprintf(`{"ContainerID":%q}`, a)
		case "/exec/" + c + "/json":
			data = fmt.Sprintf(`{"ContainerID":%q}`, c)
		default:
			t.Fatalf("unexpected request %s", r.URL.Path)
		}
		rr := httptest.NewRecorder()
		rr.WriteString(data)
		return rr.Result(), nil
	})}
	for _, tc := range []struct {
		method, path string
		ok           bool
	}{
		{"HEAD", "/_ping", true}, {"GET", "/v1.52/containers/json", false},
		{"POST", "/v1.52/containers/" + a[:12] + "/exec", true},
		{"POST", "/containers/" + c + "/exec", false},
		{"POST", "/containers/" + b + "/stop", false},
		{"PUT", "/containers/" + b + "/archive", true},
		{"GET", "/containers/" + c + "/archive", false},
		{"POST", "/exec/" + a + "/start", true}, {"POST", "/exec/" + c + "/start", false},
		{"GET", "/containers/main/json", false},
	} {
		if allowed(httptest.NewRequest(tc.method, tc.path, nil), client) != tc.ok {
			t.Errorf("unexpected decision for %s", tc.path)
		}
	}
	fleet = "[]"
	if allowed(httptest.NewRequest("POST", "/containers/"+a+"/exec", nil), client) {
		t.Fatal("access retained after cleanup")
	}
}
