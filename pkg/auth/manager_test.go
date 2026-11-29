package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

const testNamespace = "harvester-system"

type fixture struct {
	clientset *fake.Clientset
	manager   *Manager
	now       time.Time
}

func newFixture(t *testing.T, password string) *fixture {
	t.Helper()
	secret, err := NewCredentialSecret(testNamespace, password, true)
	require.NoError(t, err)
	clientset := fake.NewSimpleClientset(secret)
	f := &fixture{clientset: clientset, now: time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)}
	f.manager = NewManager(testNamespace,
		fakeclients.SecretClient(clientset.CoreV1().Secrets),
		fakeclients.SecretCache(clientset.CoreV1().Secrets))
	f.manager.now = func() time.Time { return f.now }
	return f
}

func bearerRequest(bearer string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/v1/harvester/kubevirt.io.virtualmachines", nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	return req
}

func cookieRequest(method, target, bearer string) *http.Request {
	req := httptest.NewRequest(method, target, nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: bearer})
	return req
}

func (f *fixture) authenticates(bearer string) bool {
	_, _, ok := f.manager.Authenticate(bearerRequest(bearer))
	return ok
}

func TestLogin(t *testing.T) {
	f := newFixture(t, "admin")

	_, _, err := f.manager.Login("admin", "wrong", KindSession, "UI session", time.Hour)
	assert.ErrorIs(t, err, ErrInvalidCredentials)
	_, _, err = f.manager.Login("root", "admin", KindSession, "UI session", time.Hour)
	assert.ErrorIs(t, err, ErrInvalidCredentials)

	bearer, token, err := f.manager.Login("admin", "admin", KindSession, "UI session", time.Hour)
	require.NoError(t, err)
	assert.Equal(t, KindSession, token.Kind)
	assert.Equal(t, "UI session", token.Description)
	assert.Equal(t, f.now.Add(time.Hour), token.ExpiresAt)

	got, fromCookie, ok := f.manager.Authenticate(bearerRequest(bearer))
	require.True(t, ok)
	assert.False(t, fromCookie)
	assert.Equal(t, token.Name, got.Name)

	_, fromCookie, ok = f.manager.Authenticate(cookieRequest(http.MethodGet, "/v1/schemas", bearer))
	assert.True(t, ok)
	assert.True(t, fromCookie)
}

func TestTokenSecretHoldsNoKey(t *testing.T) {
	f := newFixture(t, "admin")
	bearer, token, err := f.manager.IssueToken(KindAPIKey, "ci", 0)
	require.NoError(t, err)
	_, key, _ := splitBearer(bearer)

	secret, err := f.clientset.CoreV1().Secrets(testNamespace).Get(t.Context(), token.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, string(KindAPIKey), secret.Labels[KindLabel])
	for k, v := range secret.Data {
		assert.NotContains(t, string(v), key, "data %s holds the key", k)
	}
}

func TestRejectedBearers(t *testing.T) {
	f := newFixture(t, "admin")
	bearer, token, err := f.manager.IssueToken(KindAPIKey, "", 0)
	require.NoError(t, err)
	binding, err := f.manager.NewBinding(KindKubeconfig, "token-", "", time.Hour)
	require.NoError(t, err)

	assert.True(t, f.authenticates(bearer))
	for name, value := range map[string]string{
		"wrong key":          token.Name + ":nope",
		"no key":             token.Name,
		"empty key":          token.Name + ":",
		"unknown name":       "token-zzzzzzzz:abc",
		"credential secret":  CredentialSecretName + ":abc",
		"keyless binding":    binding.Name + ":x",
		"not a harvester id": "kubeconfig-u-abc:def",
	} {
		assert.False(t, f.authenticates(value), name)
	}
}

func TestTokenExpires(t *testing.T) {
	f := newFixture(t, "admin")
	bearer, _, err := f.manager.Login("admin", "admin", KindSession, "", time.Hour)
	require.NoError(t, err)

	f.now = f.now.Add(time.Hour - time.Second)
	assert.True(t, f.authenticates(bearer))
	f.now = f.now.Add(time.Second)
	assert.False(t, f.authenticates(bearer))
}

func TestTokenWithoutTTLDoesNotExpire(t *testing.T) {
	f := newFixture(t, "admin")
	bearer, token, err := f.manager.IssueToken(KindAPIKey, "", 0)
	require.NoError(t, err)
	assert.True(t, token.ExpiresAt.IsZero())
	f.now = f.now.Add(10 * 365 * 24 * time.Hour)
	assert.True(t, f.authenticates(bearer))
}

func TestRevoke(t *testing.T) {
	f := newFixture(t, "admin")
	bearer, token, err := f.manager.IssueToken(KindAPIKey, "", 0)
	require.NoError(t, err)

	require.NoError(t, f.manager.Revoke(token.Name))
	assert.False(t, f.authenticates(bearer))

	err = f.manager.Revoke(CredentialSecretName)
	assert.True(t, apierrors.IsNotFound(err), "revoking a non-token secret must fail, got %v", err)
	_, err = f.clientset.CoreV1().Secrets(testNamespace).Get(t.Context(), CredentialSecretName, metav1.GetOptions{})
	assert.NoError(t, err, "the credential must survive")
}

func TestPasswordChangeInvalidatesEveryToken(t *testing.T) {
	f := newFixture(t, "admin")
	session, _, err := f.manager.Login("admin", "admin", KindSession, "", time.Hour)
	require.NoError(t, err)
	apiKey, _, err := f.manager.IssueToken(KindAPIKey, "", 0)
	require.NoError(t, err)

	assert.ErrorIs(t, f.manager.ChangePassword("wrong", "NewPassword-123"), ErrInvalidCredentials)
	assert.True(t, f.authenticates(session), "a failed change must not invalidate tokens")

	require.NoError(t, f.manager.ChangePassword("admin", "NewPassword-123"))
	assert.False(t, f.authenticates(session))
	assert.False(t, f.authenticates(apiKey))

	c, err := f.manager.Credential()
	require.NoError(t, err)
	assert.False(t, c.MustChangePassword)
	assert.True(t, c.Verify("NewPassword-123"))
	_, _, err = f.manager.Login("admin", "admin", KindSession, "", time.Hour)
	assert.ErrorIs(t, err, ErrInvalidCredentials)

	fresh, _, err := f.manager.Login("admin", "NewPassword-123", KindSession, "", time.Hour)
	require.NoError(t, err)
	assert.True(t, f.authenticates(fresh))
}

func TestTokens(t *testing.T) {
	f := newFixture(t, "admin")
	_, session, err := f.manager.Login("admin", "admin", KindSession, "UI session", time.Hour)
	require.NoError(t, err)
	_, apiKey, err := f.manager.IssueToken(KindAPIKey, "ci", 0)
	require.NoError(t, err)
	_, err = f.manager.NewBinding(KindKubeconfig, "kubeconfig-", "", time.Hour)
	require.NoError(t, err)

	tokens, err := f.manager.Tokens()
	require.NoError(t, err)
	names := []string{}
	for _, tok := range tokens {
		names = append(names, tok.Name)
	}
	assert.ElementsMatch(t, []string{session.Name, apiKey.Name}, names)
}

// staleCache serves a fixed set of Secrets and reports every other one as not found, the way
// a replica's informer does before it sees a write made on another replica.
type staleCache struct {
	ctlcorev1.SecretCache
	secrets map[string]*corev1.Secret
}

func (c staleCache) Get(_, name string) (*corev1.Secret, error) {
	if s, ok := c.secrets[name]; ok {
		return s, nil
	}
	return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, name)
}

func TestAuthenticateReadsThroughAStaleCache(t *testing.T) {
	f := newFixture(t, "admin")
	oldCredential, err := f.clientset.CoreV1().Secrets(testNamespace).Get(t.Context(), CredentialSecretName, metav1.GetOptions{})
	require.NoError(t, err)

	require.NoError(t, f.manager.ChangePassword("admin", "NewPassword-123"))
	bearer, _, err := f.manager.Login("admin", "NewPassword-123", KindSession, "", time.Hour)
	require.NoError(t, err)

	// This replica's cache has neither the new token nor the new credential yet.
	other := NewManager(testNamespace,
		fakeclients.SecretClient(f.clientset.CoreV1().Secrets),
		staleCache{secrets: map[string]*corev1.Secret{CredentialSecretName: oldCredential}})
	other.now = f.manager.now
	_, _, ok := other.Authenticate(bearerRequest(bearer))
	assert.True(t, ok)
}

func TestIssuingAfterAPasswordChangeIgnoresAStaleCache(t *testing.T) {
	f := newFixture(t, "admin")
	oldCredential, err := f.clientset.CoreV1().Secrets(testNamespace).Get(t.Context(), CredentialSecretName, metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, f.manager.ChangePassword("admin", "NewPassword-123"))

	// The cache still has the old credential, as on a replica that has not seen the change.
	stale := NewManager(testNamespace,
		fakeclients.SecretClient(f.clientset.CoreV1().Secrets),
		staleCache{secrets: map[string]*corev1.Secret{CredentialSecretName: oldCredential}})
	stale.now = f.manager.now

	_, _, err = stale.Login("admin", "admin", KindSession, "", time.Hour)
	assert.ErrorIs(t, err, ErrInvalidCredentials, "the old password must not log in")
	bearer, _, err := stale.Login("admin", "NewPassword-123", KindSession, "", time.Hour)
	require.NoError(t, err)
	assert.True(t, f.authenticates(bearer))
	apiKey, _, err := stale.IssueToken(KindAPIKey, "", 0)
	require.NoError(t, err)
	assert.True(t, f.authenticates(apiKey))
}
