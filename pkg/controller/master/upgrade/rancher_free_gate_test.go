package upgrade

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/util"
)

var cleanObjects = []clusterObject{
	{kind: "pod", namespace: "cattle-fleet-system", name: "fleet-agent-0", labels: map[string]string{"app": "fleet-agent"}},
	{kind: "pod", namespace: "harvester-system", name: "harvester-6d9f", labels: map[string]string{"app.kubernetes.io/name": "harvester"}},
	{kind: "ValidatingWebhookConfiguration", name: "harvester-validator"},
	{kind: "MutatingWebhookConfiguration", name: "harvester-mutator"},
	{kind: "APIService", name: "v1.harvesterhci.io"},
	{kind: "CRD", name: "helmcharts.helm.cattle.io", group: "helm.cattle.io"},
	{kind: "CRD", name: "plans.upgrade.cattle.io", group: "upgrade.cattle.io"},
	{kind: "CRD", name: "users.management.cattle.io", group: "management.cattle.io"},
	{kind: "node", name: "node-1", finalizers: []string{"example.com/keep"}, annotations: map[string]string{"rke2.io/hostname": "node-1"}},
}

func TestEvaluateCleanClusterPasses(t *testing.T) {
	assert.Empty(t, evaluate(finalCheckFacts{objects: cleanObjects}))
	assert.Empty(t, evaluate(finalCheckFacts{objects: cleanObjects, imported: true}))
}

func TestEvaluateInvariants(t *testing.T) {
	tests := []struct {
		object clusterObject
		want   string
		// importedExempt is true for what an imported cluster's agent-mode Rancher runs.
		importedExempt bool
	}{
		{
			object: clusterObject{kind: "pod", namespace: "cattle-system", name: "rancher-6b9c", labels: map[string]string{"app": "rancher"}},
			want:   "pod cattle-system/rancher-6b9c is a Rancher pod",
		},
		{
			object:         clusterObject{kind: "pod", namespace: "cattle-system", name: "rancher-webhook-5d4f", labels: map[string]string{"app": "rancher-webhook"}},
			want:           "pod cattle-system/rancher-webhook-5d4f is a rancher-webhook pod",
			importedExempt: true,
		},
		{
			object: clusterObject{kind: "pod", namespace: "cattle-turtles-system", name: "rancher-turtles-controller-1"},
			want:   "pod cattle-turtles-system/rancher-turtles-controller-1 is a Rancher Turtles or CAPI pod",
		},
		{
			object: clusterObject{kind: "pod", namespace: "cattle-capi-system", name: "capi-controller-manager-1"},
			want:   "pod cattle-capi-system/capi-controller-manager-1 is a Rancher Turtles or CAPI pod",
		},
		{
			object: clusterObject{kind: "pod", namespace: "cattle-provisioning-capi-system", name: "capi-controller-manager-2"},
			want:   "pod cattle-provisioning-capi-system/capi-controller-manager-2 is a Rancher Turtles or CAPI pod",
		},
		{
			object:         clusterObject{kind: "ValidatingWebhookConfiguration", name: "rancher.cattle.io"},
			want:           "ValidatingWebhookConfiguration rancher.cattle.io remains",
			importedExempt: true,
		},
		{
			object:         clusterObject{kind: "MutatingWebhookConfiguration", name: "rancher.cattle.io"},
			want:           "MutatingWebhookConfiguration rancher.cattle.io remains",
			importedExempt: true,
		},
		{
			object: clusterObject{kind: "ValidatingWebhookConfiguration", name: "capi-validating-webhook-configuration"},
			want:   "ValidatingWebhookConfiguration capi-validating-webhook-configuration is a CAPI webhook configuration",
		},
		{
			object: clusterObject{kind: "MutatingWebhookConfiguration", name: "rke2-bootstrap-mutating", labels: map[string]string{"cluster.x-k8s.io/provider": "bootstrap-rke2"}},
			want:   "MutatingWebhookConfiguration rke2-bootstrap-mutating is a CAPI webhook configuration",
		},
		{
			object:         clusterObject{kind: "APIService", name: "v1.ext.cattle.io"},
			want:           "APIService v1.ext.cattle.io remains",
			importedExempt: true,
		},
		{
			object: clusterObject{kind: "CRD", name: "machines.cluster.x-k8s.io", group: "cluster.x-k8s.io"},
			want:   "CRD machines.cluster.x-k8s.io of group cluster.x-k8s.io remains",
		},
		{
			object: clusterObject{kind: "CRD", name: "clusterresourcesets.addons.cluster.x-k8s.io", group: "addons.cluster.x-k8s.io"},
			want:   "CRD clusterresourcesets.addons.cluster.x-k8s.io of group addons.cluster.x-k8s.io remains",
		},
		{
			object: clusterObject{kind: "CRD", name: "rkecontrolplanes.rke.cattle.io", group: "rke.cattle.io"},
			want:   "CRD rkecontrolplanes.rke.cattle.io of group rke.cattle.io remains",
		},
		{
			object: clusterObject{kind: "CRD", name: "custommachines.rke-machine.cattle.io", group: "rke-machine.cattle.io"},
			want:   "CRD custommachines.rke-machine.cattle.io of group rke-machine.cattle.io remains",
		},
		{
			object: clusterObject{kind: "CRD", name: "harvesterconfigs.rke-machine-config.cattle.io", group: "rke-machine-config.cattle.io"},
			want:   "CRD harvesterconfigs.rke-machine-config.cattle.io of group rke-machine-config.cattle.io remains",
		},
		{
			object: clusterObject{kind: "CRD", name: "clusters.provisioning.cattle.io", group: "provisioning.cattle.io"},
			want:   "CRD clusters.provisioning.cattle.io of group provisioning.cattle.io remains",
		},
		{
			object: clusterObject{kind: "CRD", name: "capiproviders.turtles-capi.cattle.io", group: "turtles-capi.cattle.io"},
			want:   "CRD capiproviders.turtles-capi.cattle.io of group turtles-capi.cattle.io remains",
		},
		{
			object: clusterObject{kind: "node", name: "node-2", finalizers: []string{"wrangler.cattle.io/node-remove-controller"}},
			want:   "node node-2 has finalizer wrangler.cattle.io/node-remove-controller",
		},
		{
			object: clusterObject{kind: "node", name: "node-3", annotations: map[string]string{"etcd.rke2.cattle.io/remove": "true"}},
			want:   "node node-3 has annotation etcd.rke2.cattle.io/remove",
		},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			objects := append(append([]clusterObject{}, cleanObjects...), tt.object)
			assert.Equal(t, []string{tt.want}, evaluate(finalCheckFacts{objects: objects}))

			imported := evaluate(finalCheckFacts{objects: objects, imported: true})
			if tt.importedExempt {
				assert.Empty(t, imported, "an imported cluster may run it")
			} else {
				assert.Equal(t, []string{tt.want}, imported, "an imported cluster must not run it")
			}
		})
	}
}

const testBaseline = "etcd/node-1-6c1a/id\t8e9e05c52164694d\n" +
	"node/node-1/uid\tu1\n" +
	"node/node-2/uid\tu2\n" +
	"vmi/default/vm-1/uid\tv1\n" +
	"vmi/default/vm-2/uid\tv2\n"

func TestEvaluateBaseline(t *testing.T) {
	etcdKey := baselineKey{kind: "etcd", subject: "node-1-6c1a"}
	node2 := baselineKey{kind: "node", subject: "node-2"}
	vm1 := baselineKey{kind: "vmi", subject: "default/vm-1"}
	tests := []struct {
		name     string
		baseline string
		change   func(now map[baselineKey]string)
		restored []string
		halted   []string
		want     []string
	}{
		{name: "unchanged, with extra nodes and VMIs"},
		{
			name:   "node UID changed",
			change: func(now map[baselineKey]string) { now[node2] = "u2b" },
			want:   []string{"node node-2 has UID u2b, it had u2 before the upgrade"},
		},
		{
			name:   "node gone",
			change: func(now map[baselineKey]string) { delete(now, node2) },
			want:   []string{"node node-2 is gone, it was in the cluster before the upgrade"},
		},
		{
			name:   "VMI restarted",
			change: func(now map[baselineKey]string) { now[vm1] = "v1b" },
			want:   []string{"VMI default/vm-1 restarted during the upgrade (UID v1b, before v1)"},
		},
		{
			name:   "VMI stopped",
			change: func(now map[baselineKey]string) { delete(now, vm1) },
			want:   []string{"VMI default/vm-1 stopped during the upgrade"},
		},
		{
			name:     "VMI restarted by the restore-VM Job",
			change:   func(now map[baselineKey]string) { now[vm1] = "v1b" },
			restored: []string{"default/vm-1"},
		},
		{
			name:     "VMI still stopped before the restore-VM Job starts it",
			change:   func(now map[baselineKey]string) { delete(now, vm1) },
			restored: []string{"default/vm-1"},
		},
		{
			name:   "VMI of a VM asked to stay stopped",
			change: func(now map[baselineKey]string) { delete(now, vm1) },
			halted: []string{"default/vm-1"},
		},
		{
			name:   "VMI restarted although its VM is now halted",
			change: func(now map[baselineKey]string) { now[vm1] = "v1b" },
			halted: []string{"default/vm-1"},
			want:   []string{"VMI default/vm-1 restarted during the upgrade (UID v1b, before v1)"},
		},
		{
			name:   "etcd member ID changed",
			change: func(now map[baselineKey]string) { now[etcdKey] = "1111111111111111" },
			want:   []string{"etcd member node-1-6c1a has ID 1111111111111111, it had 8e9e05c52164694d before the upgrade"},
		},
		{
			name:   "etcd member gone",
			change: func(now map[baselineKey]string) { delete(now, etcdKey) },
			want:   []string{"etcd member node-1-6c1a is gone, it was a member before the upgrade"},
		},
		{
			name:     "baseline line the check does not know",
			baseline: testBaseline + "pvc/default/disk-1/uid\tp1\n",
			want:     []string{`the baseline line "pvc/default/disk-1/uid\tp1" is not an entry the check knows`},
		},
		{
			name:   "several changes, sorted",
			change: func(now map[baselineKey]string) { delete(now, vm1); now[node2] = "u2b" },
			want: []string{
				"VMI default/vm-1 stopped during the upgrade",
				"node node-2 has UID u2b, it had u2 before the upgrade",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseline := tt.baseline
			if baseline == "" {
				baseline = testBaseline
			}
			b := &baselineComparison{
				now: map[baselineKey]string{
					etcdKey:                                "8e9e05c52164694d",
					{kind: "etcd", subject: "node-3-91ab"}: "2222222222222222",
					{kind: "node", subject: "node-1"}:      "u1",
					node2:                                  "u2",
					{kind: "node", subject: "node-3"}:      "u3",
					vm1:                                    "v1",
					{kind: "vmi", subject: "default/vm-2"}: "v2",
					{kind: "vmi", subject: "default/vm-9"}: "v9",
				},
				restoredVMs: sets.New(tt.restored...),
				haltedVMs:   sets.New(tt.halted...),
			}
			b.before, b.unreadable = parseBaseline(baseline)
			if tt.change != nil {
				tt.change(b.now)
			}
			assert.Equal(t, tt.want, evaluate(finalCheckFacts{objects: cleanObjects, baseline: b}))
		})
	}
}

func TestFinalCheckMessage(t *testing.T) {
	assert.Equal(t, "the Rancher-free check after the upgrade found 1 problem(s): APIService v1.ext.cattle.io remains",
		finalCheckMessage([]string{"APIService v1.ext.cattle.io remains"}))

	var violations []string
	for i := 0; i < 25; i++ {
		violations = append(violations, fmt.Sprintf("node node-%02d has UID b, it had a before the upgrade", i))
	}
	message := finalCheckMessage(violations)
	assert.True(t, strings.HasPrefix(message, "the Rancher-free check after the upgrade found 25 problem(s): node node-00 "), message)
	assert.Contains(t, message, "node node-19 has UID b")
	assert.NotContains(t, message, "node node-20")
	assert.True(t, strings.HasSuffix(message, "it had a before the upgrade; and 5 more"), message)
}

// gateWorld is a cluster behind fake clients, with etcdctl answering in the pods of execOut.
type gateWorld struct {
	gate    *rancherFreeGate
	execOut map[string]string
	// execs lists the pods that the gate ran etcdctl in, in order.
	execs []string
}

func newGateWorld(t *testing.T, objects []runtime.Object, dynamicObjects ...runtime.Object) *gateWorld {
	t.Helper()
	listKinds := map[schema.GroupVersionResource]string{
		apiServiceGVR: "APIServiceList",
		crdGVR:        "CustomResourceDefinitionList",
		vmiGVR:        "VirtualMachineInstanceList",
		vmGVR:         "VirtualMachineList",
	}
	w := &gateWorld{execOut: map[string]string{}}
	w.gate = &rancherFreeGate{
		client:  k8sfake.NewSimpleClientset(objects...),
		dynamic: fakedynamic.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, dynamicObjects...),
		exec: func(_ context.Context, namespace, pod string, command []string) (string, error) {
			w.execs = append(w.execs, namespace+"/"+pod)
			assert.Equal(t, []string{"etcdctl", "--endpoints=https://127.0.0.1:2379",
				"--cacert=/var/lib/rancher/rke2/server/tls/etcd/server-ca.crt",
				"--cert=/var/lib/rancher/rke2/server/tls/etcd/server-client.crt",
				"--key=/var/lib/rancher/rke2/server/tls/etcd/server-client.key",
				"member", "list"}, command)
			out, ok := w.execOut[pod]
			if !ok {
				return "", errors.New("container not found")
			}
			return out, nil
		},
	}
	return w
}

func (w *gateWorld) check(t *testing.T) []string {
	t.Helper()
	upgrade := &harvesterv1.Upgrade{ObjectMeta: metav1.ObjectMeta{Name: testUpgradeName, Namespace: harvesterSystemNamespace}}
	violations, err := w.gate.check(context.Background(), upgrade)
	require.NoError(t, err)
	return violations
}

func gatePod(namespace, name string, phase corev1.PodPhase, labels map[string]string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: labels},
		Status:     corev1.PodStatus{Phase: phase},
	}
}

func etcdPod(name string, phase corev1.PodPhase) *corev1.Pod {
	return gatePod("kube-system", name, phase, map[string]string{"component": "etcd", "tier": "control-plane"})
}

func gateNode(name, uid string, finalizers ...string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid), Finalizers: finalizers}}
}

func migrationRecord(upgradeName, baseline string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: util.HarvesterSystemNamespaceName, Name: "harvester-rancher-migration"},
		Data:       map[string]string{"upgrade": upgradeName, "externalRancher": "false", "baseline": baseline},
	}
}

func restoreVMConfigMap(data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: util.HarvesterSystemNamespaceName, Name: util.GetRestoreVMConfigMapName(testUpgradeName)},
		Data:       data,
	}
}

func unstructuredObject(apiVersion, kind, namespace, name string, fields map[string]interface{}) *unstructured.Unstructured {
	metadata := map[string]interface{}{"name": name}
	if namespace != "" {
		metadata["namespace"] = namespace
	}
	object := map[string]interface{}{"apiVersion": apiVersion, "kind": kind, "metadata": metadata}
	for key, value := range fields {
		object[key] = value
	}
	return &unstructured.Unstructured{Object: object}
}

func apiServiceObject(name string) *unstructured.Unstructured {
	return unstructuredObject("apiregistration.k8s.io/v1", "APIService", "", name, nil)
}

func crdObject(name, group string) *unstructured.Unstructured {
	return unstructuredObject("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", name,
		map[string]interface{}{"spec": map[string]interface{}{"group": group}})
}

func vmiObject(namespace, name, uid string) *unstructured.Unstructured {
	vmi := unstructuredObject("kubevirt.io/v1", "VirtualMachineInstance", namespace, name, nil)
	vmi.SetUID(types.UID(uid))
	return vmi
}

func vmObject(namespace, name, runStrategy string) *unstructured.Unstructured {
	return unstructuredObject("kubevirt.io/v1", "VirtualMachine", namespace, name,
		map[string]interface{}{"spec": map[string]interface{}{"runStrategy": runStrategy}})
}

const etcdMemberList = "8e9e05c52164694d, started, node-1-6c1a, https://10.0.0.1:2380, https://10.0.0.1:2379, false\n" +
	"8211f1d0f64f3269, unstarted, , https://10.0.0.2:2380, , true\n"

func TestRancherFreeGateCleanCluster(t *testing.T) {
	baseline := "etcd/node-1-6c1a/id\t8e9e05c52164694d\n" +
		"etcd/unstarted-8211f1d0f64f3269/id\t8211f1d0f64f3269\n" +
		"node/node-1/uid\tu1\n" +
		"vmi/default/vm-1/uid\tv1\n"
	w := newGateWorld(t,
		[]runtime.Object{
			gatePod("cattle-fleet-system", "fleet-agent-0", corev1.PodRunning, map[string]string{"app": "fleet-agent"}),
			// A finished pod runs nothing.
			gatePod("cattle-system", "rancher-6b9c", corev1.PodSucceeded, map[string]string{"app": "rancher"}),
			gatePod("cattle-capi-system", "capi-controller-manager-1", corev1.PodFailed, nil),
			etcdPod("etcd-node-0", corev1.PodPending),
			etcdPod("etcd-node-1", corev1.PodRunning),
			&admissionregistrationv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "harvester-validator"}},
			gateNode("node-1", "u1"),
			migrationRecord(testUpgradeName, baseline),
		},
		apiServiceObject("v1.harvesterhci.io"),
		crdObject("helmcharts.helm.cattle.io", "helm.cattle.io"),
		vmiObject("default", "vm-1", "v1"),
		vmObject("default", "vm-1", "RerunOnFailure"),
	)
	w.execOut["etcd-node-1"] = etcdMemberList

	assert.Empty(t, w.check(t))
	assert.Equal(t, []string{"kube-system/etcd-node-1"}, w.execs, "etcdctl runs in a running etcd pod")
}

func TestRancherFreeGateReportsEveryViolation(t *testing.T) {
	baseline := "etcd/node-1-6c1a/id\t8e9e05c52164694d\n" +
		"node/node-1/uid\tu1\n" +
		"node/node-2/uid\tu2\n" +
		"vmi/default/vm-1/uid\tv1\n" +
		"vmi/default/vm-2/uid\tv2\n" +
		"vmi/default/vm-3/uid\tv3\n" +
		"vmi/default/vm-4/uid\tv4\n"
	w := newGateWorld(t,
		[]runtime.Object{
			gatePod("cattle-system", "rancher-6b9c", corev1.PodRunning, map[string]string{"app": "rancher"}),
			etcdPod("etcd-node-1", corev1.PodRunning),
			etcdPod("etcd-node-2", corev1.PodRunning),
			&admissionregistrationv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "harvester-validator"}},
			&admissionregistrationv1.MutatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "capi-mutating-webhook-configuration"}},
			gateNode("node-1", "u1", "wrangler.cattle.io/node-remove-controller"),
			gateNode("node-2", "u2b"),
			migrationRecord(testUpgradeName, baseline),
			restoreVMConfigMap(map[string]string{"node-1": "default/vm-2,default/vm-5", "node-2": ""}),
		},
		apiServiceObject("v1.ext.cattle.io"),
		apiServiceObject("v1.harvesterhci.io"),
		crdObject("machines.cluster.x-k8s.io", "cluster.x-k8s.io"),
		crdObject("helmcharts.helm.cattle.io", "helm.cattle.io"),
		vmiObject("default", "vm-1", "v1b"),
		vmiObject("default", "vm-2", "v2b"),
		vmObject("default", "vm-3", "Halted"),
		vmObject("default", "vm-4", "RerunOnFailure"),
	)
	// The first etcd pod by name fails, and the next one answers.
	w.execOut["etcd-node-2"] = "1111111111111111, started, node-1-6c1a, https://10.0.0.1:2380, https://10.0.0.1:2379, false\n"

	assert.Equal(t, []string{
		"APIService v1.ext.cattle.io remains",
		"CRD machines.cluster.x-k8s.io of group cluster.x-k8s.io remains",
		"MutatingWebhookConfiguration capi-mutating-webhook-configuration is a CAPI webhook configuration",
		"VMI default/vm-1 restarted during the upgrade (UID v1b, before v1)",
		"VMI default/vm-4 stopped during the upgrade",
		"etcd member node-1-6c1a has ID 1111111111111111, it had 8e9e05c52164694d before the upgrade",
		"node node-1 has finalizer wrangler.cattle.io/node-remove-controller",
		"node node-2 has UID u2b, it had u2 before the upgrade",
		"pod cattle-system/rancher-6b9c is a Rancher pod",
	}, w.check(t))
	assert.Equal(t, []string{"kube-system/etcd-node-1", "kube-system/etcd-node-2"}, w.execs)
}

func TestRancherFreeGateImportedCluster(t *testing.T) {
	objects := []runtime.Object{
		gatePod("cattle-system", "rancher-6b9c", corev1.PodRunning, map[string]string{"app": "rancher"}),
		gatePod("cattle-system", "rancher-webhook-5d4f", corev1.PodRunning, map[string]string{"app": "rancher-webhook"}),
		&admissionregistrationv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "rancher.cattle.io"}},
		&admissionregistrationv1.MutatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "rancher.cattle.io"}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "cattle-system", Name: "cattle-cluster-agent"}},
	}
	w := newGateWorld(t, objects, apiServiceObject("v1.ext.cattle.io"))
	assert.Equal(t, []string{"pod cattle-system/rancher-6b9c is a Rancher pod"}, w.check(t))
}

func TestRancherFreeGateSkipsTheBaseline(t *testing.T) {
	tests := []struct {
		name   string
		record []runtime.Object
	}{
		{name: "no migration record"},
		{name: "record of another upgrade", record: []runtime.Object{migrationRecord("hvst-upgrade-older", testBaseline)}},
		{name: "baseline without etcd members", record: []runtime.Object{migrationRecord(testUpgradeName, "node/node-1/uid\tu1\n")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := append([]runtime.Object{etcdPod("etcd-node-1", corev1.PodRunning), gateNode("node-1", "u1"), gateNode("node-2", "u2b")}, tt.record...)
			w := newGateWorld(t, objects)
			assert.Empty(t, w.check(t))
			assert.Empty(t, w.execs, "etcd is not checked")
		})
	}
}

func TestRancherFreeGateEtcdUnreachable(t *testing.T) {
	tests := []struct {
		name string
		pods []runtime.Object
		want string
	}{
		{name: "no running etcd pod", pods: []runtime.Object{etcdPod("etcd-node-1", corev1.PodPending)}, want: "no running etcd pod"},
		{name: "every etcd pod fails", pods: []runtime.Object{etcdPod("etcd-node-1", corev1.PodRunning), etcdPod("etcd-node-2", corev1.PodRunning)}, want: "container not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := append([]runtime.Object{gateNode("node-1", "u1"), migrationRecord(testUpgradeName, testBaseline)}, tt.pods...)
			w := newGateWorld(t, objects)
			upgrade := &harvesterv1.Upgrade{ObjectMeta: metav1.ObjectMeta{Name: testUpgradeName, Namespace: harvesterSystemNamespace}}
			violations, err := w.gate.check(context.Background(), upgrade)
			require.Error(t, err, "an unreachable etcd is an error to retry, not a violation")
			assert.Contains(t, err.Error(), tt.want)
			assert.Nil(t, violations)
		})
	}
}
