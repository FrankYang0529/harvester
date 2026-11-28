package authcompat

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"github.com/rancher/wrangler/v3/pkg/schemas/validation"

	"github.com/harvester/harvester/pkg/auth"
)

const (
	localProviderType = "localProvider"
	csrfCookie        = "CSRF"

	// The defaults of Rancher's settings of the same names.
	sessionTTLSetting        = "auth-user-session-ttl-minutes"
	defaultSessionTTLMinutes = 960
)

// authProviders lists the local provider only.
func (h *Handler) authProviders(rw http.ResponseWriter, _ *http.Request) {
	writeJSON(rw, http.StatusOK, map[string]any{
		"data": []map[string]any{{
			"id":                 "local",
			"type":               localProviderType,
			"logoutAllSupported": false,
			"logoutAllEnabled":   false,
			"logoutAllForced":    false,
		}},
	})
}

type loginRequest struct {
	Type         string `json:"type"`
	Username     string `json:"username"`
	Password     string `json:"password"`
	Description  string `json:"description"`
	ResponseType string `json:"responseType"`
	// TTL is in milliseconds. It can shorten the session, never lengthen it.
	TTL int64 `json:"ttl"`
}

// login is the UI's login. The body names the provider, and only the local one is supported.
func (h *Handler) login(rw http.ResponseWriter, req *http.Request) {
	var in loginRequest
	if !decode(rw, req, &in) {
		return
	}
	if in.Type != localProviderType {
		auth.WriteError(rw, validation.InvalidBodyContent, "only the local provider is supported")
		return
	}
	h.startSession(rw, req, in)
}

// v3Login is Rancher's v3 login action, which scripts and the documented API use. The path
// names the provider, so the body needs no type.
func (h *Handler) v3Login(rw http.ResponseWriter, req *http.Request) {
	if !hasAction(rw, req, "login") {
		return
	}
	var in loginRequest
	if !decode(rw, req, &in) {
		return
	}
	h.startSession(rw, req, in)
}

// startSession issues a session. For responseType cookie it sets the R_SESS cookie and answers
// 200 with no body, which is what the UI's first-login attempt checks for. Otherwise it returns
// the token, as Rancher does for API clients.
func (h *Handler) startSession(rw http.ResponseWriter, req *http.Request, in loginRequest) {
	bearer, token, err := h.auth.Login(in.Username, in.Password, auth.KindSession, in.Description, h.sessionTTL(in.TTL))
	if errors.Is(err, auth.ErrInvalidCredentials) {
		auth.WriteError(rw, validation.Unauthorized, "authentication failed")
		return
	}
	if err != nil {
		writeServerError(rw, err)
		return
	}

	if in.ResponseType == "cookie" {
		setSessionCookie(rw, req, bearer)
		rw.WriteHeader(http.StatusOK)
		return
	}
	writeJSON(rw, http.StatusCreated, map[string]any{
		"token":     bearer,
		"expiresAt": formatTime(token.ExpiresAt),
		"id":        token.Name,
		"baseType":  "token",
		"type":      "token",
	})
}

// sessionTTL is the session TTL setting, or requestedMillis when that is shorter. Zero means
// the session never expires.
func (h *Handler) sessionTTL(requestedMillis int64) time.Duration {
	ttl := time.Duration(h.settingInt(sessionTTLSetting, defaultSessionTTLMinutes)) * time.Minute
	if requestedMillis <= 0 || (ttl > 0 && requestedMillis >= ttl.Milliseconds()) {
		return ttl
	}
	return time.Duration(requestedMillis) * time.Millisecond
}

// setSessionCookie sets R_SESS as Rancher does, and a CSRF cookie when the browser has none,
// so the session can make the CSRF-checked requests that follow.
func setSessionCookie(rw http.ResponseWriter, req *http.Request, bearer string) {
	http.SetCookie(rw, &http.Cookie{
		Name:     auth.SessionCookie,
		Value:    bearer,
		Path:     "/",
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	if c, err := req.Cookie(csrfCookie); err == nil && c.Value != "" {
		return
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return
	}
	http.SetCookie(rw, &http.Cookie{Name: csrfCookie, Value: hex.EncodeToString(b), Path: "/", Secure: true})
}

// logout revokes the token of the request and clears the session cookie.
func (h *Handler) logout(rw http.ResponseWriter, req *http.Request) {
	if token, ok := auth.TokenFrom(req.Context()); ok {
		if err := h.auth.Revoke(token.Name); err != nil {
			writeServerError(rw, err)
			return
		}
	}
	http.SetCookie(rw, &http.Cookie{
		Name:     auth.SessionCookie,
		Path:     "/",
		MaxAge:   -1,
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(rw, http.StatusOK, map[string]any{})
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
