package forkliftproxy

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestServeHTTPAuthorizesTheAuthenticatedUser(t *testing.T) {
	unauthenticated := &user.DefaultInfo{Name: user.AllUnauthenticated, Groups: []string{user.AllUnauthenticated}}
	alice := &user.DefaultInfo{Name: "user-alice", Groups: []string{user.AllAuthenticated, "system:cattle:authenticated"}}

	tests := []struct {
		name       string
		user       user.Info
		forge      bool
		wantStatus int
		wantSAR    *authorizationv1.SubjectAccessReviewSpec
	}{
		{name: "no user", wantStatus: http.StatusUnauthorized},
		{name: "unauthenticated user", user: unauthenticated, wantStatus: http.StatusUnauthorized},
		{name: "forged impersonation headers without credentials", user: unauthenticated, forge: true, wantStatus: http.StatusUnauthorized},
		{
			name:       "authenticated user is checked as itself, not as the forged headers",
			user:       alice,
			forge:      true,
			wantStatus: http.StatusForbidden,
			wantSAR:    &authorizationv1.SubjectAccessReviewSpec{User: "user-alice", Groups: alice.Groups},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var reviews []authorizationv1.SubjectAccessReviewSpec
			clientset := k8sfake.NewSimpleClientset()
			clientset.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
				sar := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
				reviews = append(reviews, sar.Spec)
				return true, &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: false}}, nil
			})
			handler := &ForkliftProxyHandler{sar: clientset.AuthorizationV1().SubjectAccessReviews()}

			req := httptest.NewRequest(http.MethodGet, "/v1/harvester/providers/vsphere/p1/vms", nil)
			req = mux.SetURLVars(req, map[string]string{"providerId": "p1", "object": "vms"})
			if tt.forge {
				req.Header.Set("Impersonate-User", "admin")
				req.Header.Add("Impersonate-Extra-Groups", "system:masters")
				req.Header.Set("Impersonate-Extra-Username", "admin")
			}
			if tt.user != nil {
				req = req.WithContext(request.WithUser(req.Context(), tt.user))
			}
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			if tt.wantSAR == nil {
				assert.Empty(t, reviews, "no access review for a request without an authenticated user")
				return
			}
			if assert.Len(t, reviews, 1) {
				assert.Equal(t, tt.wantSAR.User, reviews[0].User)
				assert.Equal(t, tt.wantSAR.Groups, reviews[0].Groups)
			}
		})
	}
}
