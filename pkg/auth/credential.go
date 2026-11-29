// Package auth authenticates requests to the Harvester API for its only user, admin.
//
// The admin password lives in the Secret harvester-system/harvester-admin. Sessions and API
// keys are Secrets in the same namespace. Each one records a digest of the password hash it
// was issued under, so a password change invalidates all of them.
package auth

import (
	"bytes"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha3"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"

	"golang.org/x/crypto/bcrypt"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// AdminUsername is the login name of the only user.
	AdminUsername = "admin"
	// AdminUserID is the Kubernetes username that requests impersonate, and the user ID that
	// the Rancher-compatible API reports for admin.
	AdminUserID = "harvester-admin"
	// AdminDisplayName is the name the UI shows for admin.
	AdminDisplayName = "Default Admin"
	// KubeconfigServiceAccount is the cluster-admin ServiceAccount, in the Harvester namespace,
	// that the kubeconfigs admin downloads authenticate as.
	KubeconfigServiceAccount = "harvester-admin-kubeconfig"

	// CredentialSecretName is the Secret in the Harvester namespace that holds the admin password.
	CredentialSecretName = "harvester-admin"
	// PasswordHashAnnotation names the hash algorithm of the stored password.
	PasswordHashAnnotation = "harvesterhci.io/password-hash"
	HashPBKDF2SHA3512      = "pbkdf2sha3512"
	HashBcrypt             = "bcrypt"

	keyUsername           = "username"
	keyPassword           = "password"
	keySalt               = "salt"
	keyMustChangePassword = "mustChangePassword"

	// The parameters of Rancher v2.15.3 pkg/auth/providers/local/pbkdf2, so that a hash copied
	// from cattle-local-user-passwords verifies unchanged.
	pbkdf2Iterations = 210000
	pbkdf2KeyLength  = 32
	saltLength       = 32
)

// ErrInvalidCredentials means the username or the password is wrong.
var ErrInvalidCredentials = errors.New("invalid username or password")

// Credential is the parsed content of the admin credential Secret.
type Credential struct {
	hashType           string
	password           []byte
	salt               []byte
	MustChangePassword bool
	// UID is the UID of the credential Secret. The UI uses it as the user's metadata.uid.
	UID types.UID
}

// ParseCredential reads the admin credential Secret.
func ParseCredential(secret *corev1.Secret) (*Credential, error) {
	c := &Credential{
		hashType: secret.Annotations[PasswordHashAnnotation],
		password: secret.Data[keyPassword],
		salt:     secret.Data[keySalt],
		UID:      secret.UID,
	}
	switch c.hashType {
	case HashPBKDF2SHA3512:
		if len(c.salt) == 0 {
			return nil, fmt.Errorf("secret %s/%s has no salt", secret.Namespace, secret.Name)
		}
	case HashBcrypt:
	default:
		return nil, fmt.Errorf("secret %s/%s has unsupported password hash %q", secret.Namespace, secret.Name, c.hashType)
	}
	if len(c.password) == 0 {
		return nil, fmt.Errorf("secret %s/%s has no password", secret.Namespace, secret.Name)
	}
	if name := string(secret.Data[keyUsername]); name != AdminUsername {
		return nil, fmt.Errorf("secret %s/%s has username %q, want %q", secret.Namespace, secret.Name, name, AdminUsername)
	}
	c.MustChangePassword, _ = strconv.ParseBool(string(secret.Data[keyMustChangePassword]))
	return c, nil
}

// Verify reports whether password matches the stored hash.
func (c *Credential) Verify(password string) bool {
	switch c.hashType {
	case HashPBKDF2SHA3512:
		key, err := pbkdf2.Key(sha3.New512, password, c.salt, pbkdf2Iterations, pbkdf2KeyLength)
		return err == nil && subtle.ConstantTimeCompare(key, c.password) == 1
	case HashBcrypt:
		return bcrypt.CompareHashAndPassword(c.password, []byte(password)) == nil
	}
	return false
}

// Digest identifies the stored hash. Every new hash gets a new salt, so any password write
// changes the digest, even when the password stays the same.
func (c *Credential) Digest() string {
	sum := sha256.Sum256(bytes.Join([][]byte{[]byte(c.hashType), c.salt, c.password}, []byte{0}))
	return hex.EncodeToString(sum[:])
}

// NewCredentialData hashes password with pbkdf2sha3512 and returns the Secret data and
// annotations that store it.
func NewCredentialData(password string, mustChangePassword bool) (map[string][]byte, map[string]string, error) {
	salt := make([]byte, saltLength)
	if _, err := rand.Read(salt); err != nil {
		return nil, nil, err
	}
	key, err := pbkdf2.Key(sha3.New512, password, salt, pbkdf2Iterations, pbkdf2KeyLength)
	if err != nil {
		return nil, nil, err
	}
	data := map[string][]byte{
		keyUsername:           []byte(AdminUsername),
		keyPassword:           key,
		keySalt:               salt,
		keyMustChangePassword: []byte(strconv.FormatBool(mustChangePassword)),
	}
	return data, map[string]string{PasswordHashAnnotation: HashPBKDF2SHA3512}, nil
}

// NewCredentialSecret returns the admin credential Secret for password.
func NewCredentialSecret(namespace, password string, mustChangePassword bool) (*corev1.Secret, error) {
	data, annotations, err := NewCredentialData(password, mustChangePassword)
	if err != nil {
		return nil, err
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        CredentialSecretName,
			Namespace:   namespace,
			Annotations: annotations,
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}, nil
}
