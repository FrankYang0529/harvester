package authtoken

import (
	"testing"
	"time"

	"github.com/rancher/wrangler/v3/pkg/relatedresource"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/harvester/harvester/pkg/auth"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

const namespace = "harvester-system"

type fixture struct {
	t         *testing.T
	clientset *fake.Clientset
	manager   *auth.Manager
	handler   *handler
	now       time.Time
	enqueued  map[string]time.Duration
}

func newFixture(t *testing.T) *fixture {
	credential, err := auth.NewCredentialSecret(namespace, "admin", false)
	require.NoError(t, err)
	clientset := fake.NewSimpleClientset(credential)
	secrets := fakeclients.SecretClient(clientset.CoreV1().Secrets)
	cache := fakeclients.SecretCache(clientset.CoreV1().Secrets)
	f := &fixture{
		t:         t,
		clientset: clientset,
		manager:   auth.NewManager(namespace, secrets, cache),
		now:       time.Now(),
		enqueued:  map[string]time.Duration{},
	}
	f.handler = &handler{
		namespace:    namespace,
		secretCache:  cache,
		secrets:      secrets,
		enqueueAfter: func(_, name string, after time.Duration) { f.enqueued[name] = after },
		now:          func() time.Time { return f.now },
	}
	return f
}

func (f *fixture) get(name string) (*corev1.Secret, error) {
	return f.clientset.CoreV1().Secrets(namespace).Get(f.t.Context(), name, metav1.GetOptions{})
}

func (f *fixture) sync(name string) {
	secret, err := f.get(name)
	require.NoError(f.t, err)
	_, err = f.handler.OnChange(namespace+"/"+name, secret)
	require.NoError(f.t, err)
}

func (f *fixture) exists(name string) bool {
	_, err := f.get(name)
	if apierrors.IsNotFound(err) {
		return false
	}
	require.NoError(f.t, err)
	return true
}

func TestKeepsALiveTokenAndRequeuesItForExpiry(t *testing.T) {
	f := newFixture(t)
	_, token, err := f.manager.IssueToken(auth.KindSession, "", time.Hour)
	require.NoError(t, err)

	f.sync(token.Name)
	assert.True(t, f.exists(token.Name))
	assert.InDelta(t, time.Hour, f.enqueued[token.Name], float64(time.Minute))
}

func TestKeepsATokenThatNeverExpires(t *testing.T) {
	f := newFixture(t)
	_, token, err := f.manager.IssueToken(auth.KindAPIKey, "", 0)
	require.NoError(t, err)

	f.sync(token.Name)
	assert.True(t, f.exists(token.Name))
	assert.NotContains(t, f.enqueued, token.Name)
}

func TestDeletesAnExpiredToken(t *testing.T) {
	f := newFixture(t)
	_, session, err := f.manager.IssueToken(auth.KindSession, "", time.Hour)
	require.NoError(t, err)
	binding, err := f.manager.NewBinding(auth.KindKubeconfig, "kubeconfig-", "", time.Hour)
	require.NoError(t, err)

	f.now = f.now.Add(2 * time.Hour)
	f.sync(session.Name)
	f.sync(binding.Name)
	assert.False(t, f.exists(session.Name))
	assert.False(t, f.exists(binding.Name))
}

func TestDeletesTokensIssuedBeforeAPasswordChange(t *testing.T) {
	f := newFixture(t)
	_, apiKey, err := f.manager.IssueToken(auth.KindAPIKey, "", 0)
	require.NoError(t, err)
	binding, err := f.manager.NewBinding(auth.KindKubeconfig, "kubeconfig-", "", time.Hour)
	require.NoError(t, err)

	require.NoError(t, f.manager.ChangePassword("admin", "NewPassword-123"))
	_, after, err := f.manager.IssueToken(auth.KindAPIKey, "", 0)
	require.NoError(t, err)

	keys, err := f.handler.resolve(namespace, auth.CredentialSecretName, nil)
	require.NoError(t, err)
	assert.ElementsMatch(t, []relatedresource.Key{
		relatedresource.NewKey(namespace, apiKey.Name),
		relatedresource.NewKey(namespace, binding.Name),
		relatedresource.NewKey(namespace, after.Name),
	}, keys)

	for _, k := range keys {
		f.sync(k.Name)
	}
	assert.False(t, f.exists(apiKey.Name))
	assert.False(t, f.exists(binding.Name))
	assert.True(t, f.exists(after.Name))
}

func TestKeepsTokensWithoutACredential(t *testing.T) {
	f := newFixture(t)
	_, token, err := f.manager.IssueToken(auth.KindAPIKey, "", 0)
	require.NoError(t, err)
	require.NoError(t, f.clientset.CoreV1().Secrets(namespace).Delete(t.Context(), auth.CredentialSecretName, metav1.DeleteOptions{}))

	f.sync(token.Name)
	assert.True(t, f.exists(token.Name))
}

func TestIgnoresOtherSecrets(t *testing.T) {
	f := newFixture(t)
	other := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: namespace}}
	_, err := f.clientset.CoreV1().Secrets(namespace).Create(t.Context(), other, metav1.CreateOptions{})
	require.NoError(t, err)

	f.sync("other")
	f.sync(auth.CredentialSecretName)
	assert.True(t, f.exists("other"))
	assert.True(t, f.exists(auth.CredentialSecretName))

	keys, err := f.handler.resolve(namespace, "other", nil)
	require.NoError(t, err)
	assert.Empty(t, keys)
}
