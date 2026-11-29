package setting

import (
	"context"
	"testing"
	"time"

	upgradeapiv1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	coordinationclient "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/utils/ptr"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
	"github.com/harvester/harvester/pkg/util/rke2restart"
)

// The Secret cattle-system/harvester-containerd-registry as the containerd-registry syncer
// leaves it, and the registries.yaml that CAPR rendered from what the same syncer wrote for
// Rancher. Both come from a harness that ran the previous controller and a copy of rancher
// v2.15.3's renderRegistries.
var caprRegistries = []struct {
	name   string
	secret string
	capr   string
}{
	{
		name: "mirrors, auth and an insecure registry",
		secret: `mirrors:
  docker.io:
    endpoint:
    - https://mirror.example.com:5000
    rewrite:
      ^rancher/(.*): mirror/rancher/$1
  quay.io:
    endpoint:
    - https://quay-mirror.example.com
    rewrite: {}
configs:
  mirror.example.com:5000:
    auth:
      username: user
      password: p<a>ss&\"w'd
      auth: dXNlcjpwYXNz
      identity_token: tok
    tls:
      ca_file: ""
      cert_file: ""
      key_file: ""
      insecure_skip_verify: true
  plain.example.com:
    auth: null
    tls:
      ca_file: ""
      cert_file: ""
      key_file: ""
      insecure_skip_verify: false
auths: {}
`,
		capr: `{"configs":{"mirror.example.com:5000":{"auth":{"username":"user","password":"p\u003ca\u003ess\u0026\\\"w'd","auth":"ZFhObGNqcHdZWE56","identity_token":"tok"},"tls":{"ca_file":"","cert_file":"","key_file":"","insecure_skip_verify":true}},"plain.example.com":{"auth":{"username":"","password":"","auth":"","identity_token":""},"tls":null}},"mirrors":{"docker.io":{"endpoint":["https://mirror.example.com:5000"],"rewrite":{"^rancher/(.*)":"mirror/rancher/$1"}},"quay.io":{"endpoint":["https://quay-mirror.example.com"]}}}`,
	},
	{
		name: "mirrors only",
		secret: `mirrors:
  docker.io:
    endpoint:
    - https://mirror.example.com:5000
    rewrite: {}
configs: {}
auths: {}
`,
		capr: `{"configs":{},"mirrors":{"docker.io":{"endpoint":["https://mirror.example.com:5000"]}}}`,
	},
	{
		name: "configs only",
		secret: `mirrors: {}
configs:
  mirror.example.com:5000:
    auth:
      username: user
      password: pass
      auth: ""
      identity_token: ""
    tls: null
auths: {}
`,
		capr: `{"configs":{"mirror.example.com:5000":{"auth":{"username":"user","password":"pass","auth":"","identity_token":""},"tls":null}},"mirrors":null}`,
	},
	{
		name:   "an empty object",
		secret: "mirrors: {}\nconfigs: {}\nauths: {}\n",
		capr:   `{"configs":{},"mirrors":null}`,
	},
	{
		// The setting was cleared: the syncer empties the Secret, and CAPR wrote an empty file.
		name: "cleared",
	},
}

func TestRenderRegistriesMatchesCAPR(t *testing.T) {
	for _, tc := range caprRegistries {
		t.Run(tc.name, func(t *testing.T) {
			rendered, err := renderRegistries([]byte(tc.secret))
			require.NoError(t, err)
			assert.Equal(t, tc.capr, string(rendered))
		})
	}
}

func TestRenderProxy(t *testing.T) {
	builtIn := util.AddBuiltInNoProxy("")
	tests := []struct {
		value    string
		expected string
	}{
		{value: "", expected: ""},
		{value: "{}", expected: ""},
		{value: `{"noProxy":"example.com"}`, expected: ""},
		{
			value:    `{"httpProxy":"http://user:p%40ss@proxy:3128","noProxy":"example.com"}`,
			expected: "HTTP_PROXY=http://user:p%40ss@proxy:3128\nNO_PROXY=" + util.AddBuiltInNoProxy("example.com") + "\n",
		},
		{
			value:    `{"httpProxy":"http://proxy:3128","httpsProxy":"http://proxy:3129"}`,
			expected: "HTTP_PROXY=http://proxy:3128\nHTTPS_PROXY=http://proxy:3129\nNO_PROXY=" + builtIn + "\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.value, func(t *testing.T) {
			h := newTestRKE2NodeConfig(t, proxySetting(tc.value))
			rendered, err := h.proxy()
			require.NoError(t, err)
			assert.Equal(t, tc.expected, string(rendered))
		})
	}

	h := newTestRKE2NodeConfig(t, proxySetting(`{"httpProxy":"http://proxy:3128","noProxy":"a\nHTTP_PROXY=http://evil"}`))
	_, err := h.proxy()
	assert.ErrorContains(t, err, "line break")
}

func proxySetting(value string) *harvesterv1.Setting {
	return &harvesterv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: settings.HTTPProxySettingName}, Value: value, Default: "{}"}
}

func registrySecret(content string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: util.ContainerdRegistrySecretName, Namespace: util.CattleSystemNamespaceName},
		Data:       map[string][]byte{util.ContainerdRegistryFileName: []byte(content)},
	}
}

type testRKE2NodeConfig struct {
	*rke2NodeConfigHandler
	cs       *fake.Clientset
	leases   coordinationclient.LeaseInterface
	image    string
	enqueued []string
}

func newTestRKE2NodeConfig(t *testing.T, objects ...runtime.Object) *testRKE2NodeConfig {
	t.Helper()
	cs := fake.NewSimpleClientset(objects...)
	leases := k8sfake.NewSimpleClientset().CoordinationV1().Leases(rke2restart.LeaseNamespace)
	h := &testRKE2NodeConfig{cs: cs, leases: leases, image: "registry.suse.com/bci/bci-base:16.0"}
	h.rke2NodeConfigHandler = &rke2NodeConfigHandler{
		settingCache: fakeclients.HarvesterSettingCache(cs.HarvesterhciV1beta1().Settings),
		secrets:      fakeclients.SecretClient(cs.CoreV1().Secrets),
		secretCache:  fakeclients.SecretCache(cs.CoreV1().Secrets),
		plans:        fakeclients.PlanClient(cs.UpgradeV1().Plans),
		upgradeCache: fakeclients.UpgradeCache(cs.HarvesterhciV1beta1().Upgrades),
		restartLease: rke2restart.New(leases,
			fakeclients.UpgradeCache(cs.HarvesterhciV1beta1().Upgrades),
			fakeclients.NodeCache(cs.CoreV1().Nodes),
			fakeclients.PlanCache(cs.UpgradeV1().Plans)),
		generalJobImage: func() (string, error) { return h.image, nil },
		enqueueAfter: func(namespace, name string, _ time.Duration) {
			h.enqueued = append(h.enqueued, namespace+"/"+name)
		},
	}
	return h
}

func (h *testRKE2NodeConfig) reconcile(t *testing.T, name string) *upgradeapiv1.Plan {
	t.Helper()
	plan := h.plan(t, name)
	_, err := h.OnPlanChanged(util.CattleSystemNamespaceName+"/"+name, plan)
	require.NoError(t, err)
	return h.plan(t, name)
}

func (h *testRKE2NodeConfig) plan(t *testing.T, name string) *upgradeapiv1.Plan {
	t.Helper()
	plan, err := h.cs.UpgradeV1().Plans(util.CattleSystemNamespaceName).Get(context.Background(), name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	return plan
}

func (h *testRKE2NodeConfig) secretData(t *testing.T, name, key string) string {
	t.Helper()
	secret, err := h.cs.CoreV1().Secrets(util.CattleSystemNamespaceName).Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return string(secret.Data[key])
}

func (h *testRKE2NodeConfig) holder(t *testing.T) string {
	t.Helper()
	lease, err := h.leases.Get(context.Background(), rke2restart.LeaseName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ""
	}
	require.NoError(t, err)
	return ptr.Deref(lease.Spec.HolderIdentity, "")
}

func (h *testRKE2NodeConfig) holdLease(t *testing.T, holder string) {
	t.Helper()
	acquired := metav1.NewMicroTime(time.Now().Add(-time.Hour))
	_, err := h.leases.Create(context.Background(), &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: rke2restart.LeaseName, Namespace: rke2restart.LeaseNamespace},
		Spec:       coordinationv1.LeaseSpec{HolderIdentity: ptr.To(holder), AcquireTime: &acquired},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
}

// finish makes the Plan look as the system-upgrade-controller leaves it once its current
// version ran on every node.
func (h *testRKE2NodeConfig) finish(t *testing.T, plan *upgradeapiv1.Plan) {
	t.Helper()
	plan.Status.LatestVersion = plan.Spec.Version
	plan.Status.Applying = nil
	upgradeapiv1.PlanComplete.True(plan)
	_, err := h.cs.UpgradeV1().Plans(plan.Namespace).Update(context.Background(), plan, metav1.UpdateOptions{})
	require.NoError(t, err)
}

func TestRKE2NodeConfigPlan(t *testing.T) {
	h := newTestRKE2NodeConfig(t, registrySecret(caprRegistries[0].secret))

	plan := h.reconcile(t, registriesPlanName)
	require.NotNil(t, plan)
	assert.Equal(t, caprRegistries[0].capr, h.secretData(t, registriesPlanName, util.ContainerdRegistryFileName))
	assert.Equal(t, int64(1), plan.Spec.Concurrency)
	assert.Equal(t, map[string]string{util.HarvesterManagedNodeLabelKey: "true"}, plan.Spec.NodeSelector.MatchLabels)
	assert.Equal(t, "system-upgrade-controller", plan.Spec.ServiceAccountName)
	assert.Equal(t, []corev1.Toleration{{Operator: corev1.TolerationOpExists}}, plan.Spec.Tolerations)
	assert.Equal(t, []upgradeapiv1.SecretSpec{{Name: registriesPlanName, Path: rke2NodeConfigDir, IgnoreUpdates: true}}, plan.Spec.Secrets,
		"only a new version may run the jobs again, so the Plan must ignore Secret updates")
	assert.Len(t, plan.Spec.Version, 32)
	assert.Equal(t, h.image, plan.Spec.Upgrade.Image)
	assert.Equal(t, []string{"sh", "-ec", rke2NodeConfigScript}, plan.Spec.Upgrade.Command)
	assert.Equal(t, []string{"rke2-node-config", "registries"}, plan.Spec.Upgrade.Args)
	assert.Contains(t, plan.Spec.Upgrade.Env, corev1.EnvVar{Name: "RESTART_LEASE_HOLDER", Value: "plan/sync-rke2-registries"})
	assert.Equal(t, "plan/sync-rke2-registries", h.holder(t), "a rollout holds the RKE2 restart lease")

	// The same content keeps the version, and the lease while the rollout runs.
	version := plan.Spec.Version
	plan = h.reconcile(t, registriesPlanName)
	assert.Equal(t, version, plan.Spec.Version)
	assert.Equal(t, "plan/sync-rke2-registries", h.holder(t))

	// Done on every node: the Plan gives the lease up.
	h.finish(t, plan)
	plan = h.reconcile(t, registriesPlanName)
	assert.Equal(t, version, plan.Spec.Version)
	assert.Equal(t, "", h.holder(t))

	// A node joins: the Plan runs again, so it takes the lease again.
	plan.Status.Applying = []string{"node-4"}
	upgradeapiv1.PlanComplete.False(plan)
	_, err := h.cs.UpgradeV1().Plans(plan.Namespace).Update(context.Background(), plan, metav1.UpdateOptions{})
	require.NoError(t, err)
	plan = h.reconcile(t, registriesPlanName)
	assert.Equal(t, version, plan.Spec.Version)
	assert.Equal(t, "plan/sync-rke2-registries", h.holder(t))
	h.finish(t, plan)
	h.reconcile(t, registriesPlanName)

	// A new image is a new version, so every node runs the new image once.
	h.image = "registry.suse.com/bci/bci-base:16.1"
	plan = h.reconcile(t, registriesPlanName)
	assert.NotEqual(t, version, plan.Spec.Version)
	assert.Equal(t, h.image, plan.Spec.Upgrade.Image)
	version = plan.Spec.Version
	h.finish(t, plan)
	h.reconcile(t, registriesPlanName)

	// Clearing the setting empties the file on the nodes.
	_, err = h.cs.CoreV1().Secrets(util.CattleSystemNamespaceName).Update(context.Background(), registrySecret(""), metav1.UpdateOptions{})
	require.NoError(t, err)
	plan = h.reconcile(t, registriesPlanName)
	assert.NotEqual(t, version, plan.Spec.Version)
	assert.Equal(t, "", h.secretData(t, registriesPlanName, util.ContainerdRegistryFileName))
}

func TestRKE2NodeConfigPlanContentChangesDuringARollout(t *testing.T) {
	h := newTestRKE2NodeConfig(t, proxySetting(`{"httpProxy":"http://proxy:3128"}`))
	plan := h.reconcile(t, proxyPlanName)
	require.NotNil(t, plan)
	first := plan.Spec.Version
	assert.Contains(t, h.secretData(t, proxyPlanName, "proxy.env"), "HTTP_PROXY=http://proxy:3128\n")

	// The rollout stopped on a node, and the setting is fixed meanwhile. The new version
	// replaces the old one at once.
	plan.Status.LatestVersion = first
	plan.Status.Applying = []string{"node-2"}
	_, err := h.cs.UpgradeV1().Plans(plan.Namespace).Update(context.Background(), plan, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = h.cs.HarvesterhciV1beta1().Settings().Update(context.Background(), proxySetting(`{"httpProxy":"http://proxy:8080"}`), metav1.UpdateOptions{})
	require.NoError(t, err)

	plan = h.reconcile(t, proxyPlanName)
	assert.NotEqual(t, first, plan.Spec.Version)
	assert.Contains(t, h.secretData(t, proxyPlanName, "proxy.env"), "HTTP_PROXY=http://proxy:8080\n")
	assert.Equal(t, "plan/sync-rke2-proxy", h.holder(t))
}

func TestRKE2NodeConfigPlanNothingToWrite(t *testing.T) {
	h := newTestRKE2NodeConfig(t, registrySecret(""), proxySetting(""))
	assert.Nil(t, h.reconcile(t, registriesPlanName))
	assert.Nil(t, h.reconcile(t, proxyPlanName))
	assert.Equal(t, "", h.holder(t))
}

func TestRKE2NodeConfigPlanNeedsTheRegistrySecret(t *testing.T) {
	h := newTestRKE2NodeConfig(t)
	_, err := h.OnPlanChanged(util.CattleSystemNamespaceName+"/"+registriesPlanName, nil)
	assert.True(t, apierrors.IsNotFound(err), "a missing Secret must never roll out an empty file: %v", err)
	assert.Nil(t, h.plan(t, registriesPlanName))
}

func TestRKE2NodeConfigPlanWaitsForTheLease(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:        "node-2",
		Annotations: map[string]string{util.HarvesterPromoteStatusAnnotationKey: util.PromoteStatusRunning},
	}}
	h := newTestRKE2NodeConfig(t, registrySecret(caprRegistries[1].secret), node)
	h.holdLease(t, rke2restart.PromoteHolder("node-2"))

	assert.Nil(t, h.reconcile(t, registriesPlanName), "no rollout while a promotion runs")
	assert.Equal(t, "promote/node-2", h.holder(t))
	assert.Equal(t, []string{"cattle-system/sync-rke2-registries"}, h.enqueued)

	node.Annotations[util.HarvesterPromoteStatusAnnotationKey] = util.PromoteStatusComplete
	_, err := h.cs.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{})
	require.NoError(t, err)
	assert.NotNil(t, h.reconcile(t, registriesPlanName))
	assert.Equal(t, "plan/sync-rke2-registries", h.holder(t))
}

func TestRKE2NodeConfigPlanDuringAnUpgrade(t *testing.T) {
	upgrade := &harvesterv1.Upgrade{ObjectMeta: metav1.ObjectMeta{Name: "u1", Namespace: util.HarvesterSystemNamespaceName}}
	harvesterv1.UpgradeCompleted.SetStatus(upgrade, "Unknown")
	h := newTestRKE2NodeConfig(t, registrySecret(caprRegistries[1].secret), upgrade)

	// Nothing starts during an upgrade, even with a free lease.
	assert.Nil(t, h.reconcile(t, registriesPlanName))
	assert.Equal(t, "", h.holder(t))

	// The upgrade ends, and its watch brings the Plan back.
	harvesterv1.UpgradeCompleted.SetStatus(upgrade, "True")
	_, err := h.cs.HarvesterhciV1beta1().Upgrades(upgrade.Namespace).Update(context.Background(), upgrade, metav1.UpdateOptions{})
	require.NoError(t, err)
	plan := h.reconcile(t, registriesPlanName)
	require.NotNil(t, plan)
	assert.Equal(t, "plan/sync-rke2-registries", h.holder(t))

	// A node joins during the next upgrade: its job waits for the upgrade to end.
	h.finish(t, plan)
	h.reconcile(t, registriesPlanName)
	harvesterv1.UpgradeCompleted.SetStatus(upgrade, "Unknown")
	_, err = h.cs.HarvesterhciV1beta1().Upgrades(upgrade.Namespace).Update(context.Background(), upgrade, metav1.UpdateOptions{})
	require.NoError(t, err)
	plan = h.plan(t, registriesPlanName)
	plan.Status.Applying = []string{"node-4"}
	upgradeapiv1.PlanComplete.False(plan)
	_, err = h.cs.UpgradeV1().Plans(plan.Namespace).Update(context.Background(), plan, metav1.UpdateOptions{})
	require.NoError(t, err)
	h.reconcile(t, registriesPlanName)
	assert.Equal(t, "", h.holder(t))
}
