package setting

import (
	"context"
	"testing"

	"github.com/rancher/wrangler/v3/pkg/apply"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

type applyInterface = apply.Apply

// recordingApply records the objects that the handler applies. Methods the handler does not
// call are left to the embedded nil interface.
type recordingApply struct {
	applyInterface
	applied []runtime.Object
}

func (a *recordingApply) WithDynamicLookup() apply.Apply { return a }
func (a *recordingApply) WithSetID(string) apply.Apply   { return a }
func (a *recordingApply) ApplyObjects(objs ...runtime.Object) error {
	a.applied = append(a.applied, objs...)
	return nil
}

func TestSyncSSLCertificateSelectsTLSStoreCertificate(t *testing.T) {
	tests := []struct {
		name       string
		value      string
		wantSecret string
		wantCert   string
	}{
		{name: "no user certificate uses Harvester's VIP certificate", value: "", wantSecret: util.IngressTLSSecretName, wantCert: "\n"},
		{name: "an empty object uses Harvester's VIP certificate", value: "{}", wantSecret: util.IngressTLSSecretName, wantCert: "\n"},
		{
			name:       "a user certificate uses tls-ingress",
			value:      `{"publicCertificate":"user-cert","privateKey":"user-key"}`,
			wantSecret: tlsIngressSecretName,
			wantCert:   "user-cert",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// rancherd's bootstrap resources create tls-ingress with an empty certificate.
			clientset := fake.NewSimpleClientset(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: tlsIngressSecretName, Namespace: util.CattleSystemNamespaceName},
				Data:       map[string][]byte{"tls.crt": []byte("\n"), "tls.key": []byte("\n")},
			})
			applied := &recordingApply{}
			h := &Handler{
				apply:       applied,
				secrets:     fakeclients.SecretClient(clientset.CoreV1().Secrets),
				secretCache: fakeclients.SecretCache(clientset.CoreV1().Secrets),
			}
			setting := &harvesterv1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.SSLCertificatesSettingName},
				Default:    "{}",
				Value:      tt.value,
			}

			require.NoError(t, h.syncSSLCertificate(setting))

			require.Len(t, applied.applied, 1)
			store := applied.applied[0].(*unstructured.Unstructured)
			assert.Equal(t, "TLSStore", store.GetKind())
			assert.Equal(t, util.CattleSystemNamespaceName, store.GetNamespace())
			assert.Equal(t, defaultTLSStoreName, store.GetName())
			secretName, _, err := unstructured.NestedString(store.Object, "spec", "defaultCertificate", "secretName")
			require.NoError(t, err)
			assert.Equal(t, tt.wantSecret, secretName)

			tlsIngress, err := clientset.CoreV1().Secrets(util.CattleSystemNamespaceName).Get(context.TODO(), tlsIngressSecretName, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tt.wantCert, string(tlsIngress.Data["tls.crt"]))
		})
	}
}
