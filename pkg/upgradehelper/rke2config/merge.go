// The merge rules in this file are ported from k3s, whose config file parser
// RKE2 uses for /etc/rancher/rke2/config.yaml and its config.yaml.d drop-ins:
// github.com/k3s-io/k3s pkg/configfilearg/parser.go (dotDFiles, readConfigFile,
// toSlice) and convert.go (Singular, ToStringNoTrim, ToString) at commit
// c2fdd7c56c2c. Copyright The K3s Authors, licensed under the Apache License,
// Version 2.0. The remote http(s) config file branch is left out.

package rke2config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v2"
)

// source is one config file as RKE2 reads it.
type source struct {
	name string
	data []byte
}

// configFiles is what RKE2 merges: the optional base file, then the drop-ins
// in file-name order.
type configFiles struct {
	base    *source
	dropins []source
}

// arg is one key of the merged config with its values in the order RKE2 passes
// them as flags. A key whose value is an empty list has no values.
type arg struct {
	key    string
	values []string
}

func dotDFiles(basefile string) (result []string, _ error) {
	files, err := os.ReadDir(basefile + ".d")
	if os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	for _, file := range files {
		if file.IsDir() || !hasSuffixI(file.Name(), ".yaml", ".yml") {
			continue
		}
		result = append(result, filepath.Join(basefile+".d", file.Name()))
	}
	return result, nil
}

// readConfigFiles reads the files that upstream readConfigFile merges. The
// base file or at least one drop-in must exist.
func readConfigFiles(basefile string) (configFiles, error) {
	var result configFiles
	files, err := dotDFiles(basefile)
	if err != nil {
		return result, err
	}
	if _, err := os.Stat(basefile); err != nil {
		if !os.IsNotExist(err) || len(files) == 0 {
			return result, err
		}
	} else {
		data, err := os.ReadFile(basefile)
		if err != nil {
			return result, err
		}
		result.base = &source{name: filepath.Base(basefile), data: data}
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return result, err
		}
		result.dropins = append(result.dropins, source{name: filepath.Base(file), data: data})
	}
	return result, nil
}

// withDropin returns a copy in which the drop-in name holds data and the
// drop-ins in remove are gone, in the order os.ReadDir would list them.
func (c configFiles) withDropin(name string, data []byte, remove ...string) configFiles {
	result := configFiles{base: c.base}
	for _, s := range c.dropins {
		if s.name != name && !slices.Contains(remove, s.name) {
			result.dropins = append(result.dropins, s)
		}
	}
	result.dropins = append(result.dropins, source{name: name, data: data})
	slices.SortFunc(result.dropins, func(a, b source) int { return strings.Compare(a.name, b.name) })
	return result
}

// merge applies upstream readConfigFile's rules: a later file's key replaces
// the earlier value, and a key ending in "+" appends to it. Keys keep the
// order in which they were first seen.
func (c configFiles) merge() ([]arg, error) {
	files := c.dropins
	if c.base != nil {
		files = append([]source{*c.base}, files...)
	}

	var (
		keySeen  = map[string]bool{}
		keyOrder []string
		values   = map[string]any{}
	)
	for _, file := range files {
		data := yaml.MapSlice{}
		if err := yaml.Unmarshal(file.data, &data); err != nil {
			return nil, fmt.Errorf("failed to parse %s: %w", file.name, err)
		}

		for _, i := range data {
			k, v := toString(i.Key), i.Value
			isAppend := strings.HasSuffix(k, "+")
			k = strings.TrimSuffix(k, "+")

			if !keySeen[k] {
				keySeen[k] = true
				keyOrder = append(keyOrder, k)
			}

			if oldValue, ok := values[k]; ok && isAppend {
				values[k] = append(toSlice(oldValue), toSlice(v)...)
			} else {
				values[k] = v
			}
		}
	}

	result := make([]arg, 0, len(keyOrder))
	for _, k := range keyOrder {
		a := arg{key: k}
		if slice, ok := values[k].([]any); ok {
			for _, v := range slice {
				a.values = append(a.values, toString(v))
			}
		} else {
			a.values = []string{toString(values[k])}
		}
		result = append(result, a)
	}
	return result, nil
}

// flagName is the flag that RKE2 passes for a config key.
func flagName(key string) string {
	if len(key) == 1 {
		return "-" + key
	}
	return "--" + key
}

func toSlice(v any) []any {
	switch k := v.(type) {
	case string:
		return []any{k}
	case []any:
		return k
	default:
		str := strings.TrimSpace(toString(v))
		if str == "" {
			return nil
		}
		return []any{str}
	}
}

func hasSuffixI(s string, suffixes ...string) bool {
	s = strings.ToLower(s)
	for _, suffix := range suffixes {
		if strings.HasSuffix(s, strings.ToLower(suffix)) {
			return true
		}
	}
	return false
}

func singular(value any) any {
	if slice, ok := value.([]string); ok {
		if len(slice) == 0 {
			return nil
		}
		return slice[0]
	}
	if slice, ok := value.([]any); ok {
		if len(slice) == 0 {
			return nil
		}
		return slice[0]
	}
	return value
}

func toStringNoTrim(value any) string {
	if t, ok := value.(time.Time); ok {
		return t.Format(time.RFC3339)
	}
	single := singular(value)
	if single == nil {
		return ""
	}
	return fmt.Sprint(single)
}

func toString(value any) string {
	return strings.TrimSpace(toStringNoTrim(value))
}
