package readyz

import (
	"fmt"
	"time"

	"github.com/harvester/go-common/common"
	harvesterServer "github.com/harvester/harvester/pkg/server/http"
	"github.com/harvester/harvester/pkg/util"
	longhornTypes "github.com/longhorn/longhorn-manager/types"
	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	kubevirtv1 "kubevirt.io/api/core/v1"
)

type ReadyzHandler struct {
	podCache  ctlcorev1.PodCache
	nodeCache ctlcorev1.NodeCache
}

func NewReadyzHandler(podCache ctlcorev1.PodCache, nodeCache ctlcorev1.NodeCache) *ReadyzHandler {
	return &ReadyzHandler{
		podCache:  podCache,
		nodeCache: nodeCache,
	}
}

func (h *ReadyzHandler) Do(ctx *harvesterServer.Ctx) (harvesterServer.ResponseBody, error) {
	ready, msg := h.clusterReady()
	timestamp := time.Now().UTC().Format(time.RFC3339)

	if !ready {
		logrus.Debugf("Cluster not ready: %s", msg)
		ctx.SetStatusOK()
		return map[string]any{
			"ready":     false,
			"msg":       msg,
			"timestamp": timestamp,
		}, nil
	}

	ctx.SetStatusOK()
	return map[string]any{
		"ready":     true,
		"timestamp": timestamp,
	}, nil
}

func (h *ReadyzHandler) clusterReady() (bool, string) {
	if ready, msg := h.controlPlaneReady(); !ready {
		return false, msg
	}

	if ready, msg := h.longhornReady(); !ready {
		return false, msg
	}

	if ready, msg := h.kubevirtReady(); !ready {
		return false, msg
	}

	return true, ""
}

// controlPlaneReady requires every control-plane and etcd node to be Ready, and no
// node promotion to be running or failed.
func (h *ReadyzHandler) controlPlaneReady() (bool, string) {
	nodes, err := h.nodeCache.List(labels.Everything())
	if err != nil {
		logrus.Debugf("failed to list nodes: %s", err.Error())
		return false, "failed to list nodes"
	}

	controlPlaneNodes := 0
	for _, node := range nodes {
		if util.IsPromoteStatusIn(node, util.PromoteStatusRunning, util.PromoteStatusFailed) {
			return false, fmt.Sprintf("node %s promotion is %s", node.Name, node.Annotations[util.HarvesterPromoteStatusAnnotationKey])
		}
		if node.Labels[util.KubeControlPlaneNodeLabelKey] != "true" && node.Labels[util.KubeEtcdNodeLabelKey] != "true" {
			continue
		}
		controlPlaneNodes++
		if ready := util.FindNodeStatusCondition(node.Status.Conditions, corev1.NodeReady); ready == nil || ready.Status != corev1.ConditionTrue {
			return false, fmt.Sprintf("control-plane node %s is not ready", node.Name)
		}
	}

	if controlPlaneNodes == 0 {
		return false, "no control-plane node found"
	}
	return true, ""
}

func (h *ReadyzHandler) longhornReady() (bool, string) {
	longhornManagerSelector := labels.SelectorFromSet(labels.Set(longhornTypes.GetManagerLabels()))
	longhornPods, err := h.podCache.List(common.LonghornSystemNamespaceName, longhornManagerSelector)
	if err != nil {
		logrus.Debugf("failed to check longhorn-manager pods: %s", err.Error())
		return false, "failed to check longhorn-manager pods"
	}

	if !hasAtLeastOneReadyPod(longhornPods) {
		return false, "longhorn-manager pods not ready"
	}

	return true, ""
}

func (h *ReadyzHandler) kubevirtReady() (bool, string) {
	virtControllerSelector := labels.SelectorFromSet(labels.Set{kubevirtv1.AppLabel: "virt-controller"})
	virtPods, err := h.podCache.List(common.HarvesterSystemNamespaceName, virtControllerSelector)
	if err != nil {
		logrus.Debugf("failed to check virt-controller pods: %s", err.Error())
		return false, "failed to check virt-controller pods"
	}

	if !hasAtLeastOneReadyPod(virtPods) {
		return false, "virt-controller pods not ready"
	}

	return true, ""
}

func hasAtLeastOneReadyPod(pods []*corev1.Pod) bool {
	for _, pod := range pods {
		if pod.Status.Phase == corev1.PodRunning && isPodReadyConditionTrue(pod) {
			return true
		}
	}
	return false
}

func isPodReadyConditionTrue(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}
