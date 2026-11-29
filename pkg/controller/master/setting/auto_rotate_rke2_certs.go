package setting

import (
	"encoding/json"
	"fmt"

	"github.com/sirupsen/logrus"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/settings"
)

// Rancher's CAPR rotated the RKE2 certificates for auto-rotate-rke2-certs. Harvester has no
// rotation of its own yet (HEP #12072), so an enabled setting reports this error.
var errAutoRotateRKE2CertsNotSupported = fmt.Errorf("automatic RKE2 certificate rotation is %w without the embedded Rancher", errSettingNotSupported)

func (h *Handler) syncAutoRotateRKE2Certs(setting *harvesterv1.Setting) error {
	value := setting.Value
	if value == "" {
		value = setting.Default
	}
	autoRotateRKE2Certs := &settings.AutoRotateRKE2Certs{}
	if err := json.Unmarshal([]byte(value), autoRotateRKE2Certs); err != nil {
		return err
	}
	if !autoRotateRKE2Certs.Enable {
		return nil
	}

	logrus.WithField("name", setting.Name).Warn(errAutoRotateRKE2CertsNotSupported)
	return errAutoRotateRKE2CertsNotSupported
}
