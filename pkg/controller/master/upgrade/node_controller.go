package upgrade

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"

	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
)

// nodeHandler wakes the node phase of the latest upgrade when a node that waits for its reboot
// changes, so the upgrade sees the node come back with the new OS image.
type nodeHandler struct {
	namespace      string
	upgradeCache   ctlharvesterv1.UpgradeCache
	enqueueUpgrade func(namespace, name string)
}

func (h *nodeHandler) OnChanged(_ string, node *corev1.Node) (*corev1.Node, error) {
	if node == nil || node.DeletionTimestamp != nil {
		return node, nil
	}
	if _, ok := node.Annotations[harvesterNodePendingOSImage]; !ok {
		return node, nil
	}

	upgrades, err := h.upgradeCache.List(h.namespace, labels.Set{harvesterLatestUpgradeLabel: "true"}.AsSelector())
	if err != nil {
		return node, err
	}
	for _, upgrade := range upgrades {
		h.enqueueUpgrade(upgrade.Namespace, upgrade.Name)
	}
	return node, nil
}
