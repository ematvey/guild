package auth

import (
	"context"
	"encoding/json"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/testutil"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNativeDirectory(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}
	s := NewStore(pool)
	org, err := s.EnsureDefaultOrg(ctx, "Guild")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.BootstrapNative(ctx, org, "admin@example.test", "example test phrase"); err != nil {
		t.Fatal(err)
	}
	if err = s.BootstrapNative(ctx, org, "", ""); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{NativeDirectory: true}
	mux := http.NewServeMux()
	NewHandler(s, NewIDPRecheck(s, cfg, nil, nil), cfg, nil, nil).RegisterRoutes(mux)
	call := func(method, path, token, body string, want int) map[string]any {
		t.Helper()
		r := httptest.NewRequest(method, "/api/v1/"+path, strings.NewReader(body))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d expected %d", method, path, w.Code, want)
		}
		var v map[string]any
		json.Unmarshal(w.Body.Bytes(), &v)
		return v
	}
	call("GET", "auth/oidc/login", "", "", 404)
	call("POST", "auth/login", "", `{"email":"admin@example.test","password":"wrong"}`, 401)
	admin := call("POST", "auth/login", "", `{"email":"admin@example.test","password":"example test phrase"}`, 200)["token"].(string)
	alice := `{"email":"alice@example.test","password":"another test phrase","role":"member"}`
	id := call("POST", "admin/users", admin, alice, 200)["id"].(string)
	member := call("POST", "auth/login", "", alice, 200)["token"].(string)
	call("POST", "admin/teams", member, `{"name":"Research"}`, 403)
	team := call("POST", "admin/teams", admin, `{"name":"Research"}`, 200)["id"].(string)
	path := "admin/teams/" + team
	call("POST", path+"/members", admin, `{"user_id":"`+id+`"}`, 200)
	if len(call("GET", path+"/members", admin, "", 200)["members"].([]any)) != 1 {
		t.Fatal("team membership missing")
	}
	call("DELETE", path+"/members/"+id, admin, "", 200)
	call("PUT", path, admin, `{"name":"Engineering"}`, 200)
	call("DELETE", path, admin, "", 200)
	call("PUT", "admin/users/"+id, admin, `{"active":false}`, 200)
	call("GET", "auth/me", member, "", 401)
	call("POST", "auth/login", "", alice, 401)
	call("PUT", "admin/users/"+id, admin, `{"active":true,"role":"admin"}`, 200)
	call("GET", "auth/me", member, "", 401)
	cfg.NativeDirectory = false
	mux = http.NewServeMux()
	NewHandler(s, NewIDPRecheck(s, cfg, nil, nil), cfg, nil, nil).RegisterRoutes(mux)
	call("POST", "auth/login", "", alice, 404)
	call("POST", "admin/teams", admin, `{"name":"Research"}`, 405)
}
