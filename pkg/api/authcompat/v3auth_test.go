package authcompat

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	rancherv3 "github.com/rancher/rancher/pkg/apis/management.cattle.io/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/harvester/harvester/pkg/auth"
)

const (
	v3LoginURL          = "/v3-public/localProviders/local?action=login"
	v3ChangePasswordURL = "/v3/users?action=changepassword"
)

// The bodies harvester-dev's op/harvester/change-default-password.sh sends.
func scriptLogin(password string) string {
	return fmt.Sprintf(`{"username":"admin","password":"%s"}`, password)
}

func scriptChange(current, next string) string {
	return fmt.Sprintf(`{"currentPassword":"%s","newPassword":"%s"}`, current, next)
}

// curl sends a request the way harvester-dev's scripts do: JSON, an optional bearer token and
// no cookies.
func (s *testServer) curl(method, target, bearer, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rw := httptest.NewRecorder()
	s.handler.ServeHTTP(rw, req)
	return rw
}

// v3Login logs in as harvester-dev does and returns the bearer token.
func (s *testServer) v3Login(password string) string {
	s.t.Helper()
	rw := s.curl(http.MethodPost, v3LoginURL, "", scriptLogin(password))
	require.Equal(s.t, http.StatusCreated, rw.Code, rw.Body.String())
	return decodeBody(s.t, rw)["token"].(string)
}

func TestV3Login(t *testing.T) {
	s := newServer(t)

	rw := s.curl(http.MethodPost, v3LoginURL, "", scriptLogin("wrong"))
	assert.Equal(t, http.StatusUnauthorized, rw.Code)
	assert.Equal(t, "authentication failed", decodeBody(t, rw)["message"])

	before := time.Now()
	rw = s.curl(http.MethodPost, v3LoginURL, "", scriptLogin("admin"))
	require.Equal(t, http.StatusCreated, rw.Code, rw.Body.String())
	assert.Empty(t, rw.Result().Cookies())
	out := decodeBody(t, rw)
	assert.Equal(t, "token", out["type"])
	assert.Equal(t, "token", out["baseType"])
	bearer := out["token"].(string)
	assert.True(t, strings.HasPrefix(bearer, out["id"].(string)+":"), "the bearer is <name>:<key>")
	expiresAt, err := time.Parse(time.RFC3339, out["expiresAt"].(string))
	require.NoError(t, err)
	assert.WithinDuration(t, before.Add(defaultSessionTTLMinutes*time.Minute), expiresAt, 5*time.Second)

	assert.Equal(t, http.StatusOK, s.curl(http.MethodGet, "/v3/principals", bearer, "").Code)
}

func TestV3LoginWithCookie(t *testing.T) {
	b := newServer(t).browser()

	rw := b.do(http.MethodPost, v3LoginURL, `{"username":"admin","password":"admin","responseType":"cookie"}`)
	require.Equal(t, http.StatusOK, rw.Code)
	assert.Empty(t, rw.Body.String())
	session := b.cookies[auth.SessionCookie]
	require.NotNil(t, session)
	assert.True(t, session.HttpOnly)
	assert.True(t, session.Secure)
	assert.Contains(t, b.cookies, "CSRF")

	assert.Equal(t, http.StatusOK, b.do(http.MethodGet, "/v3/principals", "").Code)
}

func TestV3LoginTTLOnlyShortensTheSession(t *testing.T) {
	for name, tt := range map[string]struct {
		setting string
		ttl     string
		want    time.Duration // zero means the session never expires
	}{
		"shorter ttl":               {"30", `,"ttl":600000`, 10 * time.Minute},
		"longer ttl":                {"30", `,"ttl":7200000`, 30 * time.Minute},
		"no ttl":                    {"30", ``, 30 * time.Minute},
		"ttl under a never setting": {"0", `,"ttl":600000`, 10 * time.Minute},
		"no ttl under a never":      {"0", ``, 0},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServer(t)
			s.settings.objects[sessionTTLSetting] = &rancherv3.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: sessionTTLSetting}, Value: tt.setting}

			before := time.Now()
			body := `{"username":"admin","password":"admin"` + tt.ttl + `}`
			rw := s.curl(http.MethodPost, v3LoginURL, "", body)
			require.Equal(t, http.StatusCreated, rw.Code, rw.Body.String())
			got := decodeBody(t, rw)["expiresAt"].(string)
			if tt.want == 0 {
				assert.Empty(t, got)
				return
			}
			expiresAt, err := time.Parse(time.RFC3339, got)
			require.NoError(t, err)
			assert.WithinDuration(t, before.Add(tt.want), expiresAt, 5*time.Second)
		})
	}
}

func TestV3LoginNeedsTheLoginAction(t *testing.T) {
	s := newServer(t)
	for _, target := range []string{
		"/v3-public/localProviders/local?action=logout",
		"/v3-public/localProviders/local",
	} {
		rw := s.curl(http.MethodPost, target, "", scriptLogin("admin"))
		assert.Equal(t, http.StatusNotFound, rw.Code, target)
	}
}

// TestHarvesterDevChangesTheDefaultPassword runs the two requests of harvester-dev's
// op/harvester/change-default-password.sh.
func TestHarvesterDevChangesTheDefaultPassword(t *testing.T) {
	s := newServer(t)
	bearer := s.v3Login("admin")

	rw := s.curl(http.MethodPost, v3ChangePasswordURL, bearer, scriptChange("admin", "Harvester-New-1"))
	require.Equal(t, http.StatusOK, rw.Code, "the script checks for exactly 200: %s", rw.Body.String())
	assert.Empty(t, rw.Body.String())
	assert.Empty(t, rw.Result().Cookies(), "an API client gets no session cookie")
	assert.Equal(t, "false", s.settings.objects["first-login"].Value)

	assert.Equal(t, http.StatusUnauthorized, s.curl(http.MethodGet, "/v3/principals", bearer, "").Code,
		"the token from before the change is dead")
	assert.Equal(t, http.StatusUnauthorized, s.curl(http.MethodPost, v3LoginURL, "", scriptLogin("admin")).Code)
	bearer = s.v3Login("Harvester-New-1")

	rw = s.curl(http.MethodGet, "/v1/management.cattle.io.users/harvester-admin", bearer, "")
	require.Equal(t, http.StatusOK, rw.Code)
	assert.Equal(t, false, decodeBody(t, rw)["mustChangePassword"])
}

func TestV3ChangePasswordErrors(t *testing.T) {
	s := newServer(t)
	bearer := s.v3Login("admin")

	for name, tt := range map[string]struct {
		target, body string
		code         int
		message      string
	}{
		"wrong current password": {v3ChangePasswordURL, scriptChange("nope", "Harvester-New-1"),
			http.StatusUnprocessableEntity, "invalid current password"},
		"too short": {v3ChangePasswordURL, scriptChange("admin", "short"),
			http.StatusUnprocessableEntity, "password must be at least 12 characters"},
		"other action": {"/v3/users?action=setpassword", scriptChange("admin", "Harvester-New-1"),
			http.StatusNotFound, "action not found"},
		"no action": {"/v3/users", scriptChange("admin", "Harvester-New-1"),
			http.StatusNotFound, "action not found"},
	} {
		rw := s.curl(http.MethodPost, tt.target, bearer, tt.body)
		assert.Equal(t, tt.code, rw.Code, name)
		assert.Equal(t, tt.message, decodeBody(t, rw)["message"], name)
	}

	rw := s.curl(http.MethodPost, v3ChangePasswordURL, "", scriptChange("admin", "Harvester-New-1"))
	assert.Equal(t, http.StatusUnauthorized, rw.Code, "anonymous")

	// Nothing above changed the password.
	assert.Equal(t, http.StatusOK, s.curl(http.MethodGet, "/v3/principals", bearer, "").Code)
	s.v3Login("admin")
	assert.Equal(t, "true", s.settings.objects["first-login"].Value)
}

func TestV3ChangePasswordKeepsABrowserLoggedIn(t *testing.T) {
	s := newServer(t)
	b := loggedIn(t, s)
	old := b.cookies[auth.SessionCookie].Value

	rw := b.do(http.MethodPost, v3ChangePasswordURL, scriptChange("admin", "Harvester-New-1"))
	require.Equal(t, http.StatusOK, rw.Code, rw.Body.String())
	assert.NotEqual(t, old, b.cookies[auth.SessionCookie].Value)
	assert.Equal(t, http.StatusOK, b.do(http.MethodGet, "/v3/principals", "").Code)
}
