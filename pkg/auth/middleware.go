package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/rancher/wrangler/v3/pkg/schemas/validation"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
)

const (
	// The CSRF cookie and header of rancher/apiserver pkg/server/validate.go.
	csrfCookie = "CSRF"
	csrfHeader = "X-API-CSRF"

	// cattleAuthHeader tells the UI whether the request was authenticated, as Rancher's
	// SetXAPICattleAuthHeader does. The UI's auth guard depends on it.
	cattleAuthHeader = "X-API-Cattle-Auth"

	loginPath = "/v1-public/login"
	// v3LoginPath is Rancher's v3 login, which takes ?action=login.
	v3LoginPath = "/v3-public/localProviders/local"
)

var (
	adminUser = &user.DefaultInfo{
		Name:   AdminUserID,
		Groups: []string{user.AllAuthenticated},
	}
	// The placeholder steve's auth.ToMiddleware stores for a request without credentials.
	unauthenticatedUser = &user.DefaultInfo{
		Name:   user.AllUnauthenticated,
		UID:    user.AllUnauthenticated,
		Groups: []string{user.AllUnauthenticated},
	}
)

type tokenContextKey struct{}

// TokenFrom returns the token that authenticated the request.
func TokenFrom(ctx context.Context) (*Token, bool) {
	token, ok := ctx.Value(tokenContextKey{}).(*Token)
	return token, ok
}

// WithToken returns ctx with the token that authenticated a request.
func WithToken(ctx context.Context, token *Token) context.Context {
	return context.WithValue(ctx, tokenContextKey{}, token)
}

// Middleware guards the API on Harvester's own listener. It removes inbound impersonation
// headers, authenticates the request, and stores the user in the request context for steve
// and the handlers. It rejects an anonymous request outside the public paths, and a
// cookie-authenticated request that changes state without a matching CSRF header.
func (m *Manager) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		for name := range req.Header {
			if strings.HasPrefix(name, "Impersonate-") {
				req.Header.Del(name)
			}
		}

		token, fromCookie, ok := m.Authenticate(req)
		rw.Header().Set(cattleAuthHeader, strconv.FormatBool(ok))
		ctx := req.Context()
		if !ok {
			if !publicPath(req) {
				WriteError(rw, validation.Unauthorized, "must authenticate")
				return
			}
			ctx = request.WithUser(ctx, unauthenticatedUser)
		} else {
			login := req.URL.Path == loginPath || req.URL.Path == v3LoginPath
			if fromCookie && changesState(req) && !login && !matchesCSRF(req) {
				WriteError(rw, validation.InvalidCSRFToken, "Invalid CSRF token")
				return
			}
			ctx = WithToken(request.WithUser(ctx, adminUser), token)
		}
		next.ServeHTTP(rw, req.WithContext(ctx))
	})
}

// publicPath reports whether an anonymous request may reach req's path: what the login page
// needs, Rancher's v3 login for API clients, and readyz, which checks a token of its own.
func publicPath(req *http.Request) bool {
	p := req.URL.Path
	// A path with dot segments could match a public prefix and route elsewhere.
	if p != "/" && path.Clean(p) != strings.TrimSuffix(p, "/") {
		return false
	}
	switch {
	case p == "/",
		p == "/dashboard", strings.HasPrefix(p, "/dashboard/"),
		p == "/v1/harvester/ui-info",
		p == "/v1/harvester/plugin-assets", strings.HasPrefix(p, "/v1/harvester/plugin-assets/"),
		strings.HasPrefix(p, "/v1-public/"), p == v3LoginPath,
		p == "/rancherversion", p == "/version",
		p == "/v1/harvester/readyz":
		return true
	}
	// RBAC narrows the settings an anonymous user can read to the ones the login page shows.
	return method(req) == http.MethodGet &&
		(p == "/v1/management.cattle.io.settings" || strings.HasPrefix(p, "/v1/management.cattle.io.settings/"))
}

// method is the method rancher/apiserver acts on, which a _method query parameter overrides.
func method(req *http.Request) string {
	if m := req.URL.Query().Get("_method"); m != "" {
		return m
	}
	return req.Method
}

func changesState(req *http.Request) bool {
	for _, m := range []string{req.Method, method(req)} {
		switch m {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
		default:
			return true
		}
	}
	return false
}

func matchesCSRF(req *http.Request) bool {
	cookie, err := req.Cookie(csrfCookie)
	if err != nil || cookie.Value == "" {
		return false
	}
	return cookie.Value == req.Header.Get(csrfHeader) || cookie.Value == req.URL.Query().Get(csrfCookie)
}

// WriteError writes an error in the shape of rancher/apiserver, which the UI reads.
func WriteError(rw http.ResponseWriter, code validation.ErrorCode, message string) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(code.Status)
	_ = json.NewEncoder(rw).Encode(map[string]any{
		"type":    "error",
		"status":  code.Status,
		"code":    code.Code,
		"message": message,
	})
}
