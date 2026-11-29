package setting

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/harvester/harvester/pkg/util"
)

const (
	testScriptNode = "node-1"
	testOtherEnv   = "RKE2_KUBELET_DEBUG=1\n"
)

// TestRKE2NodeConfigScript runs rke2_node_config.sh as the Plan's job runs it, against a fake
// host root. kubectl, chroot and systemctl are stubs that record their calls. The registries
// comparison needs a real yq, as on a Harvester node.
func TestRKE2NodeConfigScript(t *testing.T) {
	yq, err := exec.LookPath("yq")
	if err != nil {
		t.Skip("yq is not installed")
	}

	registries := mustRender(t, caprRegistries[0].secret)
	otherRegistries := mustRender(t, caprRegistries[1].secret)
	proxy := "HTTP_PROXY=http://proxy:3128\nNO_PROXY=" + util.AddBuiltInNoProxy("") + "\n"

	t.Run("registries: the first run writes and restarts once, the second changes nothing", func(t *testing.T) {
		host := newScriptHost(t, yq, "rke2-server")
		out, err := host.run(t, registriesPlanName, registries)
		require.NoError(t, err, out)
		assert.Equal(t, registries, host.read(t, "etc/rancher/rke2/registries.yaml"))
		assert.Equal(t, os.FileMode(0o600), host.mode(t, "etc/rancher/rke2/registries.yaml"))
		assert.Equal(t, []string{"systemctl restart rke2-server"}, host.restarts(t))
		assert.Equal(t, registries, host.state(t, "restart-registries"), "the file must be in place when RKE2 restarts")
		host.assertClean(t)

		host.assertRerunChangesNothing(t, registriesPlanName, registries, "etc/rancher/rke2/registries.yaml")
	})

	t.Run("registries: the file CAPR wrote is up to date in any formatting", func(t *testing.T) {
		host := newScriptHost(t, yq, "rke2-server")
		// The same content as YAML, with the top-level keys in another order.
		asJSON := filepath.Join(t.TempDir(), "registries.json")
		require.NoError(t, os.WriteFile(asJSON, []byte(registries), 0o600))
		asYAML, err := exec.Command(yq, "-P", "-o=yaml", `{"mirrors": .mirrors, "configs": .configs}`, asJSON).Output()
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(string(asYAML), "mirrors:"), string(asYAML))
		host.write(t, "etc/rancher/rke2/registries.yaml", string(asYAML))
		// No lease is needed when nothing changes.
		host.setState(t, "lease-holder", "upgrade/u1")
		host.assertRerunChangesNothing(t, registriesPlanName, registries, "etc/rancher/rke2/registries.yaml")

		host.write(t, "etc/rancher/rke2/registries.yaml", registries)
		host.assertRerunChangesNothing(t, registriesPlanName, registries, "etc/rancher/rke2/registries.yaml")
	})

	t.Run("registries: without yq on the host, the bytes decide", func(t *testing.T) {
		host := newScriptHost(t, yq, "rke2-server")
		require.NoError(t, os.Remove(filepath.Join(host.root, "usr/bin/yq")))
		host.write(t, "etc/rancher/rke2/registries.yaml", registries)
		host.assertRerunChangesNothing(t, registriesPlanName, registries, "etc/rancher/rke2/registries.yaml")

		host.write(t, "etc/rancher/rke2/registries.yaml", " "+registries)
		out, err := host.run(t, registriesPlanName, registries)
		require.NoError(t, err, out)
		assert.Equal(t, registries, host.read(t, "etc/rancher/rke2/registries.yaml"))
		assert.Equal(t, []string{"systemctl restart rke2-server"}, host.restarts(t))
	})

	t.Run("registries: changed content restarts exactly once", func(t *testing.T) {
		host := newScriptHost(t, yq, "rke2-agent")
		host.write(t, "etc/rancher/rke2/registries.yaml", otherRegistries)
		out, err := host.run(t, registriesPlanName, registries)
		require.NoError(t, err, out)
		assert.Equal(t, registries, host.read(t, "etc/rancher/rke2/registries.yaml"))
		assert.Equal(t, []string{"systemctl restart rke2-agent"}, host.restarts(t))
		host.assertClean(t)
	})

	t.Run("registries: clearing the setting empties the file", func(t *testing.T) {
		host := newScriptHost(t, yq, "rke2-server")
		host.write(t, "etc/rancher/rke2/registries.yaml", registries)
		out, err := host.run(t, registriesPlanName, "")
		require.NoError(t, err, out)
		assert.Equal(t, "", host.read(t, "etc/rancher/rke2/registries.yaml"))
		assert.Equal(t, []string{"systemctl restart rke2-server"}, host.restarts(t))

		// A node without the file has nothing to clear.
		host = newScriptHost(t, yq, "rke2-server")
		out, err = host.run(t, registriesPlanName, "")
		require.NoError(t, err, out)
		assert.False(t, host.exists("etc/rancher/rke2/registries.yaml"))
		assert.Empty(t, host.restarts(t))
	})

	t.Run("a change waits for the lease", func(t *testing.T) {
		host := newScriptHost(t, yq, "rke2-server")
		host.write(t, "etc/rancher/rke2/registries.yaml", otherRegistries)
		host.setState(t, "lease-holder", "upgrade/u1")
		out, err := host.run(t, registriesPlanName, registries)
		require.Error(t, err, out)
		assert.Contains(t, out, "held by upgrade/u1")
		assert.Equal(t, otherRegistries, host.read(t, "etc/rancher/rke2/registries.yaml"))
		assert.Empty(t, host.restarts(t))
		host.assertClean(t)
	})

	t.Run("a run after a crash between the write and the restart restarts once", func(t *testing.T) {
		host := newScriptHost(t, yq, "rke2-server")
		host.write(t, "etc/rancher/rke2/registries.yaml", registries)
		host.write(t, "var/lib/rancher/rke2/harvester-"+registriesPlanName+".restart-pending", "")
		out, err := host.run(t, registriesPlanName, registries)
		require.NoError(t, err, out)
		assert.Equal(t, []string{"systemctl restart rke2-server"}, host.restarts(t))
		host.assertClean(t)
	})

	t.Run("a node that is not Ready after the restart fails the job, and the retry restarts again", func(t *testing.T) {
		host := newScriptHost(t, yq, "rke2-server")
		host.setState(t, "node-ready", "False")
		out, err := host.run(t, registriesPlanName, registries)
		require.Error(t, err, out)
		assert.Equal(t, []string{"systemctl restart rke2-server"}, host.restarts(t))
		assert.True(t, host.exists("var/lib/rancher/rke2/harvester-"+registriesPlanName+".restart-pending"))

		host.setState(t, "node-ready", "True")
		out, err = host.run(t, registriesPlanName, registries)
		require.NoError(t, err, out)
		assert.Equal(t, []string{"systemctl restart rke2-server"}, host.restarts(t))
		host.assertClean(t)
	})

	t.Run("proxy: both units get the variables, other lines stay, and the running unit restarts once", func(t *testing.T) {
		host := newScriptHost(t, yq, "rke2-agent")
		host.write(t, "etc/default/rke2-agent", testOtherEnv+"HTTP_PROXY=http://old:3128\n")
		out, err := host.run(t, proxyPlanName, proxy)
		require.NoError(t, err, out)
		assert.Equal(t, testOtherEnv+proxy, host.read(t, "etc/default/rke2-agent"))
		assert.Equal(t, proxy, host.read(t, "etc/default/rke2-server"))
		assert.Equal(t, []string{"systemctl restart rke2-agent"}, host.restarts(t))
		assert.Equal(t, testOtherEnv+proxy, host.state(t, "restart-default"))
		host.assertClean(t)

		host.assertRerunChangesNothing(t, proxyPlanName, proxy, "etc/default/rke2-agent", "etc/default/rke2-server")

		// The variables in another order are the same environment.
		lines := strings.Split(strings.TrimSpace(proxy), "\n")
		host.write(t, "etc/default/rke2-server", lines[1]+"\n"+lines[0]+"\n")
		host.assertRerunChangesNothing(t, proxyPlanName, proxy, "etc/default/rke2-agent", "etc/default/rke2-server")
	})

	t.Run("proxy: clearing the setting removes the variables only", func(t *testing.T) {
		host := newScriptHost(t, yq, "rke2-server")
		host.write(t, "etc/default/rke2-server", testOtherEnv+proxy)
		host.write(t, "etc/default/rke2-agent", proxy)
		out, err := host.run(t, proxyPlanName, "")
		require.NoError(t, err, out)
		assert.Equal(t, testOtherEnv, host.read(t, "etc/default/rke2-server"))
		assert.Equal(t, "", host.read(t, "etc/default/rke2-agent"))
		assert.Equal(t, []string{"systemctl restart rke2-server"}, host.restarts(t))
	})

	t.Run("a node where RKE2 does not run only gets the file", func(t *testing.T) {
		host := newScriptHost(t, yq, "")
		out, err := host.run(t, proxyPlanName, proxy)
		require.NoError(t, err, out)
		assert.Equal(t, proxy, host.read(t, "etc/default/rke2-server"))
		assert.Empty(t, host.restarts(t))
		host.assertClean(t)
	})
}

func mustRender(t *testing.T, secret string) string {
	t.Helper()
	rendered, err := renderRegistries([]byte(secret))
	require.NoError(t, err)
	return string(rendered)
}

type scriptHost struct {
	root     string
	stateDir string
	bin      string
}

func newScriptHost(t *testing.T, yq, activeUnit string) *scriptHost {
	t.Helper()
	base := t.TempDir()
	h := &scriptHost{root: filepath.Join(base, "host"), stateDir: filepath.Join(base, "state"), bin: filepath.Join(base, "bin")}
	rke2Bin := filepath.Join(h.root, "var/lib/rancher/rke2/data/v1.36.6-rke2r1/bin")
	for _, dir := range []string{h.stateDir, h.bin, rke2Bin, filepath.Join(h.root, "usr/bin"), filepath.Join(h.root, "etc/rancher/rke2")} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	// /var/lib/rancher/rke2/bin links to the versioned data dir with an absolute target, as on a node.
	require.NoError(t, os.Symlink("/var/lib/rancher/rke2/data/v1.36.6-rke2r1/bin", filepath.Join(h.root, "var/lib/rancher/rke2/bin")))
	require.NoError(t, os.Symlink(yq, filepath.Join(h.root, "usr/bin/yq")))

	replacer := strings.NewReplacer("@STATE@", h.stateDir, "@ROOT@", h.root, "@NODE@", testScriptNode)
	writeStub := func(path, body string) {
		require.NoError(t, os.WriteFile(path, []byte(replacer.Replace(body)), 0o755))
	}
	writeStub(filepath.Join(rke2Bin, "kubectl"), scriptKubectlStub)
	writeStub(filepath.Join(h.root, "usr/bin/systemctl"), scriptSystemctlStub)
	writeStub(filepath.Join(h.bin, "chroot"), chrootStubScript)

	if activeUnit != "" {
		h.setState(t, activeUnit+".active", "")
	}
	h.setState(t, "node-ready", "True")
	return h
}

const scriptKubectlStub = `#!/bin/sh
echo "kubectl $*" >> @STATE@/calls
case "$*" in
"get lease harvester-rke2-restart -n harvester-system -o jsonpath={.spec.holderIdentity}") cat @STATE@/lease-holder ;;
"get node @NODE@ -o jsonpath="*) cat @STATE@/node-ready ;;
*) echo "unexpected kubectl call: $*" >&2; exit 99 ;;
esac
`

// A restart saves the files that RKE2 reads as it starts.
const scriptSystemctlStub = `#!/bin/sh
echo "systemctl $*" >> @STATE@/calls
case "$1" in
is-active) [ -e @STATE@/$3.active ] ;;
restart)
  cat @ROOT@/etc/rancher/rke2/registries.yaml > @STATE@/restart-registries 2>/dev/null || true
  cat @ROOT@/etc/default/$2 > @STATE@/restart-default 2>/dev/null || true ;;
*) echo "unexpected systemctl call: $*" >&2; exit 99 ;;
esac
`

const chrootStubScript = `#!/bin/sh
root=$1
shift
cmd=$1
shift
exec "$root/usr/bin/$cmd" "$@"
`

// run runs the script with the command, arguments and environment of the Plan's job, and with
// the Plan's Secret holding content.
func (h *scriptHost) run(t *testing.T, planName, content string) (string, error) {
	t.Helper()
	nodeConfig := rke2NodeConfigs[planName]
	plan := newRKE2NodeConfigPlan(nodeConfig, []byte(content), "image")
	configDir := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.MkdirAll(configDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, nodeConfig.key), []byte(content), 0o644))
	if _, err := os.Stat(filepath.Join(h.stateDir, "lease-holder")); os.IsNotExist(err) {
		h.setState(t, "lease-holder", "plan/"+planName)
	}
	h.setState(t, "calls", "")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	container := plan.Spec.Upgrade
	args := append(append([]string{}, container.Command[1:]...), container.Args...)
	cmd := exec.CommandContext(ctx, container.Command[0], args...)
	cmd.Env = append(os.Environ(),
		"PATH="+h.bin+":"+os.Getenv("PATH"),
		"HOST_DIR="+h.root,
		"SYSTEM_UPGRADE_NODE_NAME="+testScriptNode,
		"SYSTEM_UPGRADE_PLAN_NAME="+planName,
		"WAIT_SECONDS=1",
		"POLL_SECONDS=1",
	)
	for _, env := range container.Env {
		value := env.Value
		if env.Name == "CONFIG_DIR" {
			value = configDir
		}
		cmd.Env = append(cmd.Env, env.Name+"="+value)
	}
	out, err := cmd.CombinedOutput()
	require.NoError(t, ctx.Err(), "the script timed out: %s", out)
	return string(out), err
}

func (h *scriptHost) assertRerunChangesNothing(t *testing.T, planName, content string, files ...string) {
	t.Helper()
	before := map[string]os.FileInfo{}
	contents := map[string]string{}
	for _, file := range files {
		info, err := os.Stat(filepath.Join(h.root, file))
		require.NoError(t, err)
		before[file] = info
		contents[file] = h.read(t, file)
	}

	out, err := h.run(t, planName, content)
	require.NoError(t, err, out)
	assert.Contains(t, out, "up to date")
	for _, file := range files {
		after, err := os.Stat(filepath.Join(h.root, file))
		require.NoError(t, err)
		assert.Equal(t, contents[file], h.read(t, file), file)
		assert.Equal(t, before[file].ModTime(), after.ModTime(), "%s must not be rewritten", file)
	}
	assert.Empty(t, h.restarts(t))
	assert.NotContains(t, h.state(t, "calls"), "get lease", "an unchanged node needs no lease")
	h.assertClean(t)
}

// assertClean checks that no temp file and no restart marker is left.
func (h *scriptHost) assertClean(t *testing.T) {
	t.Helper()
	for _, pattern := range []string{"etc/rancher/rke2/*.harvester-tmp", "etc/default/*.harvester-tmp", "var/lib/rancher/rke2/*.restart-pending"} {
		matches, err := filepath.Glob(filepath.Join(h.root, pattern))
		require.NoError(t, err)
		assert.Empty(t, matches)
	}
}

func (h *scriptHost) restarts(t *testing.T) []string {
	t.Helper()
	restarts := []string{}
	for _, call := range strings.Split(h.state(t, "calls"), "\n") {
		if strings.HasPrefix(call, "systemctl restart") {
			restarts = append(restarts, call)
		}
	}
	return restarts
}

func (h *scriptHost) write(t *testing.T, file, content string) {
	t.Helper()
	path := filepath.Join(h.root, file)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func (h *scriptHost) read(t *testing.T, file string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(h.root, file))
	require.NoError(t, err)
	return string(b)
}

func (h *scriptHost) mode(t *testing.T, file string) os.FileMode {
	t.Helper()
	info, err := os.Stat(filepath.Join(h.root, file))
	require.NoError(t, err)
	return info.Mode().Perm()
}

func (h *scriptHost) exists(file string) bool {
	_, err := os.Stat(filepath.Join(h.root, file))
	return err == nil
}

func (h *scriptHost) state(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(h.stateDir, name))
	require.NoError(t, err)
	return string(b)
}

func (h *scriptHost) setState(t *testing.T, name, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(h.stateDir, name), []byte(content), 0o644))
}
