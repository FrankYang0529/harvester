package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util/fakeclients"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
)

func TestTokenValidation(t *testing.T) {
	const testToken = "test-server-token-12345"

	tests := []struct {
		name          string
		secret        *corev1.Secret
		providedToken string
		expectLoadErr bool
		expectValErr  bool
	}{
		{
			name:          "Valid token matches",
			secret:        createTokenSecret(testToken),
			providedToken: testToken,
			expectLoadErr: false,
			expectValErr:  false,
		},
		{
			name:          "Invalid token doesn't match",
			secret:        createTokenSecret(testToken),
			providedToken: "wrong-token",
			expectLoadErr: false,
			expectValErr:  true,
		},
		{
			name: "Rancher's local-rke-state is not read",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "local-rke-state",
					Namespace: "fleet-local",
				},
				Data: map[string][]byte{
					"serverToken": []byte(testToken),
				},
			},
			providedToken: testToken,
			expectLoadErr: true,
			expectValErr:  false,
		},
		{
			name:          "Secret not found",
			secret:        nil,
			providedToken: testToken,
			expectLoadErr: true,
			expectValErr:  false,
		},
		{
			name: "Secret missing token key",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "harvester-cluster-token",
					Namespace: "harvester-system",
				},
				Data: map[string][]byte{
					"wrongKey": []byte("some-value"),
				},
			},
			providedToken: testToken,
			expectLoadErr: true,
			expectValErr:  false,
		},
		{
			name: "Secret with empty token",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "harvester-cluster-token",
					Namespace: "harvester-system",
				},
				Data: map[string][]byte{
					"token": []byte(""),
				},
			},
			providedToken: testToken,
			expectLoadErr: true,
			expectValErr:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset()

			if tt.secret != nil {
				err := clientset.Tracker().Add(tt.secret)
				require.NoError(t, err, "Failed to add secret to fake clientset")
			}

			secretCache := fakeclients.SecretCache(clientset.CoreV1().Secrets)

			actualToken, err := getTokenFromSecret(secretCache)
			if tt.expectLoadErr {
				assert.Error(t, err, "Expected error during token load")
				return
			}
			assert.NoError(t, err, "Expected no error during token load")

			err = validateToken(actualToken, tt.providedToken)
			if tt.expectValErr {
				assert.Error(t, err, "Expected error during token validation")
			} else {
				assert.NoError(t, err, "Expected no error during token validation")
			}
		})
	}
}

func createTokenSecret(token string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "harvester-cluster-token",
			Namespace: "harvester-system",
		},
		Data: map[string][]byte{
			"token": []byte(token),
		},
	}
}

func TestVerifyAuthMiddleware(t *testing.T) {
	unauthenticated := &user.DefaultInfo{Name: user.AllUnauthenticated, Groups: []string{user.AllUnauthenticated}}
	admin := &user.DefaultInfo{Name: "user-abcde", Groups: []string{user.AllAuthenticated}}

	tests := []struct {
		name       string
		user       user.Info
		headers    map[string]string
		wantStatus int
	}{
		{name: "no user", wantStatus: http.StatusUnauthorized},
		{name: "unauthenticated user", user: unauthenticated, wantStatus: http.StatusUnauthorized},
		{
			name: "forged impersonation headers without credentials",
			user: unauthenticated,
			headers: map[string]string{
				"Impersonate-User":           "admin",
				"Impersonate-Extra-Username": "admin",
			},
			wantStatus: http.StatusUnauthorized,
		},
		{name: "authenticated user", user: admin, wantStatus: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/harvester/kubeconfig", nil)
			for k, v := range tt.headers {
				req.Header.Set(k, v)
			}
			if tt.user != nil {
				req = req.WithContext(request.WithUser(req.Context(), tt.user))
			}
			rec := httptest.NewRecorder()
			next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

			verifyAuthMiddleware(next).ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
		})
	}
}
