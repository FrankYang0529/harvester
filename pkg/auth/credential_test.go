package auth

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Vectors from outside this package:
//   - pbkdf2: python3 hashlib.pbkdf2_hmac('sha3_512', b'Harvester-Demo-1', bytes(range(32)), 210000, 32),
//     the parameters of Rancher v2.15.3 pkg/auth/providers/local/pbkdf2.
//   - bcrypt: bcrypt.GenerateFromPassword([]byte("Legacy-Pass-1"), bcrypt.DefaultCost), the call Rancher makes.
const (
	vectorPBKDF2Salt     = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
	vectorPBKDF2Key      = "I2IqALA5eobRERfYANgADvUxA8ImwDOfjkBhgmG6o8E="
	vectorPBKDF2Password = "Harvester-Demo-1"
	vectorBcryptHash     = "$2a$10$xT2otv1FXpuuYyQHSVv7mOHKTi.uATE5nxhc0Xst7le16LdrzD4nK"
	vectorBcryptPassword = "Legacy-Pass-1"
)

func mustDecode(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	require.NoError(t, err)
	return b
}

// credentialSecret is the admin credential Secret as the migration writes it: the data of
// cattle-local-user-passwords/<admin> copied unchanged.
func credentialSecret(hash string, data map[string][]byte) *corev1.Secret {
	data["username"] = []byte("admin")
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        CredentialSecretName,
			Namespace:   "harvester-system",
			Annotations: map[string]string{PasswordHashAnnotation: hash},
		},
		Data: data,
	}
}

func TestVerifyRancherHashes(t *testing.T) {
	tests := []struct {
		name     string
		secret   *corev1.Secret
		password string
	}{
		{
			name: "pbkdf2sha3512",
			secret: credentialSecret(HashPBKDF2SHA3512, map[string][]byte{
				"password": mustDecode(t, vectorPBKDF2Key),
				"salt":     mustDecode(t, vectorPBKDF2Salt),
			}),
			password: vectorPBKDF2Password,
		},
		{
			name:     "bcrypt",
			secret:   credentialSecret(HashBcrypt, map[string][]byte{"password": []byte(vectorBcryptHash)}),
			password: vectorBcryptPassword,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := ParseCredential(tt.secret)
			require.NoError(t, err)
			assert.True(t, c.Verify(tt.password))
			assert.False(t, c.Verify(tt.password+"x"))
			assert.False(t, c.Verify(""))
		})
	}
}

func TestParseCredentialRejectsMalformedSecrets(t *testing.T) {
	valid := func() map[string][]byte {
		return map[string][]byte{"password": mustDecode(t, vectorPBKDF2Key), "salt": mustDecode(t, vectorPBKDF2Salt)}
	}
	tests := map[string]*corev1.Secret{
		"no hash annotation": credentialSecret("", valid()),
		"unknown hash":       credentialSecret("sha256", valid()),
		"pbkdf2 without salt": func() *corev1.Secret {
			d := valid()
			delete(d, "salt")
			return credentialSecret(HashPBKDF2SHA3512, d)
		}(),
		"no password": func() *corev1.Secret {
			d := valid()
			delete(d, "password")
			return credentialSecret(HashPBKDF2SHA3512, d)
		}(),
		"other username": func() *corev1.Secret {
			s := credentialSecret(HashPBKDF2SHA3512, valid())
			s.Data["username"] = []byte("root")
			return s
		}(),
	}
	for name, secret := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := ParseCredential(secret)
			assert.Error(t, err)
		})
	}
}

func TestNewCredentialSecret(t *testing.T) {
	secret, err := NewCredentialSecret("harvester-system", "admin", true)
	require.NoError(t, err)

	assert.Equal(t, "harvester-system", secret.Namespace)
	assert.Equal(t, CredentialSecretName, secret.Name)
	assert.Equal(t, corev1.SecretTypeOpaque, secret.Type)
	assert.Equal(t, HashPBKDF2SHA3512, secret.Annotations[PasswordHashAnnotation])
	assert.Equal(t, "admin", string(secret.Data["username"]))
	assert.Equal(t, "true", string(secret.Data["mustChangePassword"]))
	assert.Len(t, secret.Data["salt"], 32)
	assert.Len(t, secret.Data["password"], 32)

	c, err := ParseCredential(secret)
	require.NoError(t, err)
	assert.True(t, c.Verify("admin"))
	assert.False(t, c.Verify("Admin"))
	assert.True(t, c.MustChangePassword)

	again, err := NewCredentialSecret("harvester-system", "admin", true)
	require.NoError(t, err)
	c2, err := ParseCredential(again)
	require.NoError(t, err)
	assert.NotEqual(t, c.Digest(), c2.Digest(), "rehashing the same password must change the digest")
}
