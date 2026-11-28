package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// renderSystemCharts returns the spec of each HelmChart in 13-system-charts.yaml
// by name, and checks that its other resource is the fleet-local Namespace.
func renderSystemCharts(t *testing.T, config *HarvesterConfig) map[string]map[string]interface{} {
	t.Helper()
	resources, err := genBootstrapResources(config)
	require.NoError(t, err)
	var doc struct {
		Resources []map[string]interface{} `json:"resources"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(resources["13-system-charts.yaml"]), &doc))

	require.NotEmpty(t, doc.Resources)
	assert.Equal(t, map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata":   map[string]interface{}{"name": "fleet-local"},
	}, doc.Resources[0])

	charts := map[string]map[string]interface{}{}
	for _, r := range doc.Resources[1:] {
		require.Equal(t, "helm.cattle.io/v1", r["apiVersion"])
		require.Equal(t, "HelmChart", r["kind"])
		metadata := r["metadata"].(map[string]interface{})
		assert.Equal(t, "kube-system", metadata["namespace"])
		assert.Equal(t, map[string]interface{}{"harvesterhci.io/managed-by": "harvester"}, metadata["labels"])
		charts[metadata["name"].(string)] = r["spec"].(map[string]interface{})
	}
	return charts
}

func TestSystemChartsHelmCharts(t *testing.T) {
	config := NewHarvesterConfig()
	config.HarvesterChartVersion = "1.9.0"
	config.FleetChartVersion = "110.0.3+up0.16.3"
	config.SUCChartVersion = "110.0.0"

	charts := renderSystemCharts(t, config)

	require.Len(t, charts, 4)
	want := map[string]struct{ chart, version, namespace string }{
		"fleet-crd":                         {"fleet-crd", "110.0.3+up0.16.3", "cattle-fleet-system"},
		"fleet":                             {"fleet", "110.0.3+up0.16.3", "cattle-fleet-system"},
		"harvester-managedchart-controller": {"harvester-managedchart-controller", "1.9.0", "harvester-system"},
		// Rancher's release name for the system-upgrade-controller in Harvester
		"mcc-local-managed-system-upgrade-controller": {"system-upgrade-controller", "110.0.0", "cattle-system"},
	}
	for name, w := range want {
		spec := charts[name]
		require.NotNil(t, spec, name)
		assert.Equal(t, w.chart, spec["chart"], name)
		assert.Equal(t, w.version, spec["version"], name)
		assert.Equal(t, w.namespace, spec["targetNamespace"], name)
		assert.Equal(t, "http://harvester-cluster-repo.cattle-system.svc/charts", spec["repo"], name)
		assert.Equal(t, "retry", spec["failurePolicy"], name)
		assert.Equal(t, true, spec["forceConflicts"], name)
	}

	var values map[string]interface{}
	require.NoError(t, yaml.Unmarshal([]byte(charts["fleet"]["valuesContent"].(string)), &values))
	assert.Equal(t, map[string]interface{}{
		"bootstrap": map[string]interface{}{"enabled": true, "agentNamespace": "cattle-fleet-local-system"},
		"gitops":    map[string]interface{}{"enabled": false},
		"helmops":   map[string]interface{}{"enabled": false},
	}, values)
	assert.NotContains(t, charts["mcc-local-managed-system-upgrade-controller"], "valuesContent")
}

func TestSystemChartsSystemDefaultRegistry(t *testing.T) {
	config := NewHarvesterConfig()
	config.SystemDefaultRegistry = "registry.example.com"

	charts := renderSystemCharts(t, config)

	for _, name := range []string{"fleet", "mcc-local-managed-system-upgrade-controller"} {
		var values map[string]interface{}
		require.NoError(t, yaml.Unmarshal([]byte(charts[name]["valuesContent"].(string)), &values), name)
		assert.Equal(t, map[string]interface{}{
			"cattle": map[string]interface{}{"systemDefaultRegistry": "registry.example.com"},
		}, values["global"], name)
	}
}

func TestRenderSystemChartsMatchesTheBootstrapFile(t *testing.T) {
	config := NewHarvesterConfig()
	config.HarvesterChartVersion = "1.9.0"
	config.FleetChartVersion = "110.0.3+up0.16.3"
	config.SUCChartVersion = "110.0.0"
	config.SystemDefaultRegistry = "registry.example.com"
	resources, err := genBootstrapResources(config)
	require.NoError(t, err)

	rendered, err := RenderSystemCharts("1.9.0", "110.0.3+up0.16.3", "110.0.0", "registry.example.com")

	require.NoError(t, err)
	assert.Equal(t, resources["13-system-charts.yaml"], rendered, "an upgrade deploys the objects of a fresh install")
}
