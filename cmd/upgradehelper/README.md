# Upgrade Helpers

A collection of useful helpers for Harvester upgrades.

subcommands are listed below:

- vm-live-migrate-detector
- version-guard
- convert-rke2-config

## vm-live-migrate-detector

A simple subcommand that helps detect if the VMs on a specific node can be live-migrated to other nodes considering the following:

- Node selectors: If a VM is running on a specific node and has a node selector configured, the VM is considered non-live-migratable
- PCIe devices: If a VM has PCIe devices attached, it is considered non-live-migratable
- Node affinities: If a VM has no place to go after the node affinities are deduced, it is considered non-live-migratable

Besides detecting the live-migratability of the VMs on the node, the tool can also shut down the VMs that are not live-migratable if the `--shutdown` flag is given.

### Usage

```shell
$ upgrade-helper vm-live-migrate-detector --help
A simple VM detector and executor for Harvester upgrades

The detector accepts a node name and inferences the possible places the VMs on top of it could be live migrated to.
If there is no place to go, it can optionally shut down the VMs.

Usage:
  upgrade-helper vm-live-migrate-detector NODENAME [flags]

Flags:
  -h, --help       help for vm-live-migrate-detector
      --shutdown   Shutdown non-migratable VMs

Global Flags:
      --debug   set logging level to debug
      --trace   set logging level to trace
```

Given a node name, it can iterate all the VMs that are running on top of the node, and return with a list of non-live-migratable VMs.

```shell
$ export KUBECONFIG=/tmp/kubeconfig

$ upgrade-helper vm-live-migrate-detector harvester-z5hd8
INFO[0000] Starting VM Live Migrate Detector
INFO[0000] Checking vms on node harvester-z5hd8...
INFO[0000] default/test-vm
INFO[0000] Non-migratable VM(s): [default/test-vm]
```

It can help you shut down those non-live-migratable VMs if you have the `--shutdown` flag specified.

```shell
$ upgrade-helper vm-live-migrate-detector harvester-z5hd8 --shutdown
INFO[0000] Starting VM Live Migrate Detector
INFO[0000] Checking vms on node harvester-z5hd8...
INFO[0000] default/test-vm
INFO[0000] Non-migratable VM(s): [default/test-vm]
INFO[0000] vm default/test-vm was administratively stopped
```

## version-guard

A subcommand that checks whether the version can be upgraded to. The validating criteria includes:

- Disallow any downgrade
- Disallow upgrades from any formal release version lower than the minimal upgrade requirement of the targeting formal release version
- Disallow upgrades from any dev version to any formal release version (if the strict mode is enabled)
- Disallow upgrades from any dev version to any prerelease version (if the strict mode is enabled)
- Allow upgrades from any lower prerelease version to any higher one within the same release version but not across different release versions

Any other upgrade paths not explicitly mentioned above are allowed.

### Usage

```shell
$ export KUBECONFIG=/tmp/kubeconfig

$ upgrade-helper version-guard hvst-upgrade-gqbg5
```

## convert-rke2-config

A subcommand for the node phase of an upgrade that removes the embedded Rancher. It converts the RKE2 config drop-in that Rancher's CAPR wrote, `50-rancher.yaml`, into `50-harvester-node.yaml`, which Harvester owns:

- `node-label` entries that start with `rke.cattle.io/`, `cluster.x-k8s.io/` or `plan.cattle.io/` are dropped
- an existing `server` key is set to `https://<VIP>:9345`; the init node has none, and none is added
- every other key and value is kept, in order

Before it writes anything, the command merges the config directory the way RKE2 does, once as it is and once with the converted file in place of `50-rancher.yaml`. If RKE2's effective arguments would change in any way other than the two above, it prints every difference to stderr, changes no file and exits with code 1. Otherwise it writes `50-harvester-node.yaml` through a temp file that RKE2 never reads, removes `50-rancher.yaml`, prints one line per change to the effective arguments and a final `converted` line, and exits with code 0. Token values are never printed.

Running it again is safe. Without `50-rancher.yaml` it prints `nothing to convert`, removes a leftover temp file and exits with code 0. If both files exist after an interrupted run, it converts `50-rancher.yaml` again.

### Usage

```shell
$ upgrade-helper convert-rke2-config --config-dir /host/etc/rancher/rke2/config.yaml.d --vip 10.0.0.100
--server: https://10.0.0.11:9345 -> https://10.0.0.100:9345
--node-label: removed plan.cattle.io/cluster-group=cluster.x-k8s.io
--node-label: removed rke.cattle.io/machine=0c4e9a3b-2f7d-4b8e-9d61-5a2c7e1f0b34
converted /host/etc/rancher/rke2/config.yaml.d/50-rancher.yaml to /host/etc/rancher/rke2/config.yaml.d/50-harvester-node.yaml
```

`--config-dir` defaults to `/host/etc/rancher/rke2/config.yaml.d`, where the post-drain Job mounts the host. The base config file is the same path without `.d`.
