// Package ingresscert issues the serving certificate that traefik presents for the VIP when no
// user certificate is set in the ssl-certificates setting.
package ingresscert

import (
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"time"

	"github.com/rancher/dynamiclistener/factory"
	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/rancher/wrangler/v3/pkg/relatedresource"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/harvester/harvester/pkg/config"
	"github.com/harvester/harvester/pkg/util"
)

const (
	controllerName = "harvester-ingress-cert"

	// vipConfigMapName is the harvester chart's ConfigMap that holds the VIP in key "ip".
	vipConfigMapName = "vip"

	caCommonName   = "harvester-ingress-ca"
	leafCommonName = "harvester-ingress"
	organization   = "harvester"

	// renewBefore is how long before NotAfter the leaf is reissued, as in dynamiclistener.
	renewBefore = 90 * 24 * time.Hour
)

var leafKey = util.CattleSystemNamespaceName + "/" + util.IngressTLSSecretName

type handler struct {
	vipNamespace   string
	configMapCache ctlcorev1.ConfigMapCache
	secretCache    ctlcorev1.SecretCache
	secrets        ctlcorev1.SecretClient
	enqueueAfter   func(namespace, name string, after time.Duration)
	now            func() time.Time
}

func Register(ctx context.Context, management *config.Management, options config.Options) error {
	secrets := management.CoreFactory.Core().V1().Secret()
	configMaps := management.CoreFactory.Core().V1().ConfigMap()
	h := &handler{
		vipNamespace:   options.Namespace,
		configMapCache: configMaps.Cache(),
		secretCache:    secrets.Cache(),
		secrets:        secrets,
		enqueueAfter:   secrets.EnqueueAfter,
		now:            time.Now,
	}

	secrets.OnChange(ctx, controllerName, h.OnChange)
	relatedresource.Watch(ctx, controllerName, h.resolve, secrets, configMaps, secrets)
	return nil
}

// resolve maps the VIP ConfigMap and the CA Secret to the leaf Secret.
func (h *handler) resolve(namespace, name string, _ runtime.Object) ([]relatedresource.Key, error) {
	if (namespace == h.vipNamespace && name == vipConfigMapName) ||
		(namespace == util.CattleSystemNamespaceName && name == util.IngressCASecretName) {
		return []relatedresource.Key{relatedresource.NewKey(util.CattleSystemNamespaceName, util.IngressTLSSecretName)}, nil
	}
	return nil, nil
}

func (h *handler) OnChange(key string, leaf *corev1.Secret) (*corev1.Secret, error) {
	if key != leafKey || (leaf != nil && leaf.DeletionTimestamp != nil) {
		return leaf, nil
	}

	vip, err := h.vip()
	if err != nil {
		return leaf, err
	}
	if vip == nil {
		logrus.Warnf("no valid VIP in ConfigMap %s/%s; not issuing %s", h.vipNamespace, vipConfigMapName, leafKey)
		return leaf, nil
	}

	ca, err := h.authority()
	if err != nil {
		return leaf, err
	}

	now := h.now()
	reason, renewAt := reissueReason(leaf, ca, vip, now)
	if reason == "" {
		h.enqueueAfter(util.CattleSystemNamespaceName, util.IngressTLSSecretName, renewAt.Sub(now))
		return leaf, nil
	}

	logrus.Infof("issuing %s for VIP %s: %s", leafKey, vip, reason)
	data, err := ca.issue(vip)
	if err != nil {
		return leaf, err
	}
	if leaf == nil {
		return h.secrets.Create(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: util.IngressTLSSecretName, Namespace: util.CattleSystemNamespaceName},
			Type:       corev1.SecretTypeTLS,
			Data:       data,
		})
	}
	toUpdate := leaf.DeepCopy()
	if toUpdate.Data == nil {
		toUpdate.Data = map[string][]byte{}
	}
	for k, v := range data {
		toUpdate.Data[k] = v
	}
	return h.secrets.Update(toUpdate)
}

// vip returns the VIP from the harvester chart's ConfigMap, or nil when there is no usable one.
func (h *handler) vip() (net.IP, error) {
	cm, err := h.configMapCache.Get(h.vipNamespace, vipConfigMapName)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ip := net.ParseIP(cm.Data["ip"])
	if ip == nil || ip.IsUnspecified() {
		return nil, nil
	}
	return ip, nil
}

// authority loads the CA Secret, creating it when it does not exist. An existing CA is never
// replaced: the upgrade copies Rancher's tls-rancher-internal-ca into it so that clients keep
// seeing the same chain.
func (h *handler) authority() (*authority, error) {
	secret, err := h.secretCache.Get(util.CattleSystemNamespaceName, util.IngressCASecretName)
	if apierrors.IsNotFound(err) {
		secret, err = newCASecret()
		if err != nil {
			return nil, err
		}
		logrus.Infof("creating CA %s/%s", util.CattleSystemNamespaceName, util.IngressCASecretName)
		secret, err = h.secrets.Create(secret)
	}
	if err != nil {
		return nil, err
	}
	ca, err := loadAuthority(secret)
	if err != nil {
		return nil, fmt.Errorf("CA %s/%s: %w", secret.Namespace, secret.Name, err)
	}
	return ca, nil
}

type authority struct {
	certs []*x509.Certificate
	key   crypto.Signer
}

func newCASecret() (*corev1.Secret, error) {
	key, err := factory.NewPrivateKey()
	if err != nil {
		return nil, err
	}
	cert, err := factory.NewSelfSignedCACert(key, caCommonName, organization)
	if err != nil {
		return nil, err
	}
	certPEM, keyPEM, err := factory.Marshal(cert, key)
	if err != nil {
		return nil, err
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: util.IngressCASecretName, Namespace: util.CattleSystemNamespaceName},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: certPEM, corev1.TLSPrivateKeyKey: keyPEM},
	}, nil
}

func loadAuthority(secret *corev1.Secret) (*authority, error) {
	certs, key, err := factory.LoadCAChain(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return nil, err
	}
	if len(certs) == 0 || !certs[0].IsCA {
		return nil, fmt.Errorf("%s does not start with a CA certificate", corev1.TLSCertKey)
	}
	return &authority{certs: certs, key: key}, nil
}

// issue signs a new leaf for vip and returns the Secret data: the leaf and the CA chain in
// tls.crt, and the leaf key in tls.key.
func (a *authority) issue(vip net.IP) (map[string][]byte, error) {
	key, err := factory.NewPrivateKey()
	if err != nil {
		return nil, err
	}
	cert, err := factory.NewSignedCert(key, a.certs[0], a.key, leafCommonName, []string{organization}, nil, []net.IP{vip})
	if err != nil {
		return nil, err
	}
	keyPEM, certPEM, err := factory.MarshalChain(key, append([]*x509.Certificate{cert}, a.certs...)...)
	if err != nil {
		return nil, err
	}
	return map[string][]byte{corev1.TLSCertKey: certPEM, corev1.TLSPrivateKeyKey: keyPEM}, nil
}

// reissueReason says why the leaf in secret must be issued again, or returns "" and the time
// to renew it.
func reissueReason(secret *corev1.Secret, ca *authority, vip net.IP, now time.Time) (string, time.Time) {
	if secret == nil {
		return "the Secret does not exist", time.Time{}
	}
	pair, err := tls.X509KeyPair(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return fmt.Sprintf("the key pair is unusable: %v", err), time.Time{}
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return fmt.Sprintf("the certificate is unusable: %v", err), time.Time{}
	}

	roots := x509.NewCertPool()
	for _, c := range ca.certs {
		roots.AddCert(c)
	}
	opts := x509.VerifyOptions{Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	if _, err := leaf.Verify(opts); err != nil {
		return fmt.Sprintf("the certificate does not verify against the CA: %v", err), time.Time{}
	}
	if len(leaf.DNSNames) != 0 || len(leaf.IPAddresses) != 1 || !leaf.IPAddresses[0].Equal(vip) {
		return fmt.Sprintf("the certificate is for DNS %v IP %v, not the VIP", leaf.DNSNames, leaf.IPAddresses), time.Time{}
	}

	// A short lifetime renews at a third of it, so a renewed leaf never needs renewing at once.
	renewAt := leaf.NotAfter.Add(-min(renewBefore, leaf.NotAfter.Sub(leaf.NotBefore)/3))
	if !now.Before(renewAt) {
		return fmt.Sprintf("the certificate expires at %s", leaf.NotAfter.UTC().Format(time.RFC3339)), time.Time{}
	}
	return "", renewAt
}
