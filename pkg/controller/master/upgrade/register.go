package upgrade

import (
	"context"
	"time"

	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/config"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/scheme"
	"github.com/harvester/harvester/pkg/util/drainhelper"
	"github.com/harvester/harvester/pkg/util/rke2restart"
)

const (
	upgradeControllerName    = "harvester-upgrade-controller"
	planControllerName       = "harvester-plan-controller"
	jobControllerName        = "harvester-upgrade-job-controller"
	deploymentControllerName = "harvester-upgrade-deployment-controller"
	settingControllerName    = "harvester-version-setting-controller"
	vmImageControllerName    = "harvester-upgrade-vm-image-controller"
	nodeControllerName       = "harvester-upgrade-node-controller"
)

func Register(ctx context.Context, management *config.Management, options config.Options) error {
	if !options.HCIMode {
		return nil
	}

	upgrades := management.HarvesterFactory.Harvesterhci().V1beta1().Upgrade()
	upgradeLogs := management.HarvesterFactory.Harvesterhci().V1beta1().UpgradeLog()
	versions := management.HarvesterFactory.Harvesterhci().V1beta1().Version()
	settings := management.HarvesterFactory.Harvesterhci().V1beta1().Setting()
	plans := management.UpgradeFactory.Upgrade().V1().Plan()
	managedcharts := management.RancherManagementFactory.Management().V3().ManagedChart()
	nodes := management.CoreFactory.Core().V1().Node()
	jobs := management.BatchFactory.Batch().V1().Job()
	deployments := management.AppsFactory.Apps().V1().Deployment()
	vmImages := management.HarvesterFactory.Harvesterhci().V1beta1().VirtualMachineImage()
	vms := management.VirtFactory.Kubevirt().V1().VirtualMachine()
	kubevirts := management.VirtFactory.Kubevirt().V1().KubeVirt()
	services := management.CoreFactory.Core().V1().Service()
	namespaces := management.CoreFactory.Core().V1().Namespace()
	pvcs := management.CoreFactory.Core().V1().PersistentVolumeClaim()
	lhSettings := management.LonghornFactory.Longhorn().V1beta2().Setting()
	configMaps := management.CoreFactory.Core().V1().ConfigMap()
	addons := management.HarvesterFactory.Harvesterhci().V1beta1().Addon()
	storageClasses := management.StorageFactory.Storage().V1().StorageClass()

	virtSubsrcConfig := rest.CopyConfig(management.RestConfig)
	virtSubsrcConfig.GroupVersion = &schema.GroupVersion{Group: "subresources.kubevirt.io", Version: "v1"}
	virtSubsrcConfig.APIPath = "/apis"
	virtSubsrcConfig.NegotiatedSerializer = scheme.Codecs.WithoutConversion()
	virtSubresourceClient, err := rest.RESTClientFor(virtSubsrcConfig)
	if err != nil {
		return err
	}

	controller := &upgradeHandler{
		ctx:                ctx,
		jobClient:          jobs,
		jobCache:           jobs.Cache(),
		nodeCache:          nodes.Cache(),
		namespace:          options.Namespace,
		upgradeClient:      upgrades,
		upgradeCache:       upgrades.Cache(),
		upgradeController:  upgrades,
		upgradeLogClient:   upgradeLogs,
		upgradeLogCache:    upgradeLogs.Cache(),
		versionClient:      versions,
		versionCache:       versions.Cache(),
		planClient:         plans,
		planCache:          plans.Cache(),
		addonClient:        addons,
		addonCache:         addons.Cache(),
		managedChartClient: managedcharts,
		managedChartCache:  managedcharts.Cache(),
		vmImageClient:      vmImages,
		vmImageCache:       vmImages.Cache(),
		vmClient:           vms,
		vmCache:            vms.Cache(),
		kubevirtClient:     kubevirts,
		kubevirtCache:      kubevirts.Cache(),
		serviceClient:      services,
		pvcClient:          pvcs,
		lhSettingClient:    lhSettings,
		lhSettingCache:     lhSettings.Cache(),
		vmRestClient:       virtSubresourceClient,
		deploymentClient:   deployments,
		deploymentCache:    deployments.Cache(),
		scClient:           storageClasses,
		scCache:            storageClasses.Cache(),
		restartLease:       rke2restart.NewForManagement(management),
	}
	upgrades.OnChange(ctx, upgradeControllerName, controller.OnChanged)
	upgrades.OnRemove(ctx, upgradeControllerName, controller.OnRemove)

	planHandler := &planHandler{
		namespace:     options.Namespace,
		upgradeClient: upgrades,
		upgradeCache:  upgrades.Cache(),
		nodeCache:     nodes.Cache(),
		planClient:    plans,
		planEnqueueAfter: func(planNamespace, planName string, timeout time.Duration) {
			plans.EnqueueAfter(planNamespace, planName, timeout)
		},
	}
	plans.OnChange(ctx, planControllerName, planHandler.OnChanged)

	jobHandler := &jobHandler{
		namespace:      options.Namespace,
		planCache:      plans.Cache(),
		upgradeClient:  upgrades,
		upgradeCache:   upgrades.Cache(),
		jobClient:      jobs,
		jobCache:       jobs.Cache(),
		configMapCache: configMaps.Cache(),
		settingCache:   settings.Cache(),
		enqueueUpgrade: upgrades.Enqueue,
	}
	jobs.OnChange(ctx, jobControllerName, jobHandler.OnChanged)

	gate, err := newRancherFreeGate(management.ClientSet, management.RestConfig)
	if err != nil {
		return err
	}
	controller.nodeUpgrader = &nodeUpgrader{
		ctx:           ctx,
		upgradeClient: upgrades,
		nodeClient:    nodes,
		nodeCache:     nodes.Cache(),
		jobClient:     jobs,
		jobCache:      jobs.Cache(),
		drainNode: func(ctx context.Context, node *corev1.Node) error {
			return drainhelper.DrainNodeWithTimeout(ctx, management.RestConfig, node, nodeDrainAttemptTimeout)
		},
		sendRestoreVMJob: jobHandler.sendRestoreVMJob,
		finalCheck: func(upgrade *harvesterv1.Upgrade) ([]string, error) {
			violations, err := gate.check(ctx, upgrade)
			if err != nil {
				return nil, err
			}
			for _, violation := range violations {
				logrus.Warnf("Upgrade %s failed the Rancher-free check: %s", upgrade.Name, violation)
			}
			if len(violations) == 0 {
				logrus.Infof("Upgrade %s passed the Rancher-free check", upgrade.Name)
			}
			return violations, nil
		},
	}

	deploymentHandler := &deploymentHandler{
		upgradeClient: upgrades,
		upgradeCache:  upgrades.Cache(),
	}
	deployments.OnChange(ctx, deploymentControllerName, deploymentHandler.OnChanged)

	vmImageHandler := &vmImageHandler{
		namespace:     options.Namespace,
		upgradeClient: upgrades,
		upgradeCache:  upgrades.Cache(),
	}
	vmImages.OnChange(ctx, vmImageControllerName, vmImageHandler.OnChanged)

	nodeHandler := &nodeHandler{
		namespace:      options.Namespace,
		upgradeCache:   upgrades.Cache(),
		enqueueUpgrade: upgrades.Enqueue,
	}
	nodes.OnChange(ctx, nodeControllerName, nodeHandler.OnChanged)

	versionSyncer := newVersionSyncer(ctx, options.Namespace, versions, nodes, namespaces)

	settingHandler := settingHandler{
		versionSyncer: versionSyncer,
	}
	settings.OnChange(ctx, settingControllerName, settingHandler.OnChanged)

	addOnHandler := &addonHandler{
		namespace:    options.Namespace,
		upgradeCache: upgrades.Cache(),
		addonClient:  addons,
		addonCache:   addons.Cache(),
	}
	addons.OnChange(ctx, "harvester-descheduler-addon-controller", addOnHandler.OnChanged)

	go versionSyncer.start()

	return nil
}
