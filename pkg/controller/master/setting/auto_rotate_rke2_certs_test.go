package setting

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

// An enabled auto-rotate-rke2-certs shows that it is not supported, and is not retried.
func TestAutoRotateRKE2CertsIsNotSupported(t *testing.T) {
	for _, tc := range []struct {
		value      string
		configured string
		message    string
	}{
		{value: `{"enable":true,"expiringInHours":240}`, configured: "False", message: "automatic RKE2 certificate rotation is not supported without the embedded Rancher"},
		{value: `{"enable":false,"expiringInHours":240}`, configured: "True"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			setting := &harvesterv1.Setting{
				ObjectMeta: metav1.ObjectMeta{Name: settings.AutoRotateRKE2CertsSettingName},
				Default:    settings.InitAutoRotateRKE2Certs(),
				Value:      tc.value,
			}
			cs := fake.NewSimpleClientset(setting)
			h := &Handler{settings: fakeclients.HarvesterSettingClient(cs.HarvesterhciV1beta1().Settings)}
			previous := syncers
			t.Cleanup(func() { syncers = previous })
			syncers = map[string]syncerFunc{settings.AutoRotateRKE2CertsSettingName: h.syncAutoRotateRKE2Certs}

			_, err := h.settingOnChanged(setting.Name, setting)
			require.NoError(t, err)
			updated, err := cs.HarvesterhciV1beta1().Settings().Get(context.Background(), setting.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tc.configured, harvesterv1.SettingConfigured.GetStatus(updated))
			assert.Equal(t, tc.message, harvesterv1.SettingConfigured.GetMessage(updated))
		})
	}
}
