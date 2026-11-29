package upgrade

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"time"

	jobv1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/batch/v1"
	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/rancher/wrangler/v3/pkg/name"
	"github.com/sirupsen/logrus"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/util/retry"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/controller/master/upgrade/repoinfo"
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/util"
)

// nodeDrainAttemptTimeout bounds one drain attempt. The drain runs under upgradeControllerLock,
// and a drain that times out is retried on the next reconcile.
const nodeDrainAttemptTimeout = 2 * time.Minute

// nodeUpgrader runs the node phase of an upgrade. It upgrades one node at a time, etcd and
// control-plane nodes first and workers last, the order CAPR used. A node moves through
//
//	Images preloaded -> [Node-upgrade paused] -> Pre-draining -> Pre-drained -> Post-draining -> [Waiting Reboot] -> Succeeded
//
// It is cordoned before the pre-drain Job, drained in Pre-drained, and uncordoned when it
// succeeds. The post-drain Job upgrades RKE2, then the OS. A single-node cluster is neither
// cordoned nor drained, and runs the single-node-upgrade Job in Post-draining.
//
// Each step is decided from the Upgrade's node statuses, the node Jobs and the Nodes, and its
// side effects are safe to repeat. A restarted controller, or the controller of the next
// version taking over an upgrade that the previous one started, continues where it stopped.
type nodeUpgrader struct {
	ctx              context.Context
	upgradeClient    ctlharvesterv1.UpgradeClient
	nodeClient       ctlcorev1.NodeClient
	nodeCache        ctlcorev1.NodeCache
	jobClient        jobv1.JobClient
	jobCache         jobv1.JobCache
	drainNode        func(ctx context.Context, node *corev1.Node) error
	sendRestoreVMJob func(upgrade *harvesterv1.Upgrade, node *corev1.Node, repoInfo *repoinfo.RepoInfo) error
	// finalCheck runs when the last node finishes. It returns what is wrong with the upgraded
	// cluster, which fails the upgrade, or an error when it could not check.
	finalCheck func(upgrade *harvesterv1.Upgrade) ([]string, error)
}

// sync moves the node the upgrade works on by at most one state.
func (u *nodeUpgrader) sync(upgrade *harvesterv1.Upgrade) (*harvesterv1.Upgrade, error) {
	nodeName, err := u.currentNode(upgrade)
	if err != nil || nodeName == "" {
		return upgrade, err
	}
	repoInfo, err := getCachedRepoInfo(upgrade)
	if err != nil {
		return upgrade, err
	}
	node, err := u.nodeCache.Get(nodeName)
	if err != nil {
		return upgrade, err
	}

	toUpdate := upgrade.DeepCopy()
	if err := u.step(upgrade, toUpdate, node, repoInfo); err != nil {
		return upgrade, err
	}
	if reflect.DeepEqual(upgrade, toUpdate) {
		return upgrade, nil
	}
	return u.upgradeClient.Update(toUpdate)
}

func (u *nodeUpgrader) step(upgrade, toUpdate *harvesterv1.Upgrade, node *corev1.Node, repoInfo *repoinfo.RepoInfo) error {
	nodeName := node.Name
	singleNode := upgrade.Status.SingleNode != ""

	switch state := upgrade.Status.NodeStatuses[nodeName].State; state {
	case nodeStateImagesPreloaded:
		if shouldPauseNodeUpgrade(upgrade, nodeName) {
			logrus.Infof("Pause the upgrade of node %s", nodeName)
			setNodeUpgradeStatus(toUpdate, nodeName, nodeStateUpgradePaused, "AdministrativelyPaused", "Node upgrade paused as requested by the user")
			return nil
		}
		if err := u.checkOtherJobsSucceeded(upgrade, nodeName); err != nil {
			return err
		}
		if singleNode {
			if err := u.ensureJob(upgrade, repoInfo, nodeName, upgradeJobTypeSingleNodeUpgrade); err != nil {
				return err
			}
			setNodeUpgradeStatus(toUpdate, nodeName, nodeStatePostDraining, "", "")
			return nil
		}
		if err := u.updateNode(nodeName, func(n *corev1.Node) { n.Spec.Unschedulable = true }); err != nil {
			return err
		}
		if err := u.ensureJob(upgrade, repoInfo, nodeName, upgradeJobTypePreDrain); err != nil {
			return err
		}
		setNodeUpgradeStatus(toUpdate, nodeName, nodeStatePreDraining, "", "")

	case nodeStateUpgradePaused:
		if shouldPauseNodeUpgrade(upgrade, nodeName) {
			return nil
		}
		logrus.Infof("Resume the upgrade of node %s", nodeName)
		setNodeUpgradeStatus(toUpdate, nodeName, nodeStateImagesPreloaded, "", "")

	case nodeStatePreDraining:
		job, err := u.getOrCreateJob(upgrade, repoInfo, nodeName, upgradeJobTypePreDrain)
		if err != nil {
			return err
		}
		complete, failed := jobFinished(job)
		switch {
		case failed != nil:
			setNodeUpgradeStatus(toUpdate, nodeName, StateFailed, failed.Reason, failed.Message)
		case complete:
			setNodeUpgradeStatus(toUpdate, nodeName, nodeStatePreDrained, "", "")
		}

	case nodeStatePreDrained:
		// The post-drain Job runs on the drained node, so once it exists the node was drained,
		// and draining again would evict it.
		_, err := u.jobCache.Get(upgrade.Namespace, nodeJobName(upgrade, upgradeJobTypePostDrain, nodeName))
		if apierrors.IsNotFound(err) {
			if err := u.checkOtherJobsSucceeded(upgrade, nodeName); err != nil {
				return err
			}
			logrus.Infof("Drain node %s", nodeName)
			if err := u.drainNode(u.ctx, node); err != nil {
				return u.drainFailed(upgrade, nodeName, err)
			}
			err = u.ensureJob(upgrade, repoInfo, nodeName, upgradeJobTypePostDrain)
		}
		if err != nil {
			return err
		}
		setNodeUpgradeStatus(toUpdate, nodeName, nodeStatePostDraining, "", "")

	case nodeStatePostDraining:
		jobType := upgradeJobTypePostDrain
		if singleNode {
			jobType = upgradeJobTypeSingleNodeUpgrade
		}
		job, err := u.getOrCreateJob(upgrade, repoInfo, nodeName, jobType)
		if err != nil {
			return err
		}
		complete, failed := jobFinished(job)
		switch {
		case failed != nil:
			setNodeUpgradeStatus(toUpdate, nodeName, StateFailed, failed.Reason, failed.Message)
		case complete && node.Status.NodeInfo.OSImage == repoInfo.Release.OS:
			return u.finishNode(upgrade, toUpdate, node, repoInfo)
		case complete:
			// The node reboots into the new OS after the Job, and succeeds once it runs that OS.
			if err := u.updateNode(nodeName, func(n *corev1.Node) {
				if n.Annotations == nil {
					n.Annotations = map[string]string{}
				}
				n.Annotations[harvesterNodePendingOSImage] = repoInfo.Release.OS
			}); err != nil {
				return err
			}
			setNodeUpgradeStatus(toUpdate, nodeName, nodeStateWaitingReboot, "", "")
		}

	case nodeStateWaitingReboot:
		logrus.Debugf("Waiting for node %s's OS to be upgraded (Want: %s, Got: %s).", nodeName, repoInfo.Release.OS, node.Status.NodeInfo.OSImage)
		if node.Status.NodeInfo.OSImage == repoInfo.Release.OS {
			return u.finishNode(upgrade, toUpdate, node, repoInfo)
		}

	default:
		logrus.Warnf("Node %s is in state %q, which the node phase of upgrade %s does not handle", nodeName, state, upgrade.Name)
	}
	return nil
}

// currentNode returns the node that is past "Images preloaded" and not done yet, or else the
// first node in upgrade order that still waits. It returns "" when every node succeeded.
func (u *nodeUpgrader) currentNode(upgrade *harvesterv1.Upgrade) (string, error) {
	type candidate struct {
		name   string
		server bool
	}
	candidates := make([]candidate, 0, len(upgrade.Status.NodeStatuses))
	for nodeName := range upgrade.Status.NodeStatuses {
		node, err := u.nodeCache.Get(nodeName)
		if err != nil {
			return "", fmt.Errorf("failed to get node %s of upgrade %s: %w", nodeName, upgrade.Name, err)
		}
		server := node.Labels[util.KubeEtcdNodeLabelKey] == "true" || node.Labels[util.KubeControlPlaneNodeLabelKey] == "true"
		candidates = append(candidates, candidate{name: nodeName, server: server})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].server != candidates[j].server {
			return candidates[i].server
		}
		return candidates[i].name < candidates[j].name
	})

	next := ""
	for _, c := range candidates {
		switch upgrade.Status.NodeStatuses[c.name].State {
		case StateSucceeded:
		case nodeStateImagesPreloaded:
			if next == "" {
				next = c.name
			}
		default:
			return c.name, nil
		}
	}
	return next, nil
}

// finishNode ends the node's upgrade: it restores the VMs that the upgrade stopped on the node,
// uncordons the node and marks it Succeeded. After the last node it runs the final check, and
// its violations fail the upgrade although every node succeeded.
func (u *nodeUpgrader) finishNode(upgrade, toUpdate *harvesterv1.Upgrade, node *corev1.Node, repoInfo *repoinfo.RepoInfo) error {
	if err := u.sendRestoreVMJob(upgrade, node, repoInfo); err != nil {
		return err
	}
	if err := u.updateNode(node.Name, func(n *corev1.Node) {
		n.Spec.Unschedulable = false
		delete(n.Annotations, harvesterNodePendingOSImage)
	}); err != nil {
		return err
	}
	last := true
	for name, status := range upgrade.Status.NodeStatuses {
		last = last && (name == node.Name || status.State == StateSucceeded)
	}
	var violations []string
	if last {
		var err error
		if violations, err = u.finalCheck(upgrade); err != nil {
			return fmt.Errorf("failed to run the final check of upgrade %s: %w", upgrade.Name, err)
		}
	}
	setNodeUpgradeStatus(toUpdate, node.Name, StateSucceeded, "", "")
	if len(violations) > 0 {
		// This overrides the NodesUpgraded=True that the last Succeeded set, and markComplete
		// then sets UpgradeCompleted=False.
		message := finalCheckMessage(violations)
		setNodesUpgradedCondition(toUpdate, corev1.ConditionFalse, finalCheckFailedReason, message)
		harvesterv1.UpgradeCompleted.Reason(toUpdate, finalCheckFailedReason)
		harvesterv1.UpgradeCompleted.Message(toUpdate, message)
	}
	return nil
}

func (u *nodeUpgrader) drainFailed(upgrade *harvesterv1.Upgrade, nodeName string, drainErr error) error {
	toUpdate := upgrade.DeepCopy()
	setNodeUpgradeStatus(toUpdate, nodeName, nodeStatePreDrained, "DrainFailed", drainErr.Error())
	if !reflect.DeepEqual(upgrade, toUpdate) {
		if _, err := u.upgradeClient.Update(toUpdate); err != nil {
			return err
		}
	}
	return fmt.Errorf("failed to drain node %s: %w", nodeName, drainErr)
}

// checkOtherJobsSucceeded holds a node's next Job until every other Job of the upgrade, such as
// the previous node's restore-VM Job, has succeeded.
func (u *nodeUpgrader) checkOtherJobsSucceeded(upgrade *harvesterv1.Upgrade, nodeName string) error {
	jobs, err := u.jobCache.List(upgrade.Namespace, labels.Set{harvesterUpgradeLabel: upgrade.Name}.AsSelector())
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if job.Labels[harvesterNodeLabel] == nodeName {
			continue
		}
		if job.Status.Succeeded == 0 {
			return fmt.Errorf("there are pending jobs: (%s/%s)", job.Namespace, job.Name)
		}
	}
	return nil
}

func (u *nodeUpgrader) ensureJob(upgrade *harvesterv1.Upgrade, repoInfo *repoinfo.RepoInfo, nodeName, jobType string) error {
	_, err := u.jobClient.Create(applyNodeJob(upgrade, repoInfo, nodeName, jobType))
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to create %s job for node %s: %w", jobType, nodeName, err)
	}
	logrus.Infof("Created %s job for node %s", jobType, nodeName)
	return nil
}

// getOrCreateJob returns the node's Job of the given type. It creates the Job when it is
// missing and returns nil, which callers treat as a Job that has not finished.
func (u *nodeUpgrader) getOrCreateJob(upgrade *harvesterv1.Upgrade, repoInfo *repoinfo.RepoInfo, nodeName, jobType string) (*batchv1.Job, error) {
	job, err := u.jobCache.Get(upgrade.Namespace, nodeJobName(upgrade, jobType, nodeName))
	if apierrors.IsNotFound(err) {
		return nil, u.ensureJob(upgrade, repoInfo, nodeName, jobType)
	}
	return job, err
}

// jobFinished reports whether the Job completed, or the condition with which it failed.
func jobFinished(job *batchv1.Job) (bool, *batchv1.JobCondition) {
	if job == nil {
		return false, nil
	}
	for i, condition := range job.Status.Conditions {
		if condition.Status != corev1.ConditionTrue {
			continue
		}
		switch condition.Type {
		case batchv1.JobFailed:
			return false, &job.Status.Conditions[i]
		case batchv1.JobComplete:
			return true, nil
		}
	}
	return false, nil
}

// updateNode applies mutate to the latest Node and saves it when that changed anything.
func (u *nodeUpgrader) updateNode(nodeName string, mutate func(*corev1.Node)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := u.nodeClient.Get(nodeName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		toUpdate := current.DeepCopy()
		mutate(toUpdate)
		if reflect.DeepEqual(current, toUpdate) {
			return nil
		}
		_, err = u.nodeClient.Update(toUpdate)
		return err
	})
}

func nodeJobName(upgrade *harvesterv1.Upgrade, jobType, nodeName string) string {
	return name.SafeConcatName(upgrade.Name, jobType, nodeName)
}
