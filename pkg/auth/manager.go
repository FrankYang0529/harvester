package auth

import (
	"net/http"
	"slices"
	"strings"
	"time"

	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
)

const (
	// SessionCookie carries a session token, as in Rancher.
	SessionCookie = "R_SESS"

	tokenNamePrefix = "token-"
)

// Manager owns the admin credential and the tokens issued under it.
//
// Authentication reads the informer cache first. A token Secret another replica created a
// moment ago may not be in this replica's cache yet, and neither may a credential change, so a
// cache miss and a digest mismatch are both checked again against the API server before a
// request fails. Issuing a token always reads the credential from the API server, so a token
// issued right after a password change carries the new digest.
type Manager struct {
	namespace   string
	secrets     ctlcorev1.SecretClient
	secretCache ctlcorev1.SecretCache
	now         func() time.Time
}

// NewManager returns a Manager for the token and credential Secrets in namespace.
func NewManager(namespace string, secrets ctlcorev1.SecretClient, secretCache ctlcorev1.SecretCache) *Manager {
	return &Manager{
		namespace:   namespace,
		secrets:     secrets,
		secretCache: secretCache,
		now:         time.Now,
	}
}

func (m *Manager) getSecret(name string, fresh bool) (*corev1.Secret, error) {
	if !fresh {
		secret, err := m.secretCache.Get(m.namespace, name)
		if !apierrors.IsNotFound(err) {
			return secret, err
		}
	}
	return m.secrets.Get(m.namespace, name, metav1.GetOptions{})
}

func (m *Manager) credential(fresh bool) (*Credential, error) {
	secret, err := m.getSecret(CredentialSecretName, fresh)
	if err != nil {
		return nil, err
	}
	return ParseCredential(secret)
}

// Credential returns the admin credential.
func (m *Manager) Credential() (*Credential, error) {
	return m.credential(false)
}

// Login checks username and password and issues a token of kind for admin.
// It returns ErrInvalidCredentials when either one is wrong.
func (m *Manager) Login(username, password string, kind Kind, description string, ttl time.Duration) (string, *Token, error) {
	c, err := m.credential(true)
	if err != nil {
		return "", nil, err
	}
	if username != AdminUsername || !c.Verify(password) {
		return "", nil, ErrInvalidCredentials
	}
	return m.issue(c, kind, description, ttl)
}

// IssueToken issues a token of kind for admin, under the current credential. A ttl of zero
// means the token never expires.
func (m *Manager) IssueToken(kind Kind, description string, ttl time.Duration) (string, *Token, error) {
	c, err := m.credential(true)
	if err != nil {
		return "", nil, err
	}
	return m.issue(c, kind, description, ttl)
}

func (m *Manager) issue(c *Credential, kind Kind, description string, ttl time.Duration) (string, *Token, error) {
	key, err := randomString(32)
	if err != nil {
		return "", nil, err
	}
	secret, err := m.create(c, kind, tokenNamePrefix, description, key, ttl)
	if err != nil {
		return "", nil, err
	}
	token, err := ParseToken(secret)
	if err != nil {
		return "", nil, err
	}
	return token.Name + ":" + key, token, nil
}

// NewBinding creates a token Secret of kind that holds no key. It is the object that a
// credential Harvester does not check itself, such as a ServiceAccount token, is bound to.
// Deleting it, at expiry or after a password change, revokes that credential.
func (m *Manager) NewBinding(kind Kind, namePrefix, description string, ttl time.Duration) (*corev1.Secret, error) {
	c, err := m.credential(true)
	if err != nil {
		return nil, err
	}
	return m.create(c, kind, namePrefix, description, "", ttl)
}

func (m *Manager) create(c *Credential, kind Kind, namePrefix, description, key string, ttl time.Duration) (*corev1.Secret, error) {
	suffix, err := randomString(5)
	if err != nil {
		return nil, err
	}
	var expiresAt time.Time
	if ttl > 0 {
		expiresAt = m.now().Add(ttl)
	}
	return m.secrets.Create(newTokenSecret(m.namespace, namePrefix+suffix, kind, description, key, expiresAt, c))
}

// ChangePassword replaces the admin password after checking the current one, and clears
// mustChangePassword. Every token issued before stops authenticating.
// It returns ErrInvalidCredentials when current is wrong.
func (m *Manager) ChangePassword(current, newPassword string) error {
	secret, err := m.getSecret(CredentialSecretName, true)
	if err != nil {
		return err
	}
	c, err := ParseCredential(secret)
	if err != nil {
		return err
	}
	if !c.Verify(current) {
		return ErrInvalidCredentials
	}
	data, annotations, err := NewCredentialData(newPassword, false)
	if err != nil {
		return err
	}
	secret = secret.DeepCopy()
	secret.Data = data
	if secret.Annotations == nil {
		secret.Annotations = map[string]string{}
	}
	for k, v := range annotations {
		secret.Annotations[k] = v
	}
	_, err = m.secrets.Update(secret)
	return err
}

// bearerKinds are the kinds whose key authenticates a request.
var bearerKinds = []Kind{KindSession, KindAPIKey}

// Tokens lists the sessions and API keys, oldest first.
func (m *Manager) Tokens() ([]*Token, error) {
	kinds := make([]string, 0, len(bearerKinds))
	for _, k := range bearerKinds {
		kinds = append(kinds, string(k))
	}
	req, err := labels.NewRequirement(KindLabel, selection.In, kinds)
	if err != nil {
		return nil, err
	}
	secrets, err := m.secretCache.List(m.namespace, labels.NewSelector().Add(*req))
	if err != nil {
		return nil, err
	}
	tokens := make([]*Token, 0, len(secrets))
	for _, secret := range secrets {
		token, err := ParseToken(secret)
		if err != nil {
			logrus.WithError(err).Warn("Skipping an invalid token secret")
			continue
		}
		tokens = append(tokens, token)
	}
	slices.SortFunc(tokens, func(a, b *Token) int { return a.Created.Compare(b.Created) })
	return tokens, nil
}

var tokenResource = schema.GroupResource{Resource: "tokens"}

// Token returns the session or API key name.
func (m *Manager) Token(name string) (*Token, error) {
	secret, err := m.getSecret(name, false)
	if err != nil {
		return nil, err
	}
	token, err := ParseToken(secret)
	if err != nil || !slices.Contains(bearerKinds, token.Kind) {
		return nil, apierrors.NewNotFound(tokenResource, name)
	}
	return token, nil
}

// Revoke deletes the token Secret name, of any kind. It refuses any other Secret.
func (m *Manager) Revoke(name string) error {
	secret, err := m.getSecret(name, false)
	if err != nil {
		return err
	}
	if _, err := ParseToken(secret); err != nil {
		return apierrors.NewNotFound(tokenResource, name)
	}
	err = m.secrets.Delete(m.namespace, name, &metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// Authenticate returns the token that authenticates req, and whether it came from the
// session cookie. A bearer token in the Authorization header wins over the cookie.
func (m *Manager) Authenticate(req *http.Request) (token *Token, fromCookie, ok bool) {
	value, fromCookie := credentialFrom(req)
	if value == "" {
		return nil, false, false
	}
	token, ok = m.verify(value)
	return token, fromCookie, ok
}

func credentialFrom(req *http.Request) (string, bool) {
	if v, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer "); ok && v != "" {
		return v, false
	}
	if cookie, err := req.Cookie(SessionCookie); err == nil && cookie.Value != "" {
		return cookie.Value, true
	}
	return "", false
}

func (m *Manager) verify(value string) (*Token, bool) {
	name, key, ok := splitBearer(value)
	// The prefix check keeps arbitrary names from reaching the API server on a cache miss.
	if !ok || !strings.HasPrefix(name, tokenNamePrefix) || len(name) > 63 {
		return nil, false
	}
	secret, err := m.getSecret(name, false)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			logrus.WithError(err).Warnf("Failed to get token %s", name)
		}
		return nil, false
	}
	token, err := ParseToken(secret)
	if err != nil || !slices.Contains(bearerKinds, token.Kind) || !token.matchesKey(key) || token.Expired(m.now()) {
		return nil, false
	}
	c, err := m.credential(false)
	if err == nil && !token.IssuedUnder(c) {
		c, err = m.credential(true)
	}
	if err != nil {
		logrus.WithError(err).Warn("Failed to read the admin credential")
		return nil, false
	}
	return token, token.IssuedUnder(c)
}
