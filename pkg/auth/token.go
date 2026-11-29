package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Kind is what a token Secret was issued for.
type Kind string

const (
	// KindSession is a login session. Browsers carry it in the R_SESS cookie.
	KindSession Kind = "session"
	// KindAPIKey is an API key created on the Account page.
	KindAPIKey Kind = "apikey"
	// KindKubeconfig is the object a downloaded kubeconfig's ServiceAccount token is bound to.
	// It carries no key and never authenticates a Harvester request.
	KindKubeconfig Kind = "kubeconfig"

	// KindLabel marks a token Secret and holds its Kind.
	KindLabel = "auth.harvesterhci.io/kind"

	keyKeyHash          = "keyHash"
	keyDescription      = "description"
	keyExpiresAt        = "expiresAt"
	keyCredentialDigest = "credentialDigest"
)

// Token is a parsed token Secret.
type Token struct {
	Name        string
	Kind        Kind
	Description string
	Created     time.Time
	// ExpiresAt is zero for a token that never expires.
	ExpiresAt        time.Time
	credentialDigest string
	keyHash          string
}

// ParseToken reads a token Secret. It fails for a Secret that is not one.
func ParseToken(secret *corev1.Secret) (*Token, error) {
	kind := Kind(secret.Labels[KindLabel])
	switch kind {
	case KindSession, KindAPIKey, KindKubeconfig:
	default:
		return nil, fmt.Errorf("secret %s/%s is not a token", secret.Namespace, secret.Name)
	}
	t := &Token{
		Name:             secret.Name,
		Kind:             kind,
		Description:      string(secret.Data[keyDescription]),
		Created:          secret.CreationTimestamp.Time,
		credentialDigest: string(secret.Data[keyCredentialDigest]),
		keyHash:          string(secret.Data[keyKeyHash]),
	}
	if v := string(secret.Data[keyExpiresAt]); v != "" {
		expiresAt, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return nil, fmt.Errorf("secret %s/%s has invalid %s: %w", secret.Namespace, secret.Name, keyExpiresAt, err)
		}
		t.ExpiresAt = expiresAt
	}
	return t, nil
}

// Expired reports whether the token has expired at now.
func (t *Token) Expired(now time.Time) bool {
	return !t.ExpiresAt.IsZero() && !now.Before(t.ExpiresAt)
}

// IssuedUnder reports whether the token was issued under the credential c, which means the
// password has not changed since.
func (t *Token) IssuedUnder(c *Credential) bool {
	return t.credentialDigest == c.Digest()
}

func (t *Token) matchesKey(key string) bool {
	return t.keyHash != "" && subtle.ConstantTimeCompare([]byte(hashKey(key)), []byte(t.keyHash)) == 1
}

// newTokenSecret builds a token Secret. A non-empty key is stored only as its hash.
func newTokenSecret(namespace, name string, kind Kind, description, key string, expiresAt time.Time, c *Credential) *corev1.Secret {
	data := map[string][]byte{
		keyDescription:      []byte(description),
		keyCredentialDigest: []byte(c.Digest()),
	}
	if key != "" {
		data[keyKeyHash] = []byte(hashKey(key))
	}
	if !expiresAt.IsZero() {
		data[keyExpiresAt] = []byte(expiresAt.UTC().Format(time.RFC3339))
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{KindLabel: string(kind)},
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}
}

// The key has 256 bits of entropy, so a plain SHA-256 is enough to store it.
func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

var lowerBase32 = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// randomString returns n bytes of randomness as lowercase base32, usable in object names.
func randomString(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return lowerBase32.EncodeToString(b), nil
}

// splitBearer splits a bearer value <name>:<key>.
func splitBearer(value string) (name, key string, ok bool) {
	name, key, ok = strings.Cut(value, ":")
	return name, key, ok && name != "" && key != ""
}
