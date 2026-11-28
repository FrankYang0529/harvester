package ingresscert

import (
	"context"
	"crypto/x509"
	"net"
	"testing"
	"time"

	"github.com/rancher/dynamiclistener/cert"
	"github.com/rancher/dynamiclistener/factory"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

const harvesterNamespace = "harvester-system"

type fixture struct {
	clientset *fake.Clientset
	h         *handler
	now       time.Time
	requeues  []time.Duration
}

func newFixture(t *testing.T, objects ...runtime.Object) *fixture {
	t.Helper()
	f := &fixture{clientset: fake.NewSimpleClientset(objects...), now: time.Now()}
	f.h = &handler{
		vipNamespace:   harvesterNamespace,
		configMapCache: fakeclients.ConfigmapCache(f.clientset.CoreV1().ConfigMaps),
		secretCache:    fakeclients.SecretCache(f.clientset.CoreV1().Secrets),
		secrets:        fakeclients.SecretClient(f.clientset.CoreV1().Secrets),
		enqueueAfter:   func(_, _ string, after time.Duration) { f.requeues = append(f.requeues, after) },
		now:            func() time.Time { return f.now },
	}
	return f
}

func vipConfigMap(ip string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: vipConfigMapName, Namespace: harvesterNamespace},
		Data:       map[string]string{"enabled": "true", "mode": "dhcp", "ip": ip},
	}
}

func (f *fixture) secret(t *testing.T, name string) *corev1.Secret {
	t.Helper()
	s, err := f.clientset.CoreV1().Secrets(util.CattleSystemNamespaceName).Get(context.TODO(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return s
}

// reconcile runs the handler the way the controller does: on the current leaf, or on nil.
func (f *fixture) reconcile(t *testing.T) {
	t.Helper()
	leaf, err := f.clientset.CoreV1().Secrets(util.CattleSystemNamespaceName).Get(context.TODO(), util.IngressTLSSecretName, metav1.GetOptions{})
	if err != nil {
		leaf = nil
	}
	_, err = f.h.OnChange(leafKey, leaf)
	require.NoError(t, err)
}

func (f *fixture) setVIP(t *testing.T, ip string) {
	t.Helper()
	_, err := f.clientset.CoreV1().ConfigMaps(harvesterNamespace).Update(context.TODO(), vipConfigMap(ip), metav1.UpdateOptions{})
	require.NoError(t, err)
}

// served returns the leaf certificate and the chain that traefik would send.
func served(t *testing.T, secret *corev1.Secret) (*x509.Certificate, []*x509.Certificate) {
	t.Helper()
	assert.Equal(t, corev1.SecretTypeTLS, secret.Type)
	chain, err := cert.ParseCertsPEM(secret.Data[corev1.TLSCertKey])
	require.NoError(t, err)
	require.NotEmpty(t, chain)
	_, err = cert.ParsePrivateKeyPEM(secret.Data[corev1.TLSPrivateKeyKey])
	require.NoError(t, err)
	return chain[0], chain[1:]
}

func caCert(t *testing.T, secret *corev1.Secret) *x509.Certificate {
	t.Helper()
	certs, err := cert.ParseCertsPEM(secret.Data[corev1.TLSCertKey])
	require.NoError(t, err)
	return certs[0]
}

func verifies(leaf, ca *x509.Certificate, at time.Time) error {
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	_, err := leaf.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: at, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	return err
}

func TestIssuesLeafForVIP(t *testing.T) {
	f := newFixture(t, vipConfigMap("192.168.1.100"))

	f.reconcile(t)

	ca := caCert(t, f.secret(t, util.IngressCASecretName))
	assert.True(t, ca.IsCA)
	leaf, chain := served(t, f.secret(t, util.IngressTLSSecretName))
	assert.Equal(t, []string(nil), leaf.DNSNames)
	require.Len(t, leaf.IPAddresses, 1)
	assert.True(t, leaf.IPAddresses[0].Equal(net.ParseIP("192.168.1.100")))
	assert.NoError(t, verifies(leaf, ca, f.now))
	require.Len(t, chain, 1, "tls.crt carries the CA after the leaf")
	assert.True(t, chain[0].Equal(ca))
}

func TestUnchangedLeafIsKeptAndRequeuedForRenewal(t *testing.T) {
	f := newFixture(t, vipConfigMap("192.168.1.100"))
	f.reconcile(t)
	before := f.secret(t, util.IngressTLSSecretName)
	leaf, _ := served(t, before)
	f.requeues = nil

	f.reconcile(t)

	assert.Equal(t, before.ResourceVersion, f.secret(t, util.IngressTLSSecretName).ResourceVersion)
	require.Len(t, f.requeues, 1)
	assert.Equal(t, leaf.NotAfter.Add(-renewBefore).Sub(f.now), f.requeues[0])
}

func TestReissuesLeafWhenVIPChanges(t *testing.T) {
	f := newFixture(t, vipConfigMap("192.168.1.100"))
	f.reconcile(t)
	caBefore := f.secret(t, util.IngressCASecretName)

	f.setVIP(t, "192.168.1.200")
	f.reconcile(t)

	leaf, _ := served(t, f.secret(t, util.IngressTLSSecretName))
	require.Len(t, leaf.IPAddresses, 1)
	assert.True(t, leaf.IPAddresses[0].Equal(net.ParseIP("192.168.1.200")))
	assert.Equal(t, caBefore.ResourceVersion, f.secret(t, util.IngressCASecretName).ResourceVersion, "a VIP change keeps the CA")
}

func TestReusesExistingCA(t *testing.T) {
	// The upgrade copies Rancher's tls-rancher-internal-ca into the CA Secret before Harvester runs.
	key, err := factory.NewPrivateKey()
	require.NoError(t, err)
	rancherCA, err := factory.NewSelfSignedCACert(key, "dynamiclistener-ca@1700000000", "dynamiclistener-org")
	require.NoError(t, err)
	certPEM, keyPEM, err := factory.Marshal(rancherCA, key)
	require.NoError(t, err)
	existing := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: util.IngressCASecretName, Namespace: util.CattleSystemNamespaceName},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: certPEM, corev1.TLSPrivateKeyKey: keyPEM},
	}
	f := newFixture(t, vipConfigMap("10.0.0.10"), existing)

	f.reconcile(t)

	ca := f.secret(t, util.IngressCASecretName)
	assert.Equal(t, certPEM, ca.Data[corev1.TLSCertKey])
	assert.Equal(t, keyPEM, ca.Data[corev1.TLSPrivateKeyKey])
	leaf, chain := served(t, f.secret(t, util.IngressTLSSecretName))
	assert.NoError(t, verifies(leaf, rancherCA, f.now))
	require.Len(t, chain, 1)
	assert.True(t, chain[0].Equal(rancherCA))
}

func TestInvalidCAIsNotReplaced(t *testing.T) {
	broken := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: util.IngressCASecretName, Namespace: util.CattleSystemNamespaceName},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: []byte("not a cert"), corev1.TLSPrivateKeyKey: []byte("not a key")},
	}
	f := newFixture(t, vipConfigMap("10.0.0.10"), broken)

	_, err := f.h.OnChange(leafKey, nil)

	assert.Error(t, err)
	assert.Equal(t, []byte("not a cert"), f.secret(t, util.IngressCASecretName).Data[corev1.TLSCertKey])
	_, err = f.clientset.CoreV1().Secrets(util.CattleSystemNamespaceName).Get(context.TODO(), util.IngressTLSSecretName, metav1.GetOptions{})
	assert.Error(t, err, "no leaf without a usable CA")
}

func TestReissuesLeafWhenCAChanges(t *testing.T) {
	f := newFixture(t, vipConfigMap("10.0.0.10"))
	f.reconcile(t)

	replacement, err := newCASecret()
	require.NoError(t, err)
	_, err = f.clientset.CoreV1().Secrets(util.CattleSystemNamespaceName).Update(context.TODO(), replacement, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.reconcile(t)

	leaf, _ := served(t, f.secret(t, util.IngressTLSSecretName))
	assert.NoError(t, verifies(leaf, caCert(t, replacement), f.now))
}

func TestRenewsLeafBeforeExpiry(t *testing.T) {
	f := newFixture(t, vipConfigMap("10.0.0.10"))
	f.reconcile(t)
	first, _ := served(t, f.secret(t, util.IngressTLSSecretName))

	f.now = first.NotAfter.Add(-renewBefore).Add(-time.Minute)
	f.reconcile(t)
	notYet, _ := served(t, f.secret(t, util.IngressTLSSecretName))
	assert.Equal(t, first.SerialNumber, notYet.SerialNumber, "not renewed before the renewal time")

	f.now = first.NotAfter.Add(-renewBefore).Add(time.Minute)
	f.reconcile(t)
	renewed, _ := served(t, f.secret(t, util.IngressTLSSecretName))
	assert.NotEqual(t, first.SerialNumber, renewed.SerialNumber)
}

func TestNoVIPIssuesNothing(t *testing.T) {
	for name, objects := range map[string][]runtime.Object{
		"no ConfigMap":    nil,
		"empty ip":        {vipConfigMap("")},
		"unspecified ip":  {vipConfigMap("0.0.0.0")},
		"ip is not an IP": {vipConfigMap("harvester.example.com")},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, objects...)

			_, err := f.h.OnChange(leafKey, nil)

			require.NoError(t, err)
			secrets, err := f.clientset.CoreV1().Secrets(util.CattleSystemNamespaceName).List(context.TODO(), metav1.ListOptions{})
			require.NoError(t, err)
			assert.Empty(t, secrets.Items)
		})
	}
}

func TestIgnoresOtherSecrets(t *testing.T) {
	f := newFixture(t, vipConfigMap("10.0.0.10"))

	_, err := f.h.OnChange(util.CattleSystemNamespaceName+"/tls-rancher-internal", nil)

	require.NoError(t, err)
	secrets, err := f.clientset.CoreV1().Secrets(util.CattleSystemNamespaceName).List(context.TODO(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, secrets.Items)
}

func TestResolveMapsVIPAndCAToLeaf(t *testing.T) {
	f := newFixture(t)
	leaf := []string{util.CattleSystemNamespaceName + "/" + util.IngressTLSSecretName}

	for _, tt := range []struct {
		namespace, name string
		want            []string
	}{
		{harvesterNamespace, vipConfigMapName, leaf},
		{util.CattleSystemNamespaceName, util.IngressCASecretName, leaf},
		{util.CattleSystemNamespaceName, "tls-rancher-internal-ca", nil},
		{"default", vipConfigMapName, nil},
	} {
		keys, err := f.h.resolve(tt.namespace, tt.name, nil)
		require.NoError(t, err)
		var got []string
		for _, k := range keys {
			got = append(got, k.Namespace+"/"+k.Name)
		}
		assert.Equal(t, tt.want, got, "%s/%s", tt.namespace, tt.name)
	}
}
