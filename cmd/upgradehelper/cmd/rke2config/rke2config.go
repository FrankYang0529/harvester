package rke2config

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/harvester/harvester/cmd/upgradehelper/cmd"
	"github.com/harvester/harvester/pkg/upgradehelper/rke2config"
)

var (
	configDir string
	vip       string

	convertRKE2ConfigCmd = &cobra.Command{
		Use:   "convert-rke2-config",
		Short: "Convert the RKE2 config drop-in that Rancher wrote into one that Harvester owns",
		Long: `Convert 50-rancher.yaml in an RKE2 config.yaml.d directory into 50-harvester-node.yaml.

The new file keeps every key and value of 50-rancher.yaml in order, with two changes:

	- node-label entries starting with rke.cattle.io/, cluster.x-k8s.io/ or plan.cattle.io/ are dropped
	- an existing server key is set to https://<VIP>:9345 (none is added)

Before writing, the command merges the directory the way RKE2 does, with and without the change.
If RKE2's effective arguments would change in any other way, it prints every difference to stderr,
changes no file, and exits with code 1. Otherwise it writes 50-harvester-node.yaml through a temp
file and a rename, removes 50-rancher.yaml, prints one line per change to the effective arguments
and a final "converted" line, and exits with code 0.

Without 50-rancher.yaml there is nothing to convert: the command removes a leftover temp file and
exits with code 0. Token values are never printed.
`,
		Args: cobra.NoArgs,
		Run: func(_ *cobra.Command, _ []string) {
			if err := run(os.Stdout); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		},
	}
)

func init() {
	convertRKE2ConfigCmd.Flags().StringVar(&configDir, "config-dir", "/host/etc/rancher/rke2/config.yaml.d", "The RKE2 config.yaml.d directory; the base config file is the same path without .d")
	convertRKE2ConfigCmd.Flags().StringVar(&vip, "vip", "", "The cluster VIP that the server key points at")
	_ = convertRKE2ConfigCmd.MarkFlagRequired("vip")

	cmd.RootCmd.AddCommand(convertRKE2ConfigCmd)
}

func run(out io.Writer) error {
	ip := net.ParseIP(vip)
	if ip == nil {
		return fmt.Errorf("--vip %q is not an IP address", vip)
	}

	result, err := rke2config.Convert(configDir, ip)
	if err != nil {
		return err
	}
	if !result.Converted {
		fmt.Fprintf(out, "nothing to convert: %s does not exist\n", filepath.Join(configDir, rke2config.RancherFile))
		return nil
	}
	for _, change := range result.Changes {
		fmt.Fprintln(out, change)
	}
	fmt.Fprintf(out, "converted %s to %s\n", filepath.Join(configDir, rke2config.RancherFile), filepath.Join(configDir, rke2config.NodeFile))
	return nil
}
