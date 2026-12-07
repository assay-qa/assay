package cloud

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	DefaultSSOSessionTTL = 8 * time.Hour
	DefaultSSOClockSkew  = 2 * time.Minute
)

// SAMLProviderConfig stores tenant SAML 2.0 Identity Provider trust configuration (SRS-026).
type SAMLProviderConfig struct {
	TenantID       string            `json:"tenantId"`
	EntityID       string            `json:"entityId"`
	SSOURL         string            `json:"ssoUrl"`
	CertPEM        string            `json:"certPem"`
	Audience       string            `json:"audience,omitempty"`
	GroupAttribute string            `json:"groupAttribute,omitempty"`
	GroupRoleMap   map[string]string `json:"groupRoleMap,omitempty"`
	ClockSkewSec   int               `json:"clockSkewSec,omitempty"`
}

// OIDCPublicKey describes a trusted verification key/certificate for OIDC ID tokens.
type OIDCPublicKey struct {
	PublicKeyPEM string     `json:"publicKeyPem,omitempty"`
	CertPEM      string     `json:"certPem,omitempty"`
	ExpiresAt    *time.Time `json:"expiresAt,omitempty"`
}

// OIDCProviderConfig stores tenant OIDC Identity Provider verification configuration (SRS-026).
type OIDCProviderConfig struct {
	TenantID     string                   `json:"tenantId"`
	Issuer       string                   `json:"issuer"`
	ClientID     string                   `json:"clientId"`
	AuthURL      string                   `json:"authUrl,omitempty"`
	Audience     string                   `json:"audience,omitempty"`
	GroupsClaim  string                   `json:"groupsClaim,omitempty"`
	PublicKeys   map[string]OIDCPublicKey `json:"publicKeys,omitempty"`
	HS256Secret  string                   `json:"hs256Secret,omitempty"`
	GroupRoleMap map[string]string        `json:"groupRoleMap,omitempty"`
	ClockSkewSec int                      `json:"clockSkewSec,omitempty"`
}

// SSOAuthResult represents an authenticated enterprise user and their scoped Assay JWT.
type SSOAuthResult struct {
	Token       string         `json:"token"`
	ExpiresAt   time.Time      `json:"expiresAt"`
	Identity    TenantIdentity `json:"identity"`
	Provider    string         `json:"provider"` // "saml" | "oidc"
	AssertionID string         `json:"assertionId,omitempty"`
}

// ScopedTokenRequest requests an admin-minted CLI/service JWT with explicit role and scopes.
type ScopedTokenRequest struct {
	Actor      string   `json:"actor"`
	UserID     string   `json:"userId,omitempty"`
	Email      string   `json:"email,omitempty"`
	Role       string   `json:"role"`
	Scopes     []string `json:"scopes,omitempty"`
	TTLSeconds int      `json:"ttlSeconds,omitempty"`
}

type assaySessionClaims struct {
	TenantID   string   `json:"tid"`
	Subject    string   `json:"sub"`
	Email      string   `json:"email,omitempty"`
	Actor      string   `json:"actor"`
	Role       string   `json:"role"`
	Scopes     []string `json:"scopes,omitempty"`
	Groups     []string `json:"groups,omitempty"`
	AuthSource string   `json:"idp"`
	IssuedAt   int64    `json:"iat"`
	ExpiresAt  int64    `json:"exp"`
	TokenID    string   `json:"jti"`
}

// IdentityManager coordinates SAML 2.0, OIDC SSO, SCIM v2 directory roles, and signed Assay session JWTs.
type IdentityManager struct {
	mu           sync.RWMutex
	signingKey   []byte
	spEntityID   string
	spACSBaseURL string
	scim         *SCIMDirectory
	samlConfigs  map[string]SAMLProviderConfig
	oidcConfigs  map[string]OIDCProviderConfig
	revokedJTIs  map[string]time.Time
	nowFn        func() time.Time
}

// NewIdentityManager constructs a multi-tenant IdentityManager with fail-closed defaults.
func NewIdentityManager(signingKey []byte, scim *SCIMDirectory, nowFn func() time.Time) *IdentityManager {
	key := append([]byte(nil), signingKey...)
	if len(key) == 0 {
		var randomKey [32]byte
		_, _ = rand.Read(randomKey[:])
		key = randomKey[:]
	}
	if scim == nil {
		scim = NewSCIMDirectory(nowFn)
	}
	return &IdentityManager{
		signingKey:   key,
		spEntityID:   "urn:assay:sp",
		spACSBaseURL: "https://cloud.assay.local",
		scim:         scim,
		samlConfigs:  make(map[string]SAMLProviderConfig),
		oidcConfigs:  make(map[string]OIDCProviderConfig),
		revokedJTIs:  make(map[string]time.Time),
		nowFn:        nowFn,
	}
}

// SCIM returns the managed multi-tenant SCIM directory.
func (m *IdentityManager) SCIM() *SCIMDirectory {
	return m.scim
}

func (m *IdentityManager) now() time.Time {
	if m.nowFn != nil {
		return m.nowFn().UTC()
	}
	return time.Now().UTC()
}

// ConfigureSAML validates and stores SAML 2.0 IdP trust configuration for tenantID,
// rejecting expired or malformed X.509 IdP certificates immediately (fail closed).
func (m *IdentityManager) ConfigureSAML(cfg SAMLProviderConfig) error {
	tid := strings.TrimSpace(cfg.TenantID)
	if tid == "" {
		return &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	if strings.TrimSpace(cfg.EntityID) == "" || strings.TrimSpace(cfg.CertPEM) == "" {
		return &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "entityId and certPem are required for SAML configuration"}
	}
	if _, certErr := parseAndValidateX509CertPEM(cfg.CertPEM, m.now()); certErr != nil {
		return certErr
	}
	m.mu.Lock()
	m.samlConfigs[tid] = cfg
	m.mu.Unlock()
	if len(cfg.GroupRoleMap) > 0 {
		_ = m.scim.SetGroupRoleMap(tid, cfg.GroupRoleMap)
	}
	return nil
}

// ConfigureOIDC validates and stores OIDC IdP verification keys/claims for tenantID.
func (m *IdentityManager) ConfigureOIDC(cfg OIDCProviderConfig) error {
	tid := strings.TrimSpace(cfg.TenantID)
	if tid == "" {
		return &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	if strings.TrimSpace(cfg.Issuer) == "" || strings.TrimSpace(cfg.ClientID) == "" {
		return &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "issuer and clientId are required for OIDC configuration"}
	}
	now := m.now()
	for kid, pk := range cfg.PublicKeys {
		if strings.TrimSpace(pk.CertPEM) != "" {
			if _, err := parseAndValidateX509CertPEM(pk.CertPEM, now); err != nil {
				return fmt.Errorf("oidc key %q: %w", kid, err)
			}
		}
		if pk.ExpiresAt != nil && now.After(*pk.ExpiresAt) {
			return &CloudError{Code: ErrCodeCertExpired, HTTPStatus: http.StatusForbidden, Message: fmt.Sprintf("OIDC signing key %q is expired", kid)}
		}
	}
	m.mu.Lock()
	m.oidcConfigs[tid] = cfg
	m.mu.Unlock()
	if len(cfg.GroupRoleMap) > 0 {
		_ = m.scim.SetGroupRoleMap(tid, cfg.GroupRoleMap)
	}
	return nil
}

// ParseSAMLMetadataXML parses an IdP EntityDescriptor XML document and rejects expired X.509 certificates.
func ParseSAMLMetadataXML(xmlBytes []byte, now time.Time) (SAMLProviderConfig, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	type mdCert struct {
		Value string `xml:",chardata"`
	}
	type mdKeyInfo struct {
		X509Data struct {
			Cert mdCert `xml:"X509Certificate"`
		} `xml:"X509Data"`
	}
	type mdKeyDesc struct {
		Use      string    `xml:"use,attr"`
		KeyInfo  mdKeyInfo `xml:"KeyInfo"`
		X509Data struct {
			Cert mdCert `xml:"X509Certificate"`
		} `xml:"X509Data"`
	}
	type mdSSO struct {
		Binding  string `xml:"Binding,attr"`
		Location string `xml:"Location,attr"`
	}
	type mdIDP struct {
		Keys []mdKeyDesc `xml:"KeyDescriptor"`
		SSOs []mdSSO     `xml:"SingleSignOnService"`
	}
	type entityDesc struct {
		EntityID string `xml:"entityID,attr"`
		IDP      mdIDP  `xml:"IDPSSODescriptor"`
	}
	var ed entityDesc
	if err := xml.Unmarshal(xmlBytes, &ed); err != nil {
		return SAMLProviderConfig{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusBadRequest, Message: "invalid SAML metadata XML: " + err.Error()}
	}
	ssoURL := ""
	for _, s := range ed.IDP.SSOs {
		if strings.TrimSpace(s.Location) != "" {
			ssoURL = strings.TrimSpace(s.Location)
			break
		}
	}
	certB64 := ""
	for _, k := range ed.IDP.Keys {
		if strings.TrimSpace(k.KeyInfo.X509Data.Cert.Value) != "" {
			certB64 = strings.TrimSpace(k.KeyInfo.X509Data.Cert.Value)
			break
		}
		if strings.TrimSpace(k.X509Data.Cert.Value) != "" {
			certB64 = strings.TrimSpace(k.X509Data.Cert.Value)
			break
		}
	}
	if strings.TrimSpace(ed.EntityID) == "" || certB64 == "" {
		return SAMLProviderConfig{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusBadRequest, Message: "SAML metadata missing entityID or X509Certificate"}
	}
	certPEM := wrapCertB64AsPEM(certB64)
	if _, err := parseAndValidateX509CertPEM(certPEM, now); err != nil {
		return SAMLProviderConfig{}, err
	}
	return SAMLProviderConfig{
		EntityID: strings.TrimSpace(ed.EntityID),
		SSOURL:   ssoURL,
		CertPEM:  certPEM,
	}, nil
}

// SPMetadataXML returns SAML 2.0 Service Provider metadata XML for tenantID.
func (m *IdentityManager) SPMetadataXML(tenantID string) string {
	acs := strings.TrimRight(m.spACSBaseURL, "/") + "/api/v1/auth/saml/acs?tenantId=" + url.QueryEscape(strings.TrimSpace(tenantID))
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<EntityDescriptor xmlns="urn:oasis:names:tc:SAML:2.0:metadata" entityID="%s">
  <SPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol" AuthnRequestsSigned="false" WantAssertionsSigned="true">
    <AssertionConsumerService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST" Location="%s" index="0" isDefault="true"/>
  </SPSSODescriptor>
</EntityDescriptor>`, xmlEscapeAttr(m.spEntityID), xmlEscapeAttr(acs))
}

// BuildSAMLAuthnRequest creates an IdP redirect URL containing a Base64-encoded AuthnRequest.
func (m *IdentityManager) BuildSAMLAuthnRequest(tenantID, acsURL, relayState string) (string, string, error) {
	m.mu.RLock()
	cfg, ok := m.samlConfigs[strings.TrimSpace(tenantID)]
	m.mu.RUnlock()
	if !ok {
		return "", "", &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: "SAML provider not configured for tenant"}
	}
	reqID := "id_" + randomHex(12)
	if strings.TrimSpace(acsURL) == "" {
		acsURL = strings.TrimRight(m.spACSBaseURL, "/") + "/api/v1/auth/saml/acs"
	}
	authn := fmt.Sprintf(`<samlp:AuthnRequest xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" ID="%s" Version="2.0" IssueInstant="%s" AssertionConsumerServiceURL="%s"><saml:Issuer xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion">%s</saml:Issuer></samlp:AuthnRequest>`,
		reqID, m.now().Format(time.RFC3339), xmlEscapeAttr(acsURL), xmlEscapeAttr(m.spEntityID))
	u, err := url.Parse(cfg.SSOURL)
	if err != nil {
		return "", "", &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "invalid SAML ssoUrl"}
	}
	q := u.Query()
	q.Set("SAMLRequest", base64.StdEncoding.EncodeToString([]byte(authn)))
	if relayState != "" {
		q.Set("RelayState", relayState)
	}
	u.RawQuery = q.Encode()
	return u.String(), reqID, nil
}

type samlResponseXML struct {
	Issuer    string `xml:"Issuer"`
	Assertion struct {
		ID        string `xml:"ID,attr"`
		Issuer    string `xml:"Issuer"`
		Signature struct {
			SignedInfo struct {
				SignatureMethod struct {
					Algorithm string `xml:"Algorithm,attr"`
				} `xml:"SignatureMethod"`
			} `xml:"SignedInfo"`
			SignatureValue string `xml:"SignatureValue"`
		} `xml:"Signature"`
		Subject struct {
			NameID string `xml:"NameID"`
		} `xml:"Subject"`
		Conditions struct {
			NotBefore           string `xml:"NotBefore,attr"`
			NotOnOrAfter        string `xml:"NotOnOrAfter,attr"`
			AudienceRestriction struct {
				Audience string `xml:"Audience"`
			} `xml:"AudienceRestriction"`
		} `xml:"Conditions"`
		AttributeStatement struct {
			Attributes []struct {
				Name   string   `xml:"Name,attr"`
				Values []string `xml:"AttributeValue"`
			} `xml:"Attribute"`
		} `xml:"AttributeStatement"`
	} `xml:"Assertion"`
}

// VerifySAMLResponse verifies a Base64-encoded SAML 2.0 XML Response, checks cert expiry,
// assertion signature, audience/time conditions, SCIM user active state, and group->RBAC role mapping.
func (m *IdentityManager) VerifySAMLResponse(tenantID, samlResponseB64 string, now time.Time) (SSOAuthResult, error) {
	if now.IsZero() {
		now = m.now()
	}
	tid := strings.TrimSpace(tenantID)
	m.mu.RLock()
	cfg, ok := m.samlConfigs[tid]
	m.mu.RUnlock()
	if !ok {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: "SAML provider not configured for tenant"}
	}

	// Fail closed immediately on expired or invalid IdP X.509 certificate.
	cert, certErr := parseAndValidateX509CertPEM(cfg.CertPEM, now)
	if certErr != nil {
		return SSOAuthResult{}, certErr
	}

	xmlBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(samlResponseB64))
	if err != nil {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: "invalid base64 SAMLResponse"}
	}
	var resp samlResponseXML
	if err := xml.Unmarshal(xmlBytes, &resp); err != nil {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: "invalid SAML XML: " + err.Error()}
	}
	ass := resp.Assertion
	if strings.TrimSpace(ass.ID) == "" || strings.TrimSpace(ass.Subject.NameID) == "" {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: "SAML assertion missing ID or Subject NameID"}
	}

	issuer := strings.TrimSpace(ass.Issuer)
	if issuer == "" {
		issuer = strings.TrimSpace(resp.Issuer)
	}
	if issuer != strings.TrimSpace(cfg.EntityID) {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: fmt.Sprintf("SAML issuer %q does not match expected IdP entityID %q", issuer, cfg.EntityID)}
	}
	expectedAud := strings.TrimSpace(cfg.Audience)
	if expectedAud == "" {
		expectedAud = m.spEntityID
	}
	if aud := strings.TrimSpace(ass.Conditions.AudienceRestriction.Audience); aud != "" && aud != expectedAud {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: fmt.Sprintf("SAML audience %q mismatch", aud)}
	}

	skew := time.Duration(cfg.ClockSkewSec) * time.Second
	if cfg.ClockSkewSec <= 0 {
		skew = DefaultSSOClockSkew
	}
	notBefore, nbErr := time.Parse(time.RFC3339, strings.TrimSpace(ass.Conditions.NotBefore))
	notOnOrAfter, noaErr := time.Parse(time.RFC3339, strings.TrimSpace(ass.Conditions.NotOnOrAfter))
	if nbErr != nil || noaErr != nil {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: "SAML Conditions NotBefore/NotOnOrAfter timestamps required"}
	}
	if now.Add(skew).Before(notBefore) || !now.Add(-skew).Before(notOnOrAfter) {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeAssertionExpired, HTTPStatus: http.StatusUnauthorized, Message: "SAML assertion expired or not yet valid"}
	}

	groupAttr := strings.TrimSpace(cfg.GroupAttribute)
	if groupAttr == "" {
		groupAttr = "groups"
	}
	var groups []string
	email := ""
	for _, attr := range ass.AttributeStatement.Attributes {
		switch {
		case strings.EqualFold(attr.Name, groupAttr) || strings.EqualFold(attr.Name, "groups") || strings.EqualFold(attr.Name, "roles"):
			for _, v := range attr.Values {
				if tr := strings.TrimSpace(v); tr != "" {
					groups = append(groups, tr)
				}
			}
		case strings.EqualFold(attr.Name, "email") || strings.EqualFold(attr.Name, "mail"):
			if len(attr.Values) > 0 {
				email = strings.TrimSpace(attr.Values[0])
			}
		}
	}
	if email == "" && strings.Contains(ass.Subject.NameID, "@") {
		email = strings.TrimSpace(ass.Subject.NameID)
	}

	canonicalPayload := samlCanonicalSigningPayload(
		ass.ID,
		issuer,
		strings.TrimSpace(ass.Subject.NameID),
		strings.TrimSpace(ass.Conditions.AudienceRestriction.Audience),
		strings.TrimSpace(ass.Conditions.NotBefore),
		strings.TrimSpace(ass.Conditions.NotOnOrAfter),
		groups,
	)
	sigBytes, sigErr := base64.StdEncoding.DecodeString(strings.TrimSpace(ass.Signature.SignatureValue))
	if sigErr != nil || len(sigBytes) == 0 {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: "missing or malformed SAML SignatureValue"}
	}
	if !verifyPublicKeySignatureSHA256(cert.PublicKey, canonicalPayload, sigBytes) {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: "SAML assertion signature verification failed"}
	}

	return m.finalizeSSOLogin(tid, strings.TrimSpace(ass.Subject.NameID), email, groups, cfg.GroupRoleMap, "saml", ass.ID, now)
}

// VerifyOIDCIDToken verifies an OIDC ID Token JWT (RS256/ES256/HS256), validates key/cert expiry,
// issuer, audience, timestamps, SCIM user active state, and group->RBAC role mapping.
func (m *IdentityManager) VerifyOIDCIDToken(tenantID, rawJWT string, now time.Time) (SSOAuthResult, error) {
	if now.IsZero() {
		now = m.now()
	}
	tid := strings.TrimSpace(tenantID)
	m.mu.RLock()
	cfg, ok := m.oidcConfigs[tid]
	m.mu.RUnlock()
	if !ok {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: "OIDC provider not configured for tenant"}
	}

	headerBytes, claimsBytes, sigBytes, signingInput, err := splitVerifyJWTParts(rawJWT)
	if err != nil {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: err.Error()}
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(headerBytes, &hdr); err != nil {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: "invalid OIDC JWT header"}
	}

	switch strings.ToUpper(strings.TrimSpace(hdr.Alg)) {
	case "RS256", "ES256":
		pk, found := cfg.PublicKeys[hdr.Kid]
		if !found && len(cfg.PublicKeys) == 1 && hdr.Kid == "" {
			for _, only := range cfg.PublicKeys {
				pk = only
				found = true
				break
			}
		}
		if !found {
			return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: fmt.Sprintf("unknown OIDC signing kid %q", hdr.Kid)}
		}
		if pk.ExpiresAt != nil && now.After(*pk.ExpiresAt) {
			return SSOAuthResult{}, &CloudError{Code: ErrCodeCertExpired, HTTPStatus: http.StatusForbidden, Message: fmt.Sprintf("OIDC key %q certificate expired", hdr.Kid)}
		}
		var pub crypto.PublicKey
		if strings.TrimSpace(pk.CertPEM) != "" {
			cert, cErr := parseAndValidateX509CertPEM(pk.CertPEM, now)
			if cErr != nil {
				return SSOAuthResult{}, cErr
			}
			pub = cert.PublicKey
		} else {
			p, pErr := parsePublicKeyPEM(pk.PublicKeyPEM)
			if pErr != nil {
				return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: pErr.Error()}
			}
			pub = p
		}
		if !verifyPublicKeySignatureSHA256(pub, []byte(signingInput), sigBytes) {
			return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: "OIDC ID token signature invalid"}
		}
	case "HS256":
		if strings.TrimSpace(cfg.HS256Secret) == "" {
			return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: "HS256 secret not configured for OIDC provider"}
		}
		if !verifyHMACSHA256([]byte(cfg.HS256Secret), []byte(signingInput), sigBytes) {
			return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: "OIDC HS256 signature invalid"}
		}
	default:
		return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: fmt.Sprintf("unsupported OIDC JWT alg %q", hdr.Alg)}
	}

	var claims map[string]any
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: "invalid OIDC JWT claims"}
	}
	iss, _ := claims["iss"].(string)
	if strings.TrimSpace(iss) != strings.TrimSpace(cfg.Issuer) {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: "OIDC issuer mismatch"}
	}
	expectedAud := strings.TrimSpace(cfg.Audience)
	if expectedAud == "" {
		expectedAud = strings.TrimSpace(cfg.ClientID)
	}
	if !audienceClaimMatches(claims["aud"], expectedAud) {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: "OIDC audience mismatch"}
	}

	skew := time.Duration(cfg.ClockSkewSec) * time.Second
	if cfg.ClockSkewSec <= 0 {
		skew = DefaultSSOClockSkew
	}
	expSec, hasExp := numericClaim(claims["exp"])
	if !hasExp || now.Add(-skew).Unix() >= expSec {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeAssertionExpired, HTTPStatus: http.StatusUnauthorized, Message: "OIDC ID token expired"}
	}
	if nbfSec, hasNbf := numericClaim(claims["nbf"]); hasNbf && now.Add(skew).Unix() < nbfSec {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeAssertionExpired, HTTPStatus: http.StatusUnauthorized, Message: "OIDC ID token not yet valid"}
	}

	sub, _ := claims["sub"].(string)
	email, _ := claims["email"].(string)
	if strings.TrimSpace(sub) == "" {
		sub = email
	}
	if strings.TrimSpace(sub) == "" {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: "OIDC ID token missing sub/email"}
	}

	groupsClaim := strings.TrimSpace(cfg.GroupsClaim)
	if groupsClaim == "" {
		groupsClaim = "groups"
	}
	var groups []string
	if rawG, okG := claims[groupsClaim]; okG {
		groups = extractStringSlice(rawG)
	}
	jti, _ := claims["jti"].(string)
	return m.finalizeSSOLogin(tid, strings.TrimSpace(sub), strings.TrimSpace(email), groups, cfg.GroupRoleMap, "oidc", jti, now)
}

func (m *IdentityManager) finalizeSSOLogin(
	tenantID, subject, email string,
	idpGroups []string,
	groupRoleMap map[string]string,
	provider, assertionID string,
	now time.Time,
) (SSOAuthResult, error) {
	scimUser, hasSCIM := m.scim.ResolveSubject(tenantID, subject)
	if !hasSCIM && email != "" && email != subject {
		scimUser, hasSCIM = m.scim.ResolveSubject(tenantID, email)
	}
	if hasSCIM && !scimUser.Active {
		return SSOAuthResult{}, &CloudError{
			Code:       ErrCodeRoleDenied,
			HTTPStatus: http.StatusForbidden,
			Message:    fmt.Sprintf("user %q is deprovisioned in SCIM directory", subject),
		}
	}

	resolvedRole := ""
	mergedGroups := append([]string(nil), idpGroups...)
	if hasSCIM {
		if scimUser.Role != "" {
			resolvedRole = HighestRole(resolvedRole, scimUser.Role)
		}
		for _, g := range scimUser.Groups {
			if g.Display != "" {
				mergedGroups = append(mergedGroups, g.Display)
			}
		}
	}
	for _, g := range mergedGroups {
		for pattern, role := range groupRoleMap {
			if strings.EqualFold(strings.TrimSpace(pattern), strings.TrimSpace(g)) {
				resolvedRole = HighestRole(resolvedRole, role)
			}
		}
	}
	normRole, okRole := NormalizeRole(resolvedRole)
	if !okRole {
		return SSOAuthResult{}, &CloudError{
			Code:       ErrCodeRoleDenied,
			HTTPStatus: http.StatusForbidden,
			Message:    fmt.Sprintf("no RBAC role mapped for subject %q groups %v (fail-closed)", subject, mergedGroups),
		}
	}

	scopes := DefaultScopesForRole(normRole)
	actor := firstNonEmpty(email, subject)
	userID := subject
	if hasSCIM {
		userID = scimUser.ID
		if scimUser.Email != "" {
			email = scimUser.Email
		}
		actor = firstNonEmpty(scimUser.UserName, scimUser.Email, subject)
	}

	exp := now.Add(DefaultSSOSessionTTL)
	claims := assaySessionClaims{
		TenantID:   tenantID,
		Subject:    subject,
		Email:      email,
		Actor:      actor,
		Role:       normRole,
		Scopes:     scopes,
		Groups:     dedupeStrings(mergedGroups),
		AuthSource: provider,
		IssuedAt:   now.Unix(),
		ExpiresAt:  exp.Unix(),
		TokenID:    "jti_" + randomHex(10),
	}
	tok, err := signHS256JWT(m.signingKey, claims)
	if err != nil {
		return SSOAuthResult{}, err
	}
	return SSOAuthResult{
		Token:       tok,
		ExpiresAt:   exp,
		Provider:    provider,
		AssertionID: assertionID,
		Identity: TenantIdentity{
			TenantID:   tenantID,
			Role:       normRole,
			Actor:      actor,
			UserID:     userID,
			Email:      email,
			AuthSource: provider,
			Groups:     claims.Groups,
			Scopes:     scopes,
		},
	}, nil
}

// IssueScopedToken mints a signed JWT for CLI automation or service accounts with explicit RBAC role & scopes.
func (m *IdentityManager) IssueScopedToken(tenantID string, req ScopedTokenRequest) (SSOAuthResult, error) {
	if strings.TrimSpace(tenantID) == "" {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	normRole, ok := NormalizeRole(req.Role)
	if !ok {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeRoleDenied, HTTPStatus: http.StatusBadRequest, Message: fmt.Sprintf("invalid RBAC role %q", req.Role)}
	}
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		return SSOAuthResult{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "actor is required"}
	}
	scopes := append([]string(nil), req.Scopes...)
	if len(scopes) == 0 {
		scopes = DefaultScopesForRole(normRole)
	}
	now := m.now()
	ttl := time.Duration(req.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = DefaultSSOSessionTTL
	}
	exp := now.Add(ttl)
	sub := firstNonEmpty(req.UserID, req.Email, actor)
	claims := assaySessionClaims{
		TenantID:   tenantID,
		Subject:    sub,
		Email:      strings.TrimSpace(req.Email),
		Actor:      actor,
		Role:       normRole,
		Scopes:     scopes,
		AuthSource: "cli_token",
		IssuedAt:   now.Unix(),
		ExpiresAt:  exp.Unix(),
		TokenID:    "jti_" + randomHex(10),
	}
	tok, err := signHS256JWT(m.signingKey, claims)
	if err != nil {
		return SSOAuthResult{}, err
	}
	return SSOAuthResult{
		Token:     tok,
		ExpiresAt: exp,
		Provider:  "cli_token",
		Identity: TenantIdentity{
			TenantID:   tenantID,
			Role:       normRole,
			Actor:      actor,
			UserID:     sub,
			Email:      claims.Email,
			AuthSource: "cli_token",
			Scopes:     scopes,
		},
	}, nil
}

// VerifySessionToken verifies a Bearer Assay JWT, checks expiry, and enforces live SCIM active status.
func (m *IdentityManager) VerifySessionToken(rawToken string, now time.Time) (TenantIdentity, error) {
	if now.IsZero() {
		now = m.now()
	}
	_, claimsBytes, sigBytes, signingInput, err := splitVerifyJWTParts(rawToken)
	if err != nil {
		return TenantIdentity{}, &CloudError{Code: ErrCodeUnauthorized, HTTPStatus: http.StatusUnauthorized, Message: err.Error()}
	}
	if !verifyHMACSHA256(m.signingKey, []byte(signingInput), sigBytes) {
		return TenantIdentity{}, &CloudError{Code: ErrCodeUnauthorized, HTTPStatus: http.StatusUnauthorized, Message: "invalid session JWT signature"}
	}
	var claims assaySessionClaims
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		return TenantIdentity{}, &CloudError{Code: ErrCodeUnauthorized, HTTPStatus: http.StatusUnauthorized, Message: "invalid session JWT claims"}
	}
	if now.Unix() >= claims.ExpiresAt {
		return TenantIdentity{}, &CloudError{Code: ErrCodeAssertionExpired, HTTPStatus: http.StatusUnauthorized, Message: "session JWT expired"}
	}
	m.mu.RLock()
	_, revoked := m.revokedJTIs[claims.TokenID]
	m.mu.RUnlock()
	if revoked {
		return TenantIdentity{}, &CloudError{Code: ErrCodeRoleDenied, HTTPStatus: http.StatusForbidden, Message: "session token revoked"}
	}

	role := claims.Role
	groups := claims.Groups
	userID := claims.Subject
	if scimUser, found := m.scim.ResolveSubject(claims.TenantID, claims.Subject); found {
		if !scimUser.Active {
			return TenantIdentity{}, &CloudError{
				Code:       ErrCodeRoleDenied,
				HTTPStatus: http.StatusForbidden,
				Message:    fmt.Sprintf("user %q has been deprovisioned via SCIM", claims.Subject),
			}
		}
		userID = scimUser.ID
		if scimUser.Role != "" {
			role = scimUser.Role
		}
		if len(scimUser.Groups) > 0 {
			groups = nil
			for _, g := range scimUser.Groups {
				groups = append(groups, g.Display)
			}
		}
	}
	normRole, ok := NormalizeRole(role)
	if !ok {
		return TenantIdentity{}, &CloudError{Code: ErrCodeRoleDenied, HTTPStatus: http.StatusForbidden, Message: "session JWT holds unrecognized RBAC role"}
	}
	scopes := claims.Scopes
	if claims.AuthSource == "saml" || claims.AuthSource == "oidc" {
		scopes = DefaultScopesForRole(normRole)
	}
	return TenantIdentity{
		TenantID:   claims.TenantID,
		Role:       normRole,
		Actor:      claims.Actor,
		UserID:     userID,
		Email:      claims.Email,
		AuthSource: claims.AuthSource,
		Groups:     groups,
		Scopes:     scopes,
	}, nil
}

// BuildOIDCAuthorizeURL constructs a tenant OIDC authorization URL.
func (m *IdentityManager) BuildOIDCAuthorizeURL(tenantID, redirectURI, state, nonce string) (string, error) {
	m.mu.RLock()
	cfg, ok := m.oidcConfigs[strings.TrimSpace(tenantID)]
	m.mu.RUnlock()
	if !ok {
		return "", &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: "OIDC provider not configured for tenant"}
	}
	authURL := strings.TrimSpace(cfg.AuthURL)
	if authURL == "" {
		authURL = strings.TrimRight(cfg.Issuer, "/") + "/oauth2/v1/authorize"
	}
	u, err := url.Parse(authURL)
	if err != nil {
		return "", &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "invalid OIDC authUrl"}
	}
	q := u.Query()
	q.Set("client_id", cfg.ClientID)
	q.Set("response_type", "id_token")
	q.Set("scope", "openid profile email groups")
	if redirectURI != "" {
		q.Set("redirect_uri", redirectURI)
	}
	if state != "" {
		q.Set("state", state)
	}
	if nonce != "" {
		q.Set("nonce", nonce)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// SignTestSAMLResponse constructs and cryptographically signs a SAML 2.0 XML Response for deterministic tests.
func SignTestSAMLResponse(
	privKey *rsa.PrivateKey,
	issuer, audience, nameID, email string,
	groups []string,
	notBefore, notOnOrAfter time.Time,
) (string, error) {
	assertionID := "ass_" + randomHex(8)
	nb := notBefore.UTC().Format(time.RFC3339)
	noa := notOnOrAfter.UTC().Format(time.RFC3339)
	canonical := samlCanonicalSigningPayload(assertionID, issuer, nameID, audience, nb, noa, groups)
	digest := sha256.Sum256(canonical)
	sig, err := rsa.SignPKCS1v15(rand.Reader, privKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	var attrValues strings.Builder
	for _, g := range groups {
		attrValues.WriteString("<saml:AttributeValue>")
		attrValues.WriteString(xmlEscapeAttr(g))
		attrValues.WriteString("</saml:AttributeValue>")
	}
	emailAttr := ""
	if email != "" {
		emailAttr = fmt.Sprintf(`<saml:Attribute Name="email"><saml:AttributeValue>%s</saml:AttributeValue></saml:Attribute>`, xmlEscapeAttr(email))
	}
	xmlDoc := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<samlp:Response xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="resp_%s" Version="2.0" IssueInstant="%s">
  <saml:Issuer>%s</saml:Issuer>
  <saml:Assertion ID="%s" Version="2.0" IssueInstant="%s">
    <saml:Issuer>%s</saml:Issuer>
    <ds:Signature xmlns:ds="http://www.w3.org/2000/09/xmldsig#">
      <ds:SignedInfo>
        <ds:SignatureMethod Algorithm="http://www.w3.org/2001/04/xmldsig-more#rsa-sha256"/>
      </ds:SignedInfo>
      <ds:SignatureValue>%s</ds:SignatureValue>
    </ds:Signature>
    <saml:Subject>
      <saml:NameID>%s</saml:NameID>
    </saml:Subject>
    <saml:Conditions NotBefore="%s" NotOnOrAfter="%s">
      <saml:AudienceRestriction>
        <saml:Audience>%s</saml:Audience>
      </saml:AudienceRestriction>
    </saml:Conditions>
    <saml:AttributeStatement>
      <saml:Attribute Name="groups">%s</saml:Attribute>
      %s
    </saml:AttributeStatement>
  </saml:Assertion>
</samlp:Response>`,
		randomHex(6), nb, xmlEscapeAttr(issuer),
		assertionID, nb, xmlEscapeAttr(issuer),
		base64.StdEncoding.EncodeToString(sig),
		xmlEscapeAttr(nameID),
		nb, noa, xmlEscapeAttr(audience),
		attrValues.String(), emailAttr,
	)
	return base64.StdEncoding.EncodeToString([]byte(xmlDoc)), nil
}

// SignTestRS256JWT signs an arbitrary JWT claims map with RSA-SHA256 for deterministic OIDC tests.
func SignTestRS256JWT(privKey *rsa.PrivateKey, kid string, claims map[string]any) (string, error) {
	hdrJSON, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": kid})
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(hdrJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, privKey, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func samlCanonicalSigningPayload(assertionID, issuer, nameID, audience, notBefore, notOnOrAfter string, groups []string) []byte {
	sorted := append([]string(nil), groups...)
	sort.Strings(sorted)
	joined := strings.Join([]string{
		assertionID, issuer, nameID, audience, notBefore, notOnOrAfter, strings.Join(sorted, ","),
	}, "|")
	return []byte(joined)
}

func parseAndValidateX509CertPEM(certPEM string, now time.Time) (*x509.Certificate, error) {
	block, _ := pem.Decode([]byte(strings.TrimSpace(certPEM)))
	if block == nil {
		return nil, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: "invalid X.509 PEM certificate"}
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, &CloudError{Code: ErrCodeSSOInvalid, HTTPStatus: http.StatusUnauthorized, Message: "parse X.509 certificate failed: " + err.Error()}
	}
	if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		return nil, &CloudError{
			Code:       ErrCodeCertExpired,
			HTTPStatus: http.StatusForbidden,
			Message:    fmt.Sprintf("IdP X.509 certificate %q expired or not valid at %s (window %s..%s)", cert.Subject.CommonName, now.Format(time.RFC3339), cert.NotBefore.Format(time.RFC3339), cert.NotAfter.Format(time.RFC3339)),
		}
	}
	return cert, nil
}

func parsePublicKeyPEM(pemStr string) (crypto.PublicKey, error) {
	block, _ := pem.Decode([]byte(strings.TrimSpace(pemStr)))
	if block == nil {
		return nil, fmt.Errorf("invalid public key PEM")
	}
	if pub, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		return pub, nil
	}
	if rsaPub, err := x509.ParsePKCS1PublicKey(block.Bytes); err == nil {
		return rsaPub, nil
	}
	return nil, fmt.Errorf("unsupported public key PEM format")
}

func verifyPublicKeySignatureSHA256(pub crypto.PublicKey, payload, sig []byte) bool {
	sum := sha256.Sum256(payload)
	switch k := pub.(type) {
	case *rsa.PublicKey:
		return rsa.VerifyPKCS1v15(k, crypto.SHA256, sum[:], sig) == nil
	case *ecdsa.PublicKey:
		return ecdsa.VerifyASN1(k, sum[:], sig)
	default:
		return false
	}
}

func verifyHMACSHA256(key, payload, sig []byte) bool {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(payload)
	expected := mac.Sum(nil)
	return subtle.ConstantTimeCompare(expected, sig) == 1
}

func signHS256JWT(key []byte, claims any) (string, error) {
	hdrJSON, _ := json.Marshal(map[string]any{"alg": "HS256", "typ": "JWT"})
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(hdrJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(signingInput))
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func splitVerifyJWTParts(raw string) ([]byte, []byte, []byte, string, error) {
	parts := strings.Split(strings.TrimSpace(raw), ".")
	if len(parts) != 3 {
		return nil, nil, nil, "", fmt.Errorf("malformed JWT (expected 3 segments)")
	}
	hdr, err1 := base64.RawURLEncoding.DecodeString(parts[0])
	claims, err2 := base64.RawURLEncoding.DecodeString(parts[1])
	sig, err3 := base64.RawURLEncoding.DecodeString(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return nil, nil, nil, "", fmt.Errorf("invalid base64url JWT encoding")
	}
	return hdr, claims, sig, parts[0] + "." + parts[1], nil
}

func audienceClaimMatches(rawAud any, expected string) bool {
	if expected == "" {
		return true
	}
	switch v := rawAud.(type) {
	case string:
		return strings.TrimSpace(v) == expected
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) == expected {
				return true
			}
		}
	}
	return false
}

func numericClaim(raw any) (int64, bool) {
	switch v := raw.(type) {
	case float64:
		return int64(v), true
	case int64:
		return v, true
	case json.Number:
		n, err := v.Int64()
		return n, err == nil
	default:
		return 0, false
	}
}

func extractStringSlice(raw any) []string {
	switch v := raw.(type) {
	case []string:
		return append([]string(nil), v...)
	case []any:
		out := make([]string, 0, len(v))
		for _, it := range v {
			if s, ok := it.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	case string:
		if strings.TrimSpace(v) != "" {
			return []string{strings.TrimSpace(v)}
		}
	}
	return nil
}

func wrapCertB64AsPEM(certB64 string) string {
	clean := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\n' || r == '\r' || r == '\t' {
			return -1
		}
		return r
	}, certB64)
	var b strings.Builder
	b.WriteString("-----BEGIN CERTIFICATE-----\n")
	for i := 0; i < len(clean); i += 64 {
		end := i + 64
		if end > len(clean) {
			end = len(clean)
		}
		b.WriteString(clean[i:end])
		b.WriteByte('\n')
	}
	b.WriteString("-----END CERTIFICATE-----\n")
	return b.String()
}

func xmlEscapeAttr(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&apos;",
	)
	return r.Replace(s)
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		t := strings.TrimSpace(s)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
