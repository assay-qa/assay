package cloud

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"
)

func generateTestCertAndKey(t *testing.T, cn string, notBefore, notAfter time.Time) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1001),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return priv, string(pemBytes)
}

func TestSAMLAndOIDCAssertionsCertExpiryAndFailClosedRBAC(t *testing.T) {
	now := time.Date(2026, 12, 7, 18, 0, 0, 0, time.UTC)
	privGood, certGoodPEM := generateTestCertAndKey(t, "okta.acme.test", now.Add(-24*time.Hour), now.Add(365*24*time.Hour))
	privExp, certExpPEM := generateTestCertAndKey(t, "expired.acme.test", now.Add(-48*time.Hour), now.Add(-2*time.Hour))

	identity := NewIdentityManager([]byte("super-secret-hmac-signing-key-32b"), nil, func() time.Time { return now })
	srv, err := NewServer(ServerConfig{
		IdentityManager: identity,
		TenantTokens: map[string]TenantIdentity{
			"tok-admin":  {TenantID: "acme", Role: RoleAdmin, Actor: "sec-admin"},
			"tok-viewer": {TenantID: "acme", Role: RoleViewer, Actor: "pm-reader"},
		},
		RetentionNowFn: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()

	// 1. Expired IdP X.509 cert metadata & SAML config MUST fail closed with 403 ASY-AUTH-CERT_EXPIRED.
	if _, mErr := ParseSAMLMetadataXML([]byte(fmt.Sprintf(`<EntityDescriptor entityID="idp-exp"><IDPSSODescriptor><KeyDescriptor><X509Data><X509Certificate>%s</X509Certificate></X509Data></KeyDescriptor><SingleSignOnService Location="https://idp/sso"/></IDPSSODescriptor></EntityDescriptor>`, stripPEMHeaders(certExpPEM))), now); mErr == nil || !strings.Contains(mErr.Error(), ErrCodeCertExpired) {
		t.Fatalf("expected ASY-AUTH-CERT_EXPIRED on expired SAML metadata cert, got %v", mErr)
	}
	recExpCfg := doCloudReq(t, h, "tok-admin", http.MethodPut, "/api/v1/sso/saml/config", SAMLProviderConfig{
		EntityID: "https://idp.acme.example/saml",
		SSOURL:   "https://idp.acme.example/sso",
		CertPEM:  certExpPEM,
	})
	if recExpCfg.Code != http.StatusForbidden || !strings.Contains(recExpCfg.Body.String(), ErrCodeCertExpired) {
		t.Fatalf("expected 403 ASY-AUTH-CERT_EXPIRED on expired cert upload, got %d: %s", recExpCfg.Code, recExpCfg.Body.String())
	}

	// Non-Admin (viewer) cannot configure SSO.
	recViewerCfg := doCloudReq(t, h, "tok-viewer", http.MethodPut, "/api/v1/sso/saml/config", SAMLProviderConfig{
		EntityID: "https://idp.acme.example/saml",
		CertPEM:  certGoodPEM,
	})
	if recViewerCfg.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for viewer SSO config, got %d", recViewerCfg.Code)
	}

	// 2. Configure valid SAML & OIDC IdPs.
	recCfg := doCloudReq(t, h, "tok-admin", http.MethodPut, "/api/v1/sso/saml/config", SAMLProviderConfig{
		EntityID: "https://idp.acme.example/saml",
		SSOURL:   "https://idp.acme.example/sso",
		CertPEM:  certGoodPEM,
		Audience: "urn:assay:sp",
		GroupRoleMap: map[string]string{
			"qa-viewers": RoleViewer,
			"qa-authors": RoleAuthor,
			"qa-leads":   RoleLead,
			"qa-admins":  RoleAdmin,
		},
	})
	if recCfg.Code != http.StatusOK {
		t.Fatalf("PUT SAML config expected 200, got %d: %s", recCfg.Code, recCfg.Body.String())
	}

	recOIDC := doCloudReq(t, h, "tok-admin", http.MethodPut, "/api/v1/sso/oidc/config", OIDCProviderConfig{
		Issuer:   "https://login.acme.example",
		ClientID: "assay-cli",
		PublicKeys: map[string]OIDCPublicKey{
			"k1": {CertPEM: certGoodPEM},
		},
		GroupRoleMap: map[string]string{
			"qa-leads": RoleLead,
		},
	})
	if recOIDC.Code != http.StatusOK {
		t.Fatalf("PUT OIDC config expected 200, got %d: %s", recOIDC.Code, recOIDC.Body.String())
	}

	// 3. Valid signed SAML assertion grants Author session JWT; tampered or unmapped group fails closed.
	samlB64, err := SignTestSAMLResponse(privGood, "https://idp.acme.example/saml", "urn:assay:sp", "alice@acme.test", "alice@acme.test", []string{"qa-authors"}, now.Add(-1*time.Minute), now.Add(15*time.Minute))
	if err != nil {
		t.Fatalf("SignTestSAMLResponse: %v", err)
	}
	recACS := doCloudReq(t, h, "", http.MethodPost, "/api/v1/auth/saml/acs", map[string]any{
		"tenantId":     "acme",
		"samlResponse": samlB64,
	})
	if recACS.Code != http.StatusOK {
		t.Fatalf("SAML ACS expected 200, got %d: %s", recACS.Code, recACS.Body.String())
	}
	var ssoRes SSOAuthResult
	if err := json.Unmarshal(recACS.Body.Bytes(), &ssoRes); err != nil {
		t.Fatalf("decode SAML result: %v", err)
	}
	if ssoRes.Identity.Role != RoleAuthor || ssoRes.Token == "" {
		t.Fatalf("expected author JWT, got %+v", ssoRes)
	}

	// Tampered NameID without re-signing MUST fail closed with 401 ASY-AUTH-SSO_INVALID.
	rawXMLBytes, _ := base64.StdEncoding.DecodeString(samlB64)
	tamperedB64 := base64.StdEncoding.EncodeToString([]byte(strings.ReplaceAll(string(rawXMLBytes), "alice@acme.test", "evil@acme.test")))
	recTampered := doCloudReq(t, h, "", http.MethodPost, "/api/v1/auth/saml/acs", map[string]any{
		"tenantId":     "acme",
		"samlResponse": tamperedB64,
	})
	if recTampered.Code != http.StatusUnauthorized || !strings.Contains(recTampered.Body.String(), ErrCodeSSOInvalid) {
		t.Fatalf("expected 401 ASY-AUTH-SSO_INVALID on tampered SAML, got %d: %s", recTampered.Code, recTampered.Body.String())
	}

	// Expired SAML assertion MUST fail closed with 401 ASY-AUTH-ASSERTION_EXPIRED.
	expiredSAML, _ := SignTestSAMLResponse(privGood, "https://idp.acme.example/saml", "urn:assay:sp", "alice@acme.test", "alice@acme.test", []string{"qa-authors"}, now.Add(-30*time.Minute), now.Add(-10*time.Minute))
	recExpiredSAML := doCloudReq(t, h, "", http.MethodPost, "/api/v1/auth/saml/acs", map[string]any{
		"tenantId":     "acme",
		"samlResponse": expiredSAML,
	})
	if recExpiredSAML.Code != http.StatusUnauthorized || !strings.Contains(recExpiredSAML.Body.String(), ErrCodeAssertionExpired) {
		t.Fatalf("expected 401 ASY-AUTH-ASSERTION_EXPIRED, got %d: %s", recExpiredSAML.Code, recExpiredSAML.Body.String())
	}

	// Unmapped group MUST fail closed (403 ASY-AUTH-ROLE_DENIED).
	unmappedSAML, _ := SignTestSAMLResponse(privGood, "https://idp.acme.example/saml", "urn:assay:sp", "nomap@acme.test", "nomap@acme.test", []string{"unknown-group"}, now.Add(-1*time.Minute), now.Add(15*time.Minute))
	recUnmapped := doCloudReq(t, h, "", http.MethodPost, "/api/v1/auth/saml/acs", map[string]any{
		"tenantId":     "acme",
		"samlResponse": unmappedSAML,
	})
	if recUnmapped.Code != http.StatusForbidden || !strings.Contains(recUnmapped.Body.String(), ErrCodeRoleDenied) {
		t.Fatalf("expected 403 ASY-AUTH-ROLE_DENIED for unmapped SAML groups, got %d: %s", recUnmapped.Code, recUnmapped.Body.String())
	}

	// Simulate IdP cert expiration later in time -> subsequent SAML verification MUST fail closed with 403 ASY-AUTH-CERT_EXPIRED.
	if _, err := identity.VerifySAMLResponse("acme", samlB64, now.Add(400*24*time.Hour)); err == nil || !strings.Contains(err.Error(), ErrCodeCertExpired) {
		t.Fatalf("expected ASY-AUTH-CERT_EXPIRED once cert expires, got %v", err)
	}

	// 4. OIDC RS256 valid token vs wrong key signature.
	oidcJWT, err := SignTestRS256JWT(privGood, "k1", map[string]any{
		"iss":    "https://login.acme.example",
		"aud":    "assay-cli",
		"sub":    "lead-oidc",
		"email":  "lead@acme.test",
		"groups": []string{"qa-leads"},
		"exp":    now.Add(30 * time.Minute).Unix(),
	})
	if err != nil {
		t.Fatalf("SignTestRS256JWT: %v", err)
	}
	recOIDCCallback := doCloudReq(t, h, "", http.MethodPost, "/api/v1/auth/oidc/callback", map[string]any{
		"tenantId": "acme",
		"idToken":  oidcJWT,
	})
	if recOIDCCallback.Code != http.StatusOK || !strings.Contains(recOIDCCallback.Body.String(), `"role":"lead"`) {
		t.Fatalf("expected OIDC lead session JWT, got %d: %s", recOIDCCallback.Code, recOIDCCallback.Body.String())
	}

	badOIDC, _ := SignTestRS256JWT(privExp, "k1", map[string]any{
		"iss": "https://login.acme.example",
		"aud": "assay-cli",
		"sub": "lead-oidc",
		"exp": now.Add(30 * time.Minute).Unix(),
	})
	recBadOIDC := doCloudReq(t, h, "", http.MethodPost, "/api/v1/auth/oidc/callback", map[string]any{
		"tenantId": "acme",
		"idToken":  badOIDC,
	})
	if recBadOIDC.Code != http.StatusUnauthorized || !strings.Contains(recBadOIDC.Body.String(), ErrCodeSSOInvalid) {
		t.Fatalf("expected 401 ASY-AUTH-SSO_INVALID on mismatched OIDC signature, got %d: %s", recBadOIDC.Code, recBadOIDC.Body.String())
	}
}

func TestSCIMProvisioningGroupRoleMappingDeprovisionAndScopedCLITokens(t *testing.T) {
	now := time.Date(2026, 12, 7, 19, 0, 0, 0, time.UTC)
	priv, certPEM := generateTestCertAndKey(t, "scim.idp.test", now.Add(-time.Hour), now.Add(30*24*time.Hour))

	identity := NewIdentityManager([]byte("scim-jwt-secret-key-for-testing-32b"), nil, func() time.Time { return now })
	if err := identity.ConfigureSAML(SAMLProviderConfig{
		TenantID: "org-sec",
		EntityID: "https://idp.org-sec.test",
		SSOURL:   "https://idp.org-sec.test/sso",
		CertPEM:  certPEM,
		GroupRoleMap: map[string]string{
			"Assay Viewers": RoleViewer,
			"Assay Authors": RoleAuthor,
			"Assay Leads":   RoleLead,
			"Assay Admins":  RoleAdmin,
		},
	}); err != nil {
		t.Fatalf("ConfigureSAML: %v", err)
	}

	srv, err := NewServer(ServerConfig{
		IdentityManager: identity,
		TenantTokens: map[string]TenantIdentity{
			"admin-tok": {TenantID: "org-sec", Role: RoleAdmin, Actor: "scim-sync-bot"},
		},
		RetentionNowFn: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()

	// 1. Provision SCIM user bob (initially active=true, no direct role) and group "Assay Authors".
	recUser := doCloudReq(t, h, "admin-tok", http.MethodPost, "/scim/v2/Users", SCIMUser{
		UserName:    "bob@org-sec.test",
		Email:       "bob@org-sec.test",
		DisplayName: "Bob QA",
		Active:      true,
	})
	if recUser.Code != http.StatusCreated {
		t.Fatalf("SCIM create user expected 201, got %d: %s", recUser.Code, recUser.Body.String())
	}
	var bob SCIMUser
	_ = json.Unmarshal(recUser.Body.Bytes(), &bob)

	recGrpAuth := doCloudReq(t, h, "admin-tok", http.MethodPost, "/scim/v2/Groups", SCIMGroup{
		DisplayName: "Assay Authors",
		MappedRole:  RoleAuthor,
		Members:     []SCIMMemberRef{{Value: bob.ID, Display: bob.UserName}},
	})
	if recGrpAuth.Code != http.StatusCreated {
		t.Fatalf("SCIM create authors group expected 201, got %d: %s", recGrpAuth.Code, recGrpAuth.Body.String())
	}
	recGrpLead := doCloudReq(t, h, "admin-tok", http.MethodPost, "/scim/v2/Groups", SCIMGroup{
		DisplayName: "Assay Leads",
		MappedRole:  RoleLead,
	})
	if recGrpLead.Code != http.StatusCreated {
		t.Fatalf("SCIM create leads group expected 201, got %d: %s", recGrpLead.Code, recGrpLead.Body.String())
	}
	var leadGrp SCIMGroup
	_ = json.Unmarshal(recGrpLead.Body.Bytes(), &leadGrp)

	// 2. Bob logs in via SAML with no IdP role attribute — receives Author role from SCIM group sync!
	samlBob, _ := SignTestSAMLResponse(priv, "https://idp.org-sec.test", "urn:assay:sp", "bob@org-sec.test", "bob@org-sec.test", nil, now.Add(-time.Minute), now.Add(30*time.Minute))
	recLogin := doCloudReq(t, h, "", http.MethodPost, "/api/v1/auth/saml/acs", map[string]any{
		"tenantId":     "org-sec",
		"samlResponse": samlBob,
	})
	if recLogin.Code != http.StatusOK {
		t.Fatalf("Bob SAML login expected 200, got %d: %s", recLogin.Code, recLogin.Body.String())
	}
	var bobSession SSOAuthResult
	_ = json.Unmarshal(recLogin.Body.Bytes(), &bobSession)
	if bobSession.Identity.Role != RoleAuthor {
		t.Fatalf("expected Bob SCIM-derived role author, got %q", bobSession.Identity.Role)
	}

	// Bob (Author) can create a suite, CANNOT read audit events (Lead+), CANNOT call SCIM (Admin).
	if rec := doCloudReq(t, h, bobSession.Token, http.MethodPost, "/api/v1/suites", SuiteRecord{SuiteID: "s1", Name: "Core"}); rec.Code != http.StatusCreated {
		t.Fatalf("author POST suite expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doCloudReq(t, h, bobSession.Token, http.MethodGet, "/api/v1/audit/events", nil); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), ErrCodeRoleDenied) {
		t.Fatalf("author GET audit expected 403 ASY-AUTH-ROLE_DENIED, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doCloudReq(t, h, bobSession.Token, http.MethodGet, "/scim/v2/Users", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("author GET SCIM users expected 403, got %d", rec.Code)
	}

	// 3. SCIM promotes Bob into "Assay Leads" -> live token dynamically reflects Lead permissions!
	recPromote := doCloudReq(t, h, "admin-tok", http.MethodPatch, "/scim/v2/Groups/"+leadGrp.ID, SCIMPatchRequest{
		Operations: []SCIMPatchOperation{{
			Op:    "add",
			Path:  "members",
			Value: []map[string]any{{"value": bob.ID, "display": bob.UserName}},
		}},
	})
	if recPromote.Code != http.StatusOK {
		t.Fatalf("SCIM promote group expected 200, got %d: %s", recPromote.Code, recPromote.Body.String())
	}
	if rec := doCloudReq(t, h, bobSession.Token, http.MethodGet, "/api/v1/audit/events", nil); rec.Code != http.StatusOK {
		t.Fatalf("promoted Lead GET audit expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. SCIM deprovisions Bob (active=false) -> BOTH live JWT calls and fresh logins fail closed immediately!
	recDeprov := doCloudReq(t, h, "admin-tok", http.MethodPatch, "/scim/v2/Users/"+bob.ID, SCIMPatchRequest{
		Operations: []SCIMPatchOperation{{Op: "replace", Path: "active", Value: false}},
	})
	if recDeprov.Code != http.StatusOK {
		t.Fatalf("SCIM deprovision expected 200, got %d: %s", recDeprov.Code, recDeprov.Body.String())
	}
	if rec := doCloudReq(t, h, bobSession.Token, http.MethodGet, "/api/v1/suites", nil); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), ErrCodeRoleDenied) {
		t.Fatalf("deprovisioned user token must fail closed with 403 ASY-AUTH-ROLE_DENIED, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doCloudReq(t, h, "", http.MethodPost, "/api/v1/auth/saml/acs", map[string]any{
		"tenantId":     "org-sec",
		"samlResponse": samlBob,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("deprovisioned user SAML login must fail closed 403, got %d", rec.Code)
	}

	// 5. Admin mints a narrow CLI token scoped strictly to "runs:write" & "read" — cannot create suites!
	recCLI := doCloudReq(t, h, "admin-tok", http.MethodPost, "/api/v1/rbac/tokens", ScopedTokenRequest{
		Actor:  "ci-runner-svc",
		Role:   RoleLead,
		Scopes: []string{"read", "runs:write"},
	})
	if recCLI.Code != http.StatusCreated {
		t.Fatalf("mint scoped CLI token expected 201, got %d: %s", recCLI.Code, recCLI.Body.String())
	}
	var cliTok SSOAuthResult
	_ = json.Unmarshal(recCLI.Body.Bytes(), &cliTok)
	if rec := doCloudReq(t, h, cliTok.Token, http.MethodPost, "/api/v1/runs", RunRecord{RunID: "r1", TestID: "t1", FinalState: "PASS_RECORD", Passed: true}); rec.Code != http.StatusCreated {
		t.Fatalf("scoped runs:write CLI token POST /runs expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doCloudReq(t, h, cliTok.Token, http.MethodPost, "/api/v1/suites", SuiteRecord{SuiteID: "s2", Name: "Blocked"}); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), ErrCodeScopeDenied) {
		t.Fatalf("scoped CLI token without suites:write expected 403 ASY-AUTH-SCOPE_DENIED, got %d: %s", rec.Code, rec.Body.String())
	}
}

func stripPEMHeaders(p string) string {
	lines := strings.Split(strings.TrimSpace(p), "\n")
	var out strings.Builder
	for _, line := range lines {
		if strings.HasPrefix(line, "-----") {
			continue
		}
		out.WriteString(strings.TrimSpace(line))
	}
	return out.String()
}
