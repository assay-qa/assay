// Package studio implements the ADR-011 authenticated loopback Authoring Studio gateway,
// 1:1 pacing: ack WebSocket proxy, out-of-band snapshot tap, and local REST API (TSD-MOD-01).
package studio

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookieName = "assay_studio_session"
	sessionTTL        = 24 * time.Hour
	wsTicketTTL       = 30 * time.Second

	// Error codes emitted on ADR-011 security & RBAC rejections.
	ErrCodeHostMismatch   = "ASY-STUDIO-HOST"
	ErrCodeOriginMismatch = "ASY-STUDIO-ORIGIN"
	ErrCodeUnauthorized   = "ASY-STUDIO-AUTH"
	ErrCodeTicketInvalid  = "ASY-STUDIO-TICKET"
)

type wsTicket struct {
	sessionID string
	expiresAt time.Time
}

type authStore struct {
	mu          sync.Mutex
	launchToken string
	sessions    map[string]time.Time
	tickets     map[string]wsTicket
}

func newAuthStore() (*authStore, error) {
	tok, err := generateToken256()
	if err != nil {
		return nil, err
	}
	return &authStore{
		launchToken: tok,
		sessions:    make(map[string]time.Time),
		tickets:     make(map[string]wsTicket),
	}, nil
}

func generateToken256() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func (a *authStore) LaunchToken() string {
	return a.launchToken
}

func (a *authStore) VerifyLaunchToken(candidate string) bool {
	if candidate == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(a.launchToken)) == 1
}

func (a *authStore) CreateSession() (string, error) {
	sid, err := generateToken256()
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pruneLocked(time.Now())
	a.sessions[sid] = time.Now().Add(sessionTTL)
	return sid, nil
}

func (a *authStore) ValidateSession(r *http.Request) (string, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return "", false
	}
	sid := strings.TrimSpace(c.Value)
	a.mu.Lock()
	defer a.mu.Unlock()
	exp, ok := a.sessions[sid]
	if !ok || time.Now().After(exp) {
		delete(a.sessions, sid)
		return "", false
	}
	return sid, true
}

func (a *authStore) IssueWSTicket(sessionID string) (string, error) {
	ticket, err := generateToken256()
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	a.pruneLocked(now)
	a.tickets[ticket] = wsTicket{
		sessionID: sessionID,
		expiresAt: now.Add(wsTicketTTL),
	}
	return ticket, nil
}

// ConsumeWSTicket atomically verifies and invalidates ticket on first use (single-use ADR-011 ticket).
func (a *authStore) ConsumeWSTicket(ticket, sessionID string) bool {
	ticket = strings.TrimSpace(ticket)
	if ticket == "" || sessionID == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	entry, ok := a.tickets[ticket]
	delete(a.tickets, ticket) // Always delete immediately so replay never succeeds.
	if !ok {
		return false
	}
	if time.Now().After(entry.expiresAt) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(entry.sessionID), []byte(sessionID)) == 1
}

func (a *authStore) pruneLocked(now time.Time) {
	for k, exp := range a.sessions {
		if now.After(exp) {
			delete(a.sessions, k)
		}
	}
	for k, t := range a.tickets {
		if now.After(t.expiresAt) {
			delete(a.tickets, k)
		}
	}
}

func setSessionCookie(w http.ResponseWriter, sessionID string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sessionID,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(sessionTTL.Seconds()),
	})
}

func validateHost(r *http.Request, expectedHost string) bool {
	return expectedHost != "" && r.Host == expectedHost
}

func validateOrigin(r *http.Request, expectedOrigin string, requirePresent bool) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return !requirePresent
	}
	return origin == expectedOrigin
}

func writeJSONError(w http.ResponseWriter, status int, code, msg string) {
	writeJSONResponse(w, status, map[string]any{
		"errorCode": code,
		"error":     msg,
	})
}

func writeJSONResponse(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(payload)
}
