// Package rke2config converts the RKE2 config drop-in that Rancher's CAPR
// wrote on a node into one that Harvester owns.
package rke2config

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v2"
)

const (
	RancherFile = "50-rancher.yaml"
	NodeFile    = "50-harvester-node.yaml"

	serverPort = "9345"
	// tempFile has no .yaml or .yml suffix, so RKE2 never reads it.
	tempFile = "." + NodeFile + ".tmp"
	header   = "# Converted by upgrade-helper convert-rke2-config from " + RancherFile + ".\n"
)

// droppedLabelPrefixes are the node-label prefixes that only Rancher's
// provisioning uses.
var droppedLabelPrefixes = []string{
	"rke.cattle.io/",
	"cluster.x-k8s.io/",
	"plan.cattle.io/",
}

// secretKeys are config keys whose values are never printed.
var secretKeys = map[string]bool{
	"token":                 true,
	"agent-token":           true,
	"etcd-s3-access-key":    true,
	"etcd-s3-secret-key":    true,
	"etcd-s3-session-token": true,
}

// Result describes a finished conversion.
type Result struct {
	// Converted is false when the directory had no 50-rancher.yaml.
	Converted bool
	// Changes holds one line per allowed change to RKE2's effective arguments.
	Changes []string
}

// DisallowedChangesError lists every change to RKE2's effective arguments
// that the conversion may not make. No file was changed.
type DisallowedChangesError struct {
	Differences []string
}

func (e *DisallowedChangesError) Error() string {
	return "the conversion would change RKE2's effective arguments in ways that are not allowed, so no file was changed:\n  " +
		strings.Join(e.Differences, "\n  ")
}

// Convert replaces 50-rancher.yaml in dir, an RKE2 config.yaml.d directory,
// with 50-harvester-node.yaml. The new file keeps every key in order, drops
// the node-label entries with Rancher prefixes, and points an existing
// server key at the VIP. Convert writes nothing unless the only changes to
// the effective arguments of dir are those two. Running it again converges:
// with no 50-rancher.yaml it only removes a leftover temp file.
func Convert(dir string, vip net.IP) (Result, error) {
	dir = filepath.Clean(dir)
	if filepath.Ext(dir) != ".d" {
		return Result{}, fmt.Errorf("%s is not a config.yaml.d directory", dir)
	}
	if info, err := os.Stat(dir); err != nil {
		return Result{}, err
	} else if !info.IsDir() {
		return Result{}, fmt.Errorf("%s is not a directory", dir)
	}

	rancherPath := filepath.Join(dir, RancherFile)
	if _, err := os.Stat(rancherPath); errors.Is(err, fs.ErrNotExist) {
		return Result{}, removeIfExists(filepath.Join(dir, tempFile))
	} else if err != nil {
		return Result{}, err
	}

	before, err := readConfigFiles(strings.TrimSuffix(dir, ".d"))
	if err != nil {
		return Result{}, err
	}
	i := slices.IndexFunc(before.dropins, func(s source) bool { return s.name == RancherFile })
	if i < 0 {
		return Result{}, fmt.Errorf("%s is not a regular file", rancherPath)
	}

	server := "https://" + net.JoinHostPort(vip.String(), serverPort)
	content, err := rewrite(before.dropins[i].data, server)
	if err != nil {
		return Result{}, fmt.Errorf("failed to convert %s: %w", rancherPath, err)
	}

	beforeArgs, err := before.merge()
	if err != nil {
		return Result{}, err
	}
	afterArgs, err := before.withDropin(NodeFile, content, RancherFile).merge()
	if err != nil {
		return Result{}, err
	}
	changes, differences := compare(beforeArgs, afterArgs, server)
	if len(differences) > 0 {
		return Result{}, &DisallowedChangesError{Differences: differences}
	}

	if err := writeFile(dir, content); err != nil {
		return Result{}, err
	}
	if err := os.Remove(rancherPath); err != nil {
		return Result{}, err
	}
	if err := syncDir(dir); err != nil {
		return Result{}, err
	}
	return Result{Converted: true, Changes: changes}, nil
}

// rewrite returns the content of 50-harvester-node.yaml for the content of
// 50-rancher.yaml.
func rewrite(data []byte, server string) ([]byte, error) {
	config := yaml.MapSlice{}
	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, err
	}
	for i, item := range config {
		switch toString(item.Key) {
		case "server":
			config[i].Value = server
		case "node-label", "node-label+":
			// An empty list still replaces the labels of earlier files, as
			// the original list did.
			kept := []any{}
			for _, label := range toSlice(item.Value) {
				if !hasDroppedPrefix(toString(label)) {
					kept = append(kept, label)
				}
			}
			config[i].Value = kept
		}
	}
	out, err := yaml.Marshal(config)
	if err != nil {
		return nil, err
	}
	return append([]byte(header), out...), nil
}

// compare returns the allowed changes from before to after, and every other
// difference with secret values redacted.
func compare(before, after []arg, server string) (changes, differences []string) {
	beforeValues := map[string][]string{}
	keys := make([]string, 0, len(before)+len(after))
	for _, a := range before {
		beforeValues[a.key] = a.values
		keys = append(keys, a.key)
	}
	afterValues := map[string][]string{}
	for _, a := range after {
		afterValues[a.key] = a.values
		if _, ok := beforeValues[a.key]; !ok {
			keys = append(keys, a.key)
		}
	}

	for _, key := range keys {
		b, a := beforeValues[key], afterValues[key]
		if slices.Equal(b, a) {
			continue
		}
		if lines, ok := allowedChange(key, b, a, server); ok {
			changes = append(changes, lines...)
			continue
		}
		differences = append(differences, fmt.Sprintf("%s: %s -> %s", flagName(key), printable(key, b), printable(key, a)))
	}
	return changes, differences
}

// allowedChange describes the change from before to after when the
// conversion may make it.
func allowedChange(key string, before, after []string, server string) ([]string, bool) {
	switch key {
	case "server":
		if len(before) == 1 && slices.Equal(after, []string{server}) {
			return []string{fmt.Sprintf("%s: %s -> %s", flagName(key), before[0], server)}, true
		}
	case "node-label":
		// after must be before with some entries removed, each of them
		// with a dropped prefix.
		var lines []string
		j := 0
		for _, label := range before {
			switch {
			case j < len(after) && after[j] == label:
				j++
			case hasDroppedPrefix(label):
				lines = append(lines, fmt.Sprintf("%s: removed %s", flagName(key), label))
			default:
				return nil, false
			}
		}
		return lines, j == len(after)
	}
	return nil, false
}

func hasDroppedPrefix(label string) bool {
	return slices.ContainsFunc(droppedLabelPrefixes, func(prefix string) bool {
		return strings.HasPrefix(label, prefix)
	})
}

func printable(key string, values []string) string {
	if secretKeys[key] {
		redacted := make([]string, len(values))
		for i := range redacted {
			redacted[i] = "<redacted>"
		}
		values = redacted
	}
	return fmt.Sprintf("%q", values)
}

// writeFile writes 50-harvester-node.yaml through a temp file and a rename.
// While both 50-harvester-node.yaml and 50-rancher.yaml exist, the latter
// sorts last and its keys still win.
func writeFile(dir string, content []byte) error {
	tempPath := filepath.Join(dir, tempFile)
	if err := removeIfExists(tempPath); err != nil {
		return err
	}
	f, err := os.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(content); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempPath, filepath.Join(dir, NodeFile)); err != nil {
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
