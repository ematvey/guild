package httpapi_test

import (
	"bytes"
	"compress/flate"
	"context"
	stdcrypto "crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"guild.dev/server/pkg/config"
	guildcrypto "guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/scim"
	"guild.dev/server/pkg/testutil"
)

type samlTestKeypair struct {
	key     *rsa.PrivateKey
	certPEM string
}

func newSAMLTestKeypair(t *testing.T) *samlTestKeypair {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42),
		Subject:      pkix.Name{CommonName: "Integration SAML IdP"},
		NotBefore:    time.Now().UTC().Add(-1 * time.Hour),
		NotAfter:     time.Now().UTC().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	return &samlTestKeypair{
		key:     key,
		certPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
	}
}

func buildSignedSAMLResponse(
	t *testing.T,
	kp *samlTestKeypair,
	idpEntityID, spEntityID, acsURL, inResponseTo, email, nameID string,
	attrs map[string][]string,
) []byte {
	t.Helper()
	now := time.Now().UTC()
	issueInstant := now.Format(time.RFC3339)
	notBefore := now.Add(-1 * time.Minute).Format(time.RFC3339)
	notOnOrAfter := now.Add(5 * time.Minute).Format(time.RFC3339)
	respID := "_resp_" + guildcrypto.UUIDv7()
	assertID := "_assert_" + guildcrypto.UUIDv7()

	// Build <saml:Assertion> in exact W3C Exclusive C14N form (no self-closing tags,
	// attributes sorted lexicographically, namespace declared once on root).
	var assertion strings.Builder
	assertion.WriteString(`<saml:Assertion xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="` + assertID + `" IssueInstant="` + issueInstant + `" Version="2.0">`)
	assertion.WriteString(`<saml:Issuer>` + idpEntityID + `</saml:Issuer>`)
	assertion.WriteString(`<saml:Subject>`)
	assertion.WriteString(`<saml:NameID Format="urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress">` + nameID + `</saml:NameID>`)
	assertion.WriteString(`<saml:SubjectConfirmation Method="urn:oasis:names:tc:SAML:2.0:cm:bearer">`)
	assertion.WriteString(`<saml:SubjectConfirmationData InResponseTo="` + inResponseTo + `" NotOnOrAfter="` + notOnOrAfter + `" Recipient="` + acsURL + `"></saml:SubjectConfirmationData>`)
	assertion.WriteString(`</saml:SubjectConfirmation>`)
	assertion.WriteString(`</saml:Subject>`)
	assertion.WriteString(`<saml:Conditions NotBefore="` + notBefore + `" NotOnOrAfter="` + notOnOrAfter + `">`)
	assertion.WriteString(`<saml:AudienceRestriction><saml:Audience>` + spEntityID + `</saml:Audience></saml:AudienceRestriction>`)
	assertion.WriteString(`</saml:Conditions>`)
	if len(attrs) > 0 {
		assertion.WriteString(`<saml:AttributeStatement>`)
		keys := make([]string, 0, len(attrs))
		for k := range attrs {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			assertion.WriteString(`<saml:Attribute Name="` + k + `">`)
			for _, v := range attrs[k] {
				assertion.WriteString(`<saml:AttributeValue>` + v + `</saml:AttributeValue>`)
			}
			assertion.WriteString(`</saml:Attribute>`)
		}
		assertion.WriteString(`</saml:AttributeStatement>`)
	}
	assertion.WriteString(`</saml:Assertion>`)

	assertionXML := assertion.String()
	digestSum := sha256.Sum256([]byte(assertionXML))
	digestB64 := base64.StdEncoding.EncodeToString(digestSum[:])

	signedInfoXML := fmt.Sprintf(
		`<ds:SignedInfo xmlns:ds="http://www.w3.org/2000/09/xmldsig#"><ds:CanonicalizationMethod Algorithm="http://www.w3.org/2001/10/xml-exc-c14n#"></ds:CanonicalizationMethod><ds:SignatureMethod Algorithm="http://www.w3.org/2001/04/xmldsig-more#rsa-sha256"></ds:SignatureMethod><ds:Reference URI="#%s"><ds:Transforms><ds:Transform Algorithm="http://www.w3.org/2000/09/xmldsig#enveloped-signature"></ds:Transform><ds:Transform Algorithm="http://www.w3.org/2001/10/xml-exc-c14n#"></ds:Transform></ds:Transforms><ds:DigestMethod Algorithm="http://www.w3.org/2001/04/xmlenc#sha256"></ds:DigestMethod><ds:DigestValue>%s</ds:DigestValue></ds:Reference></ds:SignedInfo>`,
		assertID, digestB64,
	)
	siHash := sha256.Sum256([]byte(signedInfoXML))
	sigBytes, err := rsa.SignPKCS1v15(rand.Reader, kp.key, stdcrypto.SHA256, siHash[:])
	if err != nil {
		t.Fatalf("rsa.SignPKCS1v15: %v", err)
	}
	sigB64 := base64.StdEncoding.EncodeToString(sigBytes)
	sigXML := `<ds:Signature xmlns:ds="http://www.w3.org/2000/09/xmldsig#">` + signedInfoXML + `<ds:SignatureValue>` + sigB64 + `</ds:SignatureValue></ds:Signature>`

	const issuerClose = `</saml:Issuer>`
	idx := strings.Index(assertionXML, issuerClose)
	if idx < 0 {
		t.Fatal("missing </saml:Issuer>")
	}
	signedAssertion := assertionXML[:idx+len(issuerClose)] + sigXML + assertionXML[idx+len(issuerClose):]

	_ = email
	respXML := fmt.Sprintf(
		`<samlp:Response xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" Destination="%s" ID="%s" InResponseTo="%s" IssueInstant="%s" Version="2.0"><saml:Issuer>%s</saml:Issuer><samlp:Status><samlp:StatusCode Value="urn:oasis:names:tc:SAML:2.0:status:Success"></samlp:StatusCode></samlp:Status>%s</samlp:Response>`,
		acsURL, respID, inResponseTo, issueInstant, idpEntityID, signedAssertion,
	)
	return []byte(respXML)
}

func decodeAuthnRequestID(t *testing.T, encoded string) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("base64 decode SAMLRequest: %v", err)
	}
	inflated, err := io.ReadAll(flate.NewReader(bytes.NewReader(raw)))
	if err != nil {
		t.Fatalf("flate inflate SAMLRequest: %v", err)
	}
	var authnReq struct {
		ID string `xml:"ID,attr"`
	}
	if err := xml.Unmarshal(inflated, &authnReq); err != nil {
		t.Fatalf("unmarshal AuthnRequest XML: %v", err)
	}
	if authnReq.ID == "" {
		t.Fatalf("AuthnRequest missing ID: %s", string(inflated))
	}
	return authnReq.ID
}

func TestSCIMAndSAMLIdPFullLifecycle(t *testing.T) {
	ctx := context.Background()
	pool, connStr := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	masterKeyHex, _ := guildcrypto.RandomToken()
	masterKey, _ := guildcrypto.MasterKeyBytes(masterKeyHex)
	jwtSecret, _ := guildcrypto.RandomToken()

	cfg := &config.Config{
		DatabaseURL: connStr,
		DevMode:     true,
		OrgName:     "Acme Corp",
		JWTSecret:   jwtSecret,
	}

	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "test", Commit: "abc"},
		pool,
		s3.NewMemoryStore(),
		masterKey,
		nil,
	)
	t.Cleanup(func() { app.Close(context.Background()) })

	srv := httptest.NewServer(app)
	t.Cleanup(srv.Close)
	cfg.APIURL = srv.URL

	// Seed default org + admin user + admin session.
	orgID, err := app.Auth.Store().EnsureDefaultOrg(ctx, cfg.OrgName)
	if err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}
	adminID := guildcrypto.UUIDv7()
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, org_id, email, password_hash, role, identity_type, display_name, oidc_issuer, oidc_subject)
		VALUES ($1::uuid, $2::uuid, 'admin@acme.test', '', 'admin', 'oidc', 'Acme Admin', 'https://idp.example.com', 'sub-acme-admin')
	`, adminID, orgID); err != nil {
		t.Fatalf("insert admin: %v", err)
	}
	adminToken, err := app.Auth.Store().CreateSessionForCredential(ctx, adminID, 0)
	if err != nil {
		t.Fatalf("CreateSessionForCredential(admin): %v", err)
	}

	noRedirectClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	doJSON := func(method, path, bearer string, body any) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			rdr = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, srv.URL+path, rdr)
		if err != nil {
			t.Fatalf("NewRequest %s %s: %v", method, path, err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := noRedirectClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body %s %s: %v", method, path, err)
		}
		return resp, raw
	}

	// -----------------------------------------------------------------------
	// 1. Admin creates a SCIM token via POST /api/v1/admin/scim/tokens
	//    and lists it via GET /api/v1/admin/scim/tokens (also verify Control surface).
	// -----------------------------------------------------------------------
	resp, raw := doJSON(http.MethodPost, "/api/v1/admin/scim/tokens", adminToken, map[string]any{
		"name":            "Okta Production",
		"expires_in_days": 90,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/admin/scim/tokens: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var createdTokResp struct {
		Token struct {
			ID          string  `json:"id"`
			Name        string  `json:"name"`
			TokenPrefix string  `json:"token_prefix"`
			Token       string  `json:"token"`
			CreatedAt   string  `json:"created_at"`
			ExpiresAt   *string `json:"expires_at"`
		} `json:"token"`
		SCIMBaseURL string `json:"scim_base_url"`
	}
	if err := json.Unmarshal(raw, &createdTokResp); err != nil {
		t.Fatalf("decode create scim token: %v", err)
	}
	if createdTokResp.Token.ID == "" || !strings.HasPrefix(createdTokResp.Token.Token, "gscim_") {
		t.Fatalf("unexpected created scim token: %+v", createdTokResp.Token)
	}
	if createdTokResp.Token.ExpiresAt == nil || *createdTokResp.Token.ExpiresAt == "" {
		t.Fatalf("expected expires_at to be populated for expires_in_days=90")
	}
	if createdTokResp.SCIMBaseURL != srv.URL+"/scim/v2" {
		t.Fatalf("scim_base_url = %q, want %q", createdTokResp.SCIMBaseURL, srv.URL+"/scim/v2")
	}
	scimTokenID := createdTokResp.Token.ID
	scimRawToken := createdTokResp.Token.Token

	resp, raw = doJSON(http.MethodGet, "/api/v1/control/admin/scim/tokens", adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/control/admin/scim/tokens: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var listTokResp struct {
		Tokens      []scim.SCIMToken `json:"tokens"`
		SCIMBaseURL string           `json:"scim_base_url"`
	}
	if err := json.Unmarshal(raw, &listTokResp); err != nil {
		t.Fatalf("decode list scim tokens: %v", err)
	}
	if len(listTokResp.Tokens) != 1 || listTokResp.Tokens[0].ID != scimTokenID {
		t.Fatalf("expected 1 SCIM token %s, got %+v", scimTokenID, listTokResp.Tokens)
	}
	if listTokResp.SCIMBaseURL != srv.URL+"/scim/v2" {
		t.Fatalf("list scim_base_url = %q, want %q", listTokResp.SCIMBaseURL, srv.URL+"/scim/v2")
	}

	// -----------------------------------------------------------------------
	// 2. External IdP pre-provisions user via POST /scim/v2/Users and adds them
	//    to "Platform Engineering" via POST /scim/v2/Groups.
	// -----------------------------------------------------------------------
	resp, raw = doJSON(http.MethodPost, "/scim/v2/Users", scimRawToken, map[string]any{
		"schemas":     []string{scim.SchemaUser, scim.SchemaEnterpriseUser},
		"userName":    "dana@acme.test",
		"externalId":  "okta-user-991",
		"displayName": "Dana Rivera",
		"name": map[string]any{
			"givenName":  "Dana",
			"familyName": "Rivera",
		},
		"title":  "Staff Platform Engineer",
		"active": true,
		scim.SchemaEnterpriseUser: map[string]any{
			"department": "Infrastructure",
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /scim/v2/Users: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var scimUser scim.UserResource
	if err := json.Unmarshal(raw, &scimUser); err != nil {
		t.Fatalf("decode scim user: %v", err)
	}
	if scimUser.ID == "" || scimUser.UserName != "dana@acme.test" {
		t.Fatalf("unexpected scim user: %+v", scimUser)
	}

	resp, raw = doJSON(http.MethodPost, "/scim/v2/Groups", scimRawToken, map[string]any{
		"schemas":     []string{scim.SchemaGroup},
		"displayName": "Platform Engineering",
		"externalId":  "okta-grp-plateng",
		"members": []map[string]any{
			{"value": scimUser.ID},
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /scim/v2/Groups: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var scimGroup scim.GroupResource
	if err := json.Unmarshal(raw, &scimGroup); err != nil {
		t.Fatalf("decode scim group: %v", err)
	}

	// Verify rich SCIM fields are exposed on admin /users, /teams, and /teams/{id}/members.
	resp, raw = doJSON(http.MethodGet, "/api/v1/admin/users", adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/admin/users: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var usersList struct {
		Users []struct {
			ID          string   `json:"id"`
			Email       string   `json:"email"`
			Active      bool     `json:"active"`
			ExternalID  *string  `json:"external_id"`
			GivenName   *string  `json:"given_name"`
			FamilyName  *string  `json:"family_name"`
			Title       *string  `json:"title"`
			Department  *string  `json:"department"`
			SCIMManaged bool     `json:"scim_managed"`
			Teams       []string `json:"teams"`
		} `json:"users"`
	}
	if err := json.Unmarshal(raw, &usersList); err != nil {
		t.Fatalf("decode admin users: %v", err)
	}
	foundDana := false
	for _, u := range usersList.Users {
		if u.ID != scimUser.ID {
			continue
		}
		foundDana = true
		if !u.Active || !u.SCIMManaged {
			t.Fatalf("expected Dana active=true scim_managed=true, got %+v", u)
		}
		if u.ExternalID == nil || *u.ExternalID != "okta-user-991" {
			t.Fatalf("expected external_id=okta-user-991, got %v", u.ExternalID)
		}
		if u.GivenName == nil || *u.GivenName != "Dana" || u.FamilyName == nil || *u.FamilyName != "Rivera" {
			t.Fatalf("expected given/family Dana Rivera, got %v / %v", u.GivenName, u.FamilyName)
		}
		if u.Title == nil || *u.Title != "Staff Platform Engineer" {
			t.Fatalf("expected title Staff Platform Engineer, got %v", u.Title)
		}
		if u.Department == nil || *u.Department != "Infrastructure" {
			t.Fatalf("expected department Infrastructure, got %v", u.Department)
		}
		if !slices.Contains(u.Teams, "Platform Engineering") {
			t.Fatalf("expected Dana in Platform Engineering team, got %v", u.Teams)
		}
	}
	if !foundDana {
		t.Fatalf("Dana (%s) missing from GET /api/v1/admin/users", scimUser.ID)
	}

	resp, raw = doJSON(http.MethodGet, "/api/v1/admin/teams", adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/admin/teams: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var teamsList struct {
		Teams []struct {
			ID          string  `json:"id"`
			Name        string  `json:"name"`
			ExternalID  *string `json:"external_id"`
			SCIMManaged bool    `json:"scim_managed"`
			MemberCount int64   `json:"member_count"`
		} `json:"teams"`
	}
	if err := json.Unmarshal(raw, &teamsList); err != nil {
		t.Fatalf("decode admin teams: %v", err)
	}
	if len(teamsList.Teams) != 1 || teamsList.Teams[0].Name != "Platform Engineering" || !teamsList.Teams[0].SCIMManaged ||
		teamsList.Teams[0].ExternalID == nil || *teamsList.Teams[0].ExternalID != "okta-grp-plateng" || teamsList.Teams[0].MemberCount != 1 {
		t.Fatalf("unexpected admin teams payload: %+v", teamsList.Teams)
	}

	resp, raw = doJSON(http.MethodGet, "/api/v1/admin/teams/"+scimGroup.ID+"/members", adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/admin/teams/{id}/members: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var teamMembers struct {
		Members []struct {
			ID          string  `json:"id"`
			Active      bool    `json:"active"`
			SCIMManaged bool    `json:"scim_managed"`
			Title       *string `json:"title"`
			Department  *string `json:"department"`
		} `json:"members"`
	}
	if err := json.Unmarshal(raw, &teamMembers); err != nil {
		t.Fatalf("decode team members: %v", err)
	}
	if len(teamMembers.Members) != 1 || teamMembers.Members[0].ID != scimUser.ID || !teamMembers.Members[0].SCIMManaged {
		t.Fatalf("unexpected team members payload: %+v", teamMembers.Members)
	}

	// -----------------------------------------------------------------------
	// 3. Admin creates a SAML 2.0 auth provider, verifies public GET /api/v1/auth/providers
	//    and valid XML from GET /api/v1/auth/saml/metadata?provider=<slug>.
	// -----------------------------------------------------------------------
	kp := newSAMLTestKeypair(t)
	const (
		samlSlug     = "okta-saml"
		idpEntityID  = "https://idp.example.com/saml/metadata"
		idpSSOURL    = "https://idp.example.com/saml/sso"
	)
	resp, raw = doJSON(http.MethodPost, "/api/v1/admin/auth/providers", adminToken, map[string]any{
		"slug":       samlSlug,
		"name":       "Okta SAML",
		"protocol":   "saml",
		"enabled":    true,
		"is_default": true,
		"config": map[string]any{
			"idp_entity_id":       idpEntityID,
			"idp_sso_url":         idpSSOURL,
			"idp_certificate_pem": kp.certPEM,
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/admin/auth/providers: status=%d body=%s", resp.StatusCode, string(raw))
	}

	// Verify public provider discovery (both direct and via Control bypass surface, unauthenticated).
	for _, path := range []string{"/api/v1/auth/providers", "/api/v1/control/auth/providers"} {
		resp, raw = doJSON(http.MethodGet, path, "", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status=%d body=%s", path, resp.StatusCode, string(raw))
		}
		var pubResp struct {
			Providers []struct {
				Slug        string `json:"slug"`
				Name        string `json:"name"`
				Protocol    string `json:"protocol"`
				LoginURL    string `json:"login_url"`
				MetadataURL string `json:"metadata_url"`
			} `json:"providers"`
		}
		if err := json.Unmarshal(raw, &pubResp); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if len(pubResp.Providers) != 1 || pubResp.Providers[0].Slug != samlSlug || pubResp.Providers[0].Protocol != "saml" {
			t.Fatalf("unexpected providers from %s: %+v", path, pubResp.Providers)
		}
	}

	// Verify SAML SP metadata returns valid XML containing EntityDescriptor + ACS URL.
	resp, raw = doJSON(http.MethodGet, "/api/v1/auth/saml/metadata?provider="+samlSlug, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/auth/saml/metadata: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var metaDoc struct {
		XMLName  xml.Name `xml:"EntityDescriptor"`
		EntityID string   `xml:"entityID,attr"`
	}
	if err := xml.Unmarshal(raw, &metaDoc); err != nil {
		t.Fatalf("invalid SAML metadata XML: %v\n%s", err, string(raw))
	}
	expectedSPEntityID := srv.URL + "/api/v1/auth/saml/metadata?provider=" + samlSlug
	if metaDoc.EntityID != expectedSPEntityID {
		t.Fatalf("metadata entityID = %q, want %q", metaDoc.EntityID, expectedSPEntityID)
	}
	if !strings.Contains(string(raw), srv.URL+"/api/v1/auth/saml/acs") {
		t.Fatalf("metadata XML missing ACS URL: %s", string(raw))
	}

	// -----------------------------------------------------------------------
	// 4. User starts GET /api/v1/auth/saml/login?provider=<slug> and completes
	//    cross-origin POST /api/v1/auth/saml/acs with real RSA-SHA256 signed SAML Response
	//    and cross-origin Origin: https://idp.example.com header.
	// -----------------------------------------------------------------------
	loginNonce, _ := guildcrypto.RandomToken()
	loginReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/auth/saml/login?provider="+samlSlug+"&nonce="+loginNonce, nil)
	loginResp, err := noRedirectClient.Do(loginReq)
	if err != nil {
		t.Fatalf("GET /api/v1/auth/saml/login: %v", err)
	}
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusFound {
		t.Fatalf("SAML login expected 302, got %d", loginResp.StatusCode)
	}
	ssoRedirect, err := url.Parse(loginResp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse SAML login Location: %v", err)
	}
	samlReqID := decodeAuthnRequestID(t, ssoRedirect.Query().Get("SAMLRequest"))
	relayState := ssoRedirect.Query().Get("RelayState")
	if relayState == "" {
		t.Fatal("missing RelayState in SAML login redirect")
	}
	stateCookies := loginResp.Cookies()
	if len(stateCookies) == 0 {
		t.Fatal("expected guild_saml_state cookie from SAML login")
	}

	acsURL := srv.URL + "/api/v1/auth/saml/acs"
	signedRespXML := buildSignedSAMLResponse(
		t, kp, idpEntityID, expectedSPEntityID, acsURL, samlReqID,
		"dana@acme.test", "dana@acme.test",
		map[string][]string{
			"email":       {"dana@acme.test"},
			"displayName": {"Dana Rivera"},
		},
	)
	form := url.Values{
		"SAMLResponse": {base64.StdEncoding.EncodeToString(signedRespXML)},
		"RelayState":   {relayState},
	}
	acsReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, acsURL, strings.NewReader(form.Encode()))
	acsReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// Simulate real external IdP cross-origin form POST to verify CSRF exemption!
	acsReq.Header.Set("Origin", "https://idp.example.com")
	for _, c := range stateCookies {
		acsReq.AddCookie(c)
	}
	acsResp, err := noRedirectClient.Do(acsReq)
	if err != nil {
		t.Fatalf("POST /api/v1/auth/saml/acs: %v", err)
	}
	acsBody, _ := io.ReadAll(acsResp.Body)
	_ = acsResp.Body.Close()
	if acsResp.StatusCode != http.StatusFound {
		t.Fatalf("POST /api/v1/auth/saml/acs expected 302, got %d body=%s", acsResp.StatusCode, string(acsBody))
	}

	redirectTarget, err := url.Parse(acsResp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse ACS Location: %v", err)
	}
	frag, err := url.ParseQuery(redirectTarget.Fragment)
	if err != nil {
		t.Fatalf("parse ACS fragment: %v", err)
	}
	danaSessionToken := frag.Get("oidc_token")
	if danaSessionToken == "" {
		t.Fatalf("missing session token in ACS redirect fragment: %s", redirectTarget.String())
	}

	// Verify session passes GET /api/v1/auth/me AND linked seamlessly to SCIM pre-provisioned user ID.
	resp, raw = doJSON(http.MethodGet, "/api/v1/auth/me", danaSessionToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/auth/me: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var meResp struct {
		ID    string `json:"id"`
		Email string `json:"email"`
		OrgID string `json:"org_id"`
	}
	if err := json.Unmarshal(raw, &meResp); err != nil {
		t.Fatalf("decode /auth/me: %v", err)
	}
	if meResp.ID != scimUser.ID {
		t.Fatalf("SAML login did not link to SCIM pre-provisioned user: got %s, want %s", meResp.ID, scimUser.ID)
	}
	if meResp.Email != "dana@acme.test" {
		t.Fatalf("unexpected /auth/me email: %s", meResp.Email)
	}

	// Verify SCIM "Platform Engineering" team membership was preserved across SAML login.
	var memberCount int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*)::int
		FROM team_members tm
		JOIN teams t ON t.id = tm.team_id
		WHERE t.org_id = $1::uuid AND t.name = 'Platform Engineering' AND tm.user_id = $2::uuid
	`, orgID, scimUser.ID).Scan(&memberCount); err != nil {
		t.Fatalf("query Platform Engineering membership: %v", err)
	}
	if memberCount != 1 {
		t.Fatalf("expected SCIM Platform Engineering membership preserved after SAML login, got count=%d", memberCount)
	}

	// -----------------------------------------------------------------------
	// 5. External IdP deactivates Dana via PATCH /scim/v2/Users/{id} ->
	//    Dana's existing session IMMEDIATELY fails GET /api/v1/auth/me (401/403)!
	// -----------------------------------------------------------------------
	resp, raw = doJSON(http.MethodPatch, "/scim/v2/Users/"+scimUser.ID, scimRawToken, map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "replace", "path": "active", "value": false},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /scim/v2/Users/{id}: status=%d body=%s", resp.StatusCode, string(raw))
	}

	resp, raw = doJSON(http.MethodGet, "/api/v1/auth/me", danaSessionToken, nil)
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected deactivated user's session to fail /auth/me with 401/403, got %d body=%s", resp.StatusCode, string(raw))
	}

	// -----------------------------------------------------------------------
	// 6. Admin revokes the SCIM token via DELETE /api/v1/admin/scim/tokens/{id} ->
	//    subsequent GET /scim/v2/Users returns 401!
	// -----------------------------------------------------------------------
	resp, raw = doJSON(http.MethodDelete, "/api/v1/admin/scim/tokens/"+scimTokenID, adminToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /api/v1/admin/scim/tokens/{id}: status=%d body=%s", resp.StatusCode, string(raw))
	}
	var delResp struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(raw, &delResp); err != nil || !delResp.OK {
		t.Fatalf("expected {\"ok\":true}, got %s", string(raw))
	}

	// Revoking again returns 404.
	resp, _ = doJSON(http.MethodDelete, "/api/v1/admin/scim/tokens/"+scimTokenID, adminToken, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on second revoke, got %d", resp.StatusCode)
	}

	// Subsequent SCIM call with revoked token returns 401.
	resp, raw = doJSON(http.MethodGet, "/scim/v2/Users", scimRawToken, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after SCIM token revocation, got %d body=%s", resp.StatusCode, string(raw))
	}
}
