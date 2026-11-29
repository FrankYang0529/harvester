package node

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

const (
	testPromoteNode = "node-4"
	testVIP         = "192.168.0.100"
	// A token with the characters YAML quoting must survive.
	testClusterToken = `my-token's #1 "x"`

	fullServerConfig = `server: https://192.168.0.100:9345
token: 'my-token''s #1 "x"'
cni: multus,canal
cluster-cidr: 10.52.0.0/16
service-cidr: 10.53.0.0/16
cluster-dns: 10.53.0.10
tls-san:
  - 192.168.0.100
audit-policy-file: /etc/rancher/rke2/config.yaml.d/92-harvester-kube-audit-policy.yaml
`
	witnessServerConfig = fullServerConfig + `disable-apiserver: true
disable-controller-manager: true
disable-scheduler: true
`
	disableChartsConfig = `disable:
- rke2-snapshot-controller
- rke2-snapshot-controller-crd
- rke2-snapshot-validation-webhook
`
	allEtcdReady = "node-1 True\nnode-2 True\nnode-3 True\n"
)

// TestPromoteScript renders promote.sh from the harvester chart and runs it as the promote Job
// would, against a fake host root. kubectl, yq, chroot and systemctl are stubs that record
// their calls and keep the units' state in files.
func TestPromoteScript(t *testing.T) {
	script := filepath.Join(t.TempDir(), "promote.sh")
	require.NoError(t, os.WriteFile(script, []byte(renderPromoteScript(t)), 0o644))

	fullServer := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: testPromoteNode}}
	witness := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   testPromoteNode,
		Labels: map[string]string{HarvesterWitnessNodeLabelKey: "true"},
	}}

	t.Run("full server", func(t *testing.T) {
		host := newFakeHost(t, allEtcdReady)

		out, err := host.runJob(t, script, fullServer)
		require.NoError(t, err, out)

		assert.Equal(t, fullServerConfig, host.read(t, "90-harvester-server.yaml"))
		assert.Equal(t, disableChartsConfig, host.read(t, "40-disable-charts.yaml"))
		assert.Equal(t, fullServerConfig, host.state(t, "rke2-server.start-config"), "rke2-server must start with the final config")
		assert.Equal(t, testClusterToken, parsedToken(t, host.read(t, "90-harvester-server.yaml")))
		assert.Equal(t, []string{
			"systemctl disable --now rke2-agent",
			"systemctl enable --now rke2-server",
		}, host.mutatingCalls(t))
		assert.False(t, host.has("rke2-agent.enabled") || host.has("rke2-agent.active"))
		assert.True(t, host.has("rke2-server.enabled") && host.has("rke2-server.active"))
		assert.Contains(t, host.calls(t), "kubectl label --overwrite nodes node-4 node-role.harvesterhci.io/witness-")
		assert.NotContains(t, strings.Join(host.calls(t), "\n"), "nodes.longhorn.io node-4 -n")
		assert.Empty(t, host.tempFiles(t))

		host.assertRerunChangesNothing(t, script, fullServer)
	})

	t.Run("witness", func(t *testing.T) {
		host := newFakeHost(t, allEtcdReady)
		host.setState(t, "longhorn-node", "")

		out, err := host.runJob(t, script, witness)
		require.NoError(t, err, out)

		assert.Equal(t, witnessServerConfig, host.read(t, "90-harvester-server.yaml"))
		assert.Equal(t, witnessServerConfig, host.state(t, "rke2-server.start-config"), "the disable flags must be in place before rke2-server first starts")
		assert.Equal(t, []string{
			"systemctl disable --now rke2-agent",
			"systemctl enable --now rke2-server",
			"kubectl taint nodes node-4 node-role.kubernetes.io/etcd=true:NoExecute --overwrite",
			"kubectl delete nodes.longhorn.io node-4 -n longhorn-system",
		}, host.mutatingCalls(t))
		assert.False(t, host.has("longhorn-node"))

		host.assertRerunChangesNothing(t, script, witness)
	})

	t.Run("an etcd node is not Ready", func(t *testing.T) {
		host := newFakeHost(t, "node-1 True\nnode-2 False\nnode-3 True\n")

		out, err := host.runJob(t, script, fullServer)
		require.Error(t, err, out)
		assert.Contains(t, out, "node-2 False")

		assert.False(t, host.exists("90-harvester-server.yaml"))
		assert.Empty(t, host.mutatingCalls(t))
		assert.True(t, host.has("rke2-agent.enabled") && host.has("rke2-agent.active"))
	})

	t.Run("the CAPR role argument is rejected", func(t *testing.T) {
		host := newFakeHost(t, allEtcdReady)

		out, err := host.run(t, script, nil, "rke.cattle.io/etcd-role=true")
		require.Error(t, err, out)
		assert.False(t, host.exists("90-harvester-server.yaml"))
		assert.Empty(t, host.mutatingCalls(t))
	})
}

func renderPromoteScript(t *testing.T) string {
	t.Helper()
	ch, err := loader.LoadDir(filepath.Join("..", "..", "..", "..", "deploy", "charts", "harvester"))
	require.NoError(t, err)

	// Render only the helpers ConfigMap; the subcharts and other templates do not matter here.
	var templates []*chart.File
	for _, f := range ch.Templates {
		if f.Name == "templates/_helpers.tpl" || f.Name == "templates/configmap.yaml" {
			templates = append(templates, f)
		}
	}
	ch.Templates = templates
	ch.SetDependencies()

	values, err := chartutil.ToRenderValues(ch, map[string]interface{}{},
		chartutil.ReleaseOptions{Name: "harvester", Namespace: "harvester-system"}, nil)
	require.NoError(t, err)
	rendered, err := engine.Render(ch, values)
	require.NoError(t, err)

	reader := utilyaml.NewYAMLReader(bufio.NewReader(strings.NewReader(rendered["harvester/templates/configmap.yaml"])))
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		var cm corev1.ConfigMap
		require.NoError(t, yaml.Unmarshal(doc, &cm))
		if cm.Name == helperConfigMapName {
			require.Contains(t, cm.Data, "promote.sh")
			return cm.Data["promote.sh"]
		}
	}
	t.Fatalf("ConfigMap %s not rendered", helperConfigMapName)
	return ""
}

func parsedToken(t *testing.T, config string) string {
	t.Helper()
	var parsed struct {
		Token string `json:"token"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(config), &parsed))
	return parsed.Token
}

type fakeHost struct {
	root      string
	stateDir  string
	bin       string
	configDir string
}

func newFakeHost(t *testing.T, etcdNodes string) *fakeHost {
	t.Helper()
	base := t.TempDir()
	h := &fakeHost{
		root:     filepath.Join(base, "host"),
		stateDir: filepath.Join(base, "state"),
		bin:      filepath.Join(base, "bin"),
	}
	h.configDir = filepath.Join(h.root, "etc/rancher/rke2/config.yaml.d")
	rke2Bin := filepath.Join(h.root, "var/lib/rancher/rke2/data/v1.36.6-rke2r1/bin")
	for _, dir := range []string{h.stateDir, h.bin, h.configDir, rke2Bin, filepath.Join(h.root, "usr/bin")} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	// /var/lib/rancher/rke2/bin links to the versioned data dir with an absolute target, as on a node.
	require.NoError(t, os.Symlink("/var/lib/rancher/rke2/data/v1.36.6-rke2r1/bin", filepath.Join(h.root, "var/lib/rancher/rke2/bin")))

	replacer := strings.NewReplacer(
		"@STATE@", h.stateDir,
		"@CONFIG@", h.configDir,
		"@NODE@", testPromoteNode,
		"@VIP@", testVIP,
		"@TOKEN@", base64.StdEncoding.EncodeToString([]byte(testClusterToken)),
	)
	writeStub := func(path, body string) {
		require.NoError(t, os.WriteFile(path, []byte(replacer.Replace(body)), 0o755))
	}
	writeStub(filepath.Join(rke2Bin, "kubectl"), kubectlStub)
	writeStub(filepath.Join(h.root, "usr/bin/systemctl"), systemctlStub)
	writeStub(filepath.Join(h.root, "usr/bin/yq"), "#!/bin/sh\ncat > /dev/null\n")
	writeStub(filepath.Join(h.bin, "chroot"), chrootStub)

	h.setState(t, "etcd-nodes", etcdNodes)
	h.setState(t, "rke2-agent.enabled", "")
	h.setState(t, "rke2-agent.active", "")
	return h
}

const kubectlStub = `#!/bin/sh
echo "kubectl $*" >> @STATE@/calls
case "$*" in
"get nodes -l node-role.kubernetes.io/etcd=true -o jsonpath="*) cat @STATE@/etcd-nodes ;;
"get configmap vip -n harvester-system -o jsonpath={.data.ip}") printf '%s' @VIP@ ;;
"get secret harvester-cluster-token -n harvester-system -o jsonpath={.data.token}") printf '%s' @TOKEN@ ;;
"get node @NODE@ -o yaml") echo "spec: {}" ;;
"get node @NODE@ -o jsonpath="*) if [ -e @STATE@/rke2-server.active ]; then printf true; fi ;;
"get nodes.longhorn.io @NODE@ -n longhorn-system --ignore-not-found -o name")
  if [ -e @STATE@/longhorn-node ]; then echo node.longhorn.io/@NODE@; fi ;;
"delete nodes.longhorn.io @NODE@ -n longhorn-system") rm @STATE@/longhorn-node ;;
"label --overwrite nodes @NODE@ "* | "taint nodes @NODE@ "*) ;;
*) echo "unexpected kubectl call: $*" >&2; exit 99 ;;
esac
`

// The unit state lives in <unit>.enabled and <unit>.active. Starting a unit saves the server
// config it starts with.
const systemctlStub = `#!/bin/sh
echo "systemctl $*" >> @STATE@/calls
case "$1 $2" in
"is-enabled --quiet") [ -e @STATE@/$3.enabled ] ;;
"is-active --quiet") [ -e @STATE@/$3.active ] ;;
"disable --now") rm -f @STATE@/$3.enabled @STATE@/$3.active ;;
"enable --now")
  cp @CONFIG@/90-harvester-server.yaml @STATE@/$3.start-config
  touch @STATE@/$3.enabled @STATE@/$3.active ;;
*) echo "unexpected systemctl call: $*" >&2; exit 99 ;;
esac
`

const chrootStub = `#!/bin/sh
root=$1
shift
cmd=$1
shift
exec "$root/usr/bin/$cmd" "$@"
`

// runJob runs the script with the command, arguments and environment of the node's promote Job.
func (h *fakeHost) runJob(t *testing.T, script string, node *corev1.Node) (string, error) {
	t.Helper()
	container := buildPromoteJob("harvester-system", node, "image").Spec.Template.Spec.Containers[0]
	require.Equal(t, []string{"sh"}, container.Command)
	require.Equal(t, []string{"-e", promoteScript}, container.Args[:2])
	return h.run(t, script, container.Env, container.Args[2:]...)
}

func (h *fakeHost) run(t *testing.T, script string, env []corev1.EnvVar, args ...string) (string, error) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(h.stateDir, "calls"), nil, 0o644))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", append([]string{"-e", script}, args...)...)
	cmd.Env = append(os.Environ(), "HOST_DIR="+h.root, "PATH="+h.bin+":"+os.Getenv("PATH"))
	for _, e := range env {
		cmd.Env = append(cmd.Env, e.Name+"="+e.Value)
	}
	out, err := cmd.CombinedOutput()
	require.NoError(t, ctx.Err(), "promote.sh timed out: %s", out)
	return string(out), err
}

func (h *fakeHost) assertRerunChangesNothing(t *testing.T, script string, node *corev1.Node) {
	t.Helper()
	before := map[string]os.FileInfo{}
	contents := map[string]string{}
	for _, name := range []string{"90-harvester-server.yaml", "40-disable-charts.yaml"} {
		info, err := os.Stat(filepath.Join(h.configDir, name))
		require.NoError(t, err)
		before[name] = info
		contents[name] = h.read(t, name)
	}

	out, err := h.runJob(t, script, node)
	require.NoError(t, err, out)

	for name, info := range before {
		after, err := os.Stat(filepath.Join(h.configDir, name))
		require.NoError(t, err)
		assert.Equal(t, contents[name], h.read(t, name), name)
		assert.Equal(t, info.ModTime(), after.ModTime(), "%s must not be rewritten", name)
	}
	for _, call := range h.mutatingCalls(t) {
		assert.True(t, strings.HasPrefix(call, "kubectl taint ") || strings.HasPrefix(call, "kubectl label "),
			"a re-run must not restart RKE2 or delete anything, got %q", call)
	}
	assert.Empty(t, h.tempFiles(t))
}

func (h *fakeHost) read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(h.configDir, name))
	require.NoError(t, err)
	return string(b)
}

func (h *fakeHost) exists(name string) bool {
	_, err := os.Stat(filepath.Join(h.configDir, name))
	return err == nil
}

func (h *fakeHost) tempFiles(t *testing.T) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(h.configDir, "*.tmp"))
	require.NoError(t, err)
	return matches
}

func (h *fakeHost) state(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(h.stateDir, name))
	require.NoError(t, err)
	return string(b)
}

func (h *fakeHost) setState(t *testing.T, name, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(h.stateDir, name), []byte(content), 0o644))
}

func (h *fakeHost) has(name string) bool {
	_, err := os.Stat(filepath.Join(h.stateDir, name))
	return err == nil
}

func (h *fakeHost) calls(t *testing.T) []string {
	t.Helper()
	return strings.Split(strings.TrimSpace(h.state(t, "calls")), "\n")
}

// mutatingCalls lists the calls of the last run that change the node or its units.
func (h *fakeHost) mutatingCalls(t *testing.T) []string {
	t.Helper()
	mutating := []string{}
	for _, call := range h.calls(t) {
		for _, prefix := range []string{"systemctl enable", "systemctl disable", "systemctl start", "systemctl stop", "systemctl restart", "kubectl taint", "kubectl delete"} {
			if strings.HasPrefix(call, prefix) {
				mutating = append(mutating, call)
				break
			}
		}
	}
	return mutating
}
