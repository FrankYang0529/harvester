package authcompat

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/gorilla/mux"
	"github.com/rancher/wrangler/v3/pkg/schemas/validation"

	"github.com/harvester/harvester/pkg/auth"
	"github.com/harvester/harvester/pkg/util"
)

const (
	adminPrincipalID = "local://" + auth.AdminUserID

	passwordMinLengthSetting = "password-min-length"
	defaultPasswordMinLength = 12
)

// selfUser tells the UI which user it is logged in as.
func (h *Handler) selfUser(rw http.ResponseWriter, req *http.Request) {
	u, ok := util.AuthenticatedUser(req.Context())
	if !ok {
		auth.WriteError(rw, validation.Unauthorized, "must authenticate")
		return
	}
	writeJSON(rw, http.StatusCreated, map[string]any{
		"id":         "",
		"type":       "ext.cattle.io.selfuser",
		"apiVersion": "ext.cattle.io/v1",
		"kind":       "SelfUser",
		"metadata":   map[string]any{},
		"status":     map[string]any{"userID": u.GetName()},
	})
}

// user answers for admin from the credential, which holds mustChangePassword. Any other name
// goes to steve.
func (h *Handler) user(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		if mux.Vars(req)["nameorns"] != auth.AdminUserID {
			next.ServeHTTP(rw, req)
			return
		}
		c, err := h.auth.Credential()
		if err != nil {
			writeServerError(rw, err)
			return
		}
		writeJSON(rw, http.StatusOK, map[string]any{
			"id":                 auth.AdminUserID,
			"type":               "management.cattle.io.user",
			"apiVersion":         "management.cattle.io/v3",
			"kind":               "User",
			"metadata":           map[string]any{"name": auth.AdminUserID, "uid": string(c.UID)},
			"username":           auth.AdminUsername,
			"displayName":        auth.AdminDisplayName,
			"enabled":            true,
			"mustChangePassword": c.MustChangePassword,
			"principalIds":       []string{adminPrincipalID},
			"links":              map[string]any{"self": "/v1/management.cattle.io.users/" + auth.AdminUserID},
		})
	})
}

type passwordChangeRequest struct {
	Spec struct {
		CurrentPassword string `json:"currentPassword"`
		NewPassword     string `json:"newPassword"`
		UserID          string `json:"userID"`
	} `json:"spec"`
}

// changePassword is the UI's password change. It answers with the request object, as
// Rancher's ext API does.
func (h *Handler) changePassword(rw http.ResponseWriter, req *http.Request) {
	var in passwordChangeRequest
	if !decode(rw, req, &in) {
		return
	}
	if in.Spec.UserID != auth.AdminUserID {
		auth.WriteError(rw, badRequest, "user "+in.Spec.UserID+" not found")
		return
	}
	if !h.setAdminPassword(rw, req, in.Spec.CurrentPassword, in.Spec.NewPassword, badRequest) {
		return
	}
	writeJSON(rw, http.StatusCreated, map[string]any{
		"type":       "ext.cattle.io.passwordchangerequest",
		"apiVersion": "ext.cattle.io/v1",
		"kind":       "PasswordChangeRequest",
		"metadata":   map[string]any{},
		"spec":       map[string]any{"userID": in.Spec.UserID},
		"status": map[string]any{
			"conditions": []map[string]any{{"type": "PasswordUpdated", "status": "True"}},
			"summary":    "Completed",
		},
	})
}

type v3PasswordChangeRequest struct {
	CurrentPassword string `json:"currentPassword"`
	NewPassword     string `json:"newPassword"`
}

// v3ChangePassword is Rancher's v3 changepassword action on the users collection, which
// scripts use. As in Rancher, it answers 200 with no body, and 422 when the request is wrong.
func (h *Handler) v3ChangePassword(rw http.ResponseWriter, req *http.Request) {
	if !hasAction(rw, req, "changepassword") {
		return
	}
	var in v3PasswordChangeRequest
	if !decode(rw, req, &in) {
		return
	}
	if h.setAdminPassword(rw, req, in.CurrentPassword, in.NewPassword, validation.InvalidBodyContent) {
		rw.WriteHeader(http.StatusOK)
	}
}

// setAdminPassword sets a new admin password after checking the current one, with Rancher's
// rules for the new one, and turns first-login false. Every earlier token stops working, so a
// request that carries a session cookie gets a new one and stays logged in. It writes any error
// itself, with invalid for a mistake in the request, and reports whether the password changed.
// invalid must not be 401, because the UI logs out on 401.
func (h *Handler) setAdminPassword(rw http.ResponseWriter, req *http.Request, current, newPassword string, invalid validation.ErrorCode) bool {
	if u, ok := util.AuthenticatedUser(req.Context()); !ok || u.GetName() != auth.AdminUserID {
		auth.WriteError(rw, validation.PermissionDenied, "not authorized to update password")
		return false
	}
	switch minLength := h.settingInt(passwordMinLengthSetting, defaultPasswordMinLength); {
	case int64(utf8.RuneCountInString(newPassword)) < minLength:
		auth.WriteError(rw, invalid, "password must be at least "+strconv.FormatInt(minLength, 10)+" characters")
		return false
	case newPassword == auth.AdminUsername:
		auth.WriteError(rw, invalid, "password cannot be the same as the username")
		return false
	}

	err := h.auth.ChangePassword(current, newPassword)
	if errors.Is(err, auth.ErrInvalidCredentials) {
		auth.WriteError(rw, invalid, "invalid current password")
		return false
	}
	if err != nil {
		writeServerError(rw, err)
		return false
	}
	// The setup page waits for first-login to turn false and does not write it itself.
	if err := h.setSetting("first-login", "false"); err != nil {
		writeServerError(rw, err)
		return false
	}
	// Only a browser keeps a session alive this way. An API client logs in again.
	token, ok := auth.TokenFrom(req.Context())
	if _, err := req.Cookie(auth.SessionCookie); err == nil && ok && token.Kind == auth.KindSession {
		bearer, _, err := h.auth.IssueToken(auth.KindSession, token.Description, time.Until(token.ExpiresAt))
		if err != nil {
			writeServerError(rw, err)
			return false
		}
		setSessionCookie(rw, req, bearer)
	}
	return true
}

func adminPrincipal() map[string]any {
	return map[string]any{
		"id":            adminPrincipalID,
		"type":          "principal",
		"baseType":      "principal",
		"principalType": "user",
		"provider":      "local",
		"name":          auth.AdminDisplayName,
		"loginName":     auth.AdminUsername,
		"me":            true,
		"memberOf":      false,
		"links":         map[string]any{"self": "/v3/principals/" + url.PathEscape(adminPrincipalID)},
	}
}

// principals lists admin's principal, marked me, which the UI looks up on every load.
func (h *Handler) principals(rw http.ResponseWriter, _ *http.Request) {
	writeJSON(rw, http.StatusOK, map[string]any{
		"type":         "collection",
		"resourceType": "principal",
		"data":         []map[string]any{adminPrincipal()},
	})
}

func (h *Handler) principal(rw http.ResponseWriter, req *http.Request) {
	id, err := url.PathUnescape(mux.Vars(req)["id"])
	if err != nil || id != adminPrincipalID {
		auth.WriteError(rw, validation.NotFound, "principal not found")
		return
	}
	writeJSON(rw, http.StatusOK, adminPrincipal())
}
