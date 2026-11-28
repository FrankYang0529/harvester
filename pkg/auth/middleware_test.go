package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/harvester/harvester/pkg/util"
)

// recorder is the handler behind the middleware. It records what reached it.
type recorder struct {
	called  bool
	user    user.Info
	token   *Token
	headers http.Header
}

func (r *recorder) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	r.called = true
	r.user, _ = request.UserFrom(req.Context())
	r.token, _ = TokenFrom(req.Context())
	r.headers = req.Header.Clone()
	rw.WriteHeader(http.StatusOK)
}

func serve(m *Manager, req *http.Request) (*httptest.ResponseRecorder, *recorder) {
	next := &recorder{}
	rw := httptest.NewRecorder()
	m.Middleware(next).ServeHTTP(rw, req)
	return rw, next
}

func TestMiddlewareRejectsAnonymousRequests(t *testing.T) {
	f := newFixture(t, "admin")
	for name, req := range map[string]*http.Request{
		"no credentials": httptest.NewRequest(http.MethodGet, "/v1/harvester/kubevirt.io.virtualmachines", nil),
		"forged impersonation": func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/v1/harvester/kubevirt.io.virtualmachines", nil)
			r.Header.Set("Impersonate-User", "admin")
			r.Header.Set("Impersonate-Group", "system:masters")
			return r
		}(),
		"invalid token":            bearerRequest("token-abcdefgh:nope"),
		"setting write":            httptest.NewRequest(http.MethodPut, "/v1/management.cattle.io.settings/first-login", nil),
		"setting write by _method": httptest.NewRequest(http.MethodGet, "/v1/management.cattle.io.settings/first-login?_method=PUT", nil),
		"dot segments":             httptest.NewRequest(http.MethodGet, "/dashboard/../v1/harvester/secrets", nil),
		"encoded dot segments":     httptest.NewRequest(http.MethodGet, "/dashboard/%2e%2e/v1/harvester/secrets", nil),
		"kube proxy":               httptest.NewRequest(http.MethodGet, "/api/v1/secrets", nil),
		"support bundle download":  httptest.NewRequest(http.MethodGet, "/v1/harvester/supportbundles/x/download", nil),
		"v3 password change":       httptest.NewRequest(http.MethodPost, "/v3/users?action=changepassword", nil),
		"other v3-public paths":    httptest.NewRequest(http.MethodGet, "/v3-public/authProviders", nil),
		"dot segments after the v3 login": httptest.NewRequest(http.MethodPost,
			"/v3-public/localProviders/local/../../../v3/users?action=changepassword", nil),
	} {
		t.Run(name, func(t *testing.T) {
			rw, next := serve(f.manager, req)
			assert.Equal(t, http.StatusUnauthorized, rw.Code)
			assert.False(t, next.called)
			assert.Equal(t, "false", rw.Header().Get("X-API-Cattle-Auth"))
			assert.Contains(t, rw.Body.String(), `"message":"must authenticate"`)
		})
	}
}

func TestMiddlewareLetsAnonymousRequestsReachPublicPaths(t *testing.T) {
	f := newFixture(t, "admin")
	for _, target := range []string{
		"GET /",
		"GET /dashboard/",
		"GET /dashboard/c/local/harvesterhci.io.dashboard",
		"GET /v1/harvester/ui-info",
		"GET /v1/harvester/plugin-assets/harvester-1.0.0.umd.min.js",
		"GET /v1-public/authproviders",
		"POST /v1-public/login",
		"POST /v3-public/localProviders/local?action=login",
		"GET /rancherversion",
		"GET /version",
		"GET /v1/harvester/readyz",
		"GET /v1/management.cattle.io.settings",
		"GET /v1/management.cattle.io.settings/ui-banners",
	} {
		t.Run(target, func(t *testing.T) {
			method, path, _ := strings.Cut(target, " ")
			req := httptest.NewRequest(method, path, nil)
			req.Header.Set("Impersonate-User", "admin")
			rw, next := serve(f.manager, req)
			require.True(t, next.called)
			assert.Equal(t, "false", rw.Header().Get("X-API-Cattle-Auth"))
			_, authenticated := util.AuthenticatedUser(request.WithUser(context.Background(), next.user))
			assert.False(t, authenticated)
			assert.Empty(t, next.headers.Get("Impersonate-User"))
		})
	}
}

func TestMiddlewareAuthenticatesAdmin(t *testing.T) {
	f := newFixture(t, "admin")
	bearer, token, err := f.manager.Login("admin", "admin", KindSession, "", time.Hour)
	require.NoError(t, err)

	req := bearerRequest(bearer)
	req.Header.Set("Impersonate-User", "system:admin")
	req.Header.Set("Impersonate-Extra-Username", "someone")
	rw, next := serve(f.manager, req)

	require.True(t, next.called)
	assert.Equal(t, "true", rw.Header().Get("X-API-Cattle-Auth"))
	assert.Equal(t, AdminUserID, next.user.GetName())
	assert.Equal(t, []string{user.AllAuthenticated}, next.user.GetGroups())
	assert.Equal(t, token.Name, next.token.Name)
	assert.Empty(t, next.headers.Get("Impersonate-User"))
	assert.Empty(t, next.headers.Get("Impersonate-Extra-Username"))
}

func TestMiddlewareChecksCSRFForCookieSessions(t *testing.T) {
	f := newFixture(t, "admin")
	bearer, _, err := f.manager.Login("admin", "admin", KindSession, "", time.Hour)
	require.NoError(t, err)

	withCSRF := func(req *http.Request, cookie, header string) *http.Request {
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: "CSRF", Value: cookie})
		}
		if header != "" {
			req.Header.Set("X-API-CSRF", header)
		}
		return req
	}
	tests := []struct {
		name string
		req  *http.Request
		want int
	}{
		{"cookie GET needs no CSRF", cookieRequest(http.MethodGet, "/v1/schemas", bearer), http.StatusOK},
		{"cookie POST without CSRF", cookieRequest(http.MethodPost, "/v1/logout", bearer), http.StatusUnprocessableEntity},
		{"cookie POST with cookie only", withCSRF(cookieRequest(http.MethodPost, "/v1/logout", bearer), "abc", ""), http.StatusUnprocessableEntity},
		{"cookie POST with a wrong header", withCSRF(cookieRequest(http.MethodPost, "/v1/logout", bearer), "abc", "abd"), http.StatusUnprocessableEntity},
		{"cookie POST with a matching header", withCSRF(cookieRequest(http.MethodPost, "/v1/logout", bearer), "abc", "abc"), http.StatusOK},
		{"cookie POST with a matching query", withCSRF(cookieRequest(http.MethodPost, "/v1/logout?CSRF=abc", bearer), "abc", ""), http.StatusOK},
		{"cookie GET turned into DELETE", cookieRequest(http.MethodGet, "/v1/harvester/kubevirt.io.virtualmachines/default/vm?_method=DELETE", bearer), http.StatusUnprocessableEntity},
		{"login is exempt", cookieRequest(http.MethodPost, "/v1-public/login", bearer), http.StatusOK},
		{"v3 login is exempt", cookieRequest(http.MethodPost, "/v3-public/localProviders/local?action=login", bearer), http.StatusOK},
		{"v3 password change is not", cookieRequest(http.MethodPost, "/v3/users?action=changepassword", bearer), http.StatusUnprocessableEntity},
		{"bearer POST needs no CSRF", func() *http.Request {
			r := bearerRequest(bearer)
			r.Method = http.MethodPost
			return r
		}(), http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rw, next := serve(f.manager, tt.req)
			assert.Equal(t, tt.want, rw.Code)
			assert.Equal(t, tt.want == http.StatusOK, next.called)
		})
	}
}
