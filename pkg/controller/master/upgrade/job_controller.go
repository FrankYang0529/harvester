package upgrade

import (
	"fmt"
	"reflect"
	"strings"

	jobv1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/batch/v1"
	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/sirupsen/logrus"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/controller/master/upgrade/repoinfo"
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	upgradev1 "github.com/harvester/harvester/pkg/generated/controllers/upgrade.cattle.io/v1"
	"github.com/harvester/harvester/pkg/util"
)

const (
	StateUpgrading               = "Upgrading"
	StatePreparingLoggingInfra   = util.UpgradeStatePreparingLoggingInfra
	StateLoggingInfraPrepared    = util.UpgradeStateLoggingInfraPrepared
	StateCreatingUpgradeImage    = "CreatingUpgradeImage"
	StatePreparingRepo           = "PreparingRepo"
	StateRepoPrepared            = "RepoPrepared"
	StatePreparingNodes          = "PreparingNodes"
	StateUpgradingSystemServices = "UpgradingSystemServices"
	StateUpgradingNodes          = "UpgradingNodes"
	StateSucceeded               = "Succeeded"
	StateFailed                  = "Failed"
	StatePending                 = "Pending"

	nodeStateImagesPreloading       = "Images preloading"
	nodeStateImagesPreloaded        = "Images preloaded"
	nodeStateUpgradePaused          = "Node-upgrade paused"
	nodeStatePreDraining            = "Pre-draining"
	nodeStatePreDrained             = "Pre-drained"
	nodeStatePostDraining           = "Post-draining"
	nodeStateWaitingReboot          = "Waiting Reboot"
	upgradePlanLabel                = "upgrade.cattle.io/plan"
	upgradeNodeLabel                = "upgrade.cattle.io/node"
	upgradeStateLabel               = util.LabelHarvesterUpgradeState
	upgradeJobTypeLabel             = "harvesterhci.io/upgradeJobType"
	upgradeCleanupLabel             = "harvesterhci.io/upgradeCleanup"
	upgradeJobTypePreDrain          = "pre-drain"
	upgradeJobTypePostDrain         = "post-drain"
	upgradeJobTypeRestoreVM         = "restore-vm"
	upgradeJobTypeSingleNodeUpgrade = "single-node-upgrade"
)

// jobHandler syncs upgrade CRD status on upgrade job changes
type jobHandler struct {
	namespace     string
	planCache     upgradev1.PlanCache
	upgradeClient ctlharvesterv1.UpgradeClient
	upgradeCache  ctlharvesterv1.UpgradeCache

	jobClient      jobv1.JobClient
	jobCache       jobv1.JobCache
	configMapCache ctlcorev1.ConfigMapCache
	settingCache   ctlharvesterv1.SettingCache

	enqueueUpgrade func(namespace, name string)
}

func (h *jobHandler) OnChanged(_ string, job *batchv1.Job) (*batchv1.Job, error) {
	if job == nil || job.DeletionTimestamp != nil || job.Labels == nil || (job.Namespace != upgradeNamespace && job.Namespace != sucNamespace) {
		return job, nil
	}

	planName := job.Labels[upgradePlanLabel]
	nodeName := job.Labels[upgradeNodeLabel]

	switch {
	case planName != "" && nodeName != "":
		upgradeControllerLock.Lock()
		defer upgradeControllerLock.Unlock()
		return h.syncPlanJob(job, planName, nodeName)
	case job.Labels[harvesterUpgradeComponentLabel] == manifestComponent:
		upgradeControllerLock.Lock()
		defer upgradeControllerLock.Unlock()
		return h.syncManifestJob(job)
	case job.Labels[harvesterUpgradeLabel] != "":
		// The node Jobs and the restore-VM Jobs move the node phase, which the upgrade handler runs.
		h.enqueueUpgrade(h.namespace, job.Labels[harvesterUpgradeLabel])
	}

	return job, nil
}

func (h *jobHandler) syncPlanJob(job *batchv1.Job, planName string, nodeName string) (*batchv1.Job, error) {
	plan, err := h.planCache.Get(sucNamespace, planName)
	if err != nil {
		return job, err
	}
	upgradeName, ok := plan.Labels[harvesterUpgradeLabel]
	if !ok {
		return job, nil
	}
	upgrade, err := h.upgradeCache.Get(h.namespace, upgradeName)
	if err != nil {
		return job, err
	}

	if upgrade.Labels[upgradeStateLabel] != StatePreparingNodes {
		return job, nil
	}

	toUpdate := upgrade.DeepCopy()

	if job.Status.Active > 0 {
		setNodeUpgradeStatus(toUpdate, nodeName, nodeStateImagesPreloading, "", "")
	}

	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobFailed && condition.Status == "True" {
			setNodeUpgradeStatus(toUpdate, nodeName, StateFailed, condition.Reason, condition.Message)
		} else if condition.Type == batchv1.JobComplete && condition.Status == "True" {
			setNodeUpgradeStatus(toUpdate, nodeName, nodeStateImagesPreloaded, "", "")
		}
	}
	if !reflect.DeepEqual(upgrade, toUpdate) {
		if _, err := h.upgradeClient.Update(toUpdate); err != nil {
			return job, err
		}
	}

	return job, nil
}

func (h *jobHandler) syncManifestJob(job *batchv1.Job) (*batchv1.Job, error) {
	upgradeName, ok := job.Labels[harvesterUpgradeLabel]
	if !ok {
		return job, nil
	}

	upgrade, err := h.upgradeCache.Get(h.namespace, upgradeName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return job, nil
		}
		return job, err
	}

	if upgrade.Labels[harvesterLatestUpgradeLabel] != "true" {
		return job, nil
	}

	if !harvesterv1.SystemServicesUpgraded.IsUnknown(upgrade) || job.Status.Active > 0 {
		return job, nil
	}

	toUpdate := upgrade.DeepCopy()
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobFailed && condition.Status == "True" {
			setHelmChartUpgradeStatus(toUpdate, v1.ConditionFalse, condition.Reason, condition.Message)
		} else if condition.Type == batchv1.JobComplete && condition.Status == "True" {
			setHelmChartUpgradeStatus(toUpdate, v1.ConditionTrue, "", "")
		}
	}
	if !reflect.DeepEqual(upgrade, toUpdate) {
		if _, err := h.upgradeClient.Update(toUpdate); err != nil {
			return job, err
		}
	}

	return job, nil
}

func (h *jobHandler) sendRestoreVMJob(upgrade *harvesterv1.Upgrade, node *v1.Node, repoInfo *repoinfo.RepoInfo) error {
	restoreVM, err := util.IsRestoreVM(h.settingCache)
	if err != nil {
		logrus.WithFields(logrus.Fields{"name": upgrade.Name, "node": node.Name}).WithError(err).
			Errorf("Failed to get setting UpgradeConfig, skip restore VM job")
		return nil
	}
	// skip if restore VM is not enabled
	if !restoreVM {
		return nil
	}
	// skip if the node is a witness node
	if _, found := node.Labels[util.HarvesterWitnessNodeLabelKey]; found {
		return nil
	}
	cmName := util.GetRestoreVMConfigMapName(upgrade.Name)
	// skip if there is no restore VM config map or the config map does not contain any VM names
	cm, err := h.configMapCache.Get(upgrade.Namespace, cmName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get ConfigMap %s: %w", cmName, err)
	}
	if cm.Data == nil || strings.TrimSpace(cm.Data[node.Name]) == "" {
		return nil
	}

	restoreVMJob := applyRestoreVMJob(upgrade, repoInfo, node.Name)
	_, err = h.jobCache.Get(restoreVMJob.Namespace, restoreVMJob.Name)
	if err == nil {
		// job already exists, no need to create it again
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get restore VM job for node %s: %w", node.Name, err)
	}
	// job does not exist, create it
	_, err = h.jobClient.Create(restoreVMJob)
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create restore VM job for node %s: %w", node.Name, err)
	}
	logrus.WithFields(logrus.Fields{"upgrade": upgrade.Name, "node": node.Name}).
		Info("Restore VM job has been created successfully")
	return nil
}
