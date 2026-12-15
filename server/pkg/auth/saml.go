package auth

import (
	"bytes"
	"compress/flate"
	"crypto"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"guild.dev/server/pkg/config"
	guildcrypto "guild.dev/server/pkg/crypto"
)

const (
	nsSAMLProtocol  = "urn:oasis:names:tc:SAML:2.0:protocol"
	nsSAMLAssertion = "urn:oasis:names:tc:SAML:2.0:assertion"
	nsSAMLMetadata  = "urn:oasis:names:tc:SAML:2.0:metadata"
	nsXMLDSig       = "http://www.w3.org/2000/09/xmldsig#"
	nsExcC14N       = "http://www.w3.org/2001/10/xml-exc-c14n#"
	nsXML           = "http://www.w3.org/XML/1998/namespace"

	samlStatusSuccess            = "urn:oasis:names:tc:SAML:2.0:status:Success"
	samlBindingHTTPPost          = "urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST"
	samlDefaultNameIDFormat      = "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress"
	samlConfirmationMethodBearer = "urn:oasis:names:tc:SAML:2.0:cm:bearer"

	algExcC14N             = "http://www.w3.org/2001/10/xml-exc-c14n#"
	algExcC14NWithComments = "http://www.w3.org/2001/10/xml-exc-c14n#WithComments"
	algC14N                = "http://www.w3.org/TR/2001/REC-xml-c14n-20010315"
	algC14NWithComments    = "http://www.w3.org/TR/2001/REC-xml-c14n-20010315#WithComments"
	algEnvelopedSignature  = "http://www.w3.org/2000/09/xmldsig#enveloped-signature"

	algDigestSHA1   = "http://www.w3.org/2000/09/xmldsig#sha1"
	algDigestSHA256 = "http://www.w3.org/2001/04/xmlenc#sha256"
	algDigestSHA384 = "http://www.w3.org/2001/04/xmldsig-more#sha384"
	algDigestSHA512 = "http://www.w3.org/2001/04/xmlenc#sha512"

	algSigRSASHA1     = "http://www.w3.org/2000/09/xmldsig#rsa-sha1"
	algSigRSASHA256   = "http://www.w3.org/2001/04/xmldsig-more#rsa-sha256"
	algSigRSASHA384   = "http://www.w3.org/2001/04/xmldsig-more#rsa-sha384"
	algSigRSASHA512   = "http://www.w3.org/2001/04/xmldsig-more#rsa-sha512"
	algSigECDSASHA256 = "http://www.w3.org/2001/04/xmldsig-more#ecdsa-sha256"
	algSigECDSASHA384 = "http://www.w3.org/2001/04/xmldsig-more#ecdsa-sha384"
	algSigECDSASHA512 = "http://www.w3.org/2001/04/xmldsig-more#ecdsa-sha512"

	samlStateCookieName  = "guild_saml_state"
	samlStateTTLSeconds  = 600
	samlClockSkew        = 60 * time.Second
	samlMaxXMLDepth      = 64
	samlMaxXMLNodes      = 10000
	samlMaxReplayEntries = 10000
)

type samlStateClaims struct {
	Org       string `json:"org"`
	Provider  string `json:"provider"`
	RequestID string `json:"req_id"`
	App       string `json:"app"`
	ReturnTo  string `json:"returnTo,omitempty"`
	Nonce     string `json:"nonce"`
	Exp       int64  `json:"exp"`
}

// SAMLAssertionData holds the verified identity attributes extracted from a SAML 2.0 assertion.
type SAMLAssertionData struct {
	AssertionID string
	Issuer      string
	NameID      string
	Email       string
	DisplayName *string
	GivenName   *string
	FamilyName  *string
	Picture     *string
	Title       *string
	Department  *string
	ExternalID  *string
	Groups      []string
	HasGroups   bool
	Roles       []string
	Role        string
}

type samlVerifyOptions struct {
	Config            *SAMLProviderConfig
	ProviderSlug      string
	ExpectedRequestID string
	ExpectedACSURL    string
	ExpectedSPEntity  string
	Now               time.Time
	ReplayCache       *samlReplayCache
}

// samlReplayCache tracks consumed SAML assertion IDs until NotOnOrAfter to prevent replay attacks.
type samlReplayCache struct {
	mu      sync.Mutex
	entries map[string]time.Time
}

func newSAMLReplayCache() *samlReplayCache {
	return &samlReplayCache{entries: make(map[string]time.Time)}
}

// checkAndRecord returns false if key was already recorded and has not yet expired.
func (c *samlReplayCache) checkAndRecord(key string, expiresAt, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if exp, ok := c.entries[key]; ok && exp.After(now) {
		return false
	}
	if len(c.entries) >= samlMaxReplayEntries {
		for k, exp := range c.entries {
			if !exp.After(now) {
				delete(c.entries, k)
			}
		}
		// If still at capacity, evict earliest-expiring entry.
		if len(c.entries) >= samlMaxReplayEntries {
			var oldestKey string
			var oldestExp time.Time
			for k, exp := range c.entries {
				if oldestKey == "" || exp.Before(oldestExp) {
					oldestKey = k
					oldestExp = exp
				}
			}
			if oldestKey != "" {
				delete(c.entries, oldestKey)
			}
		}
	}
	c.entries[key] = expiresAt
	return true
}

// ---------- SAML HTTP Handlers ----------

func (h *Handler) samlSPEntityID(p *AuthProvider) string {
	if p != nil && p.Config.SAML != nil && strings.TrimSpace(p.Config.SAML.SPEntityID) != "" {
		return strings.TrimSpace(p.Config.SAML.SPEntityID)
	}
	origin := strings.TrimRight(h.cfg.APIURL, "/")
	slug := ""
	if p != nil {
		slug = p.Slug
	}
	return origin + "/api/v1/auth/saml/metadata?provider=" + url.QueryEscape(slug)
}

func (h *Handler) samlACSURL() string {
	return strings.TrimRight(h.cfg.APIURL, "/") + "/api/v1/auth/saml/acs"
}

func (h *Handler) handleSAMLMetadata(w http.ResponseWriter, r *http.Request) {
	orgID, err := h.store.EnsureDefaultOrg(r.Context(), h.cfg.OrgName)
	if err != nil {
		writeError(w, errInternal("failed to resolve default organization"))
		return
	}
	p, err := h.resolveSAMLProvider(r.Context(), orgID, r.URL.Query().Get("provider"))
	if err != nil {
		writeError(w, err)
		return
	}
	meta := buildSAMLMetadataXML(h.samlSPEntityID(p), h.samlACSURL(), p.Config.SAML)
	w.Header().Set("Content-Type", "application/samlmetadata+xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(meta)
}

func buildSAMLMetadataXML(spEntityID, acsURL string, cfg *SAMLProviderConfig) []byte {
	nameIDFormat := samlDefaultNameIDFormat
	wantSigned := true
	if cfg != nil {
		if strings.TrimSpace(cfg.NameIDFormat) != "" {
			nameIDFormat = strings.TrimSpace(cfg.NameIDFormat)
		}
		wantSigned = cfg.WantSignedAssertions()
	}
	wantSignedStr := "true"
	if !wantSigned {
		wantSignedStr = "false"
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<md:EntityDescriptor xmlns:md="`)
	b.WriteString(nsSAMLMetadata)
	b.WriteString(`" entityID="`)
	b.WriteString(xmlEscapeAttr(spEntityID))
	b.WriteString(`">` + "\n")
	b.WriteString(`  <md:SPSSODescriptor AuthnRequestsSigned="false" WantAssertionsSigned="`)
	b.WriteString(wantSignedStr)
	b.WriteString(`" protocolSupportEnumeration="`)
	b.WriteString(nsSAMLProtocol)
	b.WriteString(`">` + "\n")
	b.WriteString(`    <md:NameIDFormat>`)
	b.WriteString(xmlEscapeText(nameIDFormat))
	b.WriteString(`</md:NameIDFormat>` + "\n")
	b.WriteString(`    <md:AssertionConsumerService Binding="`)
	b.WriteString(samlBindingHTTPPost)
	b.WriteString(`" Location="`)
	b.WriteString(xmlEscapeAttr(acsURL))
	b.WriteString(`" index="0" isDefault="true"/>` + "\n")
	b.WriteString(`  </md:SPSSODescriptor>` + "\n")
	b.WriteString(`</md:EntityDescriptor>` + "\n")
	return []byte(b.String())
}

func (h *Handler) handleSAMLLogin(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	nonce := strings.TrimSpace(q.Get("nonce"))
	if nonce != "" {
		if !reNonceHex.MatchString(nonce) {
			writeError(w, errBadRequest("invalid login nonce"))
			return
		}
	} else {
		var err error
		nonce, err = guildcrypto.RandomToken()
		if err != nil {
			writeError(w, errInternal("failed to generate login nonce"))
			return
		}
	}

	defaultOrgID, err := h.store.EnsureDefaultOrg(r.Context(), h.cfg.OrgName)
	if err != nil {
		writeError(w, errInternal("failed to ensure default organization"))
		return
	}
	orgID := strings.TrimSpace(q.Get("org_id"))
	if orgID == "" {
		orgID = defaultOrgID
	} else if !guildcrypto.IsUUID(orgID) {
		writeError(w, errBadRequest("invalid org_id"))
		return
	}
	if orgID != defaultOrgID {
		writeError(w, errNotFound("no saml config for org"))
		return
	}

	p, err := h.resolveSAMLProvider(r.Context(), orgID, q.Get("provider"))
	if err != nil {
		writeError(w, err)
		return
	}

	appOrigin := strings.TrimRight(h.cfg.APIURL, "/")
	if requestedApp := strings.TrimRight(strings.TrimSpace(q.Get("app")), "/"); requestedApp != "" && requestedApp != appOrigin {
		writeError(w, errBadRequest("invalid app origin"))
		return
	}

	returnTo := ""
	for _, candidate := range []string{q.Get("return_to"), q.Get("redirect")} {
		if reReturnTo.MatchString(candidate) {
			returnTo = candidate
			break
		}
	}

	reqHex, err := guildcrypto.RandomHex(16)
	if err != nil {
		writeError(w, errInternal("failed to generate saml request id"))
		return
	}
	reqID := "_guild_" + reqHex

	spEntityID := h.samlSPEntityID(p)
	acsURL := h.samlACSURL()
	authnReqXML := buildSAMLAuthnRequestXML(reqID, spEntityID, acsURL, p.Config.SAML, time.Now().UTC())
	encodedReq, err := deflateAndBase64(authnReqXML)
	if err != nil {
		writeError(w, errInternal("failed to encode SAML AuthnRequest"))
		return
	}

	relayState, err := guildcrypto.SignHS256JWT(h.cfg.JWTSecret, samlStateClaims{
		Org:       orgID,
		Provider:  p.Slug,
		RequestID: reqID,
		App:       appOrigin,
		ReturnTo:  returnTo,
		Nonce:     nonce,
		Exp:       time.Now().Unix() + samlStateTTLSeconds,
	})
	if err != nil {
		writeError(w, errInternal("failed to sign saml state"))
		return
	}

	ssoURL, err := url.Parse(p.Config.SAML.IDPSSOURL)
	if err != nil {
		writeError(w, errInternal("invalid saml idp_sso_url"))
		return
	}
	params := ssoURL.Query()
	params.Set("SAMLRequest", encodedReq)
	params.Set("RelayState", relayState)
	ssoURL.RawQuery = params.Encode()

	http.SetCookie(w, buildSAMLStateCookie(h.cfg.APIURL, samlStateCookieToken(reqID, nonce), samlStateTTLSeconds))
	http.Redirect(w, r, ssoURL.String(), http.StatusFound)
}

func (h *Handler) handleSAMLACS(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	if err := r.ParseForm(); err != nil {
		writeError(w, errBadRequest("invalid SAML ACS form payload"))
		return
	}
	samlResponseB64 := strings.TrimSpace(r.PostForm.Get("SAMLResponse"))
	if samlResponseB64 == "" {
		writeError(w, errBadRequest("missing SAMLResponse"))
		return
	}
	relayState := strings.TrimSpace(r.PostForm.Get("RelayState"))
	if relayState == "" {
		writeError(w, errBadRequest("missing RelayState"))
		return
	}

	var state samlStateClaims
	if err := guildcrypto.VerifyHS256JWT(h.cfg.JWTSecret, relayState, samlClockSkew, &state); err != nil {
		writeError(w, errUnauthorized("invalid or expired SAML RelayState"))
		return
	}
	if err := verifySAMLStateCookie(r, state.RequestID, state.Nonce); err != nil {
		writeError(w, err)
		return
	}

	defaultOrgID, err := h.store.EnsureDefaultOrg(r.Context(), h.cfg.OrgName)
	if err != nil {
		writeError(w, errInternal("failed to resolve default organization"))
		return
	}
	if state.Org != defaultOrgID {
		writeError(w, errNotFound("no saml config for org"))
		return
	}

	p, err := h.resolveSAMLProvider(r.Context(), state.Org, state.Provider)
	if err != nil {
		writeError(w, err)
		return
	}

	cleanedB64 := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, samlResponseB64)
	rawXML, err := base64.StdEncoding.DecodeString(cleanedB64)
	if err != nil {
		writeError(w, errBadRequest("malformed base64 SAMLResponse"))
		return
	}

	assertion, err := verifyAndParseSAMLResponse(rawXML, samlVerifyOptions{
		Config:            p.Config.SAML,
		ProviderSlug:      p.Slug,
		ExpectedRequestID: state.RequestID,
		ExpectedACSURL:    h.samlACSURL(),
		ExpectedSPEntity:  h.samlSPEntityID(p),
		Now:               time.Now().UTC(),
		ReplayCache:       h.replayCache(),
	})
	if err != nil {
		writeError(w, err)
		return
	}

	user, sessionToken, err := h.store.ResolveAndSyncFederatedLogin(r.Context(), FederatedLoginSyncInput{
		OrgID:        state.Org,
		IdentityType: ProtocolSAML,
		Issuer:       assertion.Issuer,
		Subject:      assertion.NameID,
		ExternalID:   assertion.ExternalID,
		Email:        assertion.Email,
		DisplayName:  assertion.DisplayName,
		AvatarURL:    assertion.Picture,
		GivenName:    assertion.GivenName,
		FamilyName:   assertion.FamilyName,
		Title:        assertion.Title,
		Department:   assertion.Department,
		Role:         assertion.Role,
		OIDCRoles:    assertion.Roles,
		Groups:       assertion.Groups,
		HasGroups:    assertion.HasGroups,
	})
	if err != nil {
		writeError(w, err)
		return
	}

	destPath := "/"
	if state.ReturnTo != "" {
		destPath = state.ReturnTo
	}
	target := strings.TrimRight(state.App, "/") + destPath +
		"#oidc_token=" + url.QueryEscape(sessionToken) +
		"&email=" + url.QueryEscape(user.Email) +
		"&nonce=" + url.QueryEscape(state.Nonce)

	http.SetCookie(w, buildSAMLStateCookie(h.cfg.APIURL, "", -1))
	http.Redirect(w, r, target, http.StatusFound)
}

func buildSAMLAuthnRequestXML(reqID, spEntityID, acsURL string, cfg *SAMLProviderConfig, issueInstant time.Time) []byte {
	nameIDFormat := samlDefaultNameIDFormat
	destination := ""
	if cfg != nil {
		if strings.TrimSpace(cfg.NameIDFormat) != "" {
			nameIDFormat = strings.TrimSpace(cfg.NameIDFormat)
		}
		destination = strings.TrimSpace(cfg.IDPSSOURL)
	}
	var b strings.Builder
	b.WriteString(`<samlp:AuthnRequest xmlns:samlp="`)
	b.WriteString(nsSAMLProtocol)
	b.WriteString(`" xmlns:saml="`)
	b.WriteString(nsSAMLAssertion)
	b.WriteString(`" ID="`)
	b.WriteString(xmlEscapeAttr(reqID))
	b.WriteString(`" Version="2.0" IssueInstant="`)
	b.WriteString(issueInstant.UTC().Format("2006-01-02T15:04:05Z"))
	b.WriteString(`" Destination="`)
	b.WriteString(xmlEscapeAttr(destination))
	b.WriteString(`" ProtocolBinding="`)
	b.WriteString(samlBindingHTTPPost)
	b.WriteString(`" AssertionConsumerServiceURL="`)
	b.WriteString(xmlEscapeAttr(acsURL))
	b.WriteString(`">`)
	b.WriteString(`<saml:Issuer>`)
	b.WriteString(xmlEscapeText(spEntityID))
	b.WriteString(`</saml:Issuer>`)
	b.WriteString(`<samlp:NameIDPolicy Format="`)
	b.WriteString(xmlEscapeAttr(nameIDFormat))
	b.WriteString(`" AllowCreate="true"/>`)
	b.WriteString(`</samlp:AuthnRequest>`)
	return []byte(b.String())
}

func deflateAndBase64(raw []byte) (string, error) {
	var buf bytes.Buffer
	w, err := flate.NewWriter(&buf, flate.DefaultCompression)
	if err != nil {
		return "", err
	}
	if _, err := w.Write(raw); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

func samlStateCookieToken(requestID, nonce string) string {
	return guildcrypto.SHA256HexString(requestID + ":" + nonce)
}

func buildSAMLStateCookie(apiURL, val string, maxAge int) *http.Cookie {
	secure := strings.HasPrefix(apiURL, "https://")
	sameSite := http.SameSiteLaxMode
	if secure {
		// Cross-site HTTP-POST from an external IdP to /api/v1/auth/saml/acs requires SameSite=None; Secure.
		sameSite = http.SameSiteNoneMode
	}
	return &http.Cookie{
		Name:     samlStateCookieName,
		Value:    val,
		Path:     "/api/v1/auth/saml",
		HttpOnly: true,
		Secure:   secure,
		SameSite: sameSite,
		MaxAge:   maxAge,
	}
}

func verifySAMLStateCookie(r *http.Request, requestID, nonce string) error {
	if requestID == "" || !reNonceHex.MatchString(nonce) {
		return errUnauthorized("SAML login did not originate in this browser")
	}
	expected := samlStateCookieToken(requestID, nonce)
	var found []string
	for _, c := range r.Cookies() {
		if c.Name == samlStateCookieName {
			found = append(found, c.Value)
		}
	}
	if len(found) != 1 || !guildcrypto.ConstantTimeEqual(found[0], expected) {
		return errUnauthorized("SAML login did not originate in this browser")
	}
	return nil
}

// ---------- SAML Response Verification & Attribute Extraction ----------

func verifyAndParseSAMLResponse(rawXML []byte, opts samlVerifyOptions) (*SAMLAssertionData, error) {
	if opts.Config == nil {
		return nil, errInternal("missing SAML provider configuration")
	}
	certs, err := parseSAMLCertificates(opts.Config.IDPCertificatePEM)
	if err != nil {
		return nil, errInternal("invalid SAML IdP certificate configuration")
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	root, err := parseXMLDOM(rawXML)
	if err != nil {
		return nil, errUnauthorized(fmt.Sprintf("invalid SAML XML: %v", err))
	}
	if root.Local != "Response" || root.NamespaceURI != nsSAMLProtocol {
		return nil, errUnauthorized("SAML payload root element must be samlp:Response")
	}

	// Anti-XSW: reject duplicate ID attributes anywhere in the XML document.
	seenIDs := make(map[string]struct{})
	if err := checkUniqueIDs(root, seenIDs); err != nil {
		return nil, errUnauthorized(err.Error())
	}

	// Validate StatusCode == Success.
	statusEl := root.firstDirectChild(nsSAMLProtocol, "Status")
	if statusEl == nil {
		return nil, errUnauthorized("SAML Response missing Status element")
	}
	statusCodeEl := statusEl.firstDirectChild(nsSAMLProtocol, "StatusCode")
	if statusCodeEl == nil || statusCodeEl.attr("Value") != samlStatusSuccess {
		val := ""
		if statusCodeEl != nil {
			val = statusCodeEl.attr("Value")
		}
		return nil, errUnauthorized(fmt.Sprintf("SAML authentication unsuccessful (status=%q)", val))
	}

	// Validate InResponseTo on Response.
	if opts.ExpectedRequestID != "" {
		respInResponseTo := root.attr("InResponseTo")
		if respInResponseTo != opts.ExpectedRequestID {
			return nil, errUnauthorized("SAML Response InResponseTo mismatch")
		}
	}

	// Validate Destination on Response (when present).
	if dest := strings.TrimSpace(root.attr("Destination")); dest != "" && opts.ExpectedACSURL != "" {
		if dest != opts.ExpectedACSURL {
			return nil, errUnauthorized("SAML Response Destination mismatch")
		}
	}

	// Anti-XSW: enforce strictly ONE Assertion in the entire document, and it MUST be a direct child of Response.
	directAssertions := root.directChildren(nsSAMLAssertion, "Assertion")
	allAssertions := root.findAll(nsSAMLAssertion, "Assertion")
	if len(directAssertions) != 1 || len(allAssertions) != 1 {
		return nil, errUnauthorized("SAML Response must contain exactly one direct-child Assertion")
	}
	assertion := directAssertions[0]

	// Anti-XSW: inspect ONLY direct-child <ds:Signature> on Response and on the single direct-child Assertion.
	respSigs := root.directChildren(nsXMLDSig, "Signature")
	assertSigs := assertion.directChildren(nsXMLDSig, "Signature")
	if len(respSigs) > 1 || len(assertSigs) > 1 {
		return nil, errUnauthorized("multiple XML signatures on a single SAML element are not allowed")
	}
	var respSig, assertSig *xmlElem
	if len(respSigs) == 1 {
		respSig = respSigs[0]
	}
	if len(assertSigs) == 1 {
		assertSig = assertSigs[0]
	}

	if respSig == nil && assertSig == nil {
		return nil, errUnauthorized("SAML Response/Assertion is not signed")
	}
	if opts.Config.WantSignedAssertions() && assertSig == nil {
		return nil, errUnauthorized("SAML Assertion must be signed")
	}
	if respSig != nil {
		if err := verifyXMLSignature(respSig, root, certs, now); err != nil {
			return nil, errUnauthorized(fmt.Sprintf("SAML Response XML signature verification failed: %v", err))
		}
	}
	if assertSig != nil {
		if err := verifyXMLSignature(assertSig, assertion, certs, now); err != nil {
			return nil, errUnauthorized(fmt.Sprintf("SAML Assertion XML signature verification failed: %v", err))
		}
	}

	// Validate Assertion ID (required for replay protection).
	assertionID := strings.TrimSpace(assertion.attr("ID"))
	if assertionID == "" {
		return nil, errUnauthorized("SAML Assertion missing ID attribute")
	}

	// Validate Issuer. When Response is unsigned (respSig == nil), do NOT trust
	// unsigned Response <Issuer> as fallback — require Assertion's own <Issuer>.
	issuer := ""
	if el := assertion.firstDirectChild(nsSAMLAssertion, "Issuer"); el != nil {
		issuer = strings.TrimSpace(el.textContent())
	}
	if issuer == "" && respSig != nil {
		if el := root.firstDirectChild(nsSAMLAssertion, "Issuer"); el != nil {
			issuer = strings.TrimSpace(el.textContent())
		}
	}
	if issuer == "" {
		return nil, errUnauthorized("SAML Assertion missing Issuer")
	}
	if expectedIssuer := strings.TrimSpace(opts.Config.IDPEntityID); expectedIssuer != "" {
		if issuer != expectedIssuer {
			return nil, errUnauthorized("SAML Issuer mismatch")
		}
	}

	// Validate Subject & mandatory bearer SubjectConfirmationData inside the verified Assertion.
	subjectEl := assertion.firstDirectChild(nsSAMLAssertion, "Subject")
	if subjectEl == nil {
		return nil, errUnauthorized("SAML Assertion missing Subject")
	}
	nameIDEl := subjectEl.firstDirectChild(nsSAMLAssertion, "NameID")
	nameID := ""
	if nameIDEl != nil {
		nameID = strings.TrimSpace(nameIDEl.textContent())
	}
	if nameID == "" {
		return nil, errUnauthorized("SAML Assertion missing Subject NameID")
	}

	var replayExpiry time.Time
	validBearerConfirmed := false
	var lastBearerErr error
	for _, sc := range subjectEl.directChildren(nsSAMLAssertion, "SubjectConfirmation") {
		if strings.TrimSpace(sc.attr("Method")) != samlConfirmationMethodBearer {
			continue
		}
		scd := sc.firstDirectChild(nsSAMLAssertion, "SubjectConfirmationData")
		if scd == nil {
			lastBearerErr = errUnauthorized("SAML bearer SubjectConfirmation missing SubjectConfirmationData")
			continue
		}
		if opts.ExpectedRequestID != "" {
			irt := strings.TrimSpace(scd.attr("InResponseTo"))
			if irt == "" {
				lastBearerErr = errUnauthorized("SAML SubjectConfirmationData missing InResponseTo")
				continue
			}
			if irt != opts.ExpectedRequestID {
				lastBearerErr = errUnauthorized("SAML SubjectConfirmationData InResponseTo mismatch")
				continue
			}
		}
		if opts.ExpectedACSURL != "" {
			recip := strings.TrimSpace(scd.attr("Recipient"))
			if recip == "" {
				lastBearerErr = errUnauthorized("SAML SubjectConfirmationData missing Recipient")
				continue
			}
			if recip != opts.ExpectedACSURL {
				lastBearerErr = errUnauthorized("SAML SubjectConfirmationData Recipient mismatch")
				continue
			}
		}
		if nbStr := strings.TrimSpace(scd.attr("NotBefore")); nbStr != "" {
			nb, err := parseSAMLTime(nbStr)
			if err != nil {
				lastBearerErr = errUnauthorized("invalid SubjectConfirmationData NotBefore")
				continue
			}
			if now.Add(samlClockSkew).Before(nb) {
				lastBearerErr = errUnauthorized("SAML SubjectConfirmationData is not yet valid")
				continue
			}
		}
		noaStr := strings.TrimSpace(scd.attr("NotOnOrAfter"))
		if noaStr == "" {
			lastBearerErr = errUnauthorized("SAML SubjectConfirmationData missing NotOnOrAfter")
			continue
		}
		noa, err := parseSAMLTime(noaStr)
		if err != nil {
			lastBearerErr = errUnauthorized("invalid SubjectConfirmationData NotOnOrAfter")
			continue
		}
		if !now.Before(noa.Add(samlClockSkew)) {
			lastBearerErr = errUnauthorized("SAML SubjectConfirmationData expired")
			continue
		}
		if noa.Add(samlClockSkew).After(replayExpiry) {
			replayExpiry = noa.Add(samlClockSkew)
		}
		validBearerConfirmed = true
	}
	if !validBearerConfirmed {
		if lastBearerErr != nil {
			return nil, lastBearerErr
		}
		return nil, errUnauthorized("SAML Assertion missing valid bearer SubjectConfirmationData")
	}

	// Validate mandatory Conditions (NotOnOrAfter & AudienceRestriction).
	condEl := assertion.firstDirectChild(nsSAMLAssertion, "Conditions")
	if condEl == nil {
		return nil, errUnauthorized("SAML Assertion missing Conditions")
	}
	if nbStr := strings.TrimSpace(condEl.attr("NotBefore")); nbStr != "" {
		nb, err := parseSAMLTime(nbStr)
		if err != nil {
			return nil, errUnauthorized("invalid Conditions NotBefore")
		}
		if now.Add(samlClockSkew).Before(nb) {
			return nil, errUnauthorized("SAML Assertion is not yet valid")
		}
	}
	condNOAStr := strings.TrimSpace(condEl.attr("NotOnOrAfter"))
	if condNOAStr == "" {
		return nil, errUnauthorized("SAML Assertion Conditions missing NotOnOrAfter")
	}
	condNOA, err := parseSAMLTime(condNOAStr)
	if err != nil {
		return nil, errUnauthorized("invalid Conditions NotOnOrAfter")
	}
	if !now.Before(condNOA.Add(samlClockSkew)) {
		return nil, errUnauthorized("SAML Assertion expired")
	}
	if condNOA.Add(samlClockSkew).After(replayExpiry) {
		replayExpiry = condNOA.Add(samlClockSkew)
	}
	audienceRestrictions := condEl.directChildren(nsSAMLAssertion, "AudienceRestriction")
	if opts.ExpectedSPEntity != "" {
		if len(audienceRestrictions) == 0 {
			return nil, errUnauthorized("SAML Assertion missing AudienceRestriction")
		}
		for _, ar := range audienceRestrictions {
			audiences := ar.directChildren(nsSAMLAssertion, "Audience")
			if len(audiences) == 0 {
				return nil, errUnauthorized("SAML Assertion AudienceRestriction missing Audience")
			}
			matched := false
			for _, aud := range audiences {
				if strings.TrimSpace(aud.textContent()) == opts.ExpectedSPEntity {
					matched = true
					break
				}
			}
			if !matched {
				return nil, errUnauthorized("SAML Assertion Audience mismatch")
			}
		}
	}

	// Replay protection: record assertion ID only after all cryptographic and condition checks pass.
	if opts.ReplayCache != nil {
		minExpiry := now.Add(10 * time.Minute)
		if replayExpiry.Before(minExpiry) {
			replayExpiry = minExpiry
		}
		replayKey := opts.ProviderSlug + "|" + assertionID
		if !opts.ReplayCache.checkAndRecord(replayKey, replayExpiry, now) {
			return nil, errUnauthorized("SAML Assertion replay detected")
		}
	}

	// Extract attributes ONLY from the verified Assertion!
	return extractSAMLAssertionData(assertion, assertionID, issuer, nameID, opts.Config)
}

func parseSAMLTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

func extractSAMLAssertionData(assertion *xmlElem, assertionID, issuer, nameID string, cfg *SAMLProviderConfig) (*SAMLAssertionData, error) {
	attrs := make(map[string][]string)
	attrsLower := make(map[string][]string)

	for _, stmt := range assertion.directChildren(nsSAMLAssertion, "AttributeStatement") {
		for _, attr := range stmt.directChildren(nsSAMLAssertion, "Attribute") {
			name := strings.TrimSpace(attr.attr("Name"))
			friendly := strings.TrimSpace(attr.attr("FriendlyName"))
			var vals []string
			for _, vEl := range attr.directChildren(nsSAMLAssertion, "AttributeValue") {
				v := strings.TrimSpace(vEl.textContent())
				if v != "" {
					vals = append(vals, v)
				}
			}
			if name != "" {
				attrs[name] = append(attrs[name], vals...)
				attrsLower[strings.ToLower(name)] = append(attrsLower[strings.ToLower(name)], vals...)
			}
			if friendly != "" && friendly != name {
				attrs[friendly] = append(attrs[friendly], vals...)
				attrsLower[strings.ToLower(friendly)] = append(attrsLower[strings.ToLower(friendly)], vals...)
			}
		}
	}

	firstVal := func(override string, defaults ...string) string {
		candidates := make([]string, 0, len(defaults)+1)
		if strings.TrimSpace(override) != "" {
			candidates = append(candidates, strings.TrimSpace(override))
		}
		candidates = append(candidates, defaults...)
		for _, k := range candidates {
			if vs, ok := attrs[k]; ok && len(vs) > 0 {
				return vs[0]
			}
			if vs, ok := attrsLower[strings.ToLower(k)]; ok && len(vs) > 0 {
				return vs[0]
			}
		}
		return ""
	}
	optPtr := func(s string) *string {
		s = strings.TrimSpace(s)
		if s == "" {
			return nil
		}
		return &s
	}

	allVals := func(override string, defaults ...string) ([]string, bool) {
		candidates := make([]string, 0, len(defaults)+1)
		if strings.TrimSpace(override) != "" {
			candidates = append(candidates, strings.TrimSpace(override))
		}
		candidates = append(candidates, defaults...)
		found := false
		seen := make(map[string]struct{})
		out := make([]string, 0)
		for _, k := range candidates {
			vs, ok := attrs[k]
			if !ok {
				vs, ok = attrsLower[strings.ToLower(k)]
			}
			if !ok {
				continue
			}
			found = true
			for _, raw := range vs {
				clean := strings.TrimSpace(raw)
				if clean == "" {
					continue
				}
				if _, dup := seen[clean]; !dup {
					seen[clean] = struct{}{}
					out = append(out, clean)
				}
			}
			if strings.TrimSpace(override) != "" && k == strings.TrimSpace(override) {
				break
			}
		}
		slices.Sort(out)
		return out, found
	}

	email := firstVal(cfg.EmailAttr,
		"email",
		"mail",
		"emailAddress",
		"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress",
		"urn:oid:0.9.2342.19200300.100.1.3",
	)
	if email == "" && strings.Contains(nameID, "@") {
		email = nameID
	}
	if email == "" {
		return nil, errUnauthorized("SAML Assertion did not include an email address")
	}

	givenName := firstVal(cfg.GivenNameAttr,
		"givenName",
		"firstName",
		"given_name",
		"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/givenname",
		"urn:oid:2.5.4.42",
	)
	familyName := firstVal(cfg.FamilyNameAttr,
		"sn",
		"surname",
		"familyName",
		"lastName",
		"family_name",
		"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/surname",
		"urn:oid:2.5.4.4",
	)
	displayName := firstVal(cfg.NameAttr,
		"displayName",
		"name",
		"cn",
		"http://schemas.microsoft.com/identity/claims/displayname",
		"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/name",
		"urn:oid:2.16.840.1.113730.3.1.241",
	)
	if displayName == "" && (givenName != "" || familyName != "") {
		displayName = strings.TrimSpace(givenName + " " + familyName)
	}
	picture := sanitizeAvatarURL(firstVal(cfg.PictureAttr, "picture", "avatar", "thumbnailPhoto"))
	title := firstVal(cfg.TitleAttr, "title", "jobTitle", "urn:oid:2.5.4.12")
	department := firstVal(cfg.DepartmentAttr,
		"department",
		"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/department",
	)
	externalID := firstVal("",
		"external_id",
		"externalId",
		"http://schemas.microsoft.com/identity/claims/objectidentifier",
	)

	rawGroups, hasGroups := allVals(cfg.GroupsAttr,
		"groups",
		"group",
		"memberOf",
		"http://schemas.microsoft.com/ws/2008/06/identity/claims/groups",
		"http://schemas.xmlsoap.org/claims/Group",
	)
	groups := make([]string, 0, len(rawGroups))
	seenGroup := make(map[string]struct{}, len(rawGroups))
	for _, g := range rawGroups {
		clean := strings.TrimSpace(strings.TrimLeft(g, "/"))
		if clean == "" {
			continue
		}
		if _, dup := seenGroup[clean]; !dup {
			seenGroup[clean] = struct{}{}
			groups = append(groups, clean)
		}
	}
	slices.Sort(groups)

	roles, _ := allVals(cfg.RolesAttr,
		"roles",
		"role",
		"Role",
		"http://schemas.microsoft.com/ws/2008/06/identity/claims/role",
		"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/role",
	)

	adminRole := strings.TrimSpace(cfg.AdminRole)
	if adminRole == "" {
		adminRole = config.DefaultOIDCAdminRole
	}
	guildRole := "member"
	if slices.Contains(roles, adminRole) {
		guildRole = "admin"
	}

	return &SAMLAssertionData{
		AssertionID: assertionID,
		Issuer:      issuer,
		NameID:      nameID,
		Email:       email,
		DisplayName: optPtr(displayName),
		GivenName:   optPtr(givenName),
		FamilyName:  optPtr(familyName),
		Picture:     optPtr(picture),
		Title:       optPtr(title),
		Department:  optPtr(department),
		ExternalID:  optPtr(externalID),
		Groups:      groups,
		HasGroups:   hasGroups,
		Roles:       roles,
		Role:        guildRole,
	}, nil
}

// ---------- Pure Go XML DOM Parser (Preserves Lexical Prefixes & Namespaces) ----------

type xmlAttr struct {
	Prefix       string
	Local        string
	NamespaceURI string
	Value        string
}

type xmlChild struct {
	Elem    *xmlElem
	Text    string
	Comment string
	IsText  bool
	IsComm  bool
}

type xmlElem struct {
	Prefix       string
	Local        string
	NamespaceURI string
	DeclaredNS   map[string]string
	InScopeNS    map[string]string
	Attrs        []xmlAttr
	Children     []xmlChild
	Parent       *xmlElem
}

func (e *xmlElem) attr(local string) string {
	for _, a := range e.Attrs {
		if a.Prefix == "" && a.Local == local {
			return a.Value
		}
	}
	return ""
}

func (e *xmlElem) directChildren(nsURI, local string) []*xmlElem {
	var out []*xmlElem
	for _, ch := range e.Children {
		if ch.Elem != nil && ch.Elem.Local == local && ch.Elem.NamespaceURI == nsURI {
			out = append(out, ch.Elem)
		}
	}
	return out
}

func (e *xmlElem) firstDirectChild(nsURI, local string) *xmlElem {
	for _, ch := range e.Children {
		if ch.Elem != nil && ch.Elem.Local == local && ch.Elem.NamespaceURI == nsURI {
			return ch.Elem
		}
	}
	return nil
}

func (e *xmlElem) findAll(nsURI, local string) []*xmlElem {
	var out []*xmlElem
	var walk func(*xmlElem)
	walk = func(n *xmlElem) {
		if n.Local == local && n.NamespaceURI == nsURI {
			out = append(out, n)
		}
		for _, ch := range n.Children {
			if ch.Elem != nil {
				walk(ch.Elem)
			}
		}
	}
	walk(e)
	return out
}

func (e *xmlElem) textContent() string {
	var b strings.Builder
	var walk func(*xmlElem)
	walk = func(n *xmlElem) {
		for _, ch := range n.Children {
			if ch.IsText {
				b.WriteString(ch.Text)
			} else if ch.Elem != nil {
				walk(ch.Elem)
			}
		}
	}
	walk(e)
	return b.String()
}

func parseXMLDOM(data []byte) (*xmlElem, error) {
	// #nosec G709 -- RawToken disables entity expansion, xml.Directive/DTDs are explicitly rejected below, and strict node/depth limits are enforced.
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true

	var root *xmlElem
	var stack []*xmlElem
	nodes := 0

	for {
		tok, err := dec.RawToken()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("xml syntax error: %w", err)
		}

		switch t := tok.(type) {
		case xml.Directive:
			return nil, errors.New("XML directives / DTD declarations are forbidden")

		case xml.StartElement:
			nodes++
			if nodes > samlMaxXMLNodes {
				return nil, errors.New("XML document exceeds maximum node count")
			}
			if len(stack) >= samlMaxXMLDepth {
				return nil, errors.New("XML document exceeds maximum depth")
			}

			var parent *xmlElem
			inScope := map[string]string{"xml": nsXML}
			if len(stack) > 0 {
				parent = stack[len(stack)-1]
				for k, v := range parent.InScopeNS {
					inScope[k] = v
				}
			} else if root != nil {
				return nil, errors.New("multiple root elements in XML document")
			}

			declared := make(map[string]string)
			rawAttrs := make([]xml.Attr, 0, len(t.Attr))
			for _, a := range t.Attr {
				if a.Name.Space == "" && a.Name.Local == "xmlns" {
					declared[""] = a.Value
					inScope[""] = a.Value
				} else if a.Name.Space == "xmlns" {
					declared[a.Name.Local] = a.Value
					inScope[a.Name.Local] = a.Value
				} else {
					rawAttrs = append(rawAttrs, a)
				}
			}

			elemNS := inScope[t.Name.Space]
			if t.Name.Space != "" && elemNS == "" {
				return nil, fmt.Errorf("unbound XML namespace prefix %q", t.Name.Space)
			}

			attrs := make([]xmlAttr, 0, len(rawAttrs))
			for _, a := range rawAttrs {
				var attrNS string
				if a.Name.Space != "" {
					attrNS = inScope[a.Name.Space]
					if attrNS == "" {
						return nil, fmt.Errorf("unbound XML attribute namespace prefix %q", a.Name.Space)
					}
				}
				attrs = append(attrs, xmlAttr{
					Prefix:       a.Name.Space,
					Local:        a.Name.Local,
					NamespaceURI: attrNS,
					Value:        a.Value,
				})
			}

			el := &xmlElem{
				Prefix:       t.Name.Space,
				Local:        t.Name.Local,
				NamespaceURI: elemNS,
				DeclaredNS:   declared,
				InScopeNS:    inScope,
				Attrs:        attrs,
				Parent:       parent,
			}
			if parent != nil {
				parent.Children = append(parent.Children, xmlChild{Elem: el})
			} else {
				root = el
			}
			stack = append(stack, el)

		case xml.EndElement:
			if len(stack) == 0 {
				return nil, errors.New("unexpected closing XML tag")
			}
			top := stack[len(stack)-1]
			if top.Prefix != t.Name.Space || top.Local != t.Name.Local {
				return nil, fmt.Errorf("mismatched closing tag </%s:%s>", t.Name.Space, t.Name.Local)
			}
			stack = stack[:len(stack)-1]

		case xml.CharData:
			if len(stack) > 0 {
				top := stack[len(stack)-1]
				top.Children = append(top.Children, xmlChild{Text: string(t), IsText: true})
			}

		case xml.Comment:
			if len(stack) > 0 {
				top := stack[len(stack)-1]
				top.Children = append(top.Children, xmlChild{Comment: string(t), IsComm: true})
			}
		}
	}

	if len(stack) != 0 {
		return nil, errors.New("unclosed XML element")
	}
	if root == nil {
		return nil, errors.New("empty XML document")
	}
	return root, nil
}

func checkUniqueIDs(e *xmlElem, seen map[string]struct{}) error {
	for _, a := range e.Attrs {
		if a.Local == "ID" && (a.Prefix == "" || a.NamespaceURI == nsXML) {
			if a.Value != "" {
				if _, dup := seen[a.Value]; dup {
					return fmt.Errorf("duplicate XML ID attribute %q", a.Value)
				}
				seen[a.Value] = struct{}{}
			}
		}
	}
	for _, ch := range e.Children {
		if ch.Elem != nil {
			if err := checkUniqueIDs(ch.Elem, seen); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---------- Exclusive & Inclusive XML Canonicalization (exc-c14n / c14n) ----------

type c14nOpts struct {
	exclusive         bool
	withComments      bool
	inclusivePrefixes map[string]struct{}
	skipElem          *xmlElem
}

func canonicalizeXML(elem *xmlElem, opts c14nOpts) []byte {
	var buf bytes.Buffer
	renderedNS := make(map[string]string)
	writeC14NElem(&buf, elem, renderedNS, opts, true)
	return buf.Bytes()
}

func writeC14NElem(buf *bytes.Buffer, e *xmlElem, parentRendered map[string]string, opts c14nOpts, isSubtreeRoot bool) {
	qname := xmlQualifiedName(e.Prefix, e.Local)
	buf.WriteByte('<')
	buf.WriteString(qname)

	// Copy rendered namespace state for this element and its descendants.
	rendered := make(map[string]string, len(parentRendered)+len(e.DeclaredNS))
	for k, v := range parentRendered {
		rendered[k] = v
	}

	nsToEmit := make(map[string]string)

	if opts.exclusive {
		// Visibly utilized prefixes: element's own prefix, non-xml attribute prefixes, and inclusive PrefixList.
		utilized := make(map[string]struct{})
		utilized[e.Prefix] = struct{}{}
		for _, a := range e.Attrs {
			if a.Prefix != "" && a.Prefix != "xml" {
				utilized[a.Prefix] = struct{}{}
			}
		}
		for p := range opts.inclusivePrefixes {
			if p != "xml" {
				utilized[p] = struct{}{}
			}
		}

		for p := range utilized {
			if p == "xml" {
				continue
			}
			uri := e.InScopeNS[p]
			prev, wasRendered := rendered[p]
			if p == "" {
				if uri == "" {
					if wasRendered && prev != "" {
						nsToEmit[""] = ""
						rendered[""] = ""
					}
				} else if !wasRendered || prev != uri {
					nsToEmit[""] = uri
					rendered[""] = uri
				}
			} else if uri != "" {
				if !wasRendered || prev != uri {
					nsToEmit[p] = uri
					rendered[p] = uri
				}
			}
		}
	} else {
		// Inclusive C14N 1.0.
		if isSubtreeRoot {
			for p, uri := range e.InScopeNS {
				if p == "xml" {
					continue
				}
				if p == "" && uri == "" {
					continue
				}
				nsToEmit[p] = uri
				rendered[p] = uri
			}
		} else {
			for p, uri := range e.DeclaredNS {
				if p == "xml" {
					continue
				}
				prev, wasRendered := rendered[p]
				if p == "" && uri == "" {
					if wasRendered && prev != "" {
						nsToEmit[""] = ""
						rendered[""] = ""
					}
				} else if !wasRendered || prev != uri {
					nsToEmit[p] = uri
					rendered[p] = uri
				}
			}
		}
	}

	// Emit namespace declarations sorted: default ("") first, then prefix lexicographically.
	nsKeys := make([]string, 0, len(nsToEmit))
	for k := range nsToEmit {
		nsKeys = append(nsKeys, k)
	}
	sort.Strings(nsKeys)
	for _, p := range nsKeys {
		uri := nsToEmit[p]
		if p == "" {
			buf.WriteString(` xmlns="`)
			buf.WriteString(c14nEscapeAttr(uri))
			buf.WriteByte('"')
		} else {
			buf.WriteString(` xmlns:`)
			buf.WriteString(p)
			buf.WriteString(`="`)
			buf.WriteString(c14nEscapeAttr(uri))
			buf.WriteByte('"')
		}
	}

	// Sort attributes by (NamespaceURI, Local).
	attrs := make([]xmlAttr, len(e.Attrs))
	copy(attrs, e.Attrs)
	sort.Slice(attrs, func(i, j int) bool {
		if attrs[i].NamespaceURI != attrs[j].NamespaceURI {
			return attrs[i].NamespaceURI < attrs[j].NamespaceURI
		}
		return attrs[i].Local < attrs[j].Local
	})
	for _, a := range attrs {
		buf.WriteByte(' ')
		buf.WriteString(xmlQualifiedName(a.Prefix, a.Local))
		buf.WriteString(`="`)
		buf.WriteString(c14nEscapeAttr(a.Value))
		buf.WriteByte('"')
	}

	buf.WriteByte('>')

	for _, ch := range e.Children {
		if ch.Elem != nil {
			if ch.Elem == opts.skipElem {
				continue
			}
			writeC14NElem(buf, ch.Elem, rendered, opts, false)
		} else if ch.IsText {
			buf.WriteString(c14nEscapeText(ch.Text))
		} else if ch.IsComm && opts.withComments {
			buf.WriteString("<!--")
			buf.WriteString(ch.Comment)
			buf.WriteString("-->")
		}
	}

	buf.WriteString("</")
	buf.WriteString(qname)
	buf.WriteByte('>')
}

func xmlQualifiedName(prefix, local string) string {
	if prefix == "" {
		return local
	}
	return prefix + ":" + local
}

func c14nEscapeAttr(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '"':
			b.WriteString("&quot;")
		case '\t':
			b.WriteString("&#x9;")
		case '\n':
			b.WriteString("&#xA;")
		case '\r':
			b.WriteString("&#xD;")
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func c14nEscapeText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '\r':
			b.WriteString("&#xD;")
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func xmlEscapeAttr(s string) string {
	return c14nEscapeAttr(s)
}

func xmlEscapeText(s string) string {
	return c14nEscapeText(s)
}

// ---------- Strict XML-DSig Signature Verification ----------

func verifyXMLSignature(sigElem, expectedTarget *xmlElem, certs []*x509.Certificate, now time.Time) error {
	targetID := strings.TrimSpace(expectedTarget.attr("ID"))
	if targetID == "" {
		return errors.New("signed target element missing ID attribute")
	}

	signedInfos := sigElem.directChildren(nsXMLDSig, "SignedInfo")
	if len(signedInfos) != 1 {
		return errors.New("Signature must contain exactly one SignedInfo")
	}
	signedInfo := signedInfos[0]

	sigVals := sigElem.directChildren(nsXMLDSig, "SignatureValue")
	if len(sigVals) != 1 {
		return errors.New("Signature must contain exactly one SignatureValue")
	}
	sigBytes, err := decodeCleanBase64(sigVals[0].textContent())
	if err != nil || len(sigBytes) == 0 {
		return errors.New("invalid base64 SignatureValue")
	}

	// CanonicalizationMethod for SignedInfo.
	c14nMethodEl := signedInfo.firstDirectChild(nsXMLDSig, "CanonicalizationMethod")
	if c14nMethodEl == nil {
		return errors.New("SignedInfo missing CanonicalizationMethod")
	}
	signedInfoC14N, err := parseC14NAlgorithm(c14nMethodEl.attr("Algorithm"), c14nMethodEl)
	if err != nil {
		return err
	}

	// SignatureMethod.
	sigMethodEl := signedInfo.firstDirectChild(nsXMLDSig, "SignatureMethod")
	if sigMethodEl == nil {
		return errors.New("SignedInfo missing SignatureMethod")
	}
	sigAlg := strings.TrimSpace(sigMethodEl.attr("Algorithm"))

	// Anti-XSW: require EXACTLY ONE Reference pointing strictly to #<targetID>.
	refs := signedInfo.directChildren(nsXMLDSig, "Reference")
	if len(refs) != 1 {
		return errors.New("SignedInfo must contain exactly one Reference")
	}
	ref := refs[0]
	refURI := strings.TrimSpace(ref.attr("URI"))
	if refURI != "#"+targetID {
		return fmt.Errorf("Reference URI %q does not match expected target #%s", refURI, targetID)
	}

	// Transforms: require enveloped-signature + supported C14N only.
	refC14N := c14nOpts{exclusive: true, withComments: false, skipElem: sigElem}
	sawEnveloped := false
	if transformsEl := ref.firstDirectChild(nsXMLDSig, "Transforms"); transformsEl != nil {
		for _, tr := range transformsEl.directChildren(nsXMLDSig, "Transform") {
			alg := strings.TrimSpace(tr.attr("Algorithm"))
			if alg == algEnvelopedSignature {
				sawEnveloped = true
				continue
			}
			opts, err := parseC14NAlgorithm(alg, tr)
			if err != nil {
				return fmt.Errorf("unsupported Transform algorithm %q", alg)
			}
			opts.skipElem = sigElem
			refC14N = opts
		}
	}
	if !sawEnveloped {
		return errors.New("Reference missing required enveloped-signature transform")
	}

	// DigestMethod & DigestValue.
	digestMethodEl := ref.firstDirectChild(nsXMLDSig, "DigestMethod")
	if digestMethodEl == nil {
		return errors.New("Reference missing DigestMethod")
	}
	digestHasher, err := newDigestHash(strings.TrimSpace(digestMethodEl.attr("Algorithm")))
	if err != nil {
		return err
	}
	digestValEl := ref.firstDirectChild(nsXMLDSig, "DigestValue")
	if digestValEl == nil {
		return errors.New("Reference missing DigestValue")
	}
	expectedDigest, err := decodeCleanBase64(digestValEl.textContent())
	if err != nil {
		return errors.New("invalid base64 DigestValue")
	}

	// Step 1: Canonicalize target (with enveloped signature excluded) and verify DigestValue.
	canonTarget := canonicalizeXML(expectedTarget, refC14N)
	digestHasher.Write(canonTarget)
	actualDigest := digestHasher.Sum(nil)
	if subtle.ConstantTimeCompare(actualDigest, expectedDigest) != 1 {
		return errors.New("XML digest mismatch")
	}

	// Step 2: Canonicalize SignedInfo and verify cryptographic signature against currently-valid IdP certs.
	if now.IsZero() {
		now = time.Now().UTC()
	}
	canonSignedInfo := canonicalizeXML(signedInfo, signedInfoC14N)
	validCerts := 0
	var lastErr error
	for _, cert := range certs {
		if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
			continue
		}
		validCerts++
		if err := verifyCryptographicSignature(cert.PublicKey, sigAlg, canonSignedInfo, sigBytes); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	if validCerts == 0 {
		return errors.New("no currently valid (unexpired) IdP certificate available for XML signature verification")
	}
	if lastErr != nil {
		return lastErr
	}
	return errors.New("XML signature did not verify against any configured IdP certificate")
}

func parseC14NAlgorithm(alg string, parent *xmlElem) (c14nOpts, error) {
	var opts c14nOpts
	switch strings.TrimSpace(alg) {
	case algExcC14N:
		opts.exclusive = true
	case algExcC14NWithComments:
		opts.exclusive = true
		opts.withComments = true
	case algC14N:
		opts.exclusive = false
	case algC14NWithComments:
		opts.exclusive = false
		opts.withComments = true
	default:
		return c14nOpts{}, fmt.Errorf("unsupported XML canonicalization algorithm %q", alg)
	}
	if opts.exclusive && parent != nil {
		if inc := parent.firstDirectChild(nsExcC14N, "InclusiveNamespaces"); inc != nil {
			if list := strings.TrimSpace(inc.attr("PrefixList")); list != "" {
				opts.inclusivePrefixes = make(map[string]struct{})
				for _, tok := range strings.Fields(list) {
					if tok == "#default" {
						opts.inclusivePrefixes[""] = struct{}{}
					} else {
						opts.inclusivePrefixes[tok] = struct{}{}
					}
				}
			}
		}
	}
	return opts, nil
}

func newDigestHash(alg string) (hash.Hash, error) {
	switch alg {
	case algDigestSHA256:
		return sha256.New(), nil
	case algDigestSHA384:
		return sha512.New384(), nil
	case algDigestSHA512:
		return sha512.New(), nil
	case algDigestSHA1:
		return sha1.New(), nil
	default:
		return nil, fmt.Errorf("unsupported XML DigestMethod %q", alg)
	}
}

func verifyCryptographicSignature(pub any, sigAlg string, payload, sigBytes []byte) error {
	switch sigAlg {
	case algSigRSASHA256:
		return verifyRSASignature(pub, crypto.SHA256, sha256.New(), payload, sigBytes)
	case algSigRSASHA384:
		return verifyRSASignature(pub, crypto.SHA384, sha512.New384(), payload, sigBytes)
	case algSigRSASHA512:
		return verifyRSASignature(pub, crypto.SHA512, sha512.New(), payload, sigBytes)
	case algSigRSASHA1:
		return verifyRSASignature(pub, crypto.SHA1, sha1.New(), payload, sigBytes)
	case algSigECDSASHA256:
		return verifyECDSASignature(pub, sha256.New(), payload, sigBytes)
	case algSigECDSASHA384:
		return verifyECDSASignature(pub, sha512.New384(), payload, sigBytes)
	case algSigECDSASHA512:
		return verifyECDSASignature(pub, sha512.New(), payload, sigBytes)
	default:
		return fmt.Errorf("unsupported XML SignatureMethod %q", sigAlg)
	}
}

func verifyRSASignature(pub any, hashAlg crypto.Hash, h hash.Hash, payload, sigBytes []byte) error {
	rsaPub, ok := pub.(*rsa.PublicKey)
	if !ok {
		return errors.New("certificate public key is not RSA")
	}
	h.Write(payload)
	return rsa.VerifyPKCS1v15(rsaPub, hashAlg, h.Sum(nil), sigBytes)
}

func verifyECDSASignature(pub any, h hash.Hash, payload, sigBytes []byte) error {
	ecPub, ok := pub.(*ecdsa.PublicKey)
	if !ok {
		return errors.New("certificate public key is not ECDSA")
	}
	h.Write(payload)
	digest := h.Sum(nil)
	coordBytes := (ecPub.Curve.Params().BitSize + 7) / 8
	if len(sigBytes) == 2*coordBytes {
		r := new(big.Int).SetBytes(sigBytes[:coordBytes])
		s := new(big.Int).SetBytes(sigBytes[coordBytes:])
		if ecdsa.Verify(ecPub, digest, r, s) {
			return nil
		}
		return errors.New("ECDSA signature verification failed")
	}
	if ecdsa.VerifyASN1(ecPub, digest, sigBytes) {
		return nil
	}
	return errors.New("ECDSA signature verification failed")
}

func decodeCleanBase64(s string) ([]byte, error) {
	cleaned := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, s)
	return base64.StdEncoding.DecodeString(cleaned)
}
