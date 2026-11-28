package readyz

import (
	"testing"

	"github.com/harvester/go-common/common"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util/fakeclients"
	longhornTypes "github.com/longhorn/longhorn-manager/types"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	kubevirtv1 "kubevirt.io/api/core/v1"
)

func TestClusterReady(t *testing.T) {
	readyCondition := corev1.PodCondition{
		Type:   corev1.PodReady,
		Status: corev1.ConditionTrue,
	}
	notReadyCondition := corev1.PodCondition{
		Type:   corev1.PodReady,
		Status: corev1.ConditionFalse,
	}

	controlPlaneLabels := map[string]string{
		"node-role.kubernetes.io/control-plane": "true",
		"node-role.kubernetes.io/etcd":          "true",
	}
	witnessLabels := map[string]string{"node-role.kubernetes.io/etcd": "true"}
	readyControlPlane := []*corev1.Node{
		buildMockNode("cp-1", controlPlaneLabels, corev1.ConditionTrue, ""),
		buildMockNode("witness-1", witnessLabels, corev1.ConditionTrue, "complete"),
	}

	longhornLabels := labels.Set(longhornTypes.GetManagerLabels())
	virtControllerLabels := labels.Set{kubevirtv1.AppLabel: "virt-controller"}
	readyPods := []*corev1.Pod{
		buildMockPod("longhorn-manager-1", common.LonghornSystemNamespaceName, longhornLabels, corev1.PodRunning, []corev1.PodCondition{readyCondition}),
		buildMockPod("virt-controller-1", common.HarvesterSystemNamespaceName, virtControllerLabels, corev1.PodRunning, []corev1.PodCondition{readyCondition}),
	}

	tests := []struct {
		name                string
		nodes               []*corev1.Node
		pods                []*corev1.Pod
		expectedReady       bool
		expectedMsgContains string
	}{
		{
			name:                "No control-plane node",
			nodes:               []*corev1.Node{buildMockNode("worker-1", nil, corev1.ConditionTrue, "")},
			pods:                readyPods,
			expectedReady:       false,
			expectedMsgContains: "no control-plane node found",
		},
		{
			name: "Control-plane node not ready",
			nodes: []*corev1.Node{
				buildMockNode("cp-1", controlPlaneLabels, corev1.ConditionTrue, ""),
				buildMockNode("cp-2", controlPlaneLabels, corev1.ConditionFalse, ""),
			},
			pods:                readyPods,
			expectedReady:       false,
			expectedMsgContains: "control-plane node cp-2 is not ready",
		},
		{
			name: "Witness node not ready",
			nodes: []*corev1.Node{
				buildMockNode("cp-1", controlPlaneLabels, corev1.ConditionTrue, ""),
				buildMockNode("witness-1", witnessLabels, corev1.ConditionUnknown, ""),
			},
			pods:                readyPods,
			expectedReady:       false,
			expectedMsgContains: "control-plane node witness-1 is not ready",
		},
		{
			name: "Control-plane node without a Ready condition",
			nodes: []*corev1.Node{{
				ObjectMeta: metav1.ObjectMeta{Name: "cp-1", Labels: controlPlaneLabels},
			}},
			pods:                readyPods,
			expectedReady:       false,
			expectedMsgContains: "control-plane node cp-1 is not ready",
		},
		{
			name: "Promotion running",
			nodes: append([]*corev1.Node{
				buildMockNode("worker-1", nil, corev1.ConditionTrue, "running"),
			}, readyControlPlane...),
			pods:                readyPods,
			expectedReady:       false,
			expectedMsgContains: "node worker-1 promotion is running",
		},
		{
			name: "Promotion failed",
			nodes: append([]*corev1.Node{
				buildMockNode("worker-1", nil, corev1.ConditionTrue, "failed"),
			}, readyControlPlane...),
			pods:                readyPods,
			expectedReady:       false,
			expectedMsgContains: "node worker-1 promotion is failed",
		},
		{
			name: "Unready worker and completed promotion do not block",
			nodes: append([]*corev1.Node{
				buildMockNode("worker-1", nil, corev1.ConditionFalse, ""),
				buildMockNode("worker-2", nil, corev1.ConditionTrue, "complete"),
			}, readyControlPlane...),
			pods:                readyPods,
			expectedReady:       true,
			expectedMsgContains: "",
		},
		{
			name:                "No longhorn manager pods",
			nodes:               readyControlPlane,
			pods:                []*corev1.Pod{},
			expectedReady:       false,
			expectedMsgContains: "longhorn-manager pods not ready",
		},
		{
			name:  "Longhorn manager pod not ready",
			nodes: readyControlPlane,
			pods: []*corev1.Pod{
				buildMockPod("longhorn-manager-1", common.LonghornSystemNamespaceName, longhornLabels, corev1.PodPending, []corev1.PodCondition{notReadyCondition}),
			},
			expectedReady:       false,
			expectedMsgContains: "longhorn-manager pods not ready",
		},
		{
			name:  "Virt controller pods not ready",
			nodes: readyControlPlane,
			pods: []*corev1.Pod{
				buildMockPod("longhorn-manager-1", common.LonghornSystemNamespaceName, longhornLabels, corev1.PodRunning, []corev1.PodCondition{readyCondition}),
				buildMockPod("virt-controller-1", common.HarvesterSystemNamespaceName, virtControllerLabels, corev1.PodPending, []corev1.PodCondition{notReadyCondition}),
			},
			expectedReady:       false,
			expectedMsgContains: "virt-controller pods not ready",
		},
		{
			name:                "All components ready - single pods",
			nodes:               readyControlPlane,
			pods:                readyPods,
			expectedReady:       true,
			expectedMsgContains: "",
		},
		{
			name:  "All components ready - multiple pods with some not ready",
			nodes: readyControlPlane,
			pods: []*corev1.Pod{
				buildMockPod("longhorn-manager-1", common.LonghornSystemNamespaceName, longhornLabels, corev1.PodRunning, []corev1.PodCondition{readyCondition}),
				buildMockPod("longhorn-manager-2", common.LonghornSystemNamespaceName, longhornLabels, corev1.PodPending, []corev1.PodCondition{notReadyCondition}),
				buildMockPod("virt-controller-1", common.HarvesterSystemNamespaceName, virtControllerLabels, corev1.PodRunning, []corev1.PodCondition{readyCondition}),
				buildMockPod("virt-controller-2", common.HarvesterSystemNamespaceName, virtControllerLabels, corev1.PodFailed, []corev1.PodCondition{notReadyCondition}),
			},
			expectedReady:       true,
			expectedMsgContains: "",
		},
		{
			name:  "Pod running but missing PodReady condition",
			nodes: readyControlPlane,
			pods: []*corev1.Pod{
				buildMockPod("longhorn-manager-1", common.LonghornSystemNamespaceName, longhornLabels, corev1.PodRunning, []corev1.PodCondition{readyCondition}),
				buildMockPod("virt-controller-1", common.HarvesterSystemNamespaceName, virtControllerLabels, corev1.PodRunning, []corev1.PodCondition{
					{Type: "Initialized", Status: corev1.ConditionTrue},
					{Type: "ContainersReady", Status: corev1.ConditionTrue},
				}),
			},
			expectedReady:       false,
			expectedMsgContains: "virt-controller pods not ready",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset()

			for _, pod := range tt.pods {
				err := clientset.Tracker().Add(pod)
				assert.Nil(t, err, "Mock pod should add into fake controller tracker")
			}
			for _, node := range tt.nodes {
				err := clientset.Tracker().Add(node)
				assert.Nil(t, err, "Mock node should add into fake controller tracker")
			}

			handler := NewReadyzHandler(
				fakeclients.PodCache(clientset.CoreV1().Pods),
				fakeclients.NodeCache(clientset.CoreV1().Nodes),
			)
			ready, msg := handler.clusterReady()
			assert.Equal(t, tt.expectedReady, ready, "Ready status should match expected")
			if tt.expectedMsgContains != "" {
				assert.Contains(t, msg, tt.expectedMsgContains, "Message should contain expected substring")
			} else {
				assert.Empty(t, msg, "Message should be empty when cluster is ready")
			}
		})
	}
}

func buildMockPod(name, namespace string, labels map[string]string, phase corev1.PodPhase, conditions []corev1.PodCondition) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    labels,
		},
		Status: corev1.PodStatus{
			Phase:      phase,
			Conditions: conditions,
		},
	}
}

func buildMockNode(name string, labels map[string]string, ready corev1.ConditionStatus, promoteStatus string) *corev1.Node {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Labels:      labels,
			Annotations: map[string]string{},
		},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}},
		},
	}
	if promoteStatus != "" {
		node.Annotations["harvesterhci.io/promote-status"] = promoteStatus
	}
	return node
}
