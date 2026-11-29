package upgrade

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubevirtv1 "kubevirt.io/api/core/v1"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	fake "github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/drainhelper"
	"github.com/harvester/harvester/pkg/util/fakeclients"
	werror "github.com/harvester/harvester/pkg/webhook/error"
)

const (
	node1 = "node1"
	node2 = "node2"
)

func Test_isNodeMembershipSettled(t *testing.T) {
	const kubeletVersion = "v1.36.6+rke2r1"
	newNode := func(name string, labels, annotations map[string]string) *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels, Annotations: annotations},
			Status:     corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{KubeletVersion: kubeletVersion}},
		}
	}
	etcdLabels := map[string]string{"node-role.kubernetes.io/etcd": "true", "node-role.kubernetes.io/control-plane": "true"}
	witnessLabels := map[string]string{"node-role.kubernetes.io/etcd": "true"}
	member := func(name string) map[string]string {
		return map[string]string{"etcd.rke2.cattle.io/node-name": name + "-1a2b3c4d"}
	}
	settled := func() []*corev1.Node {
		return []*corev1.Node{
			newNode("cp-1", etcdLabels, member("cp-1")),
			newNode("witness-1", witnessLabels, map[string]string{
				"etcd.rke2.cattle.io/node-name":  "witness-1-5e6f7a8b",
				"harvesterhci.io/promote-status": "complete",
			}),
			newNode("worker-1", nil, nil),
		}
	}

	tests := []struct {
		name       string
		nodes      func() []*corev1.Node
		badRequest string
	}{
		{
			name:  "members, a promoted witness and a worker on one kubelet version",
			nodes: settled,
		},
		{
			name: "etcd node that has not joined etcd",
			nodes: func() []*corev1.Node {
				return append(settled(), newNode("cp-2", etcdLabels, nil))
			},
			badRequest: "node cp-2 has no etcd.rke2.cattle.io/node-name annotation",
		},
		{
			name: "pending etcd member removal",
			nodes: func() []*corev1.Node {
				nodes := settled()
				nodes[0].Annotations["etcd.rke2.cattle.io/remove"] = "true"
				return nodes
			},
			badRequest: "node cp-1 has a pending etcd member removal",
		},
		{
			name: "promotion in progress",
			nodes: func() []*corev1.Node {
				return append(settled(), newNode("worker-2", nil, map[string]string{"harvesterhci.io/promote-status": "running"}))
			},
			badRequest: "node worker-2 is being promoted",
		},
		{
			name: "kubelet versions differ",
			nodes: func() []*corev1.Node {
				nodes := settled()
				nodes[2].Status.NodeInfo.KubeletVersion = "v1.35.4+rke2r1"
				return nodes
			},
			badRequest: "node worker-1 runs kubelet v1.35.4+rke2r1 but node cp-1 runs v1.36.6+rke2r1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := isNodeMembershipSettled(tc.nodes())
			if tc.badRequest == "" {
				assert.NoError(t, err)
				return
			}
			var admitErr werror.AdmitError
			require.ErrorAs(t, err, &admitErr)
			assert.Equal(t, metav1.StatusReasonBadRequest, admitErr.AsResult().Reason)
			assert.Contains(t, err.Error(), tc.badRequest)
		})
	}

	t.Run("no node listed", func(t *testing.T) {
		var admitErr werror.AdmitError
		require.ErrorAs(t, isNodeMembershipSettled(nil), &admitErr)
		assert.Equal(t, metav1.StatusReasonInternalError, admitErr.AsResult().Reason)
	})
}

func TestUpgradeValidator_validatePauseMapAnnotation(t *testing.T) {
	givenNodes := []*corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-0",
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-1",
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-2",
			},
		},
	}

	var testCases = []struct {
		name      string
		upgrade   *harvesterv1.Upgrade
		expectErr bool
	}{
		{
			name: "empty string",
			upgrade: &harvesterv1.Upgrade{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						util.AnnotationNodeUpgradePauseMap: "",
					},
				},
			},
			expectErr: true,
		},
		{
			name: "bad json string",
			upgrade: &harvesterv1.Upgrade{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						util.AnnotationNodeUpgradePauseMap: "{\"node-0\"}",
					},
				},
			},
			expectErr: true,
		},
		{
			name: "empty pause map",
			upgrade: &harvesterv1.Upgrade{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						util.AnnotationNodeUpgradePauseMap: "{}",
					},
				},
			},
			expectErr: false,
		},
		{
			name: "unpause nodes in pause map",
			upgrade: &harvesterv1.Upgrade{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						util.AnnotationNodeUpgradePauseMap: "{\"node-0\":\"unpause\",\"node-1\":\"pause\"}",
					},
				},
			},
			expectErr: false,
		},
		{
			name: "invalid desire action for nodes in pause map",
			upgrade: &harvesterv1.Upgrade{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						util.AnnotationNodeUpgradePauseMap: "{\"node-0\":\"pause\",\"node-1\":\"restart\"}",
					},
				},
			},
			expectErr: true,
		},
		{
			name: "nodes in pause map are a subset of cluster nodes",
			upgrade: &harvesterv1.Upgrade{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						util.AnnotationNodeUpgradePauseMap: "{\"node-0\":\"pause\"}",
					},
				},
			},
			expectErr: false,
		},
		{
			name: "some nodes in pause map do not exist",
			upgrade: &harvesterv1.Upgrade{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						util.AnnotationNodeUpgradePauseMap: "{\"node-0\":\"pause\",\"node-100\":\"pause\"}",
					},
				},
			},
			expectErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			nodes := make([]runtime.Object, 0, len(givenNodes))
			for _, node := range givenNodes {
				nodes = append(nodes, node)
			}
			clientset := fake.NewSimpleClientset(nodes...)
			validator := &upgradeValidator{
				nodes: fakeclients.NodeCache(clientset.CoreV1().Nodes),
			}

			err := validator.validatePauseMapAnnotation(tc.upgrade)

			assert.Equal(t, tc.expectErr, err != nil, tc.name)
		})
	}
}

func getTestAddon(enabled bool) *harvesterv1.Addon {
	return &harvesterv1.Addon{
		ObjectMeta: metav1.ObjectMeta{
			Name: "addon1",
		},
		Spec: harvesterv1.AddonSpec{
			Repo:          "repo1",
			Chart:         "chart1",
			Version:       "version1",
			Enabled:       enabled,
			ValuesContent: "sample",
		},
	}
}

func setAddonState(addon *harvesterv1.Addon, state harvesterv1.AddonState) {
	if addon == nil {
		return
	}
	addon.Status.Status = state
}

func Test_validateAddons(t *testing.T) {
	var testCases = []struct {
		name          string
		enabled       bool
		addonState    harvesterv1.AddonState
		expectedError bool
	}{
		{
			name:          "good: addon is enabled, and deployed",
			enabled:       true,
			expectedError: false,
			addonState:    harvesterv1.AddonDeployed,
		},
		{
			name:          "bad: addon is enabled, but with no state",
			enabled:       true,
			expectedError: true,
		},
		{
			name:          "bad: addon is enabled, but with enabling state",
			enabled:       true,
			expectedError: true,
			addonState:    harvesterv1.AddonEnabling,
		},
		{
			name:          "bad: addon is enabled, but with init state",
			enabled:       true,
			expectedError: true,
			addonState:    harvesterv1.AddonInitState,
		},
		{
			name:          "bad: addon is enabled, but with updating state",
			enabled:       true,
			expectedError: true,
			addonState:    harvesterv1.AddonUpdating,
		},
		{
			name:          "bad: addon is enabled, but with invalid state",
			enabled:       true,
			expectedError: true,
			addonState:    "invalid",
		},
		{
			name:          "good: addon is disabled, no state, it is from initial",
			enabled:       false,
			expectedError: false,
		},
		{
			name:          "good: addon is disabled, and with disabled state",
			enabled:       false,
			expectedError: false,
			addonState:    harvesterv1.AddonDisabled,
		},
		{
			name:          "bad: addon is disabled, but with disabling state",
			enabled:       false,
			expectedError: true,
			addonState:    harvesterv1.AddonDisabling,
		},
		{
			name:          "bad: addon is disabled, but with invalid state",
			enabled:       false,
			expectedError: true,
			addonState:    "invalid",
		},
	}

	for _, tc := range testCases {
		clientset := fake.NewSimpleClientset()
		fakeAddonCache := fakeclients.AddonCache(clientset.HarvesterhciV1beta1().Addons)

		validator := NewValidator(nil, fakeAddonCache, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil).(*upgradeValidator)
		addon := getTestAddon(tc.enabled)
		if tc.addonState != "" {
			setAddonState(addon, tc.addonState)
		}
		err := clientset.Tracker().Add(addon)
		assert.Nil(t, err)

		err = validator.checkAddons()
		if tc.expectedError {
			assert.NotNil(t, err, tc.name)
		} else {
			assert.Nil(t, err, tc.name)
		}
	}
}

func TestUpgradeValidator_checkStaleHotplugVolumes(t *testing.T) {
	newNode := func(name string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	hotplugVolume := func(name, claimName string) kubevirtv1.Volume {
		return kubevirtv1.Volume{
			Name: name,
			VolumeSource: kubevirtv1.VolumeSource{
				PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{
					PersistentVolumeClaimVolumeSource: corev1.PersistentVolumeClaimVolumeSource{
						ClaimName: claimName,
					},
					Hotpluggable: true,
				},
			},
		}
	}
	newVM := func(name string, volumeRequests []kubevirtv1.VirtualMachineVolumeRequest, volumes ...kubevirtv1.Volume) *kubevirtv1.VirtualMachine {
		return &kubevirtv1.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: kubevirtv1.VirtualMachineSpec{
				Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
					Spec: kubevirtv1.VirtualMachineInstanceSpec{Volumes: volumes},
				},
			},
			Status: kubevirtv1.VirtualMachineStatus{VolumeRequests: volumeRequests},
		}
	}
	newVMI := func(name string, phase kubevirtv1.VirtualMachineInstancePhase, volumes ...kubevirtv1.Volume) *kubevirtv1.VirtualMachineInstance {
		return &kubevirtv1.VirtualMachineInstance{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       kubevirtv1.VirtualMachineInstanceSpec{Volumes: volumes},
			Status:     kubevirtv1.VirtualMachineInstanceStatus{Phase: phase},
		}
	}

	testCases := []struct {
		name        string
		nodes       []*corev1.Node
		vms         []*kubevirtv1.VirtualMachine
		vmis        []*kubevirtv1.VirtualMachineInstance
		expectError bool
		errorKey    string
	}{
		{
			name:  "no stale hotplug state",
			nodes: []*corev1.Node{newNode(node1), newNode(node2)},
			vms:   []*kubevirtv1.VirtualMachine{newVM("vm1", nil)},
			vmis:  []*kubevirtv1.VirtualMachineInstance{newVMI("vm1", kubevirtv1.Running)},
		},
		{
			name:  "VM with pending volumeRequests is rejected",
			nodes: []*corev1.Node{newNode(node1), newNode(node2)},
			vms: []*kubevirtv1.VirtualMachine{
				newVM("vm1", []kubevirtv1.VirtualMachineVolumeRequest{
					{AddVolumeOptions: &kubevirtv1.AddVolumeOptions{Name: "disk-1"}},
				}),
			},
			expectError: true,
			errorKey:    "pending volume hotplug requests",
		},
		{
			name:  "single-node cluster skips the check",
			nodes: []*corev1.Node{newNode(node1)},
			vms: []*kubevirtv1.VirtualMachine{
				newVM("vm1", []kubevirtv1.VirtualMachineVolumeRequest{
					{AddVolumeOptions: &kubevirtv1.AddVolumeOptions{Name: "disk-1"}},
				}),
			},
		},
		{
			name:  "running VMI with hotplug volume missing from VM spec is rejected",
			nodes: []*corev1.Node{newNode(node1), newNode(node2)},
			vms:   []*kubevirtv1.VirtualMachine{newVM("vm1", nil)},
			vmis: []*kubevirtv1.VirtualMachineInstance{
				newVMI("vm1", kubevirtv1.Running, hotplugVolume("disk-1", "pvc-1")),
			},
			expectError: true,
			errorKey:    "exist in the VMI but not in the VM spec",
		},
		{
			name:  "running VMI with hotplug volume present in VM spec is allowed",
			nodes: []*corev1.Node{newNode(node1), newNode(node2)},
			vms:   []*kubevirtv1.VirtualMachine{newVM("vm1", nil, hotplugVolume("disk-1", "pvc-1"))},
			vmis: []*kubevirtv1.VirtualMachineInstance{
				newVMI("vm1", kubevirtv1.Running, hotplugVolume("disk-1", "pvc-1")),
			},
		},
		{
			name:  "non-running VMI with stale hotplug volume is allowed",
			nodes: []*corev1.Node{newNode(node1), newNode(node2)},
			vms:   []*kubevirtv1.VirtualMachine{newVM("vm1", nil)},
			vmis: []*kubevirtv1.VirtualMachineInstance{
				newVMI("vm1", kubevirtv1.Succeeded, hotplugVolume("disk-1", "pvc-1")),
			},
		},
		{
			name:  "standalone VMI without a VM is ignored",
			nodes: []*corev1.Node{newNode(node1), newNode(node2)},
			vmis: []*kubevirtv1.VirtualMachineInstance{
				newVMI("vmi-only", kubevirtv1.Running, hotplugVolume("disk-1", "pvc-1")),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			objs := make([]runtime.Object, 0, len(tc.nodes)+len(tc.vms)+len(tc.vmis))
			for _, node := range tc.nodes {
				objs = append(objs, node)
			}
			for _, vm := range tc.vms {
				objs = append(objs, vm)
			}
			for _, vmi := range tc.vmis {
				objs = append(objs, vmi)
			}
			clientset := fake.NewSimpleClientset(objs...)
			validator := &upgradeValidator{
				nodes:    fakeclients.NodeCache(clientset.CoreV1().Nodes),
				vmCache:  fakeclients.VirtualMachineCache(clientset.KubevirtV1().VirtualMachines),
				vmiCache: fakeclients.VirtualMachineInstanceCache(clientset.KubevirtV1().VirtualMachineInstances),
			}

			err := validator.checkStaleHotplugVolumes()

			if tc.expectError {
				assert.NotNil(t, err, tc.name)
				assert.Contains(t, err.Error(), tc.errorKey, tc.name)
			} else {
				assert.Nil(t, err, tc.name)
			}
		})
	}
}

func TestUpgradeValidator_checkNodes_PendingDrainRequest(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "test-node"},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
	drainhelper.SetDrainRequest(node, false)

	clientset := fake.NewSimpleClientset(node)
	validator := &upgradeValidator{
		nodes: fakeclients.NodeCache(clientset.CoreV1().Nodes),
	}
	upgrade := &harvesterv1.Upgrade{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				util.AnnotationSkipGarbageCollectionThresholdCheck: util.AnnotationValueTrue,
			},
		},
	}

	err := validator.checkNodes(upgrade)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "pending maintenance mode request")
}

func TestUpgradeValidator_checkNodes_MaintenanceMode(t *testing.T) {
	tests := []struct {
		name        string
		status      corev1.ConditionStatus
		reason      string
		expectError bool
	}{
		{
			name:        "no condition",
			expectError: false,
		},
		{
			name:        "validating blocks upgrade",
			status:      corev1.ConditionTrue,
			reason:      util.NodeConditionReasonValidating,
			expectError: true,
		},
		{
			name:        "completed blocks upgrade",
			status:      corev1.ConditionTrue,
			reason:      util.NodeConditionReasonCompleted,
			expectError: true,
		},
		{
			name:        "false error blocks upgrade",
			status:      corev1.ConditionFalse,
			reason:      util.NodeConditionReasonError,
			expectError: true,
		},
		{
			name:        "true error blocks upgrade",
			status:      corev1.ConditionTrue,
			reason:      util.NodeConditionReasonError,
			expectError: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-node",
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			}
			if tc.reason != "" {
				util.SetMaintenanceModeCondition(node, tc.status, tc.reason, "test")
			}

			clientset := fake.NewSimpleClientset(node)
			validator := &upgradeValidator{
				nodes: fakeclients.NodeCache(clientset.CoreV1().Nodes),
			}

			// Skip garbage collection threshold check so checkDiskSpace is not invoked
			upgrade := &harvesterv1.Upgrade{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						util.AnnotationSkipGarbageCollectionThresholdCheck: util.AnnotationValueTrue,
					},
				},
			}

			err := validator.checkNodes(upgrade)
			if tc.expectError {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "disable or clear maintenance mode before upgrading")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestUpgradeValidator_checkVersionFlavor(t *testing.T) {
	newVersion := func(flavor string) *harvesterv1.Version {
		version := &harvesterv1.Version{ObjectMeta: metav1.ObjectMeta{Name: "v1.10.0"}}
		if flavor != "" {
			version.Labels = map[string]string{util.LabelServerFlavor: flavor}
		}
		return version
	}
	newFlavorSetting := func(value, defaultValue string) *harvesterv1.Setting {
		return &harvesterv1.Setting{
			ObjectMeta: metav1.ObjectMeta{Name: settings.ServerFlavorSettingName},
			Value:      value,
			Default:    defaultValue,
		}
	}

	tests := []struct {
		name      string
		setting   *harvesterv1.Setting
		version   *harvesterv1.Version
		expectErr bool
	}{
		{
			name:      "community Version on a Prime cluster is rejected",
			setting:   newFlavorSetting(settings.ServerFlavorPrime, settings.ServerFlavorCommunity),
			version:   newVersion(settings.ServerFlavorCommunity),
			expectErr: true,
		},
		{
			name:      "community Version on a cluster with Prime default is rejected",
			setting:   newFlavorSetting("", settings.ServerFlavorPrime),
			version:   newVersion(settings.ServerFlavorCommunity),
			expectErr: true,
		},
		{
			name:    "unlabeled Version on a Prime cluster is left to the controller",
			setting: newFlavorSetting(settings.ServerFlavorPrime, settings.ServerFlavorCommunity),
			version: newVersion(""),
		},
		{
			name:    "Prime Version on a Prime cluster is allowed",
			setting: newFlavorSetting(settings.ServerFlavorPrime, settings.ServerFlavorCommunity),
			version: newVersion(settings.ServerFlavorPrime),
		},
		{
			name:    "community Version on a community cluster is allowed",
			setting: newFlavorSetting("", settings.ServerFlavorCommunity),
			version: newVersion(settings.ServerFlavorCommunity),
		},
		{
			name:    "Prime Version on a community cluster is allowed",
			setting: newFlavorSetting("", settings.ServerFlavorCommunity),
			version: newVersion(settings.ServerFlavorPrime),
		},
		{
			name:    "missing flavor setting is treated as community",
			version: newVersion(settings.ServerFlavorCommunity),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var objs []runtime.Object
			if tc.setting != nil {
				objs = append(objs, tc.setting)
			}
			clientset := fake.NewSimpleClientset(objs...)
			v := &upgradeValidator{
				settingCache: fakeclients.HarvesterSettingCache(clientset.HarvesterhciV1beta1().Settings),
			}

			err := v.checkVersionFlavor(tc.version)
			if tc.expectErr {
				assert.ErrorContains(t, err, "upgrading from a Prime release to a community release is not supported")
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestUpgradeValidator_checkStorageClass(t *testing.T) {
	cases := []struct {
		name          string
		hasDefaultSC  bool
		annotationSC  string
		addExtraSC    bool
		expectedError bool
	}{
		{
			name:          "no default StorageClass blocks upgrade",
			hasDefaultSC:  false,
			expectedError: true,
		},
		{
			name:          "default StorageClass present allows upgrade",
			hasDefaultSC:  true,
			expectedError: false,
		},
		{
			name:          "annotation SC set and exists allows upgrade without default",
			hasDefaultSC:  false,
			annotationSC:  "custom-sc",
			addExtraSC:    true,
			expectedError: false,
		},
		{
			name:          "annotation SC set but missing blocks upgrade",
			hasDefaultSC:  false,
			annotationSC:  "missing-sc",
			addExtraSC:    false,
			expectedError: true,
		},
	}

	airgapCases := []struct {
		name         string
		hasDefaultSC bool
	}{
		{name: "airgap with no default SC allows upgrade", hasDefaultSC: false},
		{name: "airgap with default SC allows upgrade", hasDefaultSC: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset()
			if tc.hasDefaultSC {
				sc := &storagev1.StorageClass{
					ObjectMeta: metav1.ObjectMeta{
						Name: "default-sc",
						Annotations: map[string]string{
							"storageclass.kubernetes.io/is-default-class": "true",
						},
					},
				}
				require.NoError(t, clientset.Tracker().Add(sc))
			}
			if tc.addExtraSC {
				sc := &storagev1.StorageClass{
					ObjectMeta: metav1.ObjectMeta{Name: "custom-sc"},
				}
				require.NoError(t, clientset.Tracker().Add(sc))
			}

			validator := &upgradeValidator{
				storageClassCache: fakeclients.StorageClassCache(clientset.StorageV1().StorageClasses),
			}
			upgrade := &harvesterv1.Upgrade{}
			if tc.annotationSC != "" {
				upgrade.Annotations = map[string]string{
					util.AnnotationUpgradeStorageClass: tc.annotationSC,
				}
			}

			err := validator.checkStorageClass(upgrade)
			if tc.expectedError {
				assert.NotNil(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}

	for _, tc := range airgapCases {
		t.Run(tc.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset()
			if tc.hasDefaultSC {
				sc := &storagev1.StorageClass{
					ObjectMeta: metav1.ObjectMeta{
						Name: "default-sc",
						Annotations: map[string]string{
							"storageclass.kubernetes.io/is-default-class": "true",
						},
					},
				}
				require.NoError(t, clientset.Tracker().Add(sc))
			}
			validator := &upgradeValidator{
				storageClassCache: fakeclients.StorageClassCache(clientset.StorageV1().StorageClasses),
			}
			upgrade := &harvesterv1.Upgrade{
				Spec: harvesterv1.UpgradeSpec{Image: "harvester-system/some-image"},
			}
			assert.NoError(t, validator.checkStorageClass(upgrade))
		})
	}
}
