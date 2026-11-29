package config

// systemChartsTemplate holds the HelmCharts that deploy fleet, the ManagedChart controller and
// the system-upgrade-controller. A fresh install applies them as a bootstrap resource, and an
// upgrade renders the same template, so both deploy the same objects.
const systemChartsTemplate = "rancherd-13-system-charts.yaml"

// RenderSystemCharts renders the bootstrap file 13-system-charts.yaml for the given chart
// versions and system default registry. An empty registry renders no registry values.
func RenderSystemCharts(harvesterChartVersion, fleetChartVersion, sucChartVersion, systemDefaultRegistry string) (string, error) {
	return render(systemChartsTemplate, &HarvesterConfig{
		HarvesterChartVersion: harvesterChartVersion,
		FleetChartVersion:     fleetChartVersion,
		SUCChartVersion:       sucChartVersion,
		SystemDefaultRegistry: systemDefaultRegistry,
	})
}
