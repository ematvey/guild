package scim_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/scim"
	"guild.dev/server/pkg/testutil"
)

// ---------------------------------------------------------------------------
// Unit Tests: Filter Parser & Compiler (no Postgres required)
// ---------------------------------------------------------------------------

func TestCompileUserFilterValid(t *testing.T) {
	tests := []struct {
		name     string
		filter   string
		wantArgs int
		wantSub  string
	}{
		{
			name:     "empty filter",
			filter:   "   ",
			wantArgs: 0,
			wantSub:  "",
		},
		{
			name:     "userName eq",
			filter:   `userName eq "alice@example.com"`,
			wantArgs: 1,
			wantSub:  `LOWER(u.email) = LOWER($2)`,
		},
		{
			name:     "externalId exact match",
			filter:   `externalId eq "00u1234AbC"`,
			wantArgs: 1,
			wantSub:  `(u.external_id = $2)`,
		},
		{
			name:     "emails work valuePath",
			filter:   `emails[type eq "work"].value eq "alice@example.com"`,
			wantArgs: 1,
			wantSub:  `((TRUE) AND ((LOWER(u.email) = LOWER($2))))`,
		},
		{
			name:     "emails home valuePath statically false",
			filter:   `emails[type eq "home"].value eq "alice@example.com"`,
			wantArgs: 1,
			wantSub:  `((FALSE) AND ((LOWER(u.email) = LOWER($2))))`,
		},
		{
			name:     "emails bare valuePath",
			filter:   `emails[value eq "alice@example.com"]`,
			wantArgs: 1,
			wantSub:  `(LOWER(u.email) = LOWER($2))`,
		},
		{
			name:     "emails.value shorthand",
			filter:   `emails.value sw "alice"`,
			wantArgs: 1,
			wantSub:  `LIKE LOWER($2) ESCAPE '\'`,
		},
		{
			name:     "enterprise department",
			filter:   `urn:ietf:params:scim:schemas:extension:enterprise:2.0:User:department co "Eng"`,
			wantArgs: 1,
			wantSub:  `LOWER(u.department) LIKE LOWER($2) ESCAPE '\'`,
		},
		{
			name:     "boolean active and logical ops",
			filter:   `active eq true and not (title pr or name.familyName ew "Smith")`,
			wantArgs: 2,
			wantSub:  `AND (NOT (`,
		},
		{
			name:     "quoted boolean accepted",
			filter:   `ACTIVE EQ "false"`,
			wantArgs: 1,
			wantSub:  `(u.active = $2)`,
		},
		{
			name:     "sql injection payload safely parameterized inside string literal",
			filter:   `userName eq "alice' OR 1=1; DROP TABLE users; --"`,
			wantArgs: 1,
			wantSub:  `(LOWER(u.email) = LOWER($2))`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sqlStr, args, err := scim.CompileUserFilter(tc.filter, 2)
			if err != nil {
				t.Fatalf("CompileUserFilter(%q) unexpected error: %v", tc.filter, err)
			}
			if len(args) != tc.wantArgs {
				t.Fatalf("CompileUserFilter(%q): got %d args (%v), want %d", tc.filter, len(args), args, tc.wantArgs)
			}
			if tc.wantSub != "" && !strings.Contains(sqlStr, tc.wantSub) {
				t.Fatalf("CompileUserFilter(%q): sql %q missing substring %q", tc.filter, sqlStr, tc.wantSub)
			}
			if strings.Contains(strings.ToUpper(sqlStr), "DROP TABLE") {
				t.Fatalf("SQL injection leaked into generated SQL: %q", sqlStr)
			}
		})
	}
}

func TestCompileUserFilterLikeEscaping(t *testing.T) {
	_, args, err := scim.CompileUserFilter(`displayName co "100%_done\\now"`, 2)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(args) != 1 {
		t.Fatalf("expected 1 arg, got %d", len(args))
	}
	want := `%100\%\_done\\now%`
	if args[0] != want {
		t.Fatalf("got LIKE arg %q, want %q", args[0], want)
	}
}

func TestCompileUserFilterInvalidAndInjection(t *testing.T) {
	badFilters := []string{
		`userName eq "a" OR 1=1--`,
		`1 = 1`,
		`userName eq "a"; DROP TABLE users`,
		`password_hash pr`,
		`unknownAttr eq "x"`,
		`userName gt "a"`,
		`userName like "a"`,
		`active co "true"`,
		`active eq "maybe"`,
		`userName eq`,
		`(userName eq "a"`,
		`userName eq "unterminated`,
		`not ()`,
		`()`,
		`and userName eq "a"`,
		`emails[unknown eq "x"].value eq "a"`,
		`groups[value eq "123"]`,
		strings.Repeat("(", 20) + `active eq true` + strings.Repeat(")", 20),
	}

	for _, f := range badFilters {
		sqlStr, _, err := scim.CompileUserFilter(f, 2)
		if err == nil {
			t.Errorf("expected error for invalid filter %q, got sql=%q", f, sqlStr)
			continue
		}
		if !errors.Is(err, scim.ErrInvalidFilter) {
			t.Errorf("expected ErrInvalidFilter for %q, got %v", f, err)
		}
	}
}

func TestCompileGroupFilter(t *testing.T) {
	sqlStr, args, err := scim.CompileGroupFilter(`displayName eq "Engineering" or externalId sw "grp-"`, 2)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(args) != 2 {
		t.Fatalf("expected 2 args, got %d", len(args))
	}
	if !strings.Contains(sqlStr, "LOWER(t.name) = LOWER($2)") || !strings.Contains(sqlStr, "t.external_id LIKE $3") {
		t.Fatalf("unexpected group SQL: %s", sqlStr)
	}

	if _, _, err := scim.CompileGroupFilter(`members[value eq "123"]`, 2); !errors.Is(err, scim.ErrInvalidFilter) {
		t.Fatalf("expected ErrInvalidFilter for unsupported group filter, got %v", err)
	}
}

func TestParseMemberPathFilter(t *testing.T) {
	uid := "01967000-0000-7000-8000-000000000001"
	got, ok, err := scim.ParseMemberPathFilter(`members[value eq "` + uid + `"]`)
	if err != nil || !ok || got != uid {
		t.Fatalf("ParseMemberPathFilter valid: got (%q, %v, %v)", got, ok, err)
	}

	got, ok, err = scim.ParseMemberPathFilter(`urn:ietf:params:scim:schemas:core:2.0:Group:Members[VALUE EQ "` + uid + `"]`)
	if err != nil || !ok || got != uid {
		t.Fatalf("ParseMemberPathFilter URN+case: got (%q, %v, %v)", got, ok, err)
	}

	_, ok, err = scim.ParseMemberPathFilter("displayName")
	if err != nil || ok {
		t.Fatalf("ParseMemberPathFilter non-member: got (%v, %v)", ok, err)
	}

	for _, bad := range []string{
		`members[value ne "` + uid + `"]`,
		`members[display eq "Alice"]`,
		`members[value eq ""]`,
		`members[broken`,
	} {
		if _, _, err := scim.ParseMemberPathFilter(bad); !errors.Is(err, scim.ErrInvalidPath) {
			t.Errorf("expected ErrInvalidPath for %q, got %v", bad, err)
		}
	}
}

// ---------------------------------------------------------------------------
// Integration Harness (HTTP + Postgres)
// ---------------------------------------------------------------------------

type scimEnv struct {
	t      *testing.T
	pool   *pgxpool.Pool
	store  *scim.Store
	server *httptest.Server
	orgID  string
	token  string
	tokID  string
}

func newSCIMTestEnv(t *testing.T) *scimEnv {
	t.Helper()
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'SCIM Test Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}

	store := scim.NewStore(pool)
	createdTok, err := store.CreateToken(ctx, orgID, "Okta Provisioning", nil, nil)
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}

	var srv *httptest.Server
	h := scim.NewHandler(store, func() string { return srv.URL }, nil)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return &scimEnv{
		t:      t,
		pool:   pool,
		store:  store,
		server: srv,
		orgID:  orgID,
		token:  createdTok.Token,
		tokID:  createdTok.ID,
	}
}

func (e *scimEnv) do(method, path string, body any, bearer string) *http.Response {
	e.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.server.URL+path, reader)
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", scim.ContentType)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

func decodeJSON[T any](t *testing.T, resp *http.Response) T {
	t.Helper()
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode JSON (status %d): %v\nbody: %s", resp.StatusCode, err, string(raw))
	}
	return out
}

func assertSCIMContentType(t *testing.T, resp *http.Response) {
	t.Helper()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, scim.ContentType) {
		t.Fatalf("expected Content-Type %q, got %q", scim.ContentType, ct)
	}
}

// ---------------------------------------------------------------------------
// Integration Tests: Auth & Discovery
// ---------------------------------------------------------------------------

func TestSCIMTokenAuthAndLifecycle(t *testing.T) {
	env := newSCIMTestEnv(t)
	ctx := context.Background()

	// Missing Authorization header -> 401 SCIM Error.
	resp := env.do(http.MethodGet, "/scim/v2/ServiceProviderConfig", nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing auth: got %d, want 401", resp.StatusCode)
	}
	assertSCIMContentType(t, resp)
	errEnv := decodeJSON[scim.ErrorResponse](t, resp)
	if errEnv.Status != "401" || len(errEnv.Schemas) != 1 || errEnv.Schemas[0] != scim.SchemaError {
		t.Fatalf("unexpected 401 error envelope: %+v", errEnv)
	}

	// Bad bearer token -> 401.
	resp = env.do(http.MethodGet, "/scim/v2/Users", nil, "gscim_00000000000000000000000000000000")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token: got %d, want 401", resp.StatusCode)
	}

	// Expired token -> 401.
	past := time.Now().UTC().Add(-1 * time.Hour)
	expTok, err := env.store.CreateToken(ctx, env.orgID, "Expired", nil, &past)
	if err != nil {
		t.Fatalf("CreateToken expired: %v", err)
	}
	resp = env.do(http.MethodGet, "/scim/v2/Users", nil, expTok.Token)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired token: got %d, want 401", resp.StatusCode)
	}

	// Valid token succeeds and updates last_used_at.
	resp = env.do(http.MethodGet, "/scim/v2/Users", nil, env.token)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid token: got %d, want 200", resp.StatusCode)
	}

	tokens, err := env.store.ListTokens(ctx, env.orgID)
	if err != nil {
		t.Fatalf("ListTokens: %v", err)
	}
	if len(tokens) != 2 {
		t.Fatalf("expected 2 tokens, got %d", len(tokens))
	}
	var foundValid *scim.SCIMToken
	for i := range tokens {
		if tokens[i].ID == env.tokID {
			foundValid = &tokens[i]
		}
	}
	if foundValid == nil || foundValid.LastUsedAt == nil {
		t.Fatalf("expected last_used_at to be populated on valid token: %+v", foundValid)
	}
	if !strings.HasPrefix(foundValid.TokenPrefix, "gscim_") || !strings.HasSuffix(foundValid.TokenPrefix, "…") {
		t.Fatalf("unexpected masked token prefix: %q", foundValid.TokenPrefix)
	}

	// Revoked token -> 401.
	if err := env.store.RevokeToken(ctx, env.orgID, env.tokID); err != nil {
		t.Fatalf("RevokeToken: %v", err)
	}
	resp = env.do(http.MethodGet, "/scim/v2/Users", nil, env.token)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked token: got %d, want 401", resp.StatusCode)
	}
}

func TestSCIMDiscoveryEndpoints(t *testing.T) {
	env := newSCIMTestEnv(t)

	// ServiceProviderConfig
	resp := env.do(http.MethodGet, "/scim/v2/ServiceProviderConfig", nil, env.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ServiceProviderConfig: got %d, want 200", resp.StatusCode)
	}
	assertSCIMContentType(t, resp)
	spc := decodeJSON[map[string]any](t, resp)
	patchCfg, _ := spc["patch"].(map[string]any)
	filterCfg, _ := spc["filter"].(map[string]any)
	if patchCfg["supported"] != true || filterCfg["supported"] != true {
		t.Fatalf("unexpected ServiceProviderConfig: %+v", spc)
	}

	// ResourceTypes
	resp = env.do(http.MethodGet, "/scim/v2/ResourceTypes", nil, env.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ResourceTypes: got %d, want 200", resp.StatusCode)
	}
	assertSCIMContentType(t, resp)
	rts := decodeJSON[scim.ListResponse](t, resp)
	if rts.TotalResults != 2 || len(rts.Resources) != 2 {
		t.Fatalf("expected 2 resource types, got %+v", rts)
	}

	// Schemas
	resp = env.do(http.MethodGet, "/scim/v2/Schemas", nil, env.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Schemas: got %d, want 200", resp.StatusCode)
	}
	assertSCIMContentType(t, resp)
	schemas := decodeJSON[scim.ListResponse](t, resp)
	if schemas.TotalResults != 3 || len(schemas.Resources) != 3 {
		t.Fatalf("expected 3 schemas, got %+v", schemas)
	}
}

// ---------------------------------------------------------------------------
// Integration Tests: Users Full Lifecycle
// ---------------------------------------------------------------------------

func TestSCIMUsersLifecycle(t *testing.T) {
	env := newSCIMTestEnv(t)
	ctx := context.Background()

	// 1. POST /Users with Enterprise extension, title, photos, externalId.
	createPayload := map[string]any{
		"schemas":     []string{scim.SchemaUser, scim.SchemaEnterpriseUser},
		"userName":    "  Alice.Rivera@Example.COM ",
		"externalId":  "okta-00u-alice",
		"displayName": "Alice Rivera",
		"title":       "Staff Engineer",
		"name": map[string]any{
			"givenName":  "Alice",
			"familyName": "Rivera",
		},
		"emails": []map[string]any{
			{"value": "Alice.Rivera@Example.COM", "type": "work", "primary": true},
		},
		"photos": []map[string]any{
			{"value": "https://cdn.example.com/alice.png", "type": "photo", "primary": true},
		},
		scim.SchemaEnterpriseUser: map[string]any{
			"department": "Platform",
		},
	}
	resp := env.do(http.MethodPost, "/scim/v2/Users", createPayload, env.token)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /Users: got %d, want 201", resp.StatusCode)
	}
	assertSCIMContentType(t, resp)
	loc := resp.Header.Get("Location")
	alice := decodeJSON[scim.UserResource](t, resp)

	if alice.ID == "" || alice.UserName != "alice.rivera@example.com" ||
		alice.ExternalID != "okta-00u-alice" ||
		alice.DisplayName != "Alice Rivera" ||
		alice.Title != "Staff Engineer" ||
		alice.Name == nil || alice.Name.GivenName != "Alice" || alice.Name.FamilyName != "Rivera" ||
		alice.Active == nil || !*alice.Active ||
		alice.EnterpriseUser == nil || alice.EnterpriseUser.Department != "Platform" ||
		len(alice.Photos) != 1 || alice.Photos[0].Value != "https://cdn.example.com/alice.png" {
		t.Fatalf("unexpected created user: %+v", alice)
	}
	wantLoc := env.server.URL + "/scim/v2/Users/" + alice.ID
	if loc != wantLoc || alice.Meta == nil || alice.Meta.Location != wantLoc {
		t.Fatalf("unexpected Location header=%q meta=%+v want=%q", loc, alice.Meta, wantLoc)
	}

	// Reject javascript:/data: avatar URLs.
	for _, badPhoto := range []string{"javascript:alert(1)", "data:image/png;base64,AAAA"} {
		resp = env.do(http.MethodPost, "/scim/v2/Users", map[string]any{
			"userName": "badphoto@example.com",
			"photos":   []map[string]any{{"value": badPhoto}},
		}, env.token)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("bad photo %q: got %d, want 400", badPhoto, resp.StatusCode)
		}
		errRes := decodeJSON[scim.ErrorResponse](t, resp)
		if errRes.SCIMType != scim.ErrorTypeInvalidValue {
			t.Fatalf("bad photo %q: got scimType=%q, want invalidValue", badPhoto, errRes.SCIMType)
		}
	}

	// Duplicate email -> 409 uniqueness.
	resp = env.do(http.MethodPost, "/scim/v2/Users", map[string]any{
		"userName": "alice.rivera@example.com",
	}, env.token)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate email: got %d, want 409", resp.StatusCode)
	}
	dupErr := decodeJSON[scim.ErrorResponse](t, resp)
	if dupErr.SCIMType != scim.ErrorTypeUniqueness {
		t.Fatalf("duplicate email scimType: got %q, want uniqueness", dupErr.SCIMType)
	}

	// Duplicate externalId -> 409 uniqueness.
	resp = env.do(http.MethodPost, "/scim/v2/Users", map[string]any{
		"userName":   "other@example.com",
		"externalId": "okta-00u-alice",
	}, env.token)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate externalId: got %d, want 409", resp.StatusCode)
	}
	resp.Body.Close()

	// Create inactive user (active: false preserved on create) + second active user.
	resp = env.do(http.MethodPost, "/scim/v2/Users", map[string]any{
		"userName":   "bob@example.com",
		"externalId": "okta-00u-bob",
		"active":     false,
	}, env.token)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST inactive user: got %d, want 201", resp.StatusCode)
	}
	bob := decodeJSON[scim.UserResource](t, resp)
	if bob.Active == nil || *bob.Active {
		t.Fatalf("expected bob active=false, got %+v", bob.Active)
	}

	resp = env.do(http.MethodPost, "/scim/v2/Users", map[string]any{
		"userName":    "carol@example.com",
		"displayName": "Carol Chen",
	}, env.token)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST carol: got %d, want 201", resp.StatusCode)
	}
	carol := decodeJSON[scim.UserResource](t, resp)

	// 2. GET /Users with filters & pagination.
	filterTests := []struct {
		filter string
		want   int
	}{
		{`userName eq "ALICE.RIVERA@EXAMPLE.COM"`, 1},
		{`externalId eq "okta-00u-bob"`, 1},
		{`active eq true`, 2},
		{`active eq false`, 1},
		{`emails[type eq "work"].value eq "alice.rivera@example.com"`, 1},
		{`urn:ietf:params:scim:schemas:extension:enterprise:2.0:User:department eq "Platform"`, 1},
	}
	for _, ft := range filterTests {
		q := "/scim/v2/Users?filter=" + url.QueryEscape(ft.filter)
		resp = env.do(http.MethodGet, q, nil, env.token)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: got %d, want 200", q, resp.StatusCode)
		}
		list := decodeJSON[scim.ListResponse](t, resp)
		if list.TotalResults != ft.want || len(list.Resources) != ft.want {
			t.Fatalf("filter %q: got total=%d len=%d, want %d", ft.filter, list.TotalResults, len(list.Resources), ft.want)
		}
	}

	// Pagination: 3 users total, startIndex=2&count=1 -> totalResults=3, itemsPerPage=1.
	resp = env.do(http.MethodGet, "/scim/v2/Users?startIndex=2&count=1", nil, env.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pagination: got %d, want 200", resp.StatusCode)
	}
	page := decodeJSON[scim.ListResponse](t, resp)
	if page.TotalResults != 3 || page.StartIndex != 2 || page.ItemsPerPage != 1 || len(page.Resources) != 1 {
		t.Fatalf("unexpected page response: %+v", page)
	}

	// Invalid filter -> 400 invalidFilter.
	resp = env.do(http.MethodGet, "/scim/v2/Users?filter="+url.QueryEscape(`badAttr eq "1"`), nil, env.token)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid filter: got %d, want 400", resp.StatusCode)
	}
	invErr := decodeJSON[scim.ErrorResponse](t, resp)
	if invErr.SCIMType != scim.ErrorTypeInvalidFilter {
		t.Fatalf("expected invalidFilter, got %q", invErr.SCIMType)
	}

	// 3. PUT /Users/{id} preserves role, identity_type, oidc_issuer, oidc_subject on existing OIDC admin.
	oidcAdminID := crypto.UUIDv7()
	if _, err := env.pool.Exec(ctx, `
		INSERT INTO users (id, org_id, email, password_hash, role, identity_type, oidc_issuer, oidc_subject)
		VALUES ($1, $2, 'admin@example.com', 'locked', 'admin', 'oidc', 'https://idp.example.com', 'sub-admin-1')
	`, oidcAdminID, env.orgID); err != nil {
		t.Fatalf("insert oidc admin: %v", err)
	}

	resp = env.do(http.MethodPut, "/scim/v2/Users/"+oidcAdminID, map[string]any{
		"schemas":     []string{scim.SchemaUser, scim.SchemaEnterpriseUser},
		"userName":    "admin@example.com",
		"externalId":  "ext-admin-1",
		"displayName": "Org Admin",
		"title":       "VP Engineering",
		"active":      true,
		scim.SchemaEnterpriseUser: map[string]any{
			"department": "Executive",
		},
	}, env.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT oidc admin: got %d, want 200", resp.StatusCode)
	}
	putRes := decodeJSON[scim.UserResource](t, resp)
	if putRes.DisplayName != "Org Admin" || putRes.Title != "VP Engineering" || putRes.EnterpriseUser.Department != "Executive" {
		t.Fatalf("unexpected PUT result: %+v", putRes)
	}

	var gotRole, gotIDType string
	var gotIssuer, gotSub *string
	if err := env.pool.QueryRow(ctx, `
		SELECT role, identity_type, oidc_issuer, oidc_subject FROM users WHERE id = $1
	`, oidcAdminID).Scan(&gotRole, &gotIDType, &gotIssuer, &gotSub); err != nil {
		t.Fatalf("query oidc admin: %v", err)
	}
	if gotRole != "admin" || gotIDType != "oidc" ||
		gotIssuer == nil || *gotIssuer != "https://idp.example.com" ||
		gotSub == nil || *gotSub != "sub-admin-1" {
		t.Fatalf("PUT clobbered preserved identity fields: role=%q idType=%q issuer=%v sub=%v", gotRole, gotIDType, gotIssuer, gotSub)
	}

	// 4. PATCH /Users/{id} — Entra ID path-based shape (capitalized ops, dotted paths, enterprise URN, emails valuePath).
	resp = env.do(http.MethodPatch, "/scim/v2/Users/"+alice.ID, map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "Replace", "path": "name.givenName", "value": "Alicia"},
			{"op": "Replace", "path": `emails[type eq "work"].value`, "value": "alicia@example.com"},
			{"op": "Replace", "path": scim.SchemaEnterpriseUser + ":department", "value": "Security"},
			{"op": "Add", "path": "title", "value": "Principal Engineer"},
		},
	}, env.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH Entra shape: got %d, want 200", resp.StatusCode)
	}
	patchedAlice := decodeJSON[scim.UserResource](t, resp)
	if patchedAlice.UserName != "alicia@example.com" ||
		patchedAlice.Name == nil || patchedAlice.Name.GivenName != "Alicia" ||
		patchedAlice.Title != "Principal Engineer" ||
		patchedAlice.EnterpriseUser == nil || patchedAlice.EnterpriseUser.Department != "Security" {
		t.Fatalf("unexpected Entra PATCH result: %+v", patchedAlice)
	}

	// 5. PATCH /Users/{id} — Okta pathless shape deactivating user, verifying session, api_key & pairing_token revocation + auth_generation bump.
	apiKeyID := crypto.UUIDv7()
	unusedPairingID := crypto.UUIDv7()
	usedPairingID := crypto.UUIDv7()
	if _, err := env.pool.Exec(ctx, `
		INSERT INTO sessions (token_hash, user_id, expires_at, auth_generation)
		VALUES ('sess-alice-1', $1, now() + interval '1 day', 0)
	`, alice.ID); err != nil {
		t.Fatalf("insert session: %v", err)
	}
	if _, err := env.pool.Exec(ctx, `
		INSERT INTO api_keys (id, org_id, created_by, user_id, name, prefix, key_hash, auth_generation)
		VALUES ($1, $2, $3, $3, 'cli', 'gk_1234567', 'hash-alice-key-1', 0)
	`, apiKeyID, env.orgID, alice.ID); err != nil {
		t.Fatalf("insert api_key: %v", err)
	}
	if _, err := env.pool.Exec(ctx, `
		INSERT INTO pairing_tokens (id, org_id, user_id, secret_hash, expires_at, auth_generation, used_at)
		VALUES
		  ($1, $3, $4, 'pair-alice-unused', now() + interval '1 hour', 0, NULL),
		  ($2, $3, $4, 'pair-alice-used', now() + interval '1 hour', 0, now() - interval '5 minutes')
	`, unusedPairingID, usedPairingID, env.orgID, alice.ID); err != nil {
		t.Fatalf("insert pairing_tokens: %v", err)
	}

	resp = env.do(http.MethodPatch, "/scim/v2/Users/"+alice.ID, map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{
				"op": "replace",
				"value": map[string]any{
					"active":      false,
					"displayName": "Alicia Inactive",
				},
			},
		},
	}, env.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH Okta deactivate: got %d, want 200", resp.StatusCode)
	}
	deactivated := decodeJSON[scim.UserResource](t, resp)
	if deactivated.Active == nil || *deactivated.Active || deactivated.DisplayName != "Alicia Inactive" {
		t.Fatalf("unexpected Okta deactivation result: %+v", deactivated)
	}

	var authGen int64
	var sessRevoked, keyRevoked *time.Time
	var unusedPairingCount, usedPairingCount int
	if err := env.pool.QueryRow(ctx, `SELECT auth_generation FROM users WHERE id = $1`, alice.ID).Scan(&authGen); err != nil {
		t.Fatalf("query auth_generation: %v", err)
	}
	if err := env.pool.QueryRow(ctx, `SELECT revoked_at FROM sessions WHERE token_hash = 'sess-alice-1'`).Scan(&sessRevoked); err != nil {
		t.Fatalf("query session: %v", err)
	}
	if err := env.pool.QueryRow(ctx, `SELECT revoked_at FROM api_keys WHERE id = $1`, apiKeyID).Scan(&keyRevoked); err != nil {
		t.Fatalf("query api_key: %v", err)
	}
	if err := env.pool.QueryRow(ctx, `SELECT COUNT(*)::int FROM pairing_tokens WHERE id = $1`, unusedPairingID).Scan(&unusedPairingCount); err != nil {
		t.Fatalf("query unused pairing_token: %v", err)
	}
	if err := env.pool.QueryRow(ctx, `SELECT COUNT(*)::int FROM pairing_tokens WHERE id = $1`, usedPairingID).Scan(&usedPairingCount); err != nil {
		t.Fatalf("query used pairing_token: %v", err)
	}
	if authGen != 1 || sessRevoked == nil || keyRevoked == nil || unusedPairingCount != 0 || usedPairingCount != 1 {
		t.Fatalf("expected auth_generation=1, revoked session+key, deleted unused pairing token; got gen=%d sess=%v key=%v unusedPairing=%d usedPairing=%d",
			authGen, sessRevoked, keyRevoked, unusedPairingCount, usedPairingCount)
	}

	// 6. DELETE /Users/{id} soft-deactivates, revokes credentials, removes from scim_managed teams, keeps FK row intact.
	scimTeamID := crypto.UUIDv7()
	manualTeamID := crypto.UUIDv7()
	if _, err := env.pool.Exec(ctx, `
		INSERT INTO teams (id, org_id, name, scim_managed) VALUES
		  ($1, $3, 'SCIM Team', true),
		  ($2, $3, 'Manual Team', false)
	`, scimTeamID, manualTeamID, env.orgID); err != nil {
		t.Fatalf("insert teams: %v", err)
	}
	if _, err := env.pool.Exec(ctx, `
		INSERT INTO team_members (team_id, user_id) VALUES ($1, $3), ($2, $3)
	`, scimTeamID, manualTeamID, carol.ID); err != nil {
		t.Fatalf("insert team_members: %v", err)
	}
	if _, err := env.pool.Exec(ctx, `
		INSERT INTO sessions (token_hash, user_id, expires_at, auth_generation)
		VALUES ('sess-carol-1', $1, now() + interval '1 day', 0)
	`, carol.ID); err != nil {
		t.Fatalf("insert carol session: %v", err)
	}
	carolPairingID := crypto.UUIDv7()
	if _, err := env.pool.Exec(ctx, `
		INSERT INTO pairing_tokens (id, org_id, user_id, secret_hash, expires_at, auth_generation)
		VALUES ($1, $2, $3, 'pair-carol-unused', now() + interval '1 hour', 0)
	`, carolPairingID, env.orgID, carol.ID); err != nil {
		t.Fatalf("insert carol pairing_token: %v", err)
	}

	resp = env.do(http.MethodDelete, "/scim/v2/Users/"+carol.ID, nil, env.token)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /Users: got %d, want 204", resp.StatusCode)
	}

	var carolActive bool
	var carolGen int64
	var carolSessRevoked *time.Time
	var scimMemberCount, manualMemberCount, carolPairingCount int
	if err := env.pool.QueryRow(ctx, `SELECT active, auth_generation FROM users WHERE id = $1`, carol.ID).Scan(&carolActive, &carolGen); err != nil {
		t.Fatalf("query carol after delete: %v", err)
	}
	if err := env.pool.QueryRow(ctx, `SELECT revoked_at FROM sessions WHERE token_hash = 'sess-carol-1'`).Scan(&carolSessRevoked); err != nil {
		t.Fatalf("query carol session: %v", err)
	}
	_ = env.pool.QueryRow(ctx, `SELECT COUNT(*)::int FROM team_members WHERE team_id = $1 AND user_id = $2`, scimTeamID, carol.ID).Scan(&scimMemberCount)
	_ = env.pool.QueryRow(ctx, `SELECT COUNT(*)::int FROM team_members WHERE team_id = $1 AND user_id = $2`, manualTeamID, carol.ID).Scan(&manualMemberCount)
	_ = env.pool.QueryRow(ctx, `SELECT COUNT(*)::int FROM pairing_tokens WHERE id = $1`, carolPairingID).Scan(&carolPairingCount)

	if carolActive || carolGen != 1 || carolSessRevoked == nil || scimMemberCount != 0 || manualMemberCount != 1 || carolPairingCount != 0 {
		t.Fatalf("unexpected post-DELETE state: active=%v gen=%d sessRevoked=%v scimMembers=%d manualMembers=%d pairing=%d",
			carolActive, carolGen, carolSessRevoked, scimMemberCount, manualMemberCount, carolPairingCount)
	}
}

// ---------------------------------------------------------------------------
// Integration Tests: Groups Full Lifecycle & Cross-Org Isolation
// ---------------------------------------------------------------------------

func TestSCIMGroupsLifecycleAndCrossOrgIsolation(t *testing.T) {
	env := newSCIMTestEnv(t)
	ctx := context.Background()

	// Provision two users in org A.
	resp := env.do(http.MethodPost, "/scim/v2/Users", map[string]any{
		"userName":    "dev1@example.com",
		"displayName": "Dev One",
	}, env.token)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create dev1: %d", resp.StatusCode)
	}
	dev1 := decodeJSON[scim.UserResource](t, resp)

	resp = env.do(http.MethodPost, "/scim/v2/Users", map[string]any{
		"userName":    "dev2@example.com",
		"displayName": "Dev Two",
	}, env.token)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create dev2: %d", resp.StatusCode)
	}
	dev2 := decodeJSON[scim.UserResource](t, resp)

	// Create a second org B + user to verify strict cross-org isolation.
	orgBID := crypto.UUIDv7()
	foreignUserID := crypto.UUIDv7()
	if _, err := env.pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Other Org')`, orgBID); err != nil {
		t.Fatalf("insert org B: %v", err)
	}
	if _, err := env.pool.Exec(ctx, `
		INSERT INTO users (id, org_id, email, password_hash, role, identity_type)
		VALUES ($1, $2, 'foreign@example.test', '', 'member', 'scim')
	`, foreignUserID, orgBID); err != nil {
		t.Fatalf("insert foreign user: %v", err)
	}

	// 1. POST /Groups with member dev1.
	resp = env.do(http.MethodPost, "/scim/v2/Groups", map[string]any{
		"schemas":     []string{scim.SchemaGroup},
		"displayName": "Engineering",
		"externalId":  "grp-eng-01",
		"members": []map[string]any{
			{"value": dev1.ID},
		},
	}, env.token)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /Groups: got %d, want 201", resp.StatusCode)
	}
	assertSCIMContentType(t, resp)
	eng := decodeJSON[scim.GroupResource](t, resp)
	wantLoc := env.server.URL + "/scim/v2/Groups/" + eng.ID
	if resp.Header.Get("Location") != wantLoc ||
		eng.DisplayName != "Engineering" ||
		eng.ExternalID != "grp-eng-01" ||
		len(eng.Members) != 1 ||
		eng.Members[0].Value != dev1.ID ||
		eng.Members[0].Ref != env.server.URL+"/scim/v2/Users/"+dev1.ID ||
		eng.Members[0].Display != "Dev One" {
		t.Fatalf("unexpected created group: %+v", eng)
	}

	// GET /Users/{dev1} reflects group membership with $ref.
	resp = env.do(http.MethodGet, "/scim/v2/Users/"+dev1.ID, nil, env.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET dev1: %d", resp.StatusCode)
	}
	dev1Fetched := decodeJSON[scim.UserResource](t, resp)
	if len(dev1Fetched.Groups) != 1 || dev1Fetched.Groups[0].Value != eng.ID || dev1Fetched.Groups[0].Ref != wantLoc {
		t.Fatalf("expected dev1 to list Engineering group, got %+v", dev1Fetched.Groups)
	}

	// Duplicate group displayName -> 409 uniqueness.
	resp = env.do(http.MethodPost, "/scim/v2/Groups", map[string]any{
		"displayName": "Engineering",
	}, env.token)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate group: got %d, want 409", resp.StatusCode)
	}
	resp.Body.Close()

	// Cross-org member on POST /Groups -> 400 invalidValue.
	resp = env.do(http.MethodPost, "/scim/v2/Groups", map[string]any{
		"displayName": "CrossOrgAttempt",
		"members":     []map[string]any{{"value": foreignUserID}},
	}, env.token)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("cross-org create group member: got %d, want 400", resp.StatusCode)
	}
	crossErr := decodeJSON[scim.ErrorResponse](t, resp)
	if crossErr.SCIMType != scim.ErrorTypeInvalidValue {
		t.Fatalf("expected invalidValue for cross-org member, got %q", crossErr.SCIMType)
	}

	// 2. GET /Groups with filter.
	resp = env.do(http.MethodGet, "/scim/v2/Groups?filter="+url.QueryEscape(`displayName eq "engineering"`), nil, env.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /Groups filter: %d", resp.StatusCode)
	}
	gList := decodeJSON[scim.ListResponse](t, resp)
	if gList.TotalResults != 1 || len(gList.Resources) != 1 {
		t.Fatalf("expected 1 filtered group, got %+v", gList)
	}

	// 3. PATCH /Groups/{id} — add dev2, then verify cross-org add fails.
	resp = env.do(http.MethodPatch, "/scim/v2/Groups/"+eng.ID, map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "add", "path": "members", "value": []map[string]any{{"value": dev2.ID}}},
		},
	}, env.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH add member: got %d, want 200", resp.StatusCode)
	}
	eng = decodeJSON[scim.GroupResource](t, resp)
	if len(eng.Members) != 2 {
		t.Fatalf("expected 2 members after add, got %+v", eng.Members)
	}

	// Cross-org member on PATCH add -> 400 invalidValue.
	resp = env.do(http.MethodPatch, "/scim/v2/Groups/"+eng.ID, map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "add", "path": "members", "value": []map[string]any{{"value": foreignUserID}}},
		},
	}, env.token)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("PATCH cross-org member: got %d, want 400", resp.StatusCode)
	}
	resp.Body.Close()

	// Cross-org user GET -> 404.
	resp = env.do(http.MethodGet, "/scim/v2/Users/"+foreignUserID, nil, env.token)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET foreign user: got %d, want 404", resp.StatusCode)
	}

	// 4. PATCH /Groups/{id} — remove member via members[value eq "<id>"].
	resp = env.do(http.MethodPatch, "/scim/v2/Groups/"+eng.ID, map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "Remove", "path": `members[value eq "` + dev1.ID + `"]`},
		},
	}, env.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH remove member via path filter: got %d, want 200", resp.StatusCode)
	}
	eng = decodeJSON[scim.GroupResource](t, resp)
	if len(eng.Members) != 1 || eng.Members[0].Value != dev2.ID {
		t.Fatalf("expected only dev2 after path-filter remove, got %+v", eng.Members)
	}

	// 5. PATCH /Groups/{id} — remove member via value array + replace displayName.
	resp = env.do(http.MethodPatch, "/scim/v2/Groups/"+eng.ID, map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "remove", "path": "members", "value": []map[string]any{{"value": dev2.ID}}},
			{"op": "replace", "path": "displayName", "value": "Core Engineering"},
		},
	}, env.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH remove value array + rename: got %d, want 200", resp.StatusCode)
	}
	eng = decodeJSON[scim.GroupResource](t, resp)
	if eng.DisplayName != "Core Engineering" || len(eng.Members) != 0 {
		t.Fatalf("expected Core Engineering with 0 members, got %+v", eng)
	}

	// 6. PUT /Groups/{id} — replace name + exact member set.
	resp = env.do(http.MethodPut, "/scim/v2/Groups/"+eng.ID, map[string]any{
		"schemas":     []string{scim.SchemaGroup},
		"displayName": "Platform Engineering",
		"externalId":  "grp-plat-01",
		"members":     []map[string]any{{"value": dev1.ID}, {"value": dev2.ID}},
	}, env.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /Groups: got %d, want 200", resp.StatusCode)
	}
	eng = decodeJSON[scim.GroupResource](t, resp)
	if eng.DisplayName != "Platform Engineering" || eng.ExternalID != "grp-plat-01" || len(eng.Members) != 2 {
		t.Fatalf("unexpected PUT group result: %+v", eng)
	}

	// 6b. PATCH /Groups/{id} — remove with explicit empty array value: [] must be a no-op (preserve existing members).
	resp = env.do(http.MethodPatch, "/scim/v2/Groups/"+eng.ID, map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "remove", "path": "members", "value": []any{}},
		},
	}, env.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH remove members empty array: got %d, want 200", resp.StatusCode)
	}
	eng = decodeJSON[scim.GroupResource](t, resp)
	if len(eng.Members) != 2 {
		t.Fatalf("expected empty-array remove to be a no-op keeping 2 members, got %+v", eng.Members)
	}

	// 6c. PATCH /Groups/{id} — remove with omitted value clears all members.
	resp = env.do(http.MethodPatch, "/scim/v2/Groups/"+eng.ID, map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "remove", "path": "members"},
		},
	}, env.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH remove all members: got %d, want 200", resp.StatusCode)
	}
	eng = decodeJSON[scim.GroupResource](t, resp)
	if len(eng.Members) != 0 {
		t.Fatalf("expected value-less remove to clear all members, got %+v", eng.Members)
	}

	// 7. DELETE /Groups/{id} -> 204, subsequent GET -> 404.
	resp = env.do(http.MethodDelete, "/scim/v2/Groups/"+eng.ID, nil, env.token)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /Groups: got %d, want 204", resp.StatusCode)
	}
	resp = env.do(http.MethodGet, "/scim/v2/Groups/"+eng.ID, nil, env.token)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET deleted group: got %d, want 404", resp.StatusCode)
	}
}

func TestSCIMDeleteGroupClearsSkillOwnership(t *testing.T) {
	env := newSCIMTestEnv(t)
	ctx := context.Background()

	// Create a SCIM group.
	resp := env.do(http.MethodPost, "/scim/v2/Groups", map[string]any{
		"schemas":     []string{scim.SchemaGroup},
		"displayName": "Skill Owners",
		"externalId":  "grp-skill-owners",
	}, env.token)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /Groups: got %d, want 201", resp.StatusCode)
	}
	grp := decodeJSON[scim.GroupResource](t, resp)

	// Seed a registry_items skill owned by this team.
	skillID := crypto.UUIDv7()
	if _, err := env.pool.Exec(ctx, `
		INSERT INTO registry_items (id, org_id, kind, slug, description, owner_team_id)
		VALUES ($1, $2, 'skill', 'team-owned-skill', 'Owned by SCIM group', $3)
	`, skillID, env.orgID, grp.ID); err != nil {
		t.Fatalf("seed registry_items skill: %v", err)
	}

	// DELETE /scim/v2/Groups/{id} MUST clear owner_team_id and succeed with 204 No Content.
	resp = env.do(http.MethodDelete, "/scim/v2/Groups/"+grp.ID, nil, env.token)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /Groups owning a skill: got %d, want 204", resp.StatusCode)
	}

	// Verify the skill row still exists with owner_team_id = NULL.
	var ownerTeamID *string
	if err := env.pool.QueryRow(ctx, `SELECT owner_team_id::text FROM registry_items WHERE id = $1`, skillID).Scan(&ownerTeamID); err != nil {
		t.Fatalf("query registry_items after group delete: %v", err)
	}
	if ownerTeamID != nil {
		t.Fatalf("expected owner_team_id to be NULL after group delete, got %q", *ownerTeamID)
	}
}
