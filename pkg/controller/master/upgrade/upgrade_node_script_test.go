package upgrade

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
)

const (
	testRKE2Version     = "v1.36.6+rke2r1"
	testInstallerImage  = "docker.io/rancher/system-agent-installer-rke2:v1.36.6-rke2r1"
	testRKE2SAEnvLine   = "EnvironmentFile=-/var/lib/rancher/rke2/system-agent-installer/rke2-sa.env"
	testRKE2UpgradeNode = "node-1"
)

// TestUpgradeRKE2Script runs upgrade_rke2 from upgrade_node.sh against a fake host root.
// chroot, systemctl, wharfie, kubectl and yq are stubs, and wharfie extracts a stub installer.sh
// that records its environment and rewrites the units, as install.sh does.
func TestUpgradeRKE2Script(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("upgrade_node.sh needs bash")
	}

	t.Run("server", func(t *testing.T) {
		host := newRKE2Host(t, "rke2-server")
		host.write(t, "var/lib/rancher/rke2/system-agent-installer/rke2-sa.env", "HTTP_PROXY=http://proxy:3128\n")

		out, err := host.upgradeRKE2(t)
		require.NoError(t, err, out)

		assert.Equal(t, []string{
			"wharfie --images-dir " + host.root + "/var/lib/rancher/agent/images " + testInstallerImage + " " + host.root + "/usr/local/upgrade_tmp/rke2-installer",
			"installer.sh INSTALL_RKE2_ARTIFACT_PATH=/usr/local/upgrade_tmp/rke2-installer INSTALL_RKE2_TAR_PREFIX=/opt/rke2 RKE2_DATA_DIR=/var/lib/rancher/rke2",
			"systemctl daemon-reload",
			"systemctl --no-block restart rke2-server",
		}, host.actions(t))
		assert.Equal(t, 1, strings.Count(host.state(t, "rke2-server.restart-unit"), testRKE2SAEnvLine+"\n"),
			"rke2-server restarts with the proxy environment that run.sh had added")
		assert.Equal(t, 1, strings.Count(host.read(t, "etc/systemd/system/rke2-server.service"), testRKE2SAEnvLine))
		assert.NotContains(t, host.read(t, "etc/systemd/system/rke2-agent.service"), testRKE2SAEnvLine)
		assert.NoDirExists(t, filepath.Join(host.root, "usr/local/upgrade_tmp/rke2-installer"))

		// A re-run before the kubelet reports the new version must not restart RKE2 again.
		out, err = host.upgradeRKE2(t)
		require.NoError(t, err, out)
		assert.Empty(t, host.actions(t))
	})

	t.Run("agent", func(t *testing.T) {
		host := newRKE2Host(t, "rke2-agent")

		out, err := host.upgradeRKE2(t)
		require.NoError(t, err, out)

		assert.Equal(t, []string{
			"wharfie --images-dir " + host.root + "/var/lib/rancher/agent/images " + testInstallerImage + " " + host.root + "/usr/local/upgrade_tmp/rke2-installer",
			"installer.sh INSTALL_RKE2_ARTIFACT_PATH=/usr/local/upgrade_tmp/rke2-installer INSTALL_RKE2_EXEC=agent INSTALL_RKE2_TAR_PREFIX=/opt/rke2 RKE2_DATA_DIR=/var/lib/rancher/rke2",
			"systemctl daemon-reload",
			"systemctl --no-block restart rke2-agent",
		}, host.actions(t))
		assert.NotContains(t, host.state(t, "rke2-agent.restart-unit"), testRKE2SAEnvLine, "no proxy file, no reference")
	})

	t.Run("the node already runs the version", func(t *testing.T) {
		host := newRKE2Host(t, "rke2-server")
		host.setState(t, "kubelet-version", testRKE2Version)

		out, err := host.upgradeRKE2(t)
		require.NoError(t, err, out)
		assert.Empty(t, host.actions(t))
	})

	t.Run("install.sh fails", func(t *testing.T) {
		host := newRKE2Host(t, "rke2-server")
		host.setState(t, "installer-fails", "")

		out, err := host.upgradeRKE2(t)
		require.Error(t, err, out)
		for _, action := range host.actions(t) {
			assert.NotContains(t, action, "restart", "RKE2 restarts only after a successful install")
		}
		assert.NoFileExists(t, filepath.Join(host.root, "usr/local/upgrade_tmp/rke2-upgrade-stamp"))

		// The Job's retry installs and restarts.
		require.NoError(t, os.Remove(filepath.Join(host.stateDir, "installer-fails")))
		out, err = host.upgradeRKE2(t)
		require.NoError(t, err, out)
		assert.Equal(t, "systemctl --no-block restart rke2-server", host.actions(t)[3])
	})

	t.Run("the installer image is not listed", func(t *testing.T) {
		host := newRKE2Host(t, "rke2-server")
		require.NoError(t, os.Remove(filepath.Join(host.root, "var/lib/rancher/agent/images/rancherd-bootstrap-images-v1.11.0.txt")))

		out, err := host.upgradeRKE2(t)
		require.Error(t, err, out)
		assert.Contains(t, out, "No system-agent-installer-rke2:v1.36.6-rke2r1 image")
		assert.Empty(t, host.actions(t))
	})
}

type rke2Host struct {
	root     string
	stateDir string
	bin      string
}

func newRKE2Host(t *testing.T, activeUnit string) *rke2Host {
	t.Helper()
	base := t.TempDir()
	h := &rke2Host{
		root:     filepath.Join(base, "host"),
		stateDir: filepath.Join(base, "state"),
		bin:      filepath.Join(base, "bin"),
	}
	require.NoError(t, os.MkdirAll(h.stateDir, 0o755))
	require.NoError(t, os.MkdirAll(h.bin, 0o755))

	replacer := strings.NewReplacer("@STATE@", h.stateDir, "@ROOT@", h.root, "@NODE@", testRKE2UpgradeNode)
	stub := func(path, body string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(replacer.Replace(body)), 0o755))
	}
	stub(filepath.Join(h.bin, "chroot"), rke2ChrootStub)
	stub(filepath.Join(h.bin, "wharfie"), wharfieStub)
	stub(filepath.Join(h.bin, "kubectl"), "#!/bin/sh\n[ \"$*\" = \"get node @NODE@ -o yaml\" ] || exit 99\ncat @STATE@/kubelet-version\n")
	stub(filepath.Join(h.bin, "yq"), "#!/bin/sh\ncat\n")
	stub(filepath.Join(h.root, "usr/bin/systemctl"), rke2SystemctlStub)
	stub(filepath.Join(h.stateDir, "installer.sh"), installerStub)
	stub(filepath.Join(h.root, "opt/rke2/bin/rke2"), "#!/bin/sh\n")

	// The units as run.sh left them under CAPR, with the proxy environment line on the active one.
	for _, unit := range []string{"rke2-server", "rke2-agent"} {
		content := "[Service]\nExecStart=/opt/rke2/bin/rke2 " + strings.TrimPrefix(unit, "rke2-") + "\n"
		if unit == activeUnit {
			content += testRKE2SAEnvLine + "\n"
		}
		h.write(t, "etc/systemd/system/"+unit+".service", content)
	}
	h.write(t, "var/lib/rancher/agent/images/rancherd-bootstrap-images-v1.10.0.txt", "docker.io/rancher/system-agent-installer-rke2:v1.35.1-rke2r1\n")
	h.write(t, "var/lib/rancher/agent/images/rancherd-bootstrap-images-v1.11.0.txt", testInstallerImage+"\n")

	h.setState(t, activeUnit+".active", "")
	h.setState(t, "kubelet-version", "v1.35.1+rke2r1")
	return h
}

// The chroot stub maps each absolute argument that exists under the root into it, and finds
// commands in the root's /usr/bin first.
const rke2ChrootStub = `#!/bin/sh
root=$1
shift
n=$#
while [ "$n" -gt 0 ]; do
  arg=$1
  shift
  case "$arg" in
  /*) if [ -e "$root$arg" ]; then arg=$root$arg; fi ;;
  esac
  set -- "$@" "$arg"
  n=$((n - 1))
done
PATH="$root/usr/bin:$PATH" exec "$@"
`

const rke2SystemctlStub = `#!/bin/sh
echo "systemctl $*" >> @STATE@/calls
case "$*" in
"is-active --quiet "*) [ -e "@STATE@/$3.active" ] ;;
daemon-reload) ;;
"--no-block restart "*) cp "@ROOT@/etc/systemd/system/$3.service" "@STATE@/$3.restart-unit" ;;
*) echo "unexpected systemctl call: $*" >&2; exit 99 ;;
esac
`

const wharfieStub = `#!/bin/sh
echo "wharfie $*" >> @STATE@/calls
[ "$1" = --images-dir ] && [ -d "$4" ] || exit 98
cp @STATE@/installer.sh "$4/installer.sh"
touch "$4/rke2.linux-amd64.tar.gz" "$4/sha256sum-amd64.txt"
`

// The installer stub records the RKE2 variables it gets and rewrites both units, which drops
// any line that run.sh appended.
const installerStub = `#!/bin/sh
echo "installer.sh $(env | grep -E '^(INSTALL_RKE2_|RKE2_)' | sort | tr '\n' ' ' | sed 's/ $//')" >> @STATE@/calls
[ -f "@ROOT@$INSTALL_RKE2_ARTIFACT_PATH/rke2.linux-amd64.tar.gz" ] || exit 97
[ ! -e @STATE@/installer-fails ] || exit 1
for unit in rke2-server rke2-agent; do
  printf '[Service]\nExecStart=/opt/rke2/bin/rke2 %s\n' "${unit#rke2-}" > "@ROOT@/etc/systemd/system/$unit.service"
done
`

func (h *rke2Host) upgradeRKE2(t *testing.T) (string, error) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(h.stateDir, "calls"), nil, 0o644))
	script, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "package", "upgrade", "upgrade_node.sh"))
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-e", "-c", `source "$0"; upgrade_rke2`, script)
	cmd.Env = append(os.Environ(),
		"HOST_DIR="+h.root,
		"PATH="+h.bin+":"+os.Getenv("PATH"),
		"HARVESTER_UPGRADE_NAME=hvst-upgrade-1",
		"HARVESTER_UPGRADE_NODE_NAME="+testRKE2UpgradeNode,
		"REPO_RKE2_VERSION="+testRKE2Version,
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, ctx.Err(), "upgrade_rke2 timed out: %s", out)
	return string(out), err
}

// actions lists the calls of the last run that install or restart RKE2.
func (h *rke2Host) actions(t *testing.T) []string {
	t.Helper()
	actions := []string{}
	for _, call := range strings.Split(strings.TrimSpace(h.state(t, "calls")), "\n") {
		if call != "" && !strings.HasPrefix(call, "systemctl is-active ") {
			actions = append(actions, call)
		}
	}
	return actions
}

func (h *rke2Host) write(t *testing.T, path, content string) {
	t.Helper()
	full := filepath.Join(h.root, path)
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
}

func (h *rke2Host) read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(h.root, path))
	require.NoError(t, err)
	return string(b)
}

func (h *rke2Host) state(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(h.stateDir, name))
	require.NoError(t, err)
	return string(b)
}

func (h *rke2Host) setState(t *testing.T, name, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(h.stateDir, name), []byte(content), 0o644))
}
