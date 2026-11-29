package setting

import (
	"encoding/json"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/util"
)

// syncHTTPProxy gives the proxy to Longhorn backups and to Harvester. The Plan sync-rke2-proxy
// gives it to RKE2 on the nodes.
func (h *Handler) syncHTTPProxy(setting *harvesterv1.Setting) error {
	httpProxyConfig, err := parseHTTPProxy(setting)
	if err != nil {
		return err
	}
	// Add envs to the backup secret used by Longhorn backups
	backupConfig := map[string]string{
		util.HTTPProxyEnv:  httpProxyConfig.HTTPProxy,
		util.HTTPSProxyEnv: httpProxyConfig.HTTPSProxy,
		util.NoProxyEnv:    util.AddBuiltInNoProxy(httpProxyConfig.NoProxy),
	}
	if err := h.updateBackupSecret(backupConfig); err != nil {
		return err
	}

	//redeploy system services. The proxy envs will be injected by the mutation webhook.
	return h.redeployDeployment(h.namespace, "harvester")
}

func parseHTTPProxy(setting *harvesterv1.Setting) (util.HTTPProxyConfig, error) {
	var httpProxyConfig util.HTTPProxyConfig
	value := setting.Value
	if value == "" {
		value = setting.Default
		// We need to check again because `Default` is allowed to be empty
		// as well.
		if value == "" {
			value = "{}"
		}
	}
	err := json.Unmarshal([]byte(value), &httpProxyConfig)
	return httpProxyConfig, err
}
