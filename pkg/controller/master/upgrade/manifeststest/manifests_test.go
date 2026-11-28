// Package manifeststest runs the steps of package/upgrade/upgrade_manifests.sh against a fake
// cluster.
package manifeststest

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/harvester/harvester/pkg/installer/config"
)

const (
	upgradeName        = "hvst-upgrade-test"
	sourceChartVersion = "1.9.1"
	targetChartVersion = "1.11.0"
	vip                = "192.168.100.10"
	kubevirtVersion    = "1.9.1-150700.3.5"
	fleetChartVersion  = "110.0.3+up0.16.3"
	sucChartVersion    = "110.0.0"

	// The repo values that detect_repo and detect_upgrade read from the upgrade repo and the
	// Upgrade, for tests that run upgrade steps of today.
	repoValues = "REPO_HARVESTER_VERSION=v1.11.0; REPO_OS_VERSION=v1.11.0; REPO_HARVESTER_CHART_VERSION=" + targetChartVersion +
		"; REPO_KUBEVIRT_VERSION=" + kubevirtVersion +
		"; REPO_MONITORING_CHART_VERSION=108.0.0; REPO_LOGGING_CHART_VERSION=108.0.0; UPGRADE_PREVIOUS_VERSION=v1.9.1" +
		"; REPO_FLEET_CHART_VERSION=" + fleetChartVersion + "; REPO_SUC_CHART_VERSION=" + sucChartVersion + "; "
)

func TestMain(m *testing.M) {
	if dir := os.Getenv(stateEnv); dir != "" {
		switch tool := filepath.Base(os.Args[0]); tool {
		case "kubectl", "helm", "curl", "harvester-installer":
			os.Exit(runFake(dir, tool, os.Args[1:]))
		}
	}
	os.Exit(m.Run())
}

type fixture struct {
	*fakeCluster
	bin string
	tmp string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	for _, tool := range []string{"bash", "jq", "yq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("the upgrade scripts need %s", tool)
		}
	}
	base := t.TempDir()
	f := &fixture{
		fakeCluster: &fakeCluster{dir: filepath.Join(base, "state")},
		bin:         filepath.Join(base, "bin"),
		tmp:         filepath.Join(base, "tmp"),
	}
	self, err := os.Executable()
	require.NoError(t, err)
	for _, dir := range []string{f.dir, f.bin, f.tmp} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	for _, tool := range []string{"kubectl", "helm", "curl", "harvester-installer"} {
		require.NoError(t, os.Symlink(self, filepath.Join(f.bin, tool)))
	}
	require.NoError(t, os.WriteFile(filepath.Join(f.bin, "sleep"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	f.setFlag("target-chart-version", targetChartVersion)
	return f
}

// script runs commands in bash after sourcing upgrade_manifests.sh, as the apply-manifests Job
// would run them, and returns the combined output.
func (f *fixture) script(t *testing.T, commands string) (string, error) {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "..", "package", "upgrade", "upgrade_manifests.sh"))
	require.NoError(t, err)
	allowedCRDs, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "..", "hack", "rancher-free", "allowed-crds.txt"))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-e", "-c", `source "$1"; UPGRADE_TMP_DIR=$2; cd "$2"; `+commands, "harness", path, f.tmp)
	cmd.Env = append(os.Environ(),
		"PATH="+f.bin+":"+os.Getenv("PATH"),
		stateEnv+"="+f.dir,
		"HARVESTER_UPGRADE_NAME="+upgradeName,
		"RANCHER_FREE_ALLOWED_CRDS="+allowedCRDs,
		"TMPDIR="+f.tmp,
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, ctx.Err(), "the script timed out:\n%s", out)
	return string(out), err
}

func (f *fixture) mustRun(t *testing.T, commands string) string {
	t.Helper()
	out, err := f.script(t, commands)
	require.NoError(t, err, out)
	return out
}

// changes returns the changes that the scripts made, in order.
func (f *fixture) changes(t *testing.T) []mutation {
	t.Helper()
	file, err := os.Open(filepath.Join(f.dir, "mutations.log"))
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	defer file.Close()
	var changes []mutation
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1<<20), 1<<24)
	for scanner.Scan() {
		var m mutation
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &m))
		changes = append(changes, m)
	}
	require.NoError(t, scanner.Err())
	return changes
}

// changesSince returns the changes after the first n.
func (f *fixture) changesSince(t *testing.T, n int) []mutation {
	all := f.changes(t)
	if n > len(all) {
		return nil
	}
	return all[n:]
}

func (f *fixture) nodeActions(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, "node-actions.log"))
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func (f *fixture) object(t *testing.T, resource, namespace, name string) object {
	obj, ok := f.get(resource, namespace, name)
	if t == nil {
		if !ok {
			panic(fmt.Sprintf("%s %s/%s is missing", resource, namespace, name))
		}
		return obj
	}
	t.Helper()
	require.True(t, ok, "%s %s/%s is missing", resource, namespace, name)
	return obj
}

func (f *fixture) exists(resource, namespace, name string) bool {
	_, ok := f.get(resource, namespace, name)
	return ok
}

func (f *fixture) add(resource, apiVersion, kind, namespace, name string, fields object) {
	metadata := object{"name": name}
	if namespace != "" {
		metadata["namespace"] = namespace
	}
	if extra, ok := fields["metadata"].(object); ok {
		for k, v := range extra {
			metadata[k] = v
		}
	}
	if metadata["uid"] == nil {
		metadata["uid"] = "uid-" + name
	}
	obj := object{"apiVersion": apiVersion, "kind": kind}
	for k, v := range fields {
		obj[k] = v
	}
	obj["metadata"] = metadata
	f.put(resource, obj)
}

func b64(s string) string {
	return base64.StdEncoding.EncodeToString([]byte(s))
}

func labels(kv ...string) object {
	m := object{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

// types installs the resource types that every Harvester has.
func (f *fixture) types() {
	for _, r := range []string{"secrets", "configmaps", "deployments", "pods", "services", "nodes", "ingresses",
		"apiservices", "plans.upgrade.cattle.io", "users.management.cattle.io", "clusters.management.cattle.io",
		managedCharts, "settings.harvesterhci.io", tlsStores, "validatingwebhookconfigurations",
		"mutatingwebhookconfigurations", "virtualmachineinstances.kubevirt.io", helmReleases, "storageclasses",
		"settings.longhorn.io", "kubevirts.kubevirt.io", helmCharts, fleetBundles, "bundledeployments.fleet.cattle.io",
		fleetClusters} {
		f.install(r)
	}
	// v1.9 keeps the VIP only here: it has no Service kube-system/ingress-expose and no ConfigMap
	// kube-system/kubevip.
	f.add("configmaps", "v1", "ConfigMap", "harvester-system", "vip", object{"data": object{
		"enabled": "true", "hwAddress": "52:54:00:0e:62:60", "ip": vip, "mode": "dhcp"}})
	f.add(helmReleases, "helm/v3", "Release", "harvester-system", "harvester", object{"values": object{
		"generalJob": object{"image": object{"repository": "registry.suse.com/bci/bci-base", "tag": "16.0"}},
	}})
	f.add("settings.harvesterhci.io", "harvesterhci.io/v1beta1", "Setting", "", "ssl-certificates", object{"value": ""})
	f.add("virtualmachineinstances.kubevirt.io", "kubevirt.io/v1", "VirtualMachineInstance", "default", "vm-1", object{})
	f.add("pods", "v1", "Pod", "kube-system", "etcd-node-1", object{
		"metadata": object{"labels": labels("component", "etcd")}, "status": object{"phase": "Running"}})
	f.setFlag("etcd-members", "8e9e05c52164694d, started, node-1-6c1a, https://10.0.0.1:2380, https://10.0.0.1:2379, false\n"+
		"91bc3c398fb3c146, started, node-2-0b7e, https://10.0.0.2:2380, https://10.0.0.2:2379, false\n")
	for _, n := range []string{"node-1", "node-2", "node-3"} {
		f.add("nodes", "v1", "Node", "", n, object{"metadata": object{"labels": labels(
			"kubernetes.io/hostname", n, "node-role.kubernetes.io/control-plane", "true",
			"node-role.kubernetes.io/etcd", "true", "harvesterhci.io/managed", "true")}})
	}
	f.add("nodes", "v1", "Node", "", "witness", object{"metadata": object{"labels": labels(
		"kubernetes.io/hostname", "witness", "node-role.kubernetes.io/etcd", "true",
		"node-role.harvesterhci.io/witness", "true", "harvesterhci.io/managed", "true")}})
	f.add("deployments", "apps/v1", "Deployment", "cattle-system", "harvester-cluster-repo", object{})
	f.add("storageclasses", "storage.k8s.io/v1", "StorageClass", "", "harvester-longhorn", object{"metadata": object{
		"annotations": labels("storageclass.kubernetes.io/is-default-class", "true")}})
	f.add("settings.longhorn.io", "longhorn.io/v1beta2", "Setting", "longhorn-system", "node-drain-policy", object{"value": "allow-if-replica-is-stopped"})
	f.add("settings.longhorn.io", "longhorn.io/v1beta2", "Setting", "longhorn-system", "detach-manually-attached-volumes-when-cordoned", object{"value": "true"})
	f.add("kubevirts.kubevirt.io", "kubevirt.io/v1", "KubeVirt", "harvester-system", "kubevirt", object{
		"status": object{"phase": "Deployed", "observedKubeVirtVersion": kubevirtVersion}})
	for _, chart := range []string{"harvester", "harvester-crd", "rancher-monitoring-crd", "rancher-logging-crd"} {
		f.add(managedCharts, "management.cattle.io/v3", "ManagedChart", "fleet-local", chart, object{
			"metadata": object{"generation": float64(1)},
			"spec":     object{"version": sourceChartVersion, "timeoutSeconds": float64(600)},
			"status":   object{"observedGeneration": float64(1), "summary": object{"ready": float64(1)}, "unavailable": float64(0)},
		})
	}
}

// managedChartBundles are the Bundles that the harvester ManagedCharts render, and the namespace of
// their BundleDeployments.
var managedChartBundles = []string{"mcc-harvester", "mcc-harvester-crd", "mcc-rancher-logging-crd", "mcc-rancher-monitoring-crd"}

const bundleDeploymentNamespace = "cluster-fleet-local-local-1a3d67d0a899"

// fleetState adds what fleet keeps for the ManagedCharts: the Bundles, their BundleDeployments, the
// agent's own Bundle, and the fleet Cluster fleet-local/local with the kubeconfig Secret it uses.
func (f *fixture) fleetState(kubeConfigSecret string) {
	for _, b := range append(managedChartBundles, "fleet-agent-local") {
		f.add(fleetBundles, "fleet.cattle.io/v1alpha1", "Bundle", "fleet-local", b, object{
			"metadata": object{"generation": float64(2)}, "spec": object{"helm": object{"chart": b}}})
		f.add("bundledeployments.fleet.cattle.io", "fleet.cattle.io/v1alpha1", "BundleDeployment", bundleDeploymentNamespace, b, object{
			"metadata": object{"labels": labels("fleet.cattle.io/bundle-name", b, "fleet.cattle.io/bundle-namespace", "fleet-local")},
			"spec":     object{"deploymentID": "s-" + b + ":0f3a"}})
	}
	f.add(fleetClusters, "fleet.cattle.io/v1alpha1", "Cluster", "fleet-local", "local", object{
		"metadata": object{"finalizers": []any{"fleet.cattle.io/cluster-finalizer"}},
		"spec":     object{"clientID": "client-6f2d", "kubeConfigSecret": kubeConfigSecret},
		"status":   object{"conditions": []any{object{"type": "Ready", "status": "True"}}}})
	f.add("pods", "v1", "Pod", "cattle-fleet-local-system", "fleet-agent-0", object{"status": object{"phase": "Running"}})
}

// rancherCluster is a v1.9.1 cluster with three servers and a witness, as the previous release leaves it.
func rancherCluster(t *testing.T) *fixture {
	f := newFixture(t)
	f.types()
	for _, r := range []string{"machines.cluster.x-k8s.io", "clusters.cluster.x-k8s.io", "rkecontrolplanes.rke.cattle.io"} {
		f.install(r)
	}
	// The previous release installs Rancher with negative chart replicas, which sets this annotation.
	f.add("deployments", "apps/v1", "Deployment", "cattle-system", "rancher", object{
		"metadata": object{"annotations": labels("management.cattle.io/scale-available", "3")},
		"spec":     object{"replicas": float64(3)}})
	for _, p := range []string{"rancher-7d9f-a", "rancher-7d9f-b"} {
		f.add("pods", "v1", "Pod", "cattle-system", p, object{
			"metadata": object{"labels": labels("app", "rancher")}, "status": object{"phase": "Running"}})
	}
	f.add("pods", "v1", "Pod", "cattle-system", "helm-operation-done", object{"status": object{"phase": "Succeeded"}})
	for i, m := range []string{"custom-1", "custom-2", "custom-3", "custom-4"} {
		f.add("secrets", "v1", "Secret", "fleet-local", m+"-machine-plan", object{
			"type": "rke.cattle.io/machine-plan",
			"data": object{"plan": b64("plan-" + m), "appliedPlan": b64("plan-" + m), "plan-state": b64("succeeded")},
		})
		f.add("machines.cluster.x-k8s.io", "cluster.x-k8s.io/v1beta1", "Machine", "fleet-local", m, object{
			"status": object{"phase": "Running", "nodeRef": object{"name": []string{"node-1", "node-2", "node-3", "witness"}[i]}}})
	}
	f.add("clusters.cluster.x-k8s.io", "cluster.x-k8s.io/v1beta1", "Cluster", "fleet-local", "local", object{"spec": object{}})
	f.add("rkecontrolplanes.rke.cattle.io", "rke.cattle.io/v1", "RKEControlPlane", "fleet-local", "local", object{
		"spec": object{"rotateCertificates": object{"generation": float64(2)}}, "status": object{"certificateRotationGeneration": float64(2)}})
	f.add("secrets", "v1", "Secret", "fleet-local", "local-rke-state", object{
		"metadata": object{"ownerReferences": []any{object{"apiVersion": "rke.cattle.io/v1", "kind": "RKEControlPlane", "name": "local", "uid": "uid-local"}}},
		"type":     "rke.cattle.io/cluster-state",
		"data":     object{"serverToken": b64("token1"), "agentToken": b64("token1")},
	})
	f.add("users.management.cattle.io", "management.cattle.io/v3", "User", "", "user-8m2kd", object{
		"metadata":           object{"labels": labels("authz.management.cattle.io/bootstrapping", "admin-user")},
		"username":           "admin",
		"mustChangePassword": false,
	})
	f.add("users.management.cattle.io", "management.cattle.io/v3", "User", "", "user-bob", object{"username": "bob"})
	f.add("secrets", "v1", "Secret", "cattle-local-user-passwords", "user-8m2kd", object{
		"metadata": object{"annotations": labels("cattle.io/password-hash", "pbkdf2sha3512")},
		"type":     "Opaque",
		"data":     object{"password": b64("derived-key-of-the-admin-password"), "salt": b64("salt-of-the-admin-password")},
	})
	f.add("secrets", "v1", "Secret", "cattle-system", "tls-rancher-internal-ca", object{
		"type": "kubernetes.io/tls",
		"data": object{"tls.crt": b64("-----BEGIN CERTIFICATE-----\nrancher CA\n-----END CERTIFICATE-----\n"), "tls.key": b64("rancher CA key")},
	})
	f.add("secrets", "v1", "Secret", "cattle-system", "tls-rancher-internal", object{"type": "kubernetes.io/tls"})
	f.add("clusters.management.cattle.io", "management.cattle.io/v3", "Cluster", "", "local", object{"status": object{"provider": "rke2"}})
	f.add("ingresses", "networking.k8s.io/v1", "Ingress", "cattle-system", "rancher-expose", object{"spec": object{"ingressClassName": "traefik"}})
	f.add("apiservices", "apiregistration.k8s.io/v1", "APIService", "", "v1.ext.cattle.io", object{
		"spec": object{"group": "ext.cattle.io", "version": "v1", "service": object{"namespace": "cattle-system", "name": "imperative-api-extension"}}})
	for _, s := range []string{"rancher", "rancher-internal", "imperative-api-extension"} {
		f.add("services", "v1", "Service", "cattle-system", s, object{})
	}
	for _, p := range []string{"system-agent-upgrader", "system-agent-upgrader-windows"} {
		f.add(plans, "upgrade.cattle.io/v1", "Plan", "cattle-system", p, object{"spec": object{}})
	}
	f.add("secrets", "v1", "Secret", "cattle-system", "stv-aggregation", object{"type": "Opaque"})
	f.add("validatingwebhookconfigurations", "admissionregistration.k8s.io/v1", "ValidatingWebhookConfiguration", "", "rancher.cattle.io", object{})
	f.add("mutatingwebhookconfigurations", "admissionregistration.k8s.io/v1", "MutatingWebhookConfiguration", "", "rancher.cattle.io", object{})
	f.add(helmReleases, "helm/v3", "Release", "cattle-system", "rancher-webhook", object{"values": object{}})
	f.add(tlsStores, "traefik.io/v1alpha1", "TLSStore", "cattle-system", "default", object{
		"spec": object{"defaultCertificate": object{"secretName": "tls-rancher-internal"}}})
	f.add("clusterrepos.catalog.cattle.io", "catalog.cattle.io/v1", "ClusterRepo", "", "harvester-charts", object{
		"spec": object{"url": "http://harvester-cluster-repo.cattle-system/charts"}, "status": object{"downloadTime": "2026-11-27T10:00:00Z"}})

	// Rancher installs fleet and SUC as system charts, at the versions that this release ships.
	f.fleetState("local-kubeconfig")
	f.add(helmReleases, "helm/v3", "Release", "cattle-fleet-system", "fleet-crd", object{"revision": float64(3), "chartVersion": fleetChartVersion})
	f.add(helmReleases, "helm/v3", "Release", "cattle-fleet-system", "fleet", object{"revision": float64(3), "chartVersion": fleetChartVersion,
		"values": object{"bootstrap": object{"enabled": false}, "apiServerURL": "https://192.168.100.10", "priorityClassName": "rancher-critical"}})
	f.add(helmReleases, "helm/v3", "Release", "cattle-system", "mcc-local-managed-system-upgrade-controller", object{
		"revision": float64(2), "chartVersion": sucChartVersion, "values": object{}})
	for _, d := range []string{"fleet-controller", "gitjob", "helmops"} {
		f.add("deployments", "apps/v1", "Deployment", "cattle-fleet-system", d, object{"status": object{"availableReplicas": float64(1)}})
	}
	f.add("deployments", "apps/v1", "Deployment", "cattle-system", "system-upgrade-controller", object{
		"metadata": object{"generation": float64(1)}, "renderedValues": object{}, "status": object{"availableReplicas": float64(1)}})
	f.capiState()
	// The rancher release owns the Deployment and Rancher's PriorityClass.
	f.add("priorityclasses.scheduling.k8s.io", "scheduling.k8s.io/v1", "PriorityClass", "", "rancher-critical", object{
		"metadata": object{"labels": labels("app.kubernetes.io/managed-by", "Helm")}, "value": float64(1000000000), "description": "Rancher critical"})
	f.add("serviceaccounts", "v1", "ServiceAccount", "cattle-system", "rancher", object{})
	f.add(helmReleases, "helm/v3", "Release", "cattle-system", "rancher", object{"resources": []any{
		object{"resource": "deployments", "namespace": "cattle-system", "name": "rancher"},
		object{"resource": "serviceaccounts", "namespace": "cattle-system", "name": "rancher"},
		object{"resource": "priorityclasses.scheduling.k8s.io", "name": "rancher-critical"}}})
	f.add("secrets", "v1", "Secret", "cattle-tokens", "token-x7k2p", object{})
	return f
}

func owner(kind, name, uid string) []any {
	return []any{object{"kind": kind, "name": name, "uid": uid}}
}

// crd adds a CRD and installs its type. A CAPI CRD converts through capi-controller-manager.
func (f *fixture) crd(name, group string) {
	spec := object{"group": group, "conversion": object{"strategy": "None"}}
	if group == "cluster.x-k8s.io" {
		spec["conversion"] = object{"strategy": "Webhook", "webhook": object{"clientConfig": object{
			"service": object{"namespace": "cattle-capi-system", "name": "capi-webhook-service"}}}}
	}
	f.add("customresourcedefinitions", "apiextensions.k8s.io/v1", "CustomResourceDefinition", "", name, object{"spec": spec})
	f.install(name)
}

// capiState adds turtles, CAPI and CAPR as Rancher v2.15.3 runs them, with their finalizers and the
// owner references that the garbage collector follows.
func (f *fixture) capiState() {
	for _, r := range []string{"customresourcedefinitions", "namespaces", "serviceaccounts", "clusterroles", "clusterrolebindings",
		"priorityclasses.scheduling.k8s.io"} {
		f.install(r)
	}
	for _, ns := range []string{"default", "kube-system", "harvester-system", "cattle-system", "fleet-local", "local",
		"cattle-fleet-system", "cattle-fleet-local-system", bundleDeploymentNamespace, "cattle-capi-system", "cattle-turtles-system",
		"cattle-global-data", "cattle-global-nt", "cattle-ui-plugin-system", "cattle-provisioning-capi-system",
		"cattle-local-user-passwords", "cattle-tokens", "cattle-impersonation-system"} {
		f.add("namespaces", "v1", "Namespace", "", ns, object{})
	}
	for name, group := range map[string]string{
		// CAPI and turtles
		"clusters.cluster.x-k8s.io": "cluster.x-k8s.io", "machines.cluster.x-k8s.io": "cluster.x-k8s.io",
		"machinesets.cluster.x-k8s.io": "cluster.x-k8s.io", "capiproviders.turtles-capi.cattle.io": "turtles-capi.cattle.io",
		"clusterctlconfigs.turtles-capi.cattle.io": "turtles-capi.cattle.io",
		// CAPR, provisioning and the rest of Rancher
		"rkecontrolplanes.rke.cattle.io": "rke.cattle.io", "rkebootstraps.rke.cattle.io": "rke.cattle.io",
		"custommachines.rke.cattle.io": "rke.cattle.io", "rkeclusters.rke.cattle.io": "rke.cattle.io",
		"etcdsnapshots.rke.cattle.io": "rke.cattle.io", "clusters.provisioning.cattle.io": "provisioning.cattle.io",
		"clusterregistrationtokens.management.cattle.io": "management.cattle.io", "tokens.management.cattle.io": "management.cattle.io",
		"apps.catalog.cattle.io": "catalog.cattle.io", "navlinks.ui.cattle.io": "ui.cattle.io",
		"clusterauthtokens.cluster.cattle.io": "cluster.cattle.io",
		// kept
		"users.management.cattle.io": "management.cattle.io", "clusters.management.cattle.io": "management.cattle.io",
		managedCharts: "management.cattle.io", fleetBundles: "fleet.cattle.io", fleetClusters: "fleet.cattle.io",
		plans: "upgrade.cattle.io", helmCharts: "helm.cattle.io", "etcdsnapshotfiles.k3s.cattle.io": "k3s.cattle.io",
		"virtualmachineinstances.kubevirt.io": "kubevirt.io",
	} {
		f.crd(name, group)
	}

	for _, d := range []struct{ namespace, name string }{
		{"cattle-turtles-system", "rancher-turtles-controller-manager"}, {"cattle-capi-system", "capi-controller-manager"}} {
		f.add("deployments", "apps/v1", "Deployment", d.namespace, d.name, object{"spec": object{"replicas": float64(1)}})
		f.add("pods", "v1", "Pod", d.namespace, d.name+"-6d4f", object{
			"metadata": object{"labels": labels("app", d.name)}, "status": object{"phase": "Running"}})
	}
	f.add(helmReleases, "helm/v3", "Release", "cattle-turtles-system", "rancher-turtles", object{"resources": []any{
		object{"resource": "deployments", "namespace": "cattle-turtles-system", "name": "rancher-turtles-controller-manager"}}})
	for _, kind := range []string{"validatingwebhookconfigurations", "mutatingwebhookconfigurations"} {
		f.add(kind, "admissionregistration.k8s.io/v1", "WebhookConfiguration", "", "capi-"+strings.TrimSuffix(kind, "webhookconfigurations")+"-webhook-configuration",
			object{"metadata": object{"labels": labels("cluster.x-k8s.io/provider", "cluster-api")}})
	}
	f.add("clusterroles", "rbac.authorization.k8s.io/v1", "ClusterRole", "", "capi-manager-role", object{
		"metadata": object{"labels": labels("cluster.x-k8s.io/provider", "cluster-api")}})
	f.add("capiproviders.turtles-capi.cattle.io", "turtles-capi.cattle.io/v1alpha1", "CAPIProvider", "cattle-turtles-system", "cluster-api", object{
		"metadata": object{"finalizers": []any{"provider.cluster.x-k8s.io"}}})
	f.add("clusterctlconfigs.turtles-capi.cattle.io", "turtles-capi.cattle.io/v1alpha1", "ClusterctlConfig", "cattle-turtles-system", "clusterctl-config", object{})

	capiCluster := f.object(nil, "clusters.cluster.x-k8s.io", "fleet-local", "local")
	mapAt(capiCluster, "metadata")["uid"] = "uid-capi-cluster-local"
	mapAt(capiCluster, "metadata")["finalizers"] = []any{"cluster.cluster.x-k8s.io"}
	f.put("clusters.cluster.x-k8s.io", capiCluster)
	cp := f.object(nil, "rkecontrolplanes.rke.cattle.io", "fleet-local", "local")
	mapAt(cp, "metadata")["finalizers"] = []any{"wrangler.cattle.io/rke-control-plane-remove"}
	mapAt(cp, "metadata")["ownerReferences"] = owner("Cluster", "local", "uid-capi-cluster-local")
	f.put("rkecontrolplanes.rke.cattle.io", cp)
	f.add("rkeclusters.rke.cattle.io", "rke.cattle.io/v1", "RKECluster", "fleet-local", "local", object{"metadata": object{
		"uid": "uid-rkecluster-local", "ownerReferences": owner("Cluster", "local", "uid-capi-cluster-local")}})
	for i, m := range []string{"custom-1", "custom-2", "custom-3", "custom-4"} {
		machine := f.object(nil, "machines.cluster.x-k8s.io", "fleet-local", m)
		mapAt(machine, "metadata")["finalizers"] = []any{"machine.cluster.x-k8s.io"}
		f.put("machines.cluster.x-k8s.io", machine)
		bootstrap := m + "-bootstrap"
		f.add("rkebootstraps.rke.cattle.io", "rke.cattle.io/v1", "RKEBootstrap", "fleet-local", bootstrap, object{"metadata": object{
			"finalizers": []any{"wrangler.cattle.io/rke-bootstrap-etcd-removal"}, "ownerReferences": owner("Machine", m, "uid-"+m)}})
		f.add("custommachines.rke.cattle.io", "rke.cattle.io/v1", "CustomMachine", "fleet-local", m, object{"metadata": object{
			"uid": "uid-custommachine-" + m, "finalizers": []any{"wrangler.cattle.io/unmanaged-machine"},
			"ownerReferences": owner("Machine", m, "uid-"+m)}})
		plan := f.object(nil, "secrets", "fleet-local", m+"-machine-plan")
		mapAt(plan, "metadata")["ownerReferences"] = owner("RKEBootstrap", bootstrap, "uid-"+bootstrap)
		f.put("secrets", plan)
		f.add("serviceaccounts", "v1", "ServiceAccount", "fleet-local", m+"-machine-bootstrap", object{"metadata": object{
			"ownerReferences": owner("RKEBootstrap", bootstrap, "uid-"+bootstrap)}})
		node := f.object(nil, "nodes", "", []string{"node-1", "node-2", "node-3", "witness"}[i])
		mapAt(node, "metadata")["finalizers"] = []any{"wrangler.cattle.io/managed-etcd-controller", "wrangler.cattle.io/node-remove-controller"}
		mapAt(mapAt(node, "metadata"), "annotations")["cluster.x-k8s.io/machine"] = m
		f.put("nodes", node)
	}
	f.add("clusters.provisioning.cattle.io", "provisioning.cattle.io/v1", "Cluster", "fleet-local", "local", object{"metadata": object{
		"uid":        "uid-provisioning-cluster-local",
		"finalizers": []any{"wrangler.cattle.io/provisioning-cluster-remove", "wrangler.cattle.io/rke-cluster-remove"}}})
	f.add("secrets", "v1", "Secret", "fleet-local", "local-kubeconfig", object{"metadata": object{
		"ownerReferences": owner("Cluster", "local", "uid-provisioning-cluster-local")}})
	f.add("clusterregistrationtokens.management.cattle.io", "management.cattle.io/v3", "ClusterRegistrationToken", "local", "default-token", object{
		"metadata": object{"finalizers": []any{"wrangler.cattle.io/cluster-registration-token-cleanup"}}})
	mgmt := f.object(nil, "clusters.management.cattle.io", "", "local")
	mapAt(mgmt, "metadata")["uid"] = "uid-mgmt-cluster-local"
	mapAt(mgmt, "metadata")["finalizers"] = []any{"wrangler.cattle.io/mgmt-cluster-remove", "controller.cattle.io/cluster-agent-controller-cleanup"}
	f.put("clusters.management.cattle.io", mgmt)
}

// systemHelmCharts are the HelmCharts that a fresh install of the target version applies.
func systemHelmCharts(t *testing.T, harvesterChartVersion, fleetVersion, sucVersion string) []object {
	t.Helper()
	rendered, err := config.RenderSystemCharts(harvesterChartVersion, fleetVersion, sucVersion, "")
	require.NoError(t, err)
	var doc struct {
		Resources []object `json:"resources"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(rendered), &doc))
	var charts []object
	for _, r := range doc.Resources {
		if r["kind"] == "HelmChart" {
			charts = append(charts, r)
		}
	}
	require.Len(t, charts, 4)
	return charts
}

// harvesterCluster is a cluster of this release, which never had the embedded Rancher.
func harvesterCluster(t *testing.T) *fixture {
	f := newFixture(t)
	f.types()
	chart := f.object(t, managedCharts, "fleet-local", "harvester")
	mapAt(chart, "spec")["version"] = targetChartVersion
	f.put(managedCharts, chart)
	f.add("ingresses", "networking.k8s.io/v1", "Ingress", "harvester-system", "harvester", object{})
	f.add(tlsStores, "traefik.io/v1alpha1", "TLSStore", "cattle-system", "default", object{
		"spec": object{"defaultCertificate": object{"secretName": "tls-harvester-ingress"}}})
	// A cluster of this release runs Harvester's ManagedChart controller.
	f.add("deployments", "apps/v1", "Deployment", "harvester-system", "harvester-managedchart-controller", object{
		"status": object{"availableReplicas": float64(1)}})
	// rancherd applied the system HelmCharts once, and helm-controller installed them.
	f.fleetState("local-cluster")
	for _, chart := range systemHelmCharts(t, targetChartVersion, fleetChartVersion, sucChartVersion) {
		f.store(helmCharts, nil, chart)
	}
	return f
}

func TestPreflightRecordsBaselineAndTakesSnapshot(t *testing.T) {
	f := rancherCluster(t)

	out := f.mustRun(t, "migrate_rancher_preflight")

	record := f.object(t, "configmaps", "harvester-system", "harvester-rancher-migration")
	data := mapAt(record, "data")
	assert.Equal(t, upgradeName, data["upgrade"])
	assert.Equal(t, "false", data["externalRancher"])
	assert.Equal(t, strings.Join([]string{
		"etcd/node-1-6c1a/id\t8e9e05c52164694d",
		"etcd/node-2-0b7e/id\t91bc3c398fb3c146",
		"node/node-1/uid\tuid-node-1",
		"node/node-2/uid\tuid-node-2",
		"node/node-3/uid\tuid-node-3",
		"node/witness/uid\tuid-witness",
		"vmi/default/vm-1/uid\tuid-vm-1",
	}, "\n"), data["baseline"], out)
	assert.Equal(t, "pre-upgrade-"+upgradeName, data["etcdSnapshot"])

	// One snapshot, on the first control-plane node, from a Plan that is gone afterwards.
	assert.Equal(t, []string{"harvester-etcd-snapshot ran on node-1"}, f.nodeActions(t))
	assert.False(t, f.exists(plans, "cattle-system", "harvester-etcd-snapshot"))
	var created object
	for _, c := range f.changes(t) {
		if c.Resource == plans && c.Verb == "create" {
			require.NoError(t, json.Unmarshal(c.Body, &created))
		}
	}
	spec := mapAt(created, "spec")
	assert.Equal(t, "registry.suse.com/bci/bci-base:16.0", mapAt(spec, "upgrade")["image"])
	assert.Contains(t, mapAt(spec, "upgrade")["args"].([]any)[0], "etcd-snapshot save --name pre-upgrade-"+upgradeName)

	// The preflight reads only: its changes are the record and the snapshot Plan.
	for _, c := range f.changes(t) {
		assert.Contains(t, []string{"configmaps/harvester-rancher-migration", plans + "/harvester-etcd-snapshot"},
			c.Resource+"/"+c.Name, "unexpected change %s %s %s/%s", c.Verb, c.Resource, c.Namespace, c.Name)
	}
}

func TestPreflightAbortsBeforeAnyChange(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(f *fixture)
		reason string
	}{
		{"a plan is running", func(f *fixture) {
			s := f.object(t, "secrets", "fleet-local", "custom-2-machine-plan")
			mapAt(s, "data")["plan-state"] = b64("in-progress")
			f.put("secrets", s)
		}, `plan Secret fleet-local/custom-2-machine-plan has not applied its plan (plan-state "in-progress")`},
		{"a plan from an older agent is not applied", func(f *fixture) {
			s := f.object(t, "secrets", "fleet-local", "custom-3-machine-plan")
			delete(mapAt(s, "data"), "plan-state")
			mapAt(s, "data")["appliedPlan"] = b64("older plan")
			f.put("secrets", s)
		}, `plan Secret fleet-local/custom-3-machine-plan has not applied its plan (plan-state "")`},
		{"a drain hook waits", func(f *fixture) {
			s := f.object(t, "secrets", "fleet-local", "custom-1-machine-plan")
			mapAt(mapAt(s, "metadata"), "annotations")["rke.cattle.io/pre-drain"] = "{}"
			f.put("secrets", s)
		}, "plan Secret fleet-local/custom-1-machine-plan has a drain hook that nothing acknowledged"},
		{"an etcd member is being removed", func(f *fixture) {
			n := f.object(t, "nodes", "", "node-3")
			mapAt(mapAt(n, "metadata"), "annotations")["etcd.rke2.cattle.io/remove"] = "true"
			f.put("nodes", n)
		}, "node node-3 has a pending etcd member removal"},
		{"a node is being promoted", func(f *fixture) {
			n := f.object(t, "nodes", "", "node-2")
			mapAt(mapAt(n, "metadata"), "annotations")["harvesterhci.io/promote-status"] = "running"
			f.put("nodes", n)
		}, "node node-2 is being promoted"},
		{"Rancher runs a helm operation", func(f *fixture) {
			f.add("pods", "v1", "Pod", "cattle-system", "helm-operation-x2k9", object{"status": object{"phase": "Running"}})
		}, "Rancher runs the helm operation cattle-system/helm-operation-x2k9"},
		{"certificates are rotating", func(f *fixture) {
			cp := f.object(t, "rkecontrolplanes.rke.cattle.io", "fleet-local", "local")
			mapAt(mapAt(cp, "spec"), "rotateCertificates")["generation"] = float64(3)
			f.put("rkecontrolplanes.rke.cattle.io", cp)
		}, "RKEControlPlane fleet-local/local is rotating certificates"},
		{"encryption keys are rotating", func(f *fixture) {
			cp := f.object(t, "rkecontrolplanes.rke.cattle.io", "fleet-local", "local")
			mapAt(cp, "spec")["rotateEncryptionKeys"] = object{"generation": float64(1)}
			f.put("rkecontrolplanes.rke.cattle.io", cp)
		}, "RKEControlPlane fleet-local/local is rotating encryption keys"},
		{"a machine is not running", func(f *fixture) {
			m := f.object(t, "machines.cluster.x-k8s.io", "fleet-local", "custom-4")
			mapAt(m, "status")["phase"] = "Provisioning"
			f.put("machines.cluster.x-k8s.io", m)
		}, "Machine fleet-local/custom-4 is Provisioning, not Running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := rancherCluster(t)
			tc.break_(f)

			out, err := f.script(t, "migrate_rancher_preflight")

			require.Error(t, err, out)
			assert.Contains(t, out, "preflight: "+tc.reason)
			assert.Contains(t, out, "nothing was changed")
			assert.Empty(t, f.changes(t))
			assert.Empty(t, f.nodeActions(t))
		})
	}
}

func TestPreflightRerunTakesNoSecondSnapshot(t *testing.T) {
	f := rancherCluster(t)
	f.mustRun(t, "migrate_rancher_preflight")
	record := f.object(t, "configmaps", "harvester-system", "harvester-rancher-migration")
	first := len(f.changes(t))

	// The migration's own changes would fail the checks on a rerun, so the record skips them.
	n := f.object(t, "nodes", "", "node-2")
	mapAt(mapAt(n, "metadata"), "annotations")["harvesterhci.io/promote-status"] = "running"
	f.put("nodes", n)
	f.mustRun(t, "migrate_rancher_preflight")

	assert.Equal(t, record, f.object(t, "configmaps", "harvester-system", "harvester-rancher-migration"))
	assert.Equal(t, []string{"harvester-etcd-snapshot ran on node-1"}, f.nodeActions(t), "the node ran the snapshot once")
	for _, c := range f.changesSince(t, first) {
		assert.Equal(t, plans, c.Resource, "a rerun only reapplies the snapshot Plan: %s %s/%s", c.Verb, c.Namespace, c.Name)
	}
}

func TestPreflightRecordsExternalRancher(t *testing.T) {
	f := rancherCluster(t)
	f.add("deployments", "apps/v1", "Deployment", "cattle-system", "cattle-cluster-agent", object{})

	f.mustRun(t, "migrate_rancher_preflight")

	assert.Equal(t, "true", mapAt(f.object(t, "configmaps", "harvester-system", "harvester-rancher-migration"), "data")["externalRancher"])
}

func TestPreflightBaselineWithoutEtcdctl(t *testing.T) {
	f := rancherCluster(t)
	f.setFlag("etcdctl-fails", "")

	out := f.mustRun(t, "migrate_rancher_preflight")

	assert.Contains(t, out, "cannot list the etcd members")
	assert.NotContains(t, mapAt(f.object(t, "configmaps", "harvester-system", "harvester-rancher-migration"), "data")["baseline"], "etcd/")
}

func TestPreflightFailsWhenTheSnapshotDoesNotRun(t *testing.T) {
	f := rancherCluster(t)
	f.setFlag("suc-stopped", "")

	out, err := f.script(t, "MIGRATION_POLL_SECONDS=100; migrate_rancher_preflight")

	require.Error(t, err)
	assert.Contains(t, out, "Plan cattle-system/harvester-etcd-snapshot did not finish in 600s on: node-1")
}

func TestPreflightWithoutRancher(t *testing.T) {
	f := harvesterCluster(t)

	out := f.mustRun(t, "migrate_rancher_preflight")

	assert.Contains(t, out, "no embedded Rancher")
	assert.Empty(t, f.changes(t))
}

func TestCopyDataCopiesWhatOnlyRancherHas(t *testing.T) {
	f := rancherCluster(t)

	f.mustRun(t, "migrate_rancher_copy_data")

	admin := f.object(t, "secrets", "harvester-system", "harvester-admin")
	assert.Equal(t, "Opaque", admin["type"])
	assert.Equal(t, "pbkdf2sha3512", mapAt(mapAt(admin, "metadata"), "annotations")["harvesterhci.io/password-hash"])
	assert.Equal(t, object{
		"username":           b64("admin"),
		"password":           b64("derived-key-of-the-admin-password"),
		"salt":               b64("salt-of-the-admin-password"),
		"mustChangePassword": b64("false"),
	}, mapAt(admin, "data"))

	token := f.object(t, "secrets", "harvester-system", "harvester-cluster-token")
	assert.Equal(t, object{"token": b64("token1")}, mapAt(token, "data"))

	ca := f.object(t, "secrets", "cattle-system", "tls-harvester-ingress-ca")
	assert.Equal(t, "kubernetes.io/tls", ca["type"])
	assert.Equal(t, mapAt(f.object(t, "secrets", "cattle-system", "tls-rancher-internal-ca"), "data"), mapAt(ca, "data"))

	assert.Equal(t, "harvester", mapAt(mapAt(f.object(t, "clusters.management.cattle.io", "", "local"), "metadata"), "labels")["provider.cattle.io"])

	// Every source stays.
	for _, name := range []string{"fleet-local/local-rke-state", "cattle-local-user-passwords/user-8m2kd", "cattle-system/tls-rancher-internal-ca"} {
		ns, n, _ := strings.Cut(name, "/")
		assert.True(t, f.exists("secrets", ns, n), name)
	}

	// A second run finds everything copied.
	before := len(f.changes(t))
	f.mustRun(t, "migrate_rancher_copy_data")
	assert.Empty(t, f.changesSince(t, before))
}

func TestCopyDataBcryptPasswords(t *testing.T) {
	t.Run("in the password Secret", func(t *testing.T) {
		f := rancherCluster(t)
		s := f.object(t, "secrets", "cattle-local-user-passwords", "user-8m2kd")
		mapAt(mapAt(s, "metadata"), "annotations")["cattle.io/password-hash"] = "bcrypt"
		s["data"] = object{"password": b64("$2a$10$bcrypt-hash")}
		f.put("secrets", s)

		f.mustRun(t, "migrate_rancher_copy_data")

		admin := f.object(t, "secrets", "harvester-system", "harvester-admin")
		assert.Equal(t, "bcrypt", mapAt(mapAt(admin, "metadata"), "annotations")["harvesterhci.io/password-hash"])
		assert.Equal(t, object{"username": b64("admin"), "password": b64("$2a$10$bcrypt-hash"), "mustChangePassword": b64("false")}, mapAt(admin, "data"))
	})
	t.Run("in a User from before password Secrets", func(t *testing.T) {
		f := rancherCluster(t)
		f.remove("secrets", "cattle-local-user-passwords", "user-8m2kd")
		u := f.object(t, "users.management.cattle.io", "", "user-8m2kd")
		u["password"] = "$2a$10$legacy-hash"
		u["mustChangePassword"] = true
		f.put("users.management.cattle.io", u)

		f.mustRun(t, "migrate_rancher_copy_data")

		admin := f.object(t, "secrets", "harvester-system", "harvester-admin")
		assert.Equal(t, "bcrypt", mapAt(mapAt(admin, "metadata"), "annotations")["harvesterhci.io/password-hash"])
		assert.Equal(t, object{"username": b64("admin"), "password": b64("$2a$10$legacy-hash"), "mustChangePassword": b64("true")}, mapAt(admin, "data"))
	})
}

func TestCopyDataKeepsACredentialThatChangedAfterTheCopy(t *testing.T) {
	f := rancherCluster(t)
	f.mustRun(t, "migrate_rancher_copy_data")

	// admin sets a new password in Harvester, and the Job reruns.
	admin := f.object(t, "secrets", "harvester-system", "harvester-admin")
	mapAt(admin, "data")["password"] = b64("new-derived-key")
	mapAt(admin, "data")["salt"] = b64("new-salt")
	f.put("secrets", admin)
	before := len(f.changes(t))

	out := f.mustRun(t, "migrate_rancher_copy_data")

	assert.Contains(t, out, "changed after the migration copied it")
	assert.Empty(t, f.changesSince(t, before))
	assert.Equal(t, b64("new-derived-key"), mapAt(f.object(t, "secrets", "harvester-system", "harvester-admin"), "data")["password"])
}

func TestCopyDataFollowsAPasswordChangeInRancher(t *testing.T) {
	f := rancherCluster(t)
	f.mustRun(t, "migrate_rancher_copy_data")

	// admin changes the password in Rancher's UI while the upgrade runs.
	s := f.object(t, "secrets", "cattle-local-user-passwords", "user-8m2kd")
	s["data"] = object{"password": b64("rancher-new-key"), "salt": b64("rancher-new-salt")}
	f.put("secrets", s)

	f.mustRun(t, "migrate_rancher_copy_data")

	data := mapAt(f.object(t, "secrets", "harvester-system", "harvester-admin"), "data")
	assert.Equal(t, b64("rancher-new-key"), data["password"])
	assert.Equal(t, b64("rancher-new-salt"), data["salt"])
}

func TestCopyDataWithoutAnAdminUser(t *testing.T) {
	f := rancherCluster(t)
	f.remove("users.management.cattle.io", "", "user-8m2kd")

	out := f.mustRun(t, "migrate_rancher_copy_data")

	assert.Contains(t, out, "Rancher has no admin User")
	assert.False(t, f.exists("secrets", "harvester-system", "harvester-admin"))
	assert.True(t, f.exists("secrets", "harvester-system", "harvester-cluster-token"))
}

func TestCopyDataRejectsAPasswordWithoutSalt(t *testing.T) {
	f := rancherCluster(t)
	s := f.object(t, "secrets", "cattle-local-user-passwords", "user-8m2kd")
	delete(mapAt(s, "data"), "salt")
	f.put("secrets", s)

	out, err := f.script(t, "migrate_rancher_copy_data")

	require.Error(t, err)
	assert.Contains(t, out, "a form that Harvester cannot read")
	assert.Empty(t, f.changes(t))
}

func TestCopyDataLeavesAHarvesterProviderAlone(t *testing.T) {
	f := rancherCluster(t)
	c := f.object(t, "clusters.management.cattle.io", "", "local")
	mapAt(c, "status")["provider"] = "harvester"
	f.put("clusters.management.cattle.io", c)

	f.mustRun(t, "migrate_rancher_copy_data")

	for _, c := range f.changes(t) {
		assert.NotEqual(t, "clusters.management.cattle.io", c.Resource)
	}
}

func TestCopyDataWithoutRancher(t *testing.T) {
	f := harvesterCluster(t)

	f.mustRun(t, "migrate_rancher_copy_data")

	assert.Empty(t, f.changes(t))
}

func freezeAnnotations() object {
	return object{
		"cluster.x-k8s.io/paused": "true",
		"pre-drain.delete.hook.machine.cluster.x-k8s.io/harvester-teardown":     "harvester",
		"pre-terminate.delete.hook.machine.cluster.x-k8s.io/harvester-teardown": "harvester",
	}
}

func TestFreezeStopsCAPIAndCAPR(t *testing.T) {
	f := rancherCluster(t)
	m := f.object(t, "machines.cluster.x-k8s.io", "fleet-local", "custom-2")
	mapAt(m, "metadata")["annotations"] = freezeAnnotations()
	f.put("machines.cluster.x-k8s.io", m)
	tokenBefore := mapAt(f.object(t, "secrets", "fleet-local", "local-rke-state"), "data")

	out := f.mustRun(t, "migrate_rancher_freeze_capi")

	assert.Equal(t, true, mapAt(f.object(t, "clusters.cluster.x-k8s.io", "fleet-local", "local"), "spec")["paused"])
	for _, name := range []string{"custom-1", "custom-2", "custom-3", "custom-4"} {
		assert.Equal(t, freezeAnnotations(), mapAt(mapAt(f.object(t, "machines.cluster.x-k8s.io", "fleet-local", name), "metadata"), "annotations"), name)
	}
	state := f.object(t, "secrets", "fleet-local", "local-rke-state")
	assert.NotContains(t, mapAt(state, "metadata"), "ownerReferences")
	assert.Equal(t, tokenBefore, mapAt(state, "data"))
	var patched []string
	for _, c := range f.changes(t) {
		patched = append(patched, c.Resource+"/"+c.Name)
	}
	assert.Equal(t, []string{
		"clusters.cluster.x-k8s.io/local",
		"machines.cluster.x-k8s.io/custom-1",
		"machines.cluster.x-k8s.io/custom-3",
		"machines.cluster.x-k8s.io/custom-4",
		"secrets/local-rke-state",
	}, patched, "the Machine that already had the annotations is left alone")
	assert.Contains(t, out, "does not report the pause yet")

	before := len(f.changes(t))
	f.mustRun(t, "migrate_rancher_freeze_capi")
	assert.Empty(t, f.changesSince(t, before))
}

func TestFreezeSeesThePlannerStop(t *testing.T) {
	f := rancherCluster(t)
	cp := f.object(t, "rkecontrolplanes.rke.cattle.io", "fleet-local", "local")
	mapAt(cp, "status")["conditions"] = []any{object{"type": "Ready", "status": "Unknown", "message": "CAPI cluster or RKEControlPlane is paused"}}
	f.put("rkecontrolplanes.rke.cattle.io", cp)

	out := f.mustRun(t, "migrate_rancher_freeze_capi")

	assert.NotContains(t, out, "WARNING")
	assert.Contains(t, out, "CAPI and CAPR are frozen")
}

func TestFreezeWithoutRancher(t *testing.T) {
	f := harvesterCluster(t)

	f.mustRun(t, "migrate_rancher_freeze_capi")

	assert.Empty(t, f.changes(t))
}

// mainSteps replaces the steps of main that the tests do not drive with stubs that log their
// name among the changes. The migration steps and the ManagedChart steps run as they are.
const mainSteps = `
wait_repo() { :; }
detect_repo() { ` + repoValues + ` }
detect_upgrade() { :; }
step() { printf '{"tool":"step","name":"%s"}\n' "$1" >>"$FAKE_CLUSTER_STATE/mutations.log"; }
for s in pre_upgrade_manifest disable_kubevirt_workload_live_migration \
  apply_extra_nonversion_manifests wait_longhorn_upgrade apply_extra_manifests upgrade_addons wait_for_fleet_bundles; do
  eval "$s() { step $s; }"
done
`

// index returns the position of the first change that matches, or -1.
func index(changes []mutation, match func(mutation) bool) int {
	for i, c := range changes {
		if match(c) {
			return i
		}
	}
	return -1
}

func isWrite(resource, namespace, name string) func(mutation) bool {
	return func(c mutation) bool {
		return c.Resource == resource && c.Namespace == namespace && c.Name == name && c.Verb != "delete"
	}
}

// chartSwitch matches the change that moves the harvester ManagedChart to the target version.
func chartSwitch(c mutation) bool {
	if c.Resource != managedCharts || c.Name != "harvester" {
		return false
	}
	var body object
	_ = json.Unmarshal(c.Body, &body)
	return mapAt(body, "spec")["version"] == targetChartVersion
}

func TestChartSwitchKeepsTheIngressOffWhileRancherServesTheUI(t *testing.T) {
	f := rancherCluster(t)

	f.mustRun(t, repoValues+"upgrade_harvester")

	spec := mapAt(f.object(t, managedCharts, "fleet-local", "harvester"), "spec")
	assert.Equal(t, targetChartVersion, spec["version"])
	assert.Equal(t, false, mapAt(mapAt(spec, "values"), "ingress")["enabled"])
	assert.False(t, f.exists("ingresses", "harvester-system", "harvester"), "rancher-expose still serves the UI")
}

func TestChartSwitchWithoutRancherKeepsTheIngress(t *testing.T) {
	f := harvesterCluster(t)

	f.mustRun(t, repoValues+"upgrade_harvester; ensure_ingress_class_name; upgrade_harvester_cluster_repo")

	assert.NotContains(t, mapAt(mapAt(f.object(t, managedCharts, "fleet-local", "harvester"), "spec"), "values"), "ingress")
	assert.True(t, f.exists("ingresses", "harvester-system", "harvester"))
	for _, c := range f.changes(t) {
		assert.NotEqual(t, "ingresses", c.Resource, "nothing touches an Ingress")
	}
}

func TestMainOrdersTheMigration(t *testing.T) {
	f := rancherCluster(t)

	f.mustRun(t, mainSteps+"main")

	changes := f.changes(t)
	sw := index(changes, chartSwitch)
	require.GreaterOrEqual(t, sw, 0, "the harvester chart moves to the target version")
	for _, before := range []struct {
		what  string
		match func(mutation) bool
	}{
		{"the preflight record", isWrite("configmaps", "harvester-system", "harvester-rancher-migration")},
		{"the admin credential", isWrite("secrets", "harvester-system", "harvester-admin")},
		{"the cluster token", isWrite("secrets", "harvester-system", "harvester-cluster-token")},
		{"the ingress CA", isWrite("secrets", "cattle-system", "tls-harvester-ingress-ca")},
		{"the CAPI pause", isWrite("clusters.cluster.x-k8s.io", "fleet-local", "local")},
		{"the last Machine freeze", isWrite("machines.cluster.x-k8s.io", "fleet-local", "custom-4")},
		{"the local-rke-state owner removal", isWrite("secrets", "fleet-local", "local-rke-state")},
	} {
		i := index(changes, before.match)
		require.GreaterOrEqual(t, i, 0, before.what)
		assert.Less(t, i, sw, "%s comes before the chart switch", before.what)
	}
	var body object
	require.NoError(t, json.Unmarshal(changes[sw].Body, &body))
	assert.Equal(t, false, mapAt(mapAt(mapAt(body, "spec"), "values"), "ingress")["enabled"])

	// Rancher stops last: after every ManagedChart change, which only its controller delivers, and
	// after Harvester serves the UI.
	scale := index(changes, func(c mutation) bool { return c.Verb == "scale" && c.Name == "rancher" })
	require.GreaterOrEqual(t, scale, 0)
	for i, c := range changes {
		if c.Resource == managedCharts || c.Tool == "step" || c.Name == "rancher-expose" {
			assert.Less(t, i, scale, "%s %s %s/%s comes before Rancher stops", c.Tool, c.Verb, c.Namespace, c.Name)
		}
		// Harvester's ManagedChart controller and fleet's new owner start only after Rancher's
		// controllers stopped.
		if c.Resource == helmCharts {
			assert.Greater(t, i, scale, "%s %s/%s comes after Rancher stops", c.Verb, c.Namespace, c.Name)
		}
	}
	assert.GreaterOrEqual(t, index(changes, isWrite(helmCharts, "kube-system", "fleet")), 0, "the fleet HelmChart is applied")
	for _, c := range changes {
		if c.Tool == "helm" {
			assert.Contains(t, c.Args, "--no-hooks", "nothing uninstalls with hooks")
		}
		if c.Verb == "delete" {
			assert.NotContains(t, []string{managedCharts, fleetBundles, fleetClusters, "nodes"}, c.Resource, "%s %s/%s", c.Verb, c.Namespace, c.Name)
		}
		// Only Rancher's and CAPI's Namespaces go, and only CRDs that allowed-crds.txt does not keep.
		if c.Verb == "delete" && c.Resource == "namespaces" {
			assert.Contains(t, []string{"cattle-capi-system", "cattle-turtles-system", "local", "cattle-global-data", "cattle-global-nt",
				"cattle-ui-plugin-system", "cattle-provisioning-capi-system", "cattle-tokens", "cattle-local-user-passwords",
				"cattle-impersonation-system"}, c.Name)
		}
		if c.Verb == "delete" && c.Resource == "customresourcedefinitions" {
			assert.NotContains(t, []string{"users.management.cattle.io", "clusters.management.cattle.io", managedCharts, fleetBundles,
				fleetClusters, plans, helmCharts}, c.Name)
		}
	}
	assert.False(t, f.exists(helmReleases, "cattle-system", "rancher"), "the rancher release is gone at the end")
	// The provisioning Cluster goes only once fleet manages fleet-local/local without it, and
	// Rancher, whose handler would uninstall the harvester release with it, has stopped.
	provisioning := index(changes, func(c mutation) bool { return c.Verb == "delete" && c.Resource == "clusters.provisioning.cattle.io" })
	fleet := index(changes, isWrite(helmCharts, "kube-system", "fleet"))
	require.GreaterOrEqual(t, provisioning, 0)
	assert.Less(t, scale, provisioning)
	assert.Less(t, fleet, provisioning)
}

// essentials is what a migration must leave the same however often it crashed: every object,
// without the annotations that record when an upgrade step ran, and the actions on nodes.
func (f *fixture) essentials(t *testing.T) object {
	t.Helper()
	all := object{}
	root := filepath.Join(f.dir, "objects")
	require.NoError(t, filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		require.NoError(t, err)
		obj := object{}
		require.NoError(t, json.Unmarshal(b, &obj))
		meta := mapAt(obj, "metadata")
		delete(meta, "generation")
		annotations := mapAt(meta, "annotations")
		delete(annotations, "upgrade.harvesterhci.io/last-upgrade-time")
		delete(annotations, "harvesterhci.io/upgrade-patched")
		if strings.Contains(path, managedCharts) {
			delete(mapAt(obj, "spec"), "timeoutSeconds")
			delete(obj, "status")
		}
		// Each refresh forces a download a second after the last one, and each rerun of a
		// ManagedChart step redeploys the chart, which moves its BundleDeployment.
		if strings.Contains(path, "clusterrepos.catalog.cattle.io") {
			delete(mapAt(obj, "spec"), "forceUpdate")
			delete(obj, "status")
		}
		if strings.Contains(path, "bundledeployments.fleet.cattle.io") {
			delete(mapAt(obj, "spec"), "deploymentID")
		}
		// The adoption's baseline holds the Bundle generations at its start, which depend on how
		// often the ManagedChart steps before it ran.
		if strings.HasSuffix(path, "harvester-rancher-migration.json") {
			delete(mapAt(obj, "data"), "chartsBaseline")
		}
		rel, _ := filepath.Rel(root, path)
		all[rel] = obj
		return nil
	}))
	actions := map[string]bool{}
	for _, a := range f.nodeActions(t) {
		actions[a] = true
	}
	all["node actions"] = actions
	return all
}

func TestMainConvergesAfterACrashAtAnyChange(t *testing.T) {
	clean := rancherCluster(t)
	clean.mustRun(t, mainSteps+"main")
	want := clean.essentials(t)
	total := 0
	for _, c := range clean.changes(t) {
		if c.Tool != "step" {
			total++
		}
	}
	require.Greater(t, total, 20)
	t.Logf("crashing the Job at each of its %d changes", total)

	for n := 1; n <= total; n++ {
		f := rancherCluster(t)
		require.NoError(t, os.WriteFile(filepath.Join(f.dir, "fail-at"), []byte(strconv.Itoa(n)), 0o644))
		out, err := f.script(t, mainSteps+"main")
		require.Error(t, err, "change %d did not stop the Job:\n%s", n, out)

		// The Job runs again.
		require.NoError(t, os.Remove(filepath.Join(f.dir, "fail-at")))
		f.mustRun(t, mainSteps+"main")
		assert.Equal(t, want, f.essentials(t), "after a crash at change %d", n)
	}
}

// A rerun of the Job after the migration stopped Rancher skips what only Rancher's controllers
// deliver, which the first run did, and never brings Rancher back.
func TestMainRerunsAfterRancherStopped(t *testing.T) {
	clean := rancherCluster(t)
	clean.mustRun(t, mainSteps+"main")
	stop := index(clean.changes(t), func(c mutation) bool { return c.Verb == "scale" && c.Name == "rancher" })
	require.GreaterOrEqual(t, stop, 0)

	f := rancherCluster(t)
	// The Job fails at its first change after the scale-down, so Rancher is stopped.
	n := 0
	for _, c := range clean.changes(t)[:stop+2] {
		if c.Tool != "step" {
			n++
		}
	}
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, "fail-at"), []byte(strconv.Itoa(n)), 0o644))
	_, err := f.script(t, mainSteps+"main")
	require.Error(t, err)
	require.NoError(t, os.Remove(filepath.Join(f.dir, "fail-at")))
	assert.False(t, f.rancherRuns())
	before := len(f.changes(t))

	out := f.mustRun(t, mainSteps+"main")

	assert.Contains(t, out, "Skip upgrade_harvester: it ran before the migration stopped Rancher")
	for _, c := range f.changesSince(t, before) {
		assert.NotEqual(t, managedCharts, c.Resource, "no ManagedChart changes while no controller runs")
		assert.NotEqual(t, "clusterrepos.catalog.cattle.io", c.Resource, "only Rancher would download the ClusterRepo")
		if c.Verb == "scale" && c.Name == "rancher" {
			assert.Equal(t, "0", string(c.Body), "Rancher is never scaled up again")
		}
	}
	if rancher, ok := f.get("deployments", "cattle-system", "rancher"); ok {
		assert.Equal(t, float64(0), mapAt(rancher, "spec")["replicas"])
	}
	assert.Equal(t, clean.essentials(t), f.essentials(t))
}

// beforeCutOver brings a Rancher cluster to the state that the migration leaves before the UI cut-over: the
// copies are made and the harvester chart runs the target version.
func beforeCutOver(t *testing.T, f *fixture) {
	t.Helper()
	f.mustRun(t, repoValues+"migrate_rancher_copy_data; upgrade_harvester")
}

func TestCutOverMovesTheUIToHarvester(t *testing.T) {
	f := rancherCluster(t)
	beforeCutOver(t, f)
	start := len(f.changes(t))

	out := f.mustRun(t, repoValues+"migrate_rancher_cut_over_ui")

	assert.True(t, f.exists("ingresses", "harvester-system", "harvester"))
	assert.False(t, f.exists("ingresses", "cattle-system", "rancher-expose"))
	assert.Equal(t, true, mapAt(mapAt(mapAt(f.object(t, managedCharts, "fleet-local", "harvester"), "spec"), "values"), "ingress")["enabled"])
	assert.Equal(t, "tls-harvester-ingress", mapAt(mapAt(f.object(t, tlsStores, "cattle-system", "default"), "spec"), "defaultCertificate")["secretName"])
	assert.Contains(t, out, "https://"+vip+" answers 200 for /dashboard/ and 401 for an anonymous API call")

	changes := f.changesSince(t, start)
	ingressOn := index(changes, isWrite(managedCharts, "fleet-local", "harvester"))
	exposeGone := index(changes, func(c mutation) bool { return c.Verb == "delete" && c.Name == "rancher-expose" })
	tlsSwitch := index(changes, isWrite("settings.harvesterhci.io", "", "ssl-certificates"))
	require.GreaterOrEqual(t, ingressOn, 0)
	assert.Less(t, ingressOn, exposeGone, "the harvester Ingress exists before rancher-expose goes")
	assert.Less(t, exposeGone, tlsSwitch)

	// A rerun finds the UI moved, and a rerun of the chart switch leaves the Ingress on.
	before := len(f.changes(t))
	f.mustRun(t, repoValues+"migrate_rancher_cut_over_ui")
	assert.Empty(t, f.changesSince(t, before))
	f.mustRun(t, repoValues+"upgrade_harvester; migrate_rancher_cut_over_ui")
	assert.Equal(t, true, mapAt(mapAt(mapAt(f.object(t, managedCharts, "fleet-local", "harvester"), "spec"), "values"), "ingress")["enabled"])
	assert.True(t, f.exists("ingresses", "harvester-system", "harvester"))
}

func TestCutOverKeepsTheUsersCertificate(t *testing.T) {
	f := rancherCluster(t)
	s := f.object(t, "settings.harvesterhci.io", "", "ssl-certificates")
	s["value"] = `{"publicCertificate":"user cert","privateKey":"user key","ca":""}`
	f.put("settings.harvesterhci.io", s)
	beforeCutOver(t, f)

	f.mustRun(t, repoValues+"migrate_rancher_cut_over_ui")

	assert.Equal(t, "tls-ingress", mapAt(mapAt(f.object(t, tlsStores, "cattle-system", "default"), "spec"), "defaultCertificate")["secretName"])
}

func TestCutOverFailsWhenTheCertificateDoesNotChainToTheCopiedCA(t *testing.T) {
	f := rancherCluster(t)
	beforeCutOver(t, f)
	// Harvester has not issued its certificate, so traefik serves its own.
	f.setFlag("no-ingress-certificate", "")
	f.remove("secrets", "cattle-system", "tls-harvester-ingress")

	out, err := f.script(t, repoValues+"MIGRATION_POLL_SECONDS=100; migrate_rancher_cut_over_ui")

	require.Error(t, err)
	assert.Contains(t, out, "answers 000 for /dashboard/")
	assert.Contains(t, out, "gave up after 300s waiting for Harvester to serve the UI")
}

func TestDetectHarvesterVIP(t *testing.T) {
	t.Run("from ConfigMap harvester-system/vip, as v1.9 has it", func(t *testing.T) {
		f := rancherCluster(t)

		out := f.mustRun(t, `detect_harvester_vip; echo "vip=$HARVESTER_VIP"`)

		assert.Contains(t, out, "vip="+vip+"\n")
	})
	t.Run("from the Service ingress-expose of an older layout", func(t *testing.T) {
		f := rancherCluster(t)
		f.remove("configmaps", "harvester-system", "vip")
		f.add("services", "v1", "Service", "kube-system", "ingress-expose", object{"spec": object{"loadBalancerIP": "10.0.0.50"}})

		out := f.mustRun(t, `detect_harvester_vip; echo "vip=$HARVESTER_VIP"`)

		assert.Contains(t, out, "vip=10.0.0.50\n")
	})
	t.Run("from no source", func(t *testing.T) {
		f := rancherCluster(t)
		f.remove("configmaps", "harvester-system", "vip")

		out := f.mustRun(t, `detect_harvester_vip; echo "vip=$HARVESTER_VIP"`)

		assert.Contains(t, out, "vip=\n")
	})
}

func TestCutOverWithoutRancher(t *testing.T) {
	f := harvesterCluster(t)

	f.mustRun(t, repoValues+"migrate_rancher_cut_over_ui")

	assert.Empty(t, f.changes(t))
}

// beforeStop brings a Rancher cluster to the state that the migration leaves before it stops Rancher.
func beforeStop(t *testing.T, f *fixture) {
	t.Helper()
	f.mustRun(t, repoValues+"migrate_rancher_preflight; migrate_rancher_copy_data; upgrade_harvester; migrate_rancher_cut_over_ui")
}

func TestStopRancherStopsRancherAndTheNodeAgents(t *testing.T) {
	f := rancherCluster(t)
	beforeStop(t, f)
	start := len(f.changes(t))

	f.mustRun(t, repoValues+"migrate_rancher_stop_rancher")

	rancher := f.object(t, "deployments", "cattle-system", "rancher")
	assert.Equal(t, float64(0), mapAt(rancher, "spec")["replicas"])
	assert.NotContains(t, mapAt(mapAt(rancher, "metadata"), "annotations"), "management.cattle.io/scale-available",
		"Rancher's scale-available controller would scale it back up")
	assert.False(t, f.exists("pods", "cattle-system", "rancher-7d9f-a"))
	for _, gone := range []struct{ resource, namespace, name string }{
		{"apiservices", "", "v1.ext.cattle.io"},
		{"services", "cattle-system", "imperative-api-extension"},
		{"services", "cattle-system", "rancher"},
		{"services", "cattle-system", "rancher-internal"},
		{plans, "cattle-system", "system-agent-upgrader"},
		{plans, "cattle-system", "system-agent-upgrader-windows"},
		{plans, "cattle-system", "harvester-disable-system-agent"},
		{"secrets", "cattle-system", "stv-aggregation"},
		{helmReleases, "cattle-system", "rancher-webhook"},
		{"validatingwebhookconfigurations", "", "rancher.cattle.io"},
		{"mutatingwebhookconfigurations", "", "rancher.cattle.io"},
	} {
		assert.False(t, f.exists(gone.resource, gone.namespace, gone.name), "%s %s/%s remains", gone.resource, gone.namespace, gone.name)
	}
	// What Harvester needs stays.
	assert.True(t, f.exists("deployments", "cattle-system", "rancher"), "the rancher release goes later, without hooks")
	assert.True(t, f.exists("secrets", "cattle-system", "tls-rancher-internal-ca"))

	actions := f.nodeActions(t)
	for _, n := range []string{"node-1", "node-2", "node-3", "witness"} {
		assert.Contains(t, actions, "harvester-disable-system-agent ran on "+n)
	}
	assert.NotContains(t, strings.Join(actions, "\n"), "helm ran the hooks")

	changes := f.changesSince(t, start)
	scale := index(changes, func(c mutation) bool { return c.Verb == "scale" && c.Name == "rancher" })
	require.GreaterOrEqual(t, scale, 0)
	require.Less(t, scale+1, len(changes))
	annotate := index(changes, func(c mutation) bool { return c.Verb == "annotate" && c.Name == "rancher" })
	require.GreaterOrEqual(t, annotate, 0)
	assert.Less(t, annotate, scale, "the annotation goes before the scale-down")
	assert.Equal(t, "delete apiservices v1.ext.cattle.io", changes[scale+1].Verb+" "+changes[scale+1].Resource+" "+changes[scale+1].Name,
		"the ext APIService goes right after Rancher stops")
	uninstall := index(changes, func(c mutation) bool { return c.Tool == "helm" })
	webhook := index(changes, isWrite("validatingwebhookconfigurations", "", "rancher.cattle.io"))
	vwc := index(changes, func(c mutation) bool { return c.Verb == "delete" && c.Resource == "validatingwebhookconfigurations" })
	assert.Less(t, scale, uninstall, "systemcharts would reinstall rancher-webhook while Rancher runs")
	assert.Less(t, uninstall, vwc)
	assert.Equal(t, -1, webhook)

	// A rerun applies and removes the agent Plan again, which runs on no node.
	before := len(f.changes(t))
	f.mustRun(t, repoValues+"migrate_rancher_stop_rancher")
	for _, c := range f.changesSince(t, before) {
		assert.Equal(t, plans+"/harvester-disable-system-agent", c.Resource+"/"+c.Name)
	}
	assert.Equal(t, actions, f.nodeActions(t))
}

func TestStopRancherKeepsWhatAnExternalRancherNeeds(t *testing.T) {
	f := rancherCluster(t)
	f.add("deployments", "apps/v1", "Deployment", "cattle-system", "cattle-cluster-agent", object{})
	s := f.object(t, "secrets", "cattle-system", "stv-aggregation")
	s["data"] = object{"url": b64("https://rancher.example.com/v3/connect"), "token": b64("stv-cluster-token")}
	f.put("secrets", s)
	beforeStop(t, f)

	f.mustRun(t, repoValues+"migrate_rancher_stop_rancher")

	assert.Equal(t, s["data"], mapAt(f.object(t, "secrets", "cattle-system", "stv-aggregation"), "data"))
	assert.False(t, f.exists("services", "cattle-system", "rancher"), "cattle-cluster-agent takes over once Service rancher is gone")
	assert.True(t, f.exists("deployments", "cattle-system", "cattle-cluster-agent"))
}

func TestStopRancherWaitsForTheUIToMove(t *testing.T) {
	f := rancherCluster(t)
	f.mustRun(t, repoValues+"migrate_rancher_preflight; migrate_rancher_copy_data; upgrade_harvester")
	before := len(f.changes(t))

	out, err := f.script(t, repoValues+"migrate_rancher_stop_rancher")

	require.Error(t, err)
	assert.Contains(t, out, "Rancher still serves the UI")
	assert.Empty(t, f.changesSince(t, before))
}

func TestStopRancherWithoutRancher(t *testing.T) {
	f := harvesterCluster(t)

	f.mustRun(t, repoValues+"migrate_rancher_stop_rancher")

	assert.Empty(t, f.changes(t))
}

// beforeAdopt brings a Rancher cluster to the state that the migration leaves before it adopts the charts.
func beforeAdopt(t *testing.T, f *fixture) {
	t.Helper()
	beforeStop(t, f)
	f.mustRun(t, repoValues+"migrate_rancher_stop_rancher")
}

// bundleSpecs are the Bundles and BundleDeployments of the ManagedCharts, without the
// annotations that their owner rewrites.
func (f *fixture) bundleSpecs(t *testing.T) object {
	t.Helper()
	all := object{}
	for _, b := range managedChartBundles {
		bundle := f.object(t, fleetBundles, "fleet-local", b)
		all["bundle/"+b] = object{"generation": mapAt(bundle, "metadata")["generation"], "spec": bundle["spec"]}
		all["bundledeployment/"+b] = f.object(t, "bundledeployments.fleet.cattle.io", bundleDeploymentNamespace, b)["spec"]
	}
	return all
}

func TestAdoptChartsTakesOverFromRancher(t *testing.T) {
	f := rancherCluster(t)
	beforeAdopt(t, f)
	bundles := f.bundleSpecs(t)
	clientID := mapAt(f.object(t, fleetClusters, "fleet-local", "local"), "spec")["clientID"]
	deploymentID := mapAt(f.object(t, "bundledeployments.fleet.cattle.io", bundleDeploymentNamespace, "mcc-harvester"), "spec")["deploymentID"]
	start := len(f.changes(t))

	out := f.mustRun(t, repoValues+"migrate_rancher_adopt_charts")

	// The four HelmCharts of a fresh install exist, as the installer renders them.
	for _, want := range systemHelmCharts(t, targetChartVersion, fleetChartVersion, sucChartVersion) {
		name := str(mapAt(want, "metadata")["name"])
		got := f.object(t, helmCharts, "kube-system", name)
		assert.Equal(t, want["spec"], got["spec"], name)
		assert.Equal(t, mapAt(want, "metadata")["labels"], mapAt(got, "metadata")["labels"], name)
	}
	// Each release that Rancher installed continues at revision n+1, and the controller is new.
	for _, r := range []struct {
		namespace, name string
		revision        float64
	}{
		{"cattle-fleet-system", "fleet-crd", 4},
		{"cattle-fleet-system", "fleet", 4},
		{"cattle-system", "mcc-local-managed-system-upgrade-controller", 3},
		{"harvester-system", "harvester-managedchart-controller", 1},
	} {
		revision, status, _ := releaseState(f.object(t, helmReleases, r.namespace, r.name))
		assert.Equal(t, r.revision, revision, r.name)
		assert.Equal(t, "deployed", status, r.name)
	}
	assert.Equal(t, true, mapAt(mapAt(f.object(t, helmReleases, "cattle-fleet-system", "fleet"), "values"), "bootstrap")["enabled"])
	// fleet manages fleet-local/local in place, and gitjob and helmops are gone.
	cluster := f.object(t, fleetClusters, "fleet-local", "local")
	assert.Equal(t, "local-cluster", mapAt(cluster, "spec")["kubeConfigSecret"])
	assert.Equal(t, clientID, mapAt(cluster, "spec")["clientID"])
	assert.False(t, f.exists("deployments", "cattle-fleet-system", "gitjob"))
	assert.False(t, f.exists("deployments", "cattle-fleet-system", "helmops"))
	// No Bundle changed, so no harvester chart was redeployed, and the SUC pod stayed.
	assert.Equal(t, bundles, f.bundleSpecs(t))
	assert.Equal(t, float64(1), mapAt(f.object(t, "deployments", "cattle-system", "system-upgrade-controller"), "metadata")["generation"])
	assert.NotContains(t, out, "WARNING")
	assert.Contains(t, out, "every mcc-* Bundle is unchanged")

	// The changes: the baseline in the record, then the HelmCharts in the adoption order,
	// and no ManagedChart.
	var order []string
	for _, c := range f.changesSince(t, start) {
		assert.NotEqual(t, managedCharts, c.Resource, "the adoption changes no ManagedChart")
		order = append(order, c.Verb+" "+c.Resource+" "+c.Name)
	}
	assert.Equal(t, []string{
		"patch configmaps harvester-rancher-migration",
		"create " + helmCharts + " harvester-managedchart-controller",
		"create " + helmCharts + " fleet-crd",
		"create " + helmCharts + " fleet",
		"create " + helmCharts + " mcc-local-managed-system-upgrade-controller",
	}, order)
	baseline := mapAt(f.object(t, "configmaps", "harvester-system", "harvester-rancher-migration"), "data")["chartsBaseline"]
	assert.Contains(t, baseline, "release/cattle-fleet-system/fleet/revision\t3")
	assert.Contains(t, baseline, fmt.Sprintf("bundledeployment/mcc-harvester/deploymentID\t%s", deploymentID))

	// A rerun finds everything adopted.
	before := len(f.changes(t))
	f.mustRun(t, repoValues+"migrate_rancher_adopt_charts")
	assert.Empty(t, f.changesSince(t, before))
}

func TestAdoptChartsWaitsForRancherToStop(t *testing.T) {
	f := rancherCluster(t)
	beforeStop(t, f)
	before := len(f.changes(t))

	out, err := f.script(t, repoValues+"migrate_rancher_adopt_charts")

	require.Error(t, err)
	assert.Contains(t, out, "two ManagedChart controllers must not run together")
	assert.Empty(t, f.changesSince(t, before))
}

func TestAdoptChartsFailsWhenItChangesWhatItMustKeep(t *testing.T) {
	for _, tc := range []struct {
		flag, problem string
	}{
		{"controller-changes-bundles", "bundle/mcc-harvester/generation is %d, it was %d before the adoption"},
		{"fleet-new-client-id", "fleetcluster/fleet-local/local/clientID is a-new-client-id, it was client-6f2d before the adoption"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			f := rancherCluster(t)
			beforeAdopt(t, f)
			f.setFlag(tc.flag, "")
			if strings.Contains(tc.problem, "%d") {
				gen := int(mapAt(f.object(t, fleetBundles, "fleet-local", "mcc-harvester"), "metadata")["generation"].(float64))
				tc.problem = fmt.Sprintf(tc.problem, gen+1, gen)
			}

			out, err := f.script(t, repoValues+"migrate_rancher_adopt_charts")

			require.Error(t, err)
			assert.Contains(t, out, "adoption: "+tc.problem)
			assert.Contains(t, out, "the chart adoption changed what it must keep")
		})
	}
}

func TestAdoptChartsFailsWhenARevisionFails(t *testing.T) {
	f := rancherCluster(t)
	beforeAdopt(t, f)
	f.setFlag("helm-fails-fleet", "")

	out, err := f.script(t, repoValues+"MIGRATION_POLL_SECONDS=100; HELMCHART_TIMEOUT=100; migrate_rancher_adopt_charts")

	require.Error(t, err)
	assert.Contains(t, out, "gave up after 100s waiting for release cattle-fleet-system/fleet to run chart version "+fleetChartVersion)
	assert.False(t, f.exists(helmCharts, "kube-system", "mcc-local-managed-system-upgrade-controller"), "SUC waits for fleet")
}

func TestAdoptChartsWithoutRancher(t *testing.T) {
	f := harvesterCluster(t)

	f.mustRun(t, repoValues+"migrate_rancher_adopt_charts")

	assert.Empty(t, f.changes(t))
}

// An upgrade between releases without Rancher moves the HelmCharts to the new charts, with a merge
// patch that keeps forceConflicts.
func TestAdoptChartsMovesHelmChartsToThisRelease(t *testing.T) {
	f := harvesterCluster(t)
	for _, chart := range systemHelmCharts(t, sourceChartVersion, "109.0.0+up0.15.0", "109.0.0") {
		name := str(mapAt(chart, "metadata")["name"])
		mapAt(chart, "metadata")["labels"] = object{}
		f.store(helmCharts, f.object(t, helmCharts, "kube-system", name), chart)
	}

	f.mustRun(t, repoValues+"migrate_rancher_adopt_charts")

	for _, want := range systemHelmCharts(t, targetChartVersion, fleetChartVersion, sucChartVersion) {
		name := str(mapAt(want, "metadata")["name"])
		got := f.object(t, helmCharts, "kube-system", name)
		assert.Equal(t, want["spec"], got["spec"], name)
		assert.Equal(t, "harvester", mapAt(mapAt(got, "metadata"), "labels")["harvesterhci.io/managed-by"], name)
		revision, _, version := releaseState(f.object(t, helmReleases, str(mapAt(want, "spec")["targetNamespace"]), name))
		assert.Equal(t, float64(3), revision, name)
		assert.Equal(t, mapAt(want, "spec")["version"], version, name)
	}
	for _, c := range f.changes(t) {
		assert.Equal(t, "patch", c.Verb)
		assert.Contains(t, c.Args, "merge")
	}
}

// beforeRemoveCAPI brings a Rancher cluster to the state that the migration leaves before it removes CAPI.
func beforeRemoveCAPI(t *testing.T, f *fixture) {
	t.Helper()
	beforeAdopt(t, f)
	f.mustRun(t, repoValues+"migrate_rancher_freeze_capi; migrate_rancher_adopt_charts")
}

func TestRemoveCAPIRemovesTurtlesCAPIAndCAPR(t *testing.T) {
	f := rancherCluster(t)
	beforeRemoveCAPI(t, f)
	nodes := map[string]any{}
	for _, n := range []string{"node-1", "node-2", "node-3", "witness"} {
		nodes[n] = mapAt(f.object(t, "nodes", "", n), "metadata")["uid"]
	}
	tokenState := f.object(t, "secrets", "fleet-local", "local-rke-state")
	start := len(f.changes(t))

	out := f.mustRun(t, repoValues+"migrate_rancher_remove_capi")

	for _, gone := range []struct{ resource, namespace, name string }{
		{"deployments", "cattle-turtles-system", "rancher-turtles-controller-manager"},
		{"deployments", "cattle-capi-system", "capi-controller-manager"},
		{"pods", "cattle-capi-system", "capi-controller-manager-6d4f"},
		{helmReleases, "cattle-turtles-system", "rancher-turtles"},
		{"validatingwebhookconfigurations", "", "capi-validating-webhook-configuration"},
		{"mutatingwebhookconfigurations", "", "capi-mutating-webhook-configuration"},
		{"clusterroles", "", "capi-manager-role"},
		{"namespaces", "", "cattle-capi-system"},
		{"namespaces", "", "cattle-turtles-system"},
		{"clusters.provisioning.cattle.io", "fleet-local", "local"},
		{"rkecontrolplanes.rke.cattle.io", "fleet-local", "local"},
		{"rkeclusters.rke.cattle.io", "fleet-local", "local"},
		{"rkebootstraps.rke.cattle.io", "fleet-local", "custom-1-bootstrap"},
		{"custommachines.rke.cattle.io", "fleet-local", "custom-4"},
		{"clusterregistrationtokens.management.cattle.io", "local", "default-token"},
		// The garbage collector took what Rancher made for them.
		{"secrets", "fleet-local", "custom-2-machine-plan"},
		{"serviceaccounts", "fleet-local", "custom-3-machine-bootstrap"},
		{"secrets", "fleet-local", "local-kubeconfig"},
	} {
		assert.False(t, f.exists(gone.resource, gone.namespace, gone.name), "%s %s/%s remains", gone.resource, gone.namespace, gone.name)
	}
	for _, crd := range []string{"clusters.cluster.x-k8s.io", "machines.cluster.x-k8s.io", "machinesets.cluster.x-k8s.io",
		"capiproviders.turtles-capi.cattle.io", "clusterctlconfigs.turtles-capi.cattle.io"} {
		assert.False(t, f.exists("customresourcedefinitions", "", crd), crd)
		assert.False(t, f.installed(crd), crd)
	}
	// What the cluster needs stays: the nodes, the cluster token's source, the management Cluster
	// without Rancher's finalizers, fleet, and RKE2's own finalizer on each node.
	for n, uid := range nodes {
		node := f.object(t, "nodes", "", n)
		assert.Equal(t, uid, mapAt(node, "metadata")["uid"], n)
		assert.Equal(t, []any{"wrangler.cattle.io/managed-etcd-controller"}, mapAt(node, "metadata")["finalizers"], n)
		assert.NotContains(t, mapAt(mapAt(node, "metadata"), "annotations"), "etcd.rke2.cattle.io/remove", n)
	}
	assert.Equal(t, mapAt(tokenState, "data"), mapAt(f.object(t, "secrets", "fleet-local", "local-rke-state"), "data"))
	assert.Empty(t, finalizers(f.object(t, "clusters.management.cattle.io", "", "local")))
	assert.True(t, f.exists(fleetClusters, "fleet-local", "local"))
	assert.True(t, f.exists(fleetBundles, "fleet-local", "mcc-harvester"))
	assert.True(t, f.installed("rkecontrolplanes.rke.cattle.io"), "CAPR's CRDs go with the other Rancher CRDs later")
	assert.Contains(t, out, "the garbage collector deletes secrets fleet-local/custom-1-machine-plan (allowed)")
	assert.Contains(t, out, "the nodes and the etcd members are unchanged")

	changes := f.changesSince(t, start)
	at := func(match func(mutation) bool) int { return index(changes, match) }
	scaleTurtles := at(func(c mutation) bool { return c.Verb == "scale" && c.Name == "rancher-turtles-controller-manager" })
	scaleCAPI := at(func(c mutation) bool { return c.Verb == "scale" && c.Name == "capi-controller-manager" })
	webhook := at(func(c mutation) bool { return c.Verb == "delete" && c.Resource == "validatingwebhookconfigurations" })
	capiCluster := at(func(c mutation) bool { return c.Verb == "delete" && c.Resource == "clusters.cluster.x-k8s.io" })
	provisioning := at(func(c mutation) bool { return c.Verb == "delete" && c.Resource == "clusters.provisioning.cattle.io" })
	require.True(t, scaleTurtles >= 0 && scaleCAPI >= 0 && webhook >= 0 && capiCluster >= 0 && provisioning >= 0)
	assert.Less(t, scaleTurtles, scaleCAPI, "turtles would scale CAPI back up")
	assert.Less(t, scaleCAPI, webhook)
	assert.Less(t, webhook, capiCluster)
	assert.Less(t, capiCluster, provisioning)
	for _, c := range changes {
		if c.Verb == "delete" && (c.Resource == "clusters.cluster.x-k8s.io" || c.Resource == "machines.cluster.x-k8s.io") {
			assert.Contains(t, c.Args, "--cascade=orphan", "%s %s", c.Resource, c.Name)
		}
		if c.Tool == "helm" {
			assert.Contains(t, c.Args, "--no-hooks")
		}
		assert.NotContains(t, []string{managedCharts, fleetBundles, fleetClusters, "nodes/delete"}, c.Resource)
		if c.Resource == "nodes" {
			assert.Equal(t, "patch", c.Verb)
		}
	}

	before := len(f.changes(t))
	f.mustRun(t, repoValues+"migrate_rancher_remove_capi")
	assert.Empty(t, f.changesSince(t, before), "a rerun finds everything removed")
}

func TestRemoveCAPIWaitsForFleetToLeaveTheOldKubeconfig(t *testing.T) {
	f := rancherCluster(t)
	beforeAdopt(t, f)
	before := len(f.changes(t))

	out, err := f.script(t, repoValues+"migrate_rancher_remove_capi")

	require.Error(t, err)
	assert.Contains(t, out, "fleet still reaches the local cluster through local-kubeconfig")
	assert.Empty(t, f.changesSince(t, before))
}

func TestRemoveCAPIKeepsWhatTheClusterNeeds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(t *testing.T, f *fixture)
		needed string
	}{
		{"the cluster token's source", func(t *testing.T, f *fixture) {
			s := f.object(t, "secrets", "fleet-local", "local-rke-state")
			mapAt(s, "metadata")["ownerReferences"] = owner("RKEControlPlane", "local", "uid-local")
			f.put("secrets", s)
		}, "secrets fleet-local/local-rke-state"},
		{"a namespace with VMs", func(t *testing.T, f *fixture) {
			f.add("namespaces", "v1", "Namespace", "", "vms", object{"metadata": object{
				"ownerReferences": owner("Cluster", "local", "uid-provisioning-cluster-local")}})
		}, "namespaces vms"},
		{"the fleet Cluster", func(t *testing.T, f *fixture) {
			c := f.object(t, fleetClusters, "fleet-local", "local")
			mapAt(c, "metadata")["ownerReferences"] = owner("Cluster", "local", "uid-provisioning-cluster-local")
			f.put(fleetClusters, c)
		}, fleetClusters + " fleet-local/local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := rancherCluster(t)
			beforeRemoveCAPI(t, f)
			tc.break_(t, f)
			before := len(f.changes(t))

			out, err := f.script(t, repoValues+"migrate_rancher_remove_capi")

			require.Error(t, err)
			assert.Contains(t, out, "deleting the CAPR objects would delete what the cluster needs: "+tc.needed)
			assert.Empty(t, f.changesSince(t, before))
		})
	}
}

func TestRemoveCAPIFailsWhenTheNodesChanged(t *testing.T) {
	f := rancherCluster(t)
	beforeRemoveCAPI(t, f)
	// The baseline says node-2 was cordoned, and now it is not.
	f.mustRun(t, `record_set capiRemovalBaseline "$(node_state | sed 's|^node/node-2/unschedulable\tfalse|node/node-2/unschedulable\ttrue|')"`)

	out, err := f.script(t, repoValues+"migrate_rancher_remove_capi")

	require.Error(t, err)
	assert.Contains(t, out, "CAPI removal: node/node-2/unschedulable is false, it was true")
}

func TestRemoveCAPIWithoutRancher(t *testing.T) {
	f := harvesterCluster(t)

	f.mustRun(t, repoValues+"migrate_rancher_remove_capi")

	assert.Empty(t, f.changes(t))
}

// beforeRemoveRelease brings a Rancher cluster to the state that the migration leaves before it removes the rancher release.
func beforeRemoveRelease(t *testing.T, f *fixture) {
	t.Helper()
	beforeRemoveCAPI(t, f)
	f.mustRun(t, repoValues+"migrate_rancher_remove_capi")
}

func TestRemoveReleaseRemovesWhatRancherLeft(t *testing.T) {
	f := rancherCluster(t)
	beforeRemoveRelease(t, f)
	start := len(f.changes(t))

	out := f.mustRun(t, repoValues+"migrate_rancher_remove_release")

	for _, gone := range []struct{ resource, namespace, name string }{
		{helmReleases, "cattle-system", "rancher"},
		{"deployments", "cattle-system", "rancher"},
		{"serviceaccounts", "cattle-system", "rancher"},
		{"priorityclasses.scheduling.k8s.io", "", "rancher-critical"},
	} {
		assert.False(t, f.exists(gone.resource, gone.namespace, gone.name), "%s %s/%s remains", gone.resource, gone.namespace, gone.name)
	}
	for _, crd := range []string{"rkecontrolplanes.rke.cattle.io", "etcdsnapshots.rke.cattle.io", "clusters.provisioning.cattle.io",
		"clusterregistrationtokens.management.cattle.io", "tokens.management.cattle.io", "apps.catalog.cattle.io",
		"navlinks.ui.cattle.io", "clusterauthtokens.cluster.cattle.io"} {
		assert.False(t, f.exists("customresourcedefinitions", "", crd), "CRD %s remains", crd)
	}
	for _, crd := range []string{"users.management.cattle.io", "clusters.management.cattle.io", managedCharts, fleetBundles,
		fleetClusters, plans, helmCharts, "etcdsnapshotfiles.k3s.cattle.io", "virtualmachineinstances.kubevirt.io"} {
		assert.True(t, f.exists("customresourcedefinitions", "", crd), "CRD %s is gone", crd)
	}
	for _, ns := range []string{"local", "cattle-global-data", "cattle-global-nt", "cattle-ui-plugin-system",
		"cattle-provisioning-capi-system", "cattle-tokens", "cattle-local-user-passwords", "cattle-impersonation-system"} {
		assert.False(t, f.exists("namespaces", "", ns), "Namespace %s remains", ns)
	}
	for _, ns := range []string{"cattle-system", "fleet-local", "cattle-fleet-system", "cattle-fleet-local-system", "harvester-system"} {
		assert.True(t, f.exists("namespaces", "", ns), "Namespace %s is gone", ns)
	}
	// What Harvester runs on stays: SUC, fleet, the ManagedCharts, the credential and the UI's certificate.
	assert.True(t, f.exists("deployments", "cattle-system", "system-upgrade-controller"))
	assert.True(t, f.exists(managedCharts, "fleet-local", "harvester"))
	assert.True(t, f.exists(fleetBundles, "fleet-local", "mcc-harvester"))
	assert.True(t, f.exists("secrets", "harvester-system", "harvester-admin"))
	assert.True(t, f.exists("secrets", "cattle-system", "tls-harvester-ingress-ca"))
	assert.True(t, f.exists("clusters.management.cattle.io", "", "local"))
	assert.NotContains(t, strings.Join(f.nodeActions(t), "\n"), "helm ran the hooks")
	assert.Contains(t, out, "the rancher release, Rancher's CRDs and its Namespaces are removed")
	for _, c := range f.changesSince(t, start) {
		if c.Tool == "helm" {
			assert.Contains(t, c.Args, "--no-hooks")
		}
		assert.NotContains(t, []string{managedCharts, fleetBundles, fleetClusters}, c.Resource)
	}

	before := len(f.changes(t))
	f.mustRun(t, repoValues+"migrate_rancher_remove_release")
	assert.Empty(t, f.changesSince(t, before), "a rerun finds everything removed")
}

func TestRemoveReleaseKeepsRancherCriticalForItsPods(t *testing.T) {
	f := rancherCluster(t)
	beforeRemoveRelease(t, f)
	f.add("pods", "v1", "Pod", "cattle-fleet-local-system", "fleet-agent-1", object{"spec": object{"priorityClassName": "rancher-critical"}})

	out := f.mustRun(t, repoValues+"migrate_rancher_remove_release")

	assert.False(t, f.exists(helmReleases, "cattle-system", "rancher"))
	pc := f.object(t, "priorityclasses.scheduling.k8s.io", "", "rancher-critical")
	assert.Equal(t, float64(1000000000), pc["value"])
	assert.NotContains(t, mapAt(pc, "metadata"), "labels", "it no longer belongs to the release")
	assert.Contains(t, out, "kept PriorityClass rancher-critical for cattle-fleet-local-system/fleet-agent-1")
}

func TestRemoveReleaseOnAnImportedCluster(t *testing.T) {
	f := rancherCluster(t)
	f.add("deployments", "apps/v1", "Deployment", "cattle-system", "cattle-cluster-agent", object{})
	beforeRemoveRelease(t, f)

	f.mustRun(t, repoValues+"migrate_rancher_remove_release")

	// CAPI, CAPR and provisioning go, and what agent-mode Rancher uses stays.
	for _, crd := range []string{"rkecontrolplanes.rke.cattle.io", "clusters.provisioning.cattle.io"} {
		assert.False(t, f.exists("customresourcedefinitions", "", crd), "CRD %s remains", crd)
	}
	for _, crd := range []string{"tokens.management.cattle.io", "apps.catalog.cattle.io", "navlinks.ui.cattle.io", "clusterauthtokens.cluster.cattle.io"} {
		assert.True(t, f.exists("customresourcedefinitions", "", crd), "CRD %s is gone", crd)
	}
	assert.True(t, f.exists("namespaces", "", "cattle-impersonation-system"))
	assert.False(t, f.exists("namespaces", "", "cattle-global-data"))
}

func TestRemoveReleaseKeepsPasswordsUntilHarvesterHasTheCredential(t *testing.T) {
	f := rancherCluster(t)
	beforeRemoveRelease(t, f)
	f.remove("secrets", "harvester-system", "harvester-admin")

	out := f.mustRun(t, repoValues+"migrate_rancher_remove_release")

	assert.True(t, f.exists("namespaces", "", "cattle-local-user-passwords"))
	assert.True(t, f.exists("secrets", "cattle-local-user-passwords", "user-8m2kd"))
	assert.Contains(t, out, "harvester-admin holds no admin password, so cattle-local-user-passwords stays")
}

func TestRemoveReleaseFailsOnAStuckNamespace(t *testing.T) {
	f := rancherCluster(t)
	beforeRemoveRelease(t, f)
	f.add("configmaps", "v1", "ConfigMap", "cattle-global-data", "kept", object{"metadata": object{"finalizers": []any{"example.com/keep"}}})

	out, err := f.script(t, repoValues+"MIGRATION_POLL_SECONDS=100; migrate_rancher_remove_release")

	require.Error(t, err)
	assert.Contains(t, out, "Namespace cattle-global-data is stuck: Some content in the namespace has finalizers remaining")
}

func TestRemoveReleaseWithoutRancher(t *testing.T) {
	f := harvesterCluster(t)

	f.mustRun(t, repoValues+"migrate_rancher_remove_release")

	assert.Empty(t, f.changes(t))
}
