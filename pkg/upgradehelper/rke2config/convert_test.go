package rke2config

import (
	"encoding/json"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

const (
	testVIP       = "10.0.0.100"
	vipServer     = "https://10.0.0.100:9345"
	initServer    = "https://10.0.0.11:9345"
	serverToken   = "K10c0ffee::server:s3cr3t-server"
	agentToken    = "K10c0ffee::node:s3cr3t-agent"
	rancherdToken = "s3cr3t-rancherd"
	clusterToken  = "s3cr3t-cluster"
	localToken    = "s3cr3t-local"
)

var secretValues = []string{serverToken, agentToken, rancherdToken, clusterToken, localToken, "s3cr3t"}

// caprFile renders a node config the way Rancher v2.15.3 CAPR addConfigFile
// does after PruneEmpty: json.MarshalIndent with sorted keys and no trailing
// newline.
func caprFile(t *testing.T, config map[string]any) string {
	t.Helper()
	data, err := json.MarshalIndent(config, "", "  ")
	require.NoError(t, err)
	return string(data)
}

// caprLabels is CAPR addLabels: the rke.cattle.io/labels annotation, the
// machine UID label and the plan.cattle.io lifecycle labels of the CAPI
// cluster and machine, sorted.
func caprLabels(machine string) []string {
	labels := []string{
		"harvesterhci.io/managed=true",
		"rke.cattle.io/machine=uid-" + machine,
		"plan.cattle.io/cluster-group=cluster.x-k8s.io",
		"plan.cattle.io/cluster-kind=Cluster",
		"plan.cattle.io/cluster-name=local",
		"plan.cattle.io/machine-group=cluster.x-k8s.io",
		"plan.cattle.io/machine-kind=Machine",
		"plan.cattle.io/machine-name=" + machine,
	}
	slices.Sort(labels)
	return labels
}

// labelChanges is what Convert reports for the labels of caprLabels(machine).
func labelChanges(machine string) []string {
	return []string{
		"--node-label: removed plan.cattle.io/cluster-group=cluster.x-k8s.io",
		"--node-label: removed plan.cattle.io/cluster-kind=Cluster",
		"--node-label: removed plan.cattle.io/cluster-name=local",
		"--node-label: removed plan.cattle.io/machine-group=cluster.x-k8s.io",
		"--node-label: removed plan.cattle.io/machine-kind=Machine",
		"--node-label: removed plan.cattle.io/machine-name=" + machine,
		"--node-label: removed rke.cattle.io/machine=uid-" + machine,
	}
}

// controlPlaneConfig holds what CAPR addETCD, addRoleConfig, addToken,
// addAddresses and addLabels write for a node with all three roles.
func controlPlaneConfig(nodeIP, machine string) map[string]any {
	return map[string]any{
		"agent-token":                         agentToken,
		"cni":                                 "multus,canal",
		"etcd-snapshot-retention":             5,
		"etcd-snapshot-schedule-cron":         "0 */5 * * *",
		"kube-controller-manager-arg":         []string{"cert-dir=/var/lib/rancher/rke2/server/tls/kube-controller-manager", "secure-port=10257"},
		"kube-controller-manager-extra-mount": []string{"/var/lib/rancher/rke2/server/tls/kube-controller-manager:/var/lib/rancher/rke2/server/tls/kube-controller-manager"},
		"kube-scheduler-arg":                  []string{"cert-dir=/var/lib/rancher/rke2/server/tls/kube-scheduler", "secure-port=10259"},
		"kube-scheduler-extra-mount":          []string{"/var/lib/rancher/rke2/server/tls/kube-scheduler:/var/lib/rancher/rke2/server/tls/kube-scheduler"},
		"node-ip":                             []string{nodeIP},
		"node-label":                          caprLabels(machine),
		"private-registry":                    "/etc/rancher/rke2/registries.yaml",
		"token":                               serverToken,
	}
}

func initServerConfig() map[string]any {
	config := controlPlaneConfig("10.0.0.11", "custom-a1")
	config["node-name"] = "harvester-node-0"
	return config
}

func joinedServerConfig() map[string]any {
	config := controlPlaneConfig("10.0.0.12", "custom-b2")
	config["server"] = initServer
	config["node-external-ip"] = []string{"203.0.113.12"}
	config["advertise-address"] = "10.0.0.12"
	config["tls-san"] = []string{"203.0.113.12"}
	config["system-default-registry"] = "registry.example.com:5000"
	return config
}

func workerConfig() map[string]any {
	return map[string]any{
		"node-ip":          []string{"10.0.0.13"},
		"node-label":       caprLabels("custom-c3"),
		"private-registry": "/etc/rancher/rke2/registries.yaml",
		"server":           initServer,
		"token":            agentToken,
	}
}

func witnessConfig() map[string]any {
	return map[string]any{
		"agent-token":                 agentToken,
		"cni":                         "multus,canal",
		"disable-apiserver":           true,
		"disable-controller-manager":  true,
		"disable-scheduler":           true,
		"etcd-snapshot-retention":     5,
		"etcd-snapshot-schedule-cron": "0 */5 * * *",
		"node-ip":                     []string{"10.0.0.14"},
		"node-label":                  caprLabels("custom-d4"),
		"node-taint":                  []string{"node-role.kubernetes.io/etcd:NoExecute"},
		"private-registry":            "/etc/rancher/rke2/registries.yaml",
		"server":                      initServer,
		"token":                       serverToken,
	}
}

// The files below are what rancherd, the installer and Harvester's node
// scripts write next to 50-rancher.yaml.
const (
	rancherdJoin = "server: https://10.0.0.100:9345\ntoken: " + rancherdToken + "\nnode-label:\n- harvesterhci.io/managed=true\n"
	rancherdInit = "token: " + rancherdToken + "\nnode-label:\n- harvesterhci.io/managed=true\n"
	// The installer's 90-harvester-server.yaml on the first node.
	installerServer = "cni: multus,canal\ncluster-cidr: 10.52.0.0/16\nservice-cidr: 10.53.0.0/16\ncluster-dns: 10.53.0.10\ntls-san:\n  - 10.0.0.100\naudit-policy-file: /etc/rancher/rke2/config.yaml.d/92-harvester-kube-audit-policy.yaml\n"
	// The promote script's 90-harvester-server.yaml.
	promotedServer = "server: https://10.0.0.100:9345\ntoken: '" + clusterToken + "'\ncni: multus,canal\ncluster-cidr: 10.52.0.0/16\nservice-cidr: 10.53.0.0/16\ncluster-dns: 10.53.0.10\ntls-san:\n  - 10.0.0.100\naudit-policy-file: /etc/rancher/rke2/config.yaml.d/92-harvester-kube-audit-policy.yaml\n"
	harvesterAgent = "kubelet-arg:\n- \"max-pods=200\"\n"
	harvesterVIP   = "server: https://10.0.0.100:9345\n"
	witnessTaint   = "node-taint:\n- \"node-role.kubernetes.io/etcd=true:NoExecute\"\n"
	cdi            = "# handle the permission issue of Longhorn for CDI\n\"nonroot-devices\": true\n"
	auditPolicy    = "apiVersion: audit.k8s.io/v1\nkind: Policy\nomitStages:\n  - \"ResponseStarted\"\n  - \"ResponseComplete\"\nrules:\n  - level: Metadata\n    verbs: [\"create\", \"delete\", \"patch\"]\n"
	cpuManager     = "kubelet-arg+:\n- \"cpu-manager-policy=static\""
)

func initServerFiles(t *testing.T) map[string]string {
	return map[string]string{
		"40-rancherd.yaml":                    rancherdInit,
		RancherFile:                           caprFile(t, initServerConfig()),
		"90-harvester-server.yaml":            installerServer,
		"91-harvester-cdi.yaml":               cdi,
		"92-harvester-kube-audit-policy.yaml": auditPolicy,
		"99-z01-harvester-cpu-manager.yaml":   cpuManager,
	}
}

func joinedServerFiles(t *testing.T) map[string]string {
	return map[string]string{
		"40-rancherd.yaml":                  rancherdJoin,
		RancherFile:                         caprFile(t, joinedServerConfig()),
		"90-harvester-agent.yaml":           harvesterAgent,
		"99-z01-harvester-cpu-manager.yaml": cpuManager,
	}
}

func workerFiles(t *testing.T) map[string]string {
	return map[string]string{
		"40-rancherd.yaml":                  rancherdJoin,
		RancherFile:                         caprFile(t, workerConfig()),
		"90-harvester-agent.yaml":           harvesterAgent,
		"90-harvester-vip.yaml":             harvesterVIP,
		"99-z01-harvester-cpu-manager.yaml": cpuManager,
	}
}

func isRancherLabelFlag(flag string) bool {
	for _, prefix := range []string{"rke.cattle.io/", "cluster.x-k8s.io/", "plan.cattle.io/"} {
		if strings.HasPrefix(flag, "--node-label="+prefix) {
			return true
		}
	}
	return false
}

func with(files map[string]string, name, content string) map[string]string {
	files = maps.Clone(files)
	files[name] = content
	return files
}

// readDir returns every file in dir, temp files included.
func readDir(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	files := map[string]string{}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		require.NoError(t, err)
		files[entry.Name()] = string(data)
	}
	return files
}

func newConfigDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "config.yaml.d")
	writeFiles(t, dir, files)
	return dir
}

func assertNoSecrets(t *testing.T, text string) {
	t.Helper()
	for _, secret := range secretValues {
		assert.NotContains(t, text, secret)
	}
}

// assertNodeFile checks that 50-harvester-node.yaml holds want with its keys
// in the order CAPR wrote them.
func assertNodeFile(t *testing.T, dir string, want map[string]any) {
	t.Helper()
	path := filepath.Join(dir, NodeFile)
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	got := yaml.MapSlice{}
	require.NoError(t, yaml.Unmarshal(data, &got))
	keys := make([]string, 0, len(got))
	values := map[string]any{}
	for _, item := range got {
		keys = append(keys, item.Key.(string))
		values[item.Key.(string)] = item.Value
	}
	assert.Equal(t, slices.Sorted(maps.Keys(want)), keys)
	wantJSON, err := json.Marshal(want)
	require.NoError(t, err)
	gotJSON, err := json.Marshal(values)
	require.NoError(t, err)
	assert.JSONEq(t, string(wantJSON), string(gotJSON))
}

func TestConvert(t *testing.T) {
	type testCase struct {
		name  string
		files map[string]string
		vip   string
		// wantNode is the content of 50-harvester-node.yaml.
		wantNode map[string]any
		// wantChanges are the reported changes to the effective arguments.
		wantChanges []string
		// wantServer is the effective --server after the conversion; empty
		// means unchanged.
		wantServer string
	}

	convertedNode := func(config map[string]any, server string) map[string]any {
		config["node-label"] = []string{"harvesterhci.io/managed=true"}
		if server != "" {
			config["server"] = server
		}
		return config
	}

	cases := []testCase{
		{
			name:        "init server keeps having no server key",
			files:       initServerFiles(t),
			vip:         testVIP,
			wantNode:    convertedNode(initServerConfig(), ""),
			wantChanges: labelChanges("custom-a1"),
		},
		{
			name:        "joined server points at the VIP",
			files:       joinedServerFiles(t),
			vip:         testVIP,
			wantNode:    convertedNode(joinedServerConfig(), vipServer),
			wantChanges: append([]string{"--server: " + initServer + " -> " + vipServer}, labelChanges("custom-b2")...),
			wantServer:  vipServer,
		},
		{
			name:        "promoted server keeps the server and token of 90-harvester-server.yaml",
			files:       with(joinedServerFiles(t), "90-harvester-server.yaml", promotedServer),
			vip:         testVIP,
			wantNode:    convertedNode(joinedServerConfig(), vipServer),
			wantChanges: labelChanges("custom-b2"),
		},
		{
			name:        "worker keeps the server of 90-harvester-vip.yaml",
			files:       workerFiles(t),
			vip:         testVIP,
			wantNode:    convertedNode(workerConfig(), vipServer),
			wantChanges: labelChanges("custom-c3"),
		},
		{
			name: "witness keeps its disable keys",
			files: map[string]string{
				"40-rancherd.yaml":                  rancherdJoin,
				RancherFile:                         caprFile(t, witnessConfig()),
				"90-harvester-agent.yaml":           harvesterAgent,
				"99-harvester-witness.yaml":         witnessTaint,
				"99-z01-harvester-cpu-manager.yaml": cpuManager,
			},
			vip:         testVIP,
			wantNode:    convertedNode(witnessConfig(), vipServer),
			wantChanges: append([]string{"--server: " + initServer + " -> " + vipServer}, labelChanges("custom-d4")...),
			wantServer:  vipServer,
		},
		{
			name:        "IPv6 VIP is bracketed",
			files:       joinedServerFiles(t),
			vip:         "fd00::100",
			wantNode:    convertedNode(joinedServerConfig(), "https://[fd00::100]:9345"),
			wantChanges: append([]string{"--server: " + initServer + " -> https://[fd00::100]:9345"}, labelChanges("custom-b2")...),
			wantServer:  "https://[fd00::100]:9345",
		},
		{
			name: "a cluster.x-k8s.io label is dropped too",
			files: map[string]string{
				RancherFile: caprFile(t, map[string]any{
					"node-label": []string{"cluster.x-k8s.io/cluster-name=local", "harvesterhci.io/managed=true"},
					"token":      serverToken,
				}),
			},
			vip:         testVIP,
			wantNode:    map[string]any{"node-label": []string{"harvesterhci.io/managed=true"}, "token": serverToken},
			wantChanges: []string{"--node-label: removed cluster.x-k8s.io/cluster-name=local"},
		},
		{
			name: "only dropped labels leave an empty list that still replaces earlier labels",
			files: map[string]string{
				"40-rancherd.yaml": rancherdInit,
				RancherFile:        caprFile(t, map[string]any{"node-label": []string{"rke.cattle.io/machine=uid-e5"}}),
			},
			vip:         testVIP,
			wantNode:    map[string]any{"node-label": []string{}},
			wantChanges: []string{"--node-label: removed rke.cattle.io/machine=uid-e5"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := newConfigDir(t, tc.files)
			basefile := strings.TrimSuffix(dir, ".d")
			before := effectiveFlags(t, basefile)

			result, err := Convert(dir, net.ParseIP(tc.vip))
			require.NoError(t, err)

			assert.True(t, result.Converted)
			assert.Equal(t, tc.wantChanges, result.Changes)
			assertNoSecrets(t, strings.Join(result.Changes, "\n"))

			wantFiles := maps.Clone(tc.files)
			delete(wantFiles, RancherFile)
			gotFiles := readDir(t, dir)
			delete(gotFiles, NodeFile)
			assert.Equal(t, wantFiles, gotFiles, "only 50-rancher.yaml is replaced, and no temp file is left")
			assertNodeFile(t, dir, tc.wantNode)

			// RKE2's arguments lose the dropped labels and, where the
			// effective server came from 50-rancher.yaml, point at the VIP.
			var want []string
			for _, flag := range before {
				switch {
				case isRancherLabelFlag(flag):
				case strings.HasPrefix(flag, "--server=") && tc.wantServer != "":
					want = append(want, "--server="+tc.wantServer)
				default:
					want = append(want, flag)
				}
			}
			assert.Equal(t, want, effectiveFlags(t, basefile))
		})
	}
}

func TestConvertRefusesOtherChanges(t *testing.T) {
	// 50-local.yaml sorts between 50-harvester-node.yaml and 50-rancher.yaml,
	// so its token beats the converted file but not the original.
	files := with(joinedServerFiles(t), "50-local.yaml", "token: "+localToken+"\n")
	dir := newConfigDir(t, files)

	_, err := Convert(dir, net.ParseIP(testVIP))

	var disallowed *DisallowedChangesError
	require.ErrorAs(t, err, &disallowed)
	assert.Equal(t, []string{`--token: ["<redacted>"] -> ["<redacted>"]`}, disallowed.Differences)
	assertNoSecrets(t, err.Error())
	assert.Equal(t, files, readDir(t, dir), "no file is changed")
}

func TestConvertConverges(t *testing.T) {
	vip := net.ParseIP(testVIP)

	t.Run("second run is a no-op", func(t *testing.T) {
		dir := newConfigDir(t, workerFiles(t))
		_, err := Convert(dir, vip)
		require.NoError(t, err)
		converted := readDir(t, dir)

		result, err := Convert(dir, vip)
		require.NoError(t, err)
		assert.Equal(t, Result{}, result)
		assert.Equal(t, converted, readDir(t, dir))
	})

	t.Run("crash after the rename finishes from 50-rancher.yaml", func(t *testing.T) {
		files := joinedServerFiles(t)
		dir := newConfigDir(t, files)
		first, err := Convert(dir, vip)
		require.NoError(t, err)
		converted := readDir(t, dir)
		writeFiles(t, dir, map[string]string{RancherFile: files[RancherFile]})

		result, err := Convert(dir, vip)
		require.NoError(t, err)
		assert.Equal(t, first, result)
		assert.Equal(t, converted, readDir(t, dir))
	})

	t.Run("crash before the rename leaves a temp file that is replaced", func(t *testing.T) {
		files := workerFiles(t)
		dir := newConfigDir(t, files)
		require.NoError(t, os.WriteFile(filepath.Join(dir, tempFile), []byte("server: https://10.0.0.11:9345\n"), 0o644))

		result, err := Convert(dir, vip)
		require.NoError(t, err)
		assert.True(t, result.Converted)
		assert.NotContains(t, readDir(t, dir), tempFile)
		assertNodeFile(t, dir, func() map[string]any {
			config := workerConfig()
			config["node-label"] = []string{"harvesterhci.io/managed=true"}
			config["server"] = vipServer
			return config
		}())
	})

	t.Run("nothing to convert removes a leftover temp file", func(t *testing.T) {
		files := map[string]string{
			"40-rancherd.yaml": rancherdJoin,
			NodeFile:           "server: https://10.0.0.100:9345\n",
			tempFile:           "server: https://10.0.0.11:9345\n",
		}
		dir := newConfigDir(t, files)

		result, err := Convert(dir, vip)
		require.NoError(t, err)
		assert.Equal(t, Result{}, result)
		delete(files, tempFile)
		assert.Equal(t, files, readDir(t, dir))
	})
}

func TestConvertRejectsAMissingConfigDir(t *testing.T) {
	vip := net.ParseIP(testVIP)

	_, err := Convert(filepath.Join(t.TempDir(), "config.yaml.d"), vip)
	assert.ErrorIs(t, err, os.ErrNotExist)

	_, err = Convert(t.TempDir(), vip)
	assert.Error(t, err)
}
