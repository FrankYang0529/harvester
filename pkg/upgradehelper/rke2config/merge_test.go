package rke2config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// effectiveFlags returns the flags that RKE2 builds from basefile and its
// drop-ins, in the form upstream readConfigFile returns them.
func effectiveFlags(t *testing.T, basefile string) []string {
	t.Helper()
	files, err := readConfigFiles(basefile)
	require.NoError(t, err)
	args, err := files.merge()
	require.NoError(t, err)
	var flags []string
	for _, a := range args {
		for _, v := range a.values {
			flags = append(flags, flagName(a.key)+"="+v)
		}
	}
	return flags
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o700))
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
}

// The files and the expected flags come from running upstream k3s
// readConfigFile at c2fdd7c56c2c on the same tree.
func TestMergeMatchesUpstreamDropinPrecedence(t *testing.T) {
	base := filepath.Join(t.TempDir(), "config.yaml")
	writeFiles(t, base+".d", map[string]string{
		"40-rancherd.yaml":                  "server: https://vip:9345\ntoken: rancherd-token\nnode-label:\n- harvesterhci.io/managed=true\n",
		"50-rancher.yaml":                   "{\n  \"server\": \"https://10.0.0.11:9345\",\n  \"token\": \"capr-token\",\n  \"node-label\": [\"harvesterhci.io/managed=true\", \"rke.cattle.io/machine=uid\"],\n  \"node-taint\": []\n}\n",
		"90-harvester-vip.yaml":             "server: https://vip:9345\n",
		"99-z01-harvester-cpu-manager.yaml": "kubelet-arg+:\n- \"cpu-manager-policy=static\"",
		"90-harvester-agent.yaml":           "kubelet-arg:\n- \"max-pods=200\"\n",
	})

	assert.Equal(t, []string{
		"--server=https://vip:9345",
		"--token=capr-token",
		"--node-label=harvesterhci.io/managed=true",
		"--node-label=rke.cattle.io/machine=uid",
		"--kubelet-arg=max-pods=200",
		"--kubelet-arg=cpu-manager-policy=static",
	}, effectiveFlags(t, base))

	require.NoError(t, os.Remove(filepath.Join(base+".d", "90-harvester-vip.yaml")))
	assert.Equal(t, []string{
		"--server=https://10.0.0.11:9345",
		"--token=capr-token",
		"--node-label=harvesterhci.io/managed=true",
		"--node-label=rke.cattle.io/machine=uid",
		"--kubelet-arg=max-pods=200",
		"--kubelet-arg=cpu-manager-policy=static",
	}, effectiveFlags(t, base))
}

func TestMergeReadsBaseFileThenYAMLDropins(t *testing.T) {
	base := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(base, []byte("t: base\nkubelet-arg: a\nnode-ip: 10.0.0.1\n"), 0o600))
	writeFiles(t, base+".d", map[string]string{
		"10-a.YML":       "kubelet-arg+: [b, c]\n",
		"20-b.yaml.tmp":  "node-ip: 10.0.0.9\n",
		"20-c.txt":       "node-ip: 10.0.0.9\n",
		"30-d.yaml":      "kubelet-arg+:\n- d\nnode-ip: 10.0.0.2\n",
		".40-hidden.yml": "t: hidden\n",
	})
	require.NoError(t, os.Mkdir(filepath.Join(base+".d", "50-dir.yaml"), 0o700))

	assert.Equal(t, []string{
		"-t=hidden",
		"--kubelet-arg=a",
		"--kubelet-arg=b",
		"--kubelet-arg=c",
		"--kubelet-arg=d",
		"--node-ip=10.0.0.2",
	}, effectiveFlags(t, base))
}
