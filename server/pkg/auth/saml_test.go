package auth

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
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
	"guild.dev/server/pkg/testutil"
)

type testSAMLIdP struct {
	entityID string
	rsaKey   *rsa.PrivateKey
	ecKey    *ecdsa.PrivateKey
	certPEM  string
	useECDSA bool
}

func newTestSAMLIdP(t *testing.T, entityID string, useECDSA bool, notBefore, notAfter time.Time) *testSAMLIdP {
	t.Helper()
	idp := &testSAMLIdP{entityID: entityID, useECDSA: useECDSA}

	var pub any
	var signer any
	if useECDSA {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("generate ECDSA key: %v", err)
		}
		idp.ecKey = k
		pub = &k.PublicKey
		signer = k
	} else {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatalf("generate RSA key: %v", err)
		}
		idp.rsaKey = k
		pub = &k.PublicKey
		signer = k
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "Test SAML IdP", Organization: []string{"Guild Test"}},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, signer)
	if err != nil {
		t.Fatalf("create self-signed cert: %v", err)
	}
	idp.certPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	return idp
}

type testSAMLResponseSpec struct {
	ResponseID    string
	AssertionID   string
	InResponseTo  string
	Destination   string
	Issuer        string
	SPEntityID    string
	StatusCode    string
	NameID        string
	NotBefore     time.Time
	NotOnOrAfter  time.Time
	Attrs         map[string][]string
	SignAssertion bool
	SignResponse  bool
}

func (idp *testSAMLIdP) buildSignedResponse(t *testing.T, spec testSAMLResponseSpec) []byte {
	t.Helper()
	if spec.ResponseID == "" {
		spec.ResponseID = "_resp_" + guildcrypto.UUIDv7()
	}
	if spec.AssertionID == "" {
		spec.AssertionID = "_assert_" + guildcrypto.UUIDv7()
	}
	if spec.Issuer == "" {
		spec.Issuer = idp.entityID
	}
	if spec.StatusCode == "" {
		spec.StatusCode = samlStatusSuccess
	}
	now := time.Now().UTC()
	if spec.NotBefore.IsZero() {
		spec.NotBefore = now.Add(-1 * time.Minute)
	}
	if spec.NotOnOrAfter.IsZero() {
		spec.NotOnOrAfter = now.Add(5 * time.Minute)
	}

	assertionXML := buildTestAssertionXML(spec)
	if spec.SignAssertion {
		assertionXML = idp.signEnvelopedXML(t, assertionXML, spec.AssertionID, true)
	}

	var resp strings.Builder
	resp.WriteString(`<samlp:Response xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion"`)
	resp.WriteString(` ID="` + xmlEscapeAttr(spec.ResponseID) + `"`)
	resp.WriteString(` Version="2.0"`)
	resp.WriteString(` IssueInstant="` + now.Format(time.RFC3339) + `"`)
	if spec.InResponseTo != "" {
		resp.WriteString(` InResponseTo="` + xmlEscapeAttr(spec.InResponseTo) + `"`)
	}
	if spec.Destination != "" {
		resp.WriteString(` Destination="` + xmlEscapeAttr(spec.Destination) + `"`)
	}
	resp.WriteString(`>`)
	resp.WriteString(`<saml:Issuer>` + xmlEscapeText(spec.Issuer) + `</saml:Issuer>`)
	resp.WriteString(`<samlp:Status><samlp:StatusCode Value="` + xmlEscapeAttr(spec.StatusCode) + `"/></samlp:Status>`)
	resp.WriteString(assertionXML)
	resp.WriteString(`</samlp:Response>`)

	out := resp.String()
	if spec.SignResponse {
		out = idp.signEnvelopedXML(t, out, spec.ResponseID, false)
	}
	return []byte(out)
}

func buildTestAssertionXML(spec testSAMLResponseSpec) string {
	now := time.Now().UTC()
	var b strings.Builder
	b.WriteString(`<saml:Assertion xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="` + xmlEscapeAttr(spec.AssertionID) + `" IssueInstant="` + now.Format(time.RFC3339) + `" Version="2.0">`)
	b.WriteString(`<saml:Issuer>` + xmlEscapeText(spec.Issuer) + `</saml:Issuer>`)
	b.WriteString(`<saml:Subject>`)
	b.WriteString(`<saml:NameID Format="` + samlDefaultNameIDFormat + `">` + xmlEscapeText(spec.NameID) + `</saml:NameID>`)
	b.WriteString(`<saml:SubjectConfirmation Method="urn:oasis:names:tc:SAML:2.0:cm:bearer">`)
	b.WriteString(`<saml:SubjectConfirmationData NotOnOrAfter="` + spec.NotOnOrAfter.UTC().Format(time.RFC3339) + `"`)
	if spec.InResponseTo != "" {
		b.WriteString(` InResponseTo="` + xmlEscapeAttr(spec.InResponseTo) + `"`)
	}
	if spec.Destination != "" {
		b.WriteString(` Recipient="` + xmlEscapeAttr(spec.Destination) + `"`)
	}
	b.WriteString(`/>`)
	b.WriteString(`</saml:SubjectConfirmation>`)
	b.WriteString(`</saml:Subject>`)
	b.WriteString(`<saml:Conditions NotBefore="` + spec.NotBefore.UTC().Format(time.RFC3339) + `" NotOnOrAfter="` + spec.NotOnOrAfter.UTC().Format(time.RFC3339) + `">`)
	if spec.SPEntityID != "" {
		b.WriteString(`<saml:AudienceRestriction><saml:Audience>` + xmlEscapeText(spec.SPEntityID) + `</saml:Audience></saml:AudienceRestriction>`)
	}
	b.WriteString(`</saml:Conditions>`)
	if len(spec.Attrs) > 0 {
		b.WriteString(`<saml:AttributeStatement>`)
		// Deterministic key order.
		keys := make([]string, 0, len(spec.Attrs))
		for k := range spec.Attrs {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			b.WriteString(`<saml:Attribute Name="` + xmlEscapeAttr(k) + `">`)
			for _, v := range spec.Attrs[k] {
				b.WriteString(`<saml:AttributeValue>` + xmlEscapeText(v) + `</saml:AttributeValue>`)
			}
			b.WriteString(`</saml:Attribute>`)
		}
		b.WriteString(`</saml:AttributeStatement>`)
	}
	b.WriteString(`</saml:Assertion>`)
	return b.String()
}

// signEnvelopedXML inserts a real W3C XML-DSig enveloped signature (exc-c14n + SHA-256)
// as a direct child of the root element of rawXML.
func (idp *testSAMLIdP) signEnvelopedXML(t *testing.T, rawXML, targetID string, isAssertion bool) string {
	t.Helper()
	elem, err := parseXMLDOM([]byte(rawXML))
	if err != nil {
		t.Fatalf("parse XML for signing: %v", err)
	}
	canonTarget := canonicalizeXML(elem, c14nOpts{exclusive: true})
	digestSum := sha256.Sum256(canonTarget)
	digestB64 := base64.StdEncoding.EncodeToString(digestSum[:])

	sigAlg := algSigRSASHA256
	if idp.useECDSA {
		sigAlg = algSigECDSASHA256
	}

	signedInfoXML := fmt.Sprintf(
		`<ds:SignedInfo xmlns:ds="%s"><ds:CanonicalizationMethod Algorithm="%s"></ds:CanonicalizationMethod><ds:SignatureMethod Algorithm="%s"></ds:SignatureMethod><ds:Reference URI="#%s"><ds:Transforms><ds:Transform Algorithm="%s"></ds:Transform><ds:Transform Algorithm="%s"></ds:Transform></ds:Transforms><ds:DigestMethod Algorithm="%s"></ds:DigestMethod><ds:DigestValue>%s</ds:DigestValue></ds:Reference></ds:SignedInfo>`,
		nsXMLDSig, algExcC14N, sigAlg, xmlEscapeAttr(targetID), algEnvelopedSignature, algExcC14N, algDigestSHA256, digestB64,
	)

	siElem, err := parseXMLDOM([]byte(signedInfoXML))
	if err != nil {
		t.Fatalf("parse SignedInfo: %v", err)
	}
	canonSI := canonicalizeXML(siElem, c14nOpts{exclusive: true})
	siHash := sha256.Sum256(canonSI)

	var sigBytes []byte
	if idp.useECDSA {
		r, s, err := ecdsa.Sign(rand.Reader, idp.ecKey, siHash[:])
		if err != nil {
			t.Fatalf("ecdsa sign: %v", err)
		}
		coordBytes := (idp.ecKey.Curve.Params().BitSize + 7) / 8
		sigBytes = make([]byte, 2*coordBytes)
		r.FillBytes(sigBytes[:coordBytes])
		s.FillBytes(sigBytes[coordBytes:])
	} else {
		sigBytes, err = rsa.SignPKCS1v15(rand.Reader, idp.rsaKey, crypto.SHA256, siHash[:])
		if err != nil {
			t.Fatalf("rsa sign: %v", err)
		}
	}
	sigB64 := base64.StdEncoding.EncodeToString(sigBytes)

	sigXML := fmt.Sprintf(`<ds:Signature xmlns:ds="%s">%s<ds:SignatureValue>%s</ds:SignatureValue></ds:Signature>`, nsXMLDSig, signedInfoXML, sigB64)

	// Insert right after </saml:Issuer> (standard SAML 2.0 schema placement).
	const marker = `</saml:Issuer>`
	idx := strings.Index(rawXML, marker)
	if idx == -1 {
		t.Fatalf("expected %s in XML for signature placement", marker)
	}
	insertPos := idx + len(marker)
	_ = isAssertion
	return rawXML[:insertPos] + sigXML + rawXML[insertPos:]
}

func setupTestSAMLHandler(t *testing.T, idp *testSAMLIdP, slug string, customCfg *SAMLProviderConfig) (*Handler, *http.ServeMux, *AuthProvider, string) {
	t.Helper()
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	masterKeyHex := strings.Repeat("ab", 32)
	masterKey, _ := guildcrypto.MasterKeyBytes(masterKeyHex)
	cfg := &config.Config{
		APIURL:       "https://guild.example.com",
		OrgName:      "SAML Test Org",
		JWTSecret:    "test-jwt-secret-key-for-saml-tests-123456",
		MasterKeyHex: masterKeyHex,
	}
	store := NewStore(pool)
	orgID, err := store.EnsureDefaultOrg(ctx, cfg.OrgName)
	if err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}

	sc := SAMLProviderConfig{
		IDPEntityID:       idp.entityID,
		IDPSSOURL:         "https://idp.example.com/sso/saml",
		IDPCertificatePEM: idp.certPEM,
	}
	if customCfg != nil {
		sc = *customCfg
		if sc.IDPEntityID == "" {
			sc.IDPEntityID = idp.entityID
		}
		if sc.IDPSSOURL == "" {
			sc.IDPSSOURL = "https://idp.example.com/sso/saml"
		}
		if sc.IDPCertificatePEM == "" {
			sc.IDPCertificatePEM = idp.certPEM
		}
	}

	prov, err := store.CreateAuthProvider(ctx, orgID, masterKey, AuthProviderInput{
		Slug:     slug,
		Name:     "Corporate SAML",
		Protocol: ProtocolSAML,
		Config:   AuthProviderConfig{SAML: &sc},
	})
	if err != nil {
		t.Fatalf("CreateAuthProvider: %v", err)
	}

	h := NewHandler(store, nil, cfg, masterKey, nil)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	return h, mux, prov, orgID
}

func TestSAMLMetadataAndAuthnRequest(t *testing.T) {
	now := time.Now().UTC()
	idp := newTestSAMLIdP(t, "https://idp.example.com/saml", false, now.Add(-time.Hour), now.Add(24*time.Hour))
	_, mux, _, _ := setupTestSAMLHandler(t, idp, "okta-saml", nil)

	// 1. Metadata XML
	metaRec := httptest.NewRecorder()
	metaReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/saml/metadata?provider=okta-saml", nil)
	mux.ServeHTTP(metaRec, metaReq)
	if metaRec.Code != http.StatusOK {
		t.Fatalf("metadata status=%d body=%s", metaRec.Code, metaRec.Body.String())
	}
	if ct := metaRec.Header().Get("Content-Type"); !strings.Contains(ct, "application/samlmetadata+xml") {
		t.Fatalf("unexpected Content-Type: %q", ct)
	}
	metaBody := metaRec.Body.String()
	wantEntity := `entityID="https://guild.example.com/api/v1/auth/saml/metadata?provider=okta-saml"`
	if !strings.Contains(metaBody, wantEntity) || !strings.Contains(metaBody, `Location="https://guild.example.com/api/v1/auth/saml/acs"`) {
		t.Fatalf("metadata missing expected entityID or ACS URL:\n%s", metaBody)
	}

	// 2. AuthnRequest redirect
	nonce, _ := guildcrypto.RandomToken()
	loginRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/saml/login?provider=okta-saml&return_to=/control/settings&nonce="+nonce, nil)
	mux.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusFound {
		t.Fatalf("login status=%d body=%s", loginRec.Code, loginRec.Body.String())
	}
	loc, err := url.Parse(loginRec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	if loc.Host != "idp.example.com" || loc.Path != "/sso/saml" {
		t.Fatalf("unexpected redirect location: %s", loc.String())
	}
	samlReqB64 := loc.Query().Get("SAMLRequest")
	relayState := loc.Query().Get("RelayState")
	if samlReqB64 == "" || relayState == "" {
		t.Fatalf("missing SAMLRequest or RelayState in redirect: %s", loc.String())
	}

	// Decode & raw-inflate SAMLRequest to verify valid SAML 2.0 AuthnRequest XML.
	compressed, err := base64.StdEncoding.DecodeString(samlReqB64)
	if err != nil {
		t.Fatalf("decode SAMLRequest base64: %v", err)
	}
	inflated, err := io.ReadAll(flate.NewReader(bytes.NewReader(compressed)))
	if err != nil {
		t.Fatalf("inflate SAMLRequest: %v", err)
	}
	reqElem, err := parseXMLDOM(inflated)
	if err != nil {
		t.Fatalf("parse AuthnRequest XML: %v", err)
	}
	if reqElem.Local != "AuthnRequest" || reqElem.NamespaceURI != nsSAMLProtocol {
		t.Fatalf("unexpected root element: %s (%s)", reqElem.Local, reqElem.NamespaceURI)
	}
	if !strings.HasPrefix(reqElem.attr("ID"), "_guild_") {
		t.Fatalf("expected _guild_ ID prefix, got %q", reqElem.attr("ID"))
	}
	if reqElem.attr("AssertionConsumerServiceURL") != "https://guild.example.com/api/v1/auth/saml/acs" {
		t.Fatalf("unexpected ACS URL in AuthnRequest: %q", reqElem.attr("AssertionConsumerServiceURL"))
	}

	// Verify state cookie is HttpOnly + Secure + SameSite=None (for HTTPS cross-site POST).
	cookies := loginRec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != samlStateCookieName || !cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].SameSite != http.SameSiteNoneMode {
		t.Fatalf("unexpected SAML state cookies: %+v", cookies)
	}
}

func TestSAMLACSEndToEndRSAAndECDSA(t *testing.T) {
	boolPtr := func(b bool) *bool { return &b }
	cases := []struct {
		name                 string
		useECDSA             bool
		signAssertion        bool
		signResponse         bool
		wantAssertionsSigned *bool
	}{
		{name: "RSA-SHA256-Assertion", useECDSA: false, signAssertion: true, signResponse: false},
		{name: "ECDSA-SHA256-Assertion", useECDSA: true, signAssertion: true, signResponse: false},
		{name: "RSA-SHA256-Response", useECDSA: false, signAssertion: false, signResponse: true, wantAssertionsSigned: boolPtr(false)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			idp := newTestSAMLIdP(t, "https://idp.example.com/saml", tc.useECDSA, now.Add(-time.Hour), now.Add(24*time.Hour))
			h, mux, prov, _ := setupTestSAMLHandler(t, idp, "corp-saml", &SAMLProviderConfig{
				AdminRole:            "saml-admin",
				WantAssertionsSigned: tc.wantAssertionsSigned,
			})

			// Step 1: Start login to get state cookie, RelayState, and AuthnRequest ID.
			nonce, _ := guildcrypto.RandomToken()
			loginRec := httptest.NewRecorder()
			mux.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/saml/login?provider=corp-saml&nonce="+nonce, nil))
			if loginRec.Code != http.StatusFound {
				t.Fatalf("login failed: %d %s", loginRec.Code, loginRec.Body.String())
			}
			loc, _ := url.Parse(loginRec.Header().Get("Location"))
			relayState := loc.Query().Get("RelayState")
			stateCookie := loginRec.Result().Cookies()[0]

			compressed, _ := base64.StdEncoding.DecodeString(loc.Query().Get("SAMLRequest"))
			inflated, _ := io.ReadAll(flate.NewReader(bytes.NewReader(compressed)))
			reqElem, _ := parseXMLDOM(inflated)
			reqID := reqElem.attr("ID")

			// Step 2: Build signed SAMLResponse with rich directory attributes & ADFS/Entra URIs.
			rawResp := idp.buildSignedResponse(t, testSAMLResponseSpec{
				InResponseTo:  reqID,
				Destination:   h.samlACSURL(),
				SPEntityID:    h.samlSPEntityID(prov),
				NameID:        "saml-user-001",
				SignAssertion: tc.signAssertion,
				SignResponse:  tc.signResponse,
				Attrs: map[string][]string{
					"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress": {"alice@corp.example.com"},
					"http://schemas.microsoft.com/identity/claims/displayname":           {"Alice Corp"},
					"givenName":   {"Alice"},
					"sn":          {"Corp"},
					"title":       {"Principal Engineer"},
					"department":  {"Platform"},
					"http://schemas.microsoft.com/ws/2008/06/identity/claims/groups": {"/engineering", "security"},
					"roles": {"saml-admin", "mcp:github"},
				},
			})

			form := url.Values{
				"SAMLResponse": {base64.StdEncoding.EncodeToString(rawResp)},
				"RelayState":   {relayState},
			}
			acsReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/saml/acs", strings.NewReader(form.Encode()))
			acsReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			acsReq.AddCookie(stateCookie)

			acsRec := httptest.NewRecorder()
			mux.ServeHTTP(acsRec, acsReq)
			if acsRec.Code != http.StatusFound {
				t.Fatalf("ACS expected 302, got %d body=%s", acsRec.Code, acsRec.Body.String())
			}

			redir, err := url.Parse(acsRec.Header().Get("Location"))
			if err != nil {
				t.Fatalf("parse redirect: %v", err)
			}
			frag, _ := url.ParseQuery(redir.Fragment)
			sessToken := frag.Get("oidc_token")
			if sessToken == "" || frag.Get("email") != "alice@corp.example.com" || frag.Get("nonce") != nonce {
				t.Fatalf("unexpected post-login fragment: %q", redir.Fragment)
			}

			// Step 3: Verify session token works on /api/v1/auth/me and user fields/teams were persisted.
			meReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
			meReq.Header.Set("Authorization", "Bearer "+sessToken)
			meRec := httptest.NewRecorder()
			mux.ServeHTTP(meRec, meReq)
			if meRec.Code != http.StatusOK {
				t.Fatalf("/api/v1/auth/me failed: %d %s", meRec.Code, meRec.Body.String())
			}
			var info UserInfo
			if err := json.Unmarshal(meRec.Body.Bytes(), &info); err != nil {
				t.Fatalf("decode /me: %v", err)
			}
			if info.Email != "alice@corp.example.com" || info.Role != "admin" {
				t.Fatalf("unexpected /me user info: %+v", info)
			}

			u, err := h.store.GetUser(context.Background(), info.ID)
			if err != nil {
				t.Fatalf("GetUser: %v", err)
			}
			if u.IdentityType != ProtocolSAML || !u.Active ||
				u.GivenName == nil || *u.GivenName != "Alice" ||
				u.FamilyName == nil || *u.FamilyName != "Corp" ||
				u.Title == nil || *u.Title != "Principal Engineer" ||
				u.Department == nil || *u.Department != "Platform" {
				t.Fatalf("unexpected persisted SAML user: %+v", u)
			}
			teams, err := h.store.ListTeams(context.Background(), u.OrgID)
			if err != nil {
				t.Fatalf("ListTeams: %v", err)
			}
			var teamNames []string
			for _, tm := range teams {
				teamNames = append(teamNames, tm.Name)
			}
			if !slices.Equal(teamNames, []string{"engineering", "security"}) {
				t.Fatalf("unexpected SAML teams: %v", teamNames)
			}
		})
	}
}

func TestSAMLSecurityRejectionsAndXSW(t *testing.T) {
	now := time.Now().UTC()
	idp := newTestSAMLIdP(t, "https://idp.example.com/saml", false, now.Add(-time.Hour), now.Add(24*time.Hour))
	otherIdP := newTestSAMLIdP(t, "https://idp.example.com/saml", false, now.Add(-time.Hour), now.Add(24*time.Hour))

	spEntity := "https://guild.example.com/api/v1/auth/saml/metadata?provider=corp"
	acsURL := "https://guild.example.com/api/v1/auth/saml/acs"
	reqID := "_guild_0123456789abcdef0123456789abcdef"

	baseCfg := &SAMLProviderConfig{
		IDPEntityID:       idp.entityID,
		IDPSSOURL:         "https://idp.example.com/sso/saml",
		IDPCertificatePEM: idp.certPEM,
	}

	makeOpts := func(cache *samlReplayCache) samlVerifyOptions {
		return samlVerifyOptions{
			Config:            baseCfg,
			ProviderSlug:      "corp",
			ExpectedRequestID: reqID,
			ExpectedACSURL:    acsURL,
			ExpectedSPEntity:  spEntity,
			Now:               now,
			ReplayCache:       cache,
		}
	}

	// 1. XSW Attack #1: Signed decoy Assertion hidden in <samlp:Extensions>, unsigned attacker Assertion as direct child.
	t.Run("XSW_SignedDecoyInExtensions_UnsignedEvilDirectChild", func(t *testing.T) {
		decoySpec := testSAMLResponseSpec{
			AssertionID:   "_decoy_signed",
			InResponseTo:  reqID,
			Destination:   acsURL,
			Issuer:        idp.entityID,
			SPEntityID:    spEntity,
			NameID:        "legit@corp.example.com",
			Attrs:         map[string][]string{"email": {"legit@corp.example.com"}},
			SignAssertion: true,
		}
		signedDecoy := idp.signEnvelopedXML(t, buildTestAssertionXML(decoySpec), decoySpec.AssertionID, true)
		evilSpec := testSAMLResponseSpec{
			AssertionID:  "_evil_unsigned",
			InResponseTo: reqID,
			Destination:  acsURL,
			Issuer:       idp.entityID,
			SPEntityID:   spEntity,
			NameID:       "attacker-admin@corp.example.com",
			Attrs:        map[string][]string{"email": {"attacker-admin@corp.example.com"}, "roles": {"guild-admin"}},
		}
		unsignedEvil := buildTestAssertionXML(evilSpec)
		xswXML := fmt.Sprintf(
			`<samlp:Response xmlns:samlp="%s" xmlns:saml="%s" ID="_resp_xsw1" Version="2.0" IssueInstant="%s" InResponseTo="%s" Destination="%s"><saml:Issuer>%s</saml:Issuer><samlp:Extensions>%s</samlp:Extensions><samlp:Status><samlp:StatusCode Value="%s"/></samlp:Status>%s</samlp:Response>`,
			nsSAMLProtocol, nsSAMLAssertion, now.Format(time.RFC3339), reqID, acsURL, idp.entityID, signedDecoy, samlStatusSuccess, unsignedEvil,
		)
		if _, err := verifyAndParseSAMLResponse([]byte(xswXML), makeOpts(newSAMLReplayCache())); err == nil {
			t.Fatal("XSW attack (signed decoy in Extensions + unsigned attacker assertion) MUST fail")
		}
	})

	// 2. XSW Attack #2: Two direct-child Assertions (one signed, one unsigned attacker).
	t.Run("XSW_MultipleDirectChildAssertions", func(t *testing.T) {
		legit := idp.signEnvelopedXML(t, buildTestAssertionXML(testSAMLResponseSpec{
			AssertionID: "_legit_1", InResponseTo: reqID, Destination: acsURL, Issuer: idp.entityID, SPEntityID: spEntity, NameID: "legit@corp.example.com",
		}), "_legit_1", true)
		evil := buildTestAssertionXML(testSAMLResponseSpec{
			AssertionID: "_evil_2", InResponseTo: reqID, Destination: acsURL, Issuer: idp.entityID, SPEntityID: spEntity, NameID: "evil@corp.example.com",
		})
		xswXML := fmt.Sprintf(
			`<samlp:Response xmlns:samlp="%s" xmlns:saml="%s" ID="_resp_xsw2" Version="2.0" IssueInstant="%s" InResponseTo="%s" Destination="%s"><saml:Issuer>%s</saml:Issuer><samlp:Status><samlp:StatusCode Value="%s"/></samlp:Status>%s%s</samlp:Response>`,
			nsSAMLProtocol, nsSAMLAssertion, now.Format(time.RFC3339), reqID, acsURL, idp.entityID, samlStatusSuccess, evil, legit,
		)
		if _, err := verifyAndParseSAMLResponse([]byte(xswXML), makeOpts(newSAMLReplayCache())); err == nil {
			t.Fatal("XSW attack (multiple direct-child assertions) MUST fail")
		}
	})

	// 3. XSW Attack #3: Signature inside attacker Assertion whose Reference URI points to a different element ID.
	t.Run("XSW_ReferenceURIMismatch", func(t *testing.T) {
		legitXML := idp.signEnvelopedXML(t, buildTestAssertionXML(testSAMLResponseSpec{
			AssertionID: "_legit_ref", InResponseTo: reqID, Destination: acsURL, Issuer: idp.entityID, SPEntityID: spEntity, NameID: "legit@corp.example.com",
		}), "_legit_ref", true)
		// Mutate Assertion ID without updating Reference URI -> URI points to #_legit_ref while Assertion ID is #_evil_ref.
		mutated := strings.Replace(legitXML, `ID="_legit_ref"`, `ID="_evil_ref"`, 1)
		respXML := fmt.Sprintf(
			`<samlp:Response xmlns:samlp="%s" xmlns:saml="%s" ID="_resp_xsw3" Version="2.0" IssueInstant="%s" InResponseTo="%s" Destination="%s"><saml:Issuer>%s</saml:Issuer><samlp:Status><samlp:StatusCode Value="%s"/></samlp:Status>%s</samlp:Response>`,
			nsSAMLProtocol, nsSAMLAssertion, now.Format(time.RFC3339), reqID, acsURL, idp.entityID, samlStatusSuccess, mutated,
		)
		if _, err := verifyAndParseSAMLResponse([]byte(respXML), makeOpts(newSAMLReplayCache())); err == nil {
			t.Fatal("Reference URI mismatch MUST fail")
		}
	})

	// 4. Tampered email after signing.
	t.Run("TamperedAttributeAfterSigning", func(t *testing.T) {
		valid := idp.buildSignedResponse(t, testSAMLResponseSpec{
			InResponseTo: reqID, Destination: acsURL, SPEntityID: spEntity, NameID: "alice@corp.example.com",
			Attrs: map[string][]string{"email": {"alice@corp.example.com"}}, SignAssertion: true,
		})
		tampered := bytes.ReplaceAll(valid, []byte("alice@corp.example.com"), []byte("admin@corp.example.com"))
		if _, err := verifyAndParseSAMLResponse(tampered, makeOpts(newSAMLReplayCache())); err == nil {
			t.Fatal("tampered assertion MUST fail digest verification")
		}
	})

	// 5. Unsigned Response and Assertion.
	t.Run("UnsignedAssertionRejected", func(t *testing.T) {
		unsigned := idp.buildSignedResponse(t, testSAMLResponseSpec{
			InResponseTo: reqID, Destination: acsURL, SPEntityID: spEntity, NameID: "alice@corp.example.com",
			SignAssertion: false, SignResponse: false,
		})
		if _, err := verifyAndParseSAMLResponse(unsigned, makeOpts(newSAMLReplayCache())); err == nil {
			t.Fatal("unsigned assertion MUST fail")
		}
	})

	// 6. Wrong certificate.
	t.Run("WrongCertificateRejected", func(t *testing.T) {
		wrongSigned := otherIdP.buildSignedResponse(t, testSAMLResponseSpec{
			InResponseTo: reqID, Destination: acsURL, SPEntityID: spEntity, NameID: "alice@corp.example.com",
			SignAssertion: true,
		})
		if _, err := verifyAndParseSAMLResponse(wrongSigned, makeOpts(newSAMLReplayCache())); err == nil {
			t.Fatal("response signed by untrusted certificate MUST fail")
		}
	})

	// 7. Expired assertion.
	t.Run("ExpiredAssertionRejected", func(t *testing.T) {
		expired := idp.buildSignedResponse(t, testSAMLResponseSpec{
			InResponseTo: reqID, Destination: acsURL, SPEntityID: spEntity, NameID: "alice@corp.example.com",
			NotBefore: now.Add(-10 * time.Minute), NotOnOrAfter: now.Add(-2 * time.Minute),
			SignAssertion: true,
		})
		if _, err := verifyAndParseSAMLResponse(expired, makeOpts(newSAMLReplayCache())); err == nil {
			t.Fatal("expired assertion MUST fail")
		}
	})

	// 8. Wrong Audience.
	t.Run("WrongAudienceRejected", func(t *testing.T) {
		badAud := idp.buildSignedResponse(t, testSAMLResponseSpec{
			InResponseTo: reqID, Destination: acsURL, SPEntityID: "https://other-sp.example.com/metadata",
			NameID: "alice@corp.example.com", SignAssertion: true,
		})
		if _, err := verifyAndParseSAMLResponse(badAud, makeOpts(newSAMLReplayCache())); err == nil {
			t.Fatal("wrong audience MUST fail")
		}
	})

	// 9. Wrong InResponseTo.
	t.Run("WrongInResponseToRejected", func(t *testing.T) {
		badIRT := idp.buildSignedResponse(t, testSAMLResponseSpec{
			InResponseTo: "_guild_wrong_request_id", Destination: acsURL, SPEntityID: spEntity,
			NameID: "alice@corp.example.com", SignAssertion: true,
		})
		if _, err := verifyAndParseSAMLResponse(badIRT, makeOpts(newSAMLReplayCache())); err == nil {
			t.Fatal("wrong InResponseTo MUST fail")
		}
	})

	// 10. DTD / XXE Directive rejected.
	t.Run("DTDRejected", func(t *testing.T) {
		dtd := []byte(`<!DOCTYPE foo [<!ENTITY xxe "bar">]><samlp:Response xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol"/>`)
		if _, err := verifyAndParseSAMLResponse(dtd, makeOpts(newSAMLReplayCache())); err == nil {
			t.Fatal("DTD/XXE directive MUST fail")
		}
	})

	// 11. Replay attack rejected.
	t.Run("ReplayAttackRejected", func(t *testing.T) {
		cache := newSAMLReplayCache()
		valid := idp.buildSignedResponse(t, testSAMLResponseSpec{
			AssertionID: "_unique_replay_id_1", InResponseTo: reqID, Destination: acsURL, SPEntityID: spEntity,
			NameID: "alice@corp.example.com", SignAssertion: true,
		})
		if _, err := verifyAndParseSAMLResponse(valid, makeOpts(cache)); err != nil {
			t.Fatalf("first presentation should succeed: %v", err)
		}
		if _, err := verifyAndParseSAMLResponse(valid, makeOpts(cache)); err == nil {
			t.Fatal("second presentation (replay) MUST fail")
		}
	})

	// 12. Finding #3: WantAssertionsSigned=true (default) MUST reject unsigned Assertion inside signed Response;
	// WantAssertionsSigned=false MUST allow it.
	t.Run("WantAssertionsSignedEnforcement", func(t *testing.T) {
		respSignedOnly := idp.buildSignedResponse(t, testSAMLResponseSpec{
			InResponseTo: reqID, Destination: acsURL, SPEntityID: spEntity,
			NameID: "alice@corp.example.com", SignAssertion: false, SignResponse: true,
		})
		// Default (nil -> true) rejects unsigned Assertion.
		if _, err := verifyAndParseSAMLResponse(respSignedOnly, makeOpts(newSAMLReplayCache())); err == nil {
			t.Fatal("unsigned Assertion inside signed Response MUST fail when WantAssertionsSigned=true (default)")
		}
		// Explicit WantAssertionsSigned=true rejects unsigned Assertion.
		wantTrue := true
		optsTrue := makeOpts(newSAMLReplayCache())
		cfgTrue := *baseCfg
		cfgTrue.WantAssertionsSigned = &wantTrue
		optsTrue.Config = &cfgTrue
		if _, err := verifyAndParseSAMLResponse(respSignedOnly, optsTrue); err == nil {
			t.Fatal("unsigned Assertion inside signed Response MUST fail when WantAssertionsSigned=true")
		}
		// Explicit WantAssertionsSigned=false accepts signed Response.
		wantFalse := false
		optsFalse := makeOpts(newSAMLReplayCache())
		cfgFalse := *baseCfg
		cfgFalse.WantAssertionsSigned = &wantFalse
		optsFalse.Config = &cfgFalse
		if _, err := verifyAndParseSAMLResponse(respSignedOnly, optsFalse); err != nil {
			t.Fatalf("signed Response should succeed when WantAssertionsSigned=false, got err=%v", err)
		}
	})

	// 13. Finding #4: Unsigned Response wrapper attacks (IdP-initiated assertion missing InResponseTo,
	// missing AudienceRestriction, missing NotOnOrAfter, missing Recipient, or missing Assertion Issuer).
	t.Run("UnsignedResponseWrapperRejections", func(t *testing.T) {
		wrapUnsignedResp := func(signedAssertionXML string) []byte {
			return []byte(fmt.Sprintf(
				`<samlp:Response xmlns:samlp="%s" xmlns:saml="%s" ID="_resp_forged_%s" Version="2.0" IssueInstant="%s" InResponseTo="%s" Destination="%s"><saml:Issuer>%s</saml:Issuer><samlp:Status><samlp:StatusCode Value="%s"/></samlp:Status>%s</samlp:Response>`,
				nsSAMLProtocol, nsSAMLAssertion, guildcrypto.UUIDv7(), now.Format(time.RFC3339), reqID, acsURL, idp.entityID, samlStatusSuccess, signedAssertionXML,
			))
		}
		notBefore := now.Add(-1 * time.Minute).Format(time.RFC3339)
		notOnOrAfter := now.Add(5 * time.Minute).Format(time.RFC3339)

		// 13a. Signed IdP-initiated assertion missing SubjectConfirmationData.InResponseTo.
		noIRTAssertion := fmt.Sprintf(
			`<saml:Assertion xmlns:saml="%s" ID="_a_no_irt" IssueInstant="%s" Version="2.0"><saml:Issuer>%s</saml:Issuer><saml:Subject><saml:NameID>alice@corp.example.com</saml:NameID><saml:SubjectConfirmation Method="%s"><saml:SubjectConfirmationData NotOnOrAfter="%s" Recipient="%s"/></saml:SubjectConfirmation></saml:Subject><saml:Conditions NotBefore="%s" NotOnOrAfter="%s"><saml:AudienceRestriction><saml:Audience>%s</saml:Audience></saml:AudienceRestriction></saml:Conditions></saml:Assertion>`,
			nsSAMLAssertion, now.Format(time.RFC3339), idp.entityID, samlConfirmationMethodBearer, notOnOrAfter, acsURL, notBefore, notOnOrAfter, spEntity,
		)
		signedNoIRT := idp.signEnvelopedXML(t, noIRTAssertion, "_a_no_irt", true)
		if _, err := verifyAndParseSAMLResponse(wrapUnsignedResp(signedNoIRT), makeOpts(newSAMLReplayCache())); err == nil {
			t.Fatal("assertion missing SubjectConfirmationData.InResponseTo MUST be rejected")
		}

		// 13b. Signed assertion missing SubjectConfirmationData.NotOnOrAfter.
		noSCDNOA := fmt.Sprintf(
			`<saml:Assertion xmlns:saml="%s" ID="_a_no_scd_noa" IssueInstant="%s" Version="2.0"><saml:Issuer>%s</saml:Issuer><saml:Subject><saml:NameID>alice@corp.example.com</saml:NameID><saml:SubjectConfirmation Method="%s"><saml:SubjectConfirmationData InResponseTo="%s" Recipient="%s"/></saml:SubjectConfirmation></saml:Subject><saml:Conditions NotBefore="%s" NotOnOrAfter="%s"><saml:AudienceRestriction><saml:Audience>%s</saml:Audience></saml:AudienceRestriction></saml:Conditions></saml:Assertion>`,
			nsSAMLAssertion, now.Format(time.RFC3339), idp.entityID, samlConfirmationMethodBearer, reqID, acsURL, notBefore, notOnOrAfter, spEntity,
		)
		signedNoSCDNOA := idp.signEnvelopedXML(t, noSCDNOA, "_a_no_scd_noa", true)
		if _, err := verifyAndParseSAMLResponse(wrapUnsignedResp(signedNoSCDNOA), makeOpts(newSAMLReplayCache())); err == nil {
			t.Fatal("assertion missing SubjectConfirmationData.NotOnOrAfter MUST be rejected")
		}

		// 13c. Signed assertion missing SubjectConfirmationData.Recipient.
		noRecip := fmt.Sprintf(
			`<saml:Assertion xmlns:saml="%s" ID="_a_no_recip" IssueInstant="%s" Version="2.0"><saml:Issuer>%s</saml:Issuer><saml:Subject><saml:NameID>alice@corp.example.com</saml:NameID><saml:SubjectConfirmation Method="%s"><saml:SubjectConfirmationData InResponseTo="%s" NotOnOrAfter="%s"/></saml:SubjectConfirmation></saml:Subject><saml:Conditions NotBefore="%s" NotOnOrAfter="%s"><saml:AudienceRestriction><saml:Audience>%s</saml:Audience></saml:AudienceRestriction></saml:Conditions></saml:Assertion>`,
			nsSAMLAssertion, now.Format(time.RFC3339), idp.entityID, samlConfirmationMethodBearer, reqID, notOnOrAfter, notBefore, notOnOrAfter, spEntity,
		)
		signedNoRecip := idp.signEnvelopedXML(t, noRecip, "_a_no_recip", true)
		if _, err := verifyAndParseSAMLResponse(wrapUnsignedResp(signedNoRecip), makeOpts(newSAMLReplayCache())); err == nil {
			t.Fatal("assertion missing SubjectConfirmationData.Recipient MUST be rejected")
		}

		// 13d. Signed assertion missing AudienceRestriction.
		noAud := fmt.Sprintf(
			`<saml:Assertion xmlns:saml="%s" ID="_a_no_aud" IssueInstant="%s" Version="2.0"><saml:Issuer>%s</saml:Issuer><saml:Subject><saml:NameID>alice@corp.example.com</saml:NameID><saml:SubjectConfirmation Method="%s"><saml:SubjectConfirmationData InResponseTo="%s" NotOnOrAfter="%s" Recipient="%s"/></saml:SubjectConfirmation></saml:Subject><saml:Conditions NotBefore="%s" NotOnOrAfter="%s"></saml:Conditions></saml:Assertion>`,
			nsSAMLAssertion, now.Format(time.RFC3339), idp.entityID, samlConfirmationMethodBearer, reqID, notOnOrAfter, acsURL, notBefore, notOnOrAfter,
		)
		signedNoAud := idp.signEnvelopedXML(t, noAud, "_a_no_aud", true)
		if _, err := verifyAndParseSAMLResponse(wrapUnsignedResp(signedNoAud), makeOpts(newSAMLReplayCache())); err == nil {
			t.Fatal("assertion missing AudienceRestriction MUST be rejected")
		}

		// 13e. Signed assertion missing Conditions.NotOnOrAfter.
		noCondNOA := fmt.Sprintf(
			`<saml:Assertion xmlns:saml="%s" ID="_a_no_cond_noa" IssueInstant="%s" Version="2.0"><saml:Issuer>%s</saml:Issuer><saml:Subject><saml:NameID>alice@corp.example.com</saml:NameID><saml:SubjectConfirmation Method="%s"><saml:SubjectConfirmationData InResponseTo="%s" NotOnOrAfter="%s" Recipient="%s"/></saml:SubjectConfirmation></saml:Subject><saml:Conditions NotBefore="%s"><saml:AudienceRestriction><saml:Audience>%s</saml:Audience></saml:AudienceRestriction></saml:Conditions></saml:Assertion>`,
			nsSAMLAssertion, now.Format(time.RFC3339), idp.entityID, samlConfirmationMethodBearer, reqID, notOnOrAfter, acsURL, notBefore, spEntity,
		)
		signedNoCondNOA := idp.signEnvelopedXML(t, noCondNOA, "_a_no_cond_noa", true)
		if _, err := verifyAndParseSAMLResponse(wrapUnsignedResp(signedNoCondNOA), makeOpts(newSAMLReplayCache())); err == nil {
			t.Fatal("assertion missing Conditions.NotOnOrAfter MUST be rejected")
		}

		// 13f. Signed assertion missing its own <Issuer> when outer <Response> is unsigned.
		noIssuerAssertion := fmt.Sprintf(
			`<saml:Assertion xmlns:saml="%s" ID="_a_no_iss" IssueInstant="%s" Version="2.0"><saml:Subject><saml:NameID>alice@corp.example.com</saml:NameID><saml:SubjectConfirmation Method="%s"><saml:SubjectConfirmationData InResponseTo="%s" NotOnOrAfter="%s" Recipient="%s"/></saml:SubjectConfirmation></saml:Subject><saml:Conditions NotBefore="%s" NotOnOrAfter="%s"><saml:AudienceRestriction><saml:Audience>%s</saml:Audience></saml:AudienceRestriction></saml:Conditions></saml:Assertion>`,
			nsSAMLAssertion, now.Format(time.RFC3339), samlConfirmationMethodBearer, reqID, notOnOrAfter, acsURL, notBefore, notOnOrAfter, spEntity,
		)
		// Sign manually by placing signature right before <saml:Subject>.
		elem, err := parseXMLDOM([]byte(noIssuerAssertion))
		if err != nil {
			t.Fatalf("parse noIssuerAssertion: %v", err)
		}
		canon := canonicalizeXML(elem, c14nOpts{exclusive: true})
		sum := sha256.Sum256(canon)
		siXML := fmt.Sprintf(
			`<ds:SignedInfo xmlns:ds="%s"><ds:CanonicalizationMethod Algorithm="%s"></ds:CanonicalizationMethod><ds:SignatureMethod Algorithm="%s"></ds:SignatureMethod><ds:Reference URI="#_a_no_iss"><ds:Transforms><ds:Transform Algorithm="%s"></ds:Transform><ds:Transform Algorithm="%s"></ds:Transform></ds:Transforms><ds:DigestMethod Algorithm="%s"></ds:DigestMethod><ds:DigestValue>%s</ds:DigestValue></ds:Reference></ds:SignedInfo>`,
			nsXMLDSig, algExcC14N, algSigRSASHA256, algEnvelopedSignature, algExcC14N, algDigestSHA256, base64.StdEncoding.EncodeToString(sum[:]),
		)
		siElem, _ := parseXMLDOM([]byte(siXML))
		siHash := sha256.Sum256(canonicalizeXML(siElem, c14nOpts{exclusive: true}))
		sigBytes, _ := rsa.SignPKCS1v15(rand.Reader, idp.rsaKey, crypto.SHA256, siHash[:])
		sigXML := fmt.Sprintf(`<ds:Signature xmlns:ds="%s">%s<ds:SignatureValue>%s</ds:SignatureValue></ds:Signature>`, nsXMLDSig, siXML, base64.StdEncoding.EncodeToString(sigBytes))
		signedNoIssuer := strings.Replace(noIssuerAssertion, "<saml:Subject>", sigXML+"<saml:Subject>", 1)
		if _, err := verifyAndParseSAMLResponse(wrapUnsignedResp(signedNoIssuer), makeOpts(newSAMLReplayCache())); err == nil {
			t.Fatal("assertion missing its own Issuer in unsigned Response MUST be rejected")
		}
	})

	// 14. Finding #5: Expired and not-yet-valid IdP certificates MUST NEVER verify assertions.
	t.Run("ExpiredAndNotYetValidIdPCertificatesRejected", func(t *testing.T) {
		expiredIdP := newTestSAMLIdP(t, idp.entityID, false, now.Add(-48*time.Hour), now.Add(-1*time.Hour))
		futureIdP := newTestSAMLIdP(t, idp.entityID, false, now.Add(1*time.Hour), now.Add(48*time.Hour))

		expResp := expiredIdP.buildSignedResponse(t, testSAMLResponseSpec{
			InResponseTo: reqID, Destination: acsURL, SPEntityID: spEntity,
			NameID: "alice@corp.example.com", SignAssertion: true,
		})
		expOpts := makeOpts(newSAMLReplayCache())
		expCfg := *baseCfg
		expCfg.IDPCertificatePEM = expiredIdP.certPEM
		expOpts.Config = &expCfg
		if _, err := verifyAndParseSAMLResponse(expResp, expOpts); err == nil {
			t.Fatal("expired IdP certificate MUST fail signature verification")
		}

		futResp := futureIdP.buildSignedResponse(t, testSAMLResponseSpec{
			InResponseTo: reqID, Destination: acsURL, SPEntityID: spEntity,
			NameID: "alice@corp.example.com", SignAssertion: true,
		})
		futOpts := makeOpts(newSAMLReplayCache())
		futCfg := *baseCfg
		futCfg.IDPCertificatePEM = futureIdP.certPEM
		futOpts.Config = &futCfg
		if _, err := verifyAndParseSAMLResponse(futResp, futOpts); err == nil {
			t.Fatal("not-yet-valid IdP certificate MUST fail signature verification")
		}

		// Multi-cert PEM bundle [expired, valid]: expired signer fails, valid signer succeeds.
		multiOpts := makeOpts(newSAMLReplayCache())
		multiCfg := *baseCfg
		multiCfg.IDPCertificatePEM = expiredIdP.certPEM + "\n" + idp.certPEM
		multiOpts.Config = &multiCfg
		if _, err := verifyAndParseSAMLResponse(expResp, multiOpts); err == nil {
			t.Fatal("assertion signed by expired cert in multi-cert bundle MUST fail")
		}
		validResp := idp.buildSignedResponse(t, testSAMLResponseSpec{
			InResponseTo: reqID, Destination: acsURL, SPEntityID: spEntity,
			NameID: "alice@corp.example.com", SignAssertion: true,
		})
		if _, err := verifyAndParseSAMLResponse(validResp, multiOpts); err != nil {
			t.Fatalf("assertion signed by active cert in multi-cert bundle should succeed: %v", err)
		}
	})

	// 15. Finding #7: SAML picture attribute with javascript:/data: scheme MUST be stripped.
	t.Run("DangerousPictureSchemeSanitized", func(t *testing.T) {
		resp := idp.buildSignedResponse(t, testSAMLResponseSpec{
			InResponseTo: reqID, Destination: acsURL, SPEntityID: spEntity,
			NameID: "alice@corp.example.com", SignAssertion: true,
			Attrs: map[string][]string{
				"email":   {"alice@corp.example.com"},
				"picture": {"javascript:alert(document.cookie)"},
			},
		})
		data, err := verifyAndParseSAMLResponse(resp, makeOpts(newSAMLReplayCache()))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if data.Picture != nil {
			t.Fatalf("expected javascript: picture to be sanitized to nil, got %q", *data.Picture)
		}
	})
}

func TestSAMLProviderTestHelper(t *testing.T) {
	now := time.Now().UTC()
	validIdP := newTestSAMLIdP(t, "https://idp.example.com/valid", false, now.Add(-time.Hour), now.Add(48*time.Hour))
	h, _, prov, orgID := setupTestSAMLHandler(t, validIdP, "valid-saml", nil)

	res, err := h.TestAuthProvider(context.Background(), orgID, prov.ID)
	if err != nil {
		t.Fatalf("TestAuthProvider: %v", err)
	}
	if !res.OK || res.Protocol != ProtocolSAML {
		t.Fatalf("expected OK SAML test result, got %+v", res)
	}
	if res.Details["sp_acs_url"] != "https://guild.example.com/api/v1/auth/saml/acs" {
		t.Fatalf("unexpected sp_acs_url: %+v", res.Details)
	}

	// Expired cert should return OK == false.
	expiredIdP := newTestSAMLIdP(t, "https://idp.example.com/expired", false, now.Add(-48*time.Hour), now.Add(-time.Hour))
	expProv, err := h.store.CreateAuthProvider(context.Background(), orgID, h.masterKey, AuthProviderInput{
		Slug:     "expired-saml",
		Name:     "Expired SAML",
		Protocol: ProtocolSAML,
		Config: AuthProviderConfig{SAML: &SAMLProviderConfig{
			IDPEntityID:       expiredIdP.entityID,
			IDPSSOURL:         "https://idp.example.com/sso",
			IDPCertificatePEM: expiredIdP.certPEM,
		}},
	})
	if err != nil {
		t.Fatalf("create expired saml provider: %v", err)
	}
	expRes, err := h.TestAuthProvider(context.Background(), orgID, expProv.ID)
	if err != nil {
		t.Fatalf("TestAuthProvider expired: %v", err)
	}
	if expRes.OK {
		t.Fatalf("expected OK=false for expired cert, got %+v", expRes)
	}

	// Multi-cert bundle: 1 expired + 1 active -> OK=true with expired_certificate_count=1.
	mixedProv, err := h.store.CreateAuthProvider(context.Background(), orgID, h.masterKey, AuthProviderInput{
		Slug:     "mixed-cert-saml",
		Name:     "Mixed Cert SAML",
		Protocol: ProtocolSAML,
		Config: AuthProviderConfig{SAML: &SAMLProviderConfig{
			IDPEntityID:       validIdP.entityID,
			IDPSSOURL:         "https://idp.example.com/sso",
			IDPCertificatePEM: expiredIdP.certPEM + "\n" + validIdP.certPEM,
		}},
	})
	if err != nil {
		t.Fatalf("create mixed-cert saml provider: %v", err)
	}
	mixedRes, err := h.TestAuthProvider(context.Background(), orgID, mixedProv.ID)
	if err != nil {
		t.Fatalf("TestAuthProvider mixed: %v", err)
	}
	if !mixedRes.OK {
		t.Fatalf("expected OK=true when at least one active cert exists, got %+v", mixedRes)
	}
	if mixedRes.Details["valid_certificate_count"] != 1 || mixedRes.Details["expired_certificate_count"] != 1 {
		t.Fatalf("unexpected mixed cert counts: %+v", mixedRes.Details)
	}

	// Multi-cert bundle: 2 expired certs -> OK=false with expired_certificate_count=2.
	expiredIdP2 := newTestSAMLIdP(t, "https://idp.example.com/expired2", false, now.Add(-72*time.Hour), now.Add(-24*time.Hour))
	allExpProv, err := h.store.CreateAuthProvider(context.Background(), orgID, h.masterKey, AuthProviderInput{
		Slug:     "all-expired-saml",
		Name:     "All Expired SAML",
		Protocol: ProtocolSAML,
		Config: AuthProviderConfig{SAML: &SAMLProviderConfig{
			IDPEntityID:       expiredIdP.entityID,
			IDPSSOURL:         "https://idp.example.com/sso",
			IDPCertificatePEM: expiredIdP.certPEM + "\n" + expiredIdP2.certPEM,
		}},
	})
	if err != nil {
		t.Fatalf("create all-expired saml provider: %v", err)
	}
	allExpRes, err := h.TestAuthProvider(context.Background(), orgID, allExpProv.ID)
	if err != nil {
		t.Fatalf("TestAuthProvider all-expired: %v", err)
	}
	if allExpRes.OK {
		t.Fatalf("expected OK=false when all certs are expired, got %+v", allExpRes)
	}
	if allExpRes.Details["valid_certificate_count"] != 0 || allExpRes.Details["expired_certificate_count"] != 2 {
		t.Fatalf("unexpected all-expired cert counts: %+v", allExpRes.Details)
	}
}
