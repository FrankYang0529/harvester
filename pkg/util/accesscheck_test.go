package util

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	steveauth "github.com/rancher/steve/pkg/auth"
	"github.com/stretchr/testify/assert"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
)

// steveContext returns the context that steve's auth middleware builds for a request whose
// authenticator returns (info, ok, err).
func steveContext(t *testing.T, info user.Info, ok bool, err error) context.Context {
	t.Helper()
	var ctx context.Context
	authn := steveauth.AuthenticatorFunc(func(*http.Request) (user.Info, bool, error) { return info, ok, err })
	steveauth.ToMiddleware(authn)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		ctx = r.Context()
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	return ctx
}

func TestAuthenticatedUser(t *testing.T) {
	admin := &user.DefaultInfo{Name: "user-abcde", Groups: []string{user.AllAuthenticated}}

	tests := []struct {
		name     string
		ctx      context.Context
		wantUser string
	}{
		{name: "no user in context", ctx: context.Background()},
		{name: "user with an empty name", ctx: request.WithUser(context.Background(), &user.DefaultInfo{})},
		{name: "steve placeholder for a request without credentials", ctx: steveContext(t, nil, false, nil)},
		{name: "steve placeholder for a failed authentication", ctx: steveContext(t, nil, false, assert.AnError)},
		{name: "authenticated user", ctx: steveContext(t, admin, true, nil), wantUser: "user-abcde"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, ok := AuthenticatedUser(tt.ctx)
			if tt.wantUser == "" {
				assert.False(t, ok)
				assert.Nil(t, u)
				return
			}
			assert.True(t, ok)
			assert.Equal(t, tt.wantUser, u.GetName())
		})
	}
}
