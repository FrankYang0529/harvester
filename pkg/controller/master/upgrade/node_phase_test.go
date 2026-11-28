package upgrade

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/controller/master/upgrade/repoinfo"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

const (
	phaseOldOS = "Harvester v1.10.0"
	phaseNewOS = "Harvester v1.11.0"
)

// phaseWorld holds the objects the node phase reads and writes. Every sync runs a new
// nodeUpgrader, as a restarted controller would.
type phaseWorld struct {
	t         *testing.T
	clientset *fake.Clientset
	drained   []string
	restored  []string
	drainErr  error
	// checked lists the node states that each final check saw.
	checked    []map[string]string
	violations []string
	checkErr   error
}

func newPhaseWorld(t *testing.T, upgrade *harvesterv1.Upgrade, nodes ...*corev1.Node) *phaseWorld {
	t.Helper()
	objs := []runtime.Object{upgrade}
	for _, node := range nodes {
		objs = append(objs, node)
	}
	return &phaseWorld{t: t, clientset: fake.NewSimpleClientset(objs...)}
}

func (w *phaseWorld) upgrader() *nodeUpgrader {
	return &nodeUpgrader{
		ctx:           context.Background(),
		upgradeClient: fakeclients.UpgradeClient(w.clientset.HarvesterhciV1beta1().Upgrades),
		nodeClient:    fakeclients.NodeClient(w.clientset.CoreV1().Nodes),
		nodeCache:     fakeclients.NodeCache(w.clientset.CoreV1().Nodes),
		jobClient:     fakeclients.JobClient(w.clientset.BatchV1().Jobs),
		jobCache:      fakeclients.JobCache(w.clientset.BatchV1().Jobs),
		drainNode: func(_ context.Context, node *corev1.Node) error {
			if w.drainErr != nil {
				return w.drainErr
			}
			w.drained = append(w.drained, node.Name)
			return nil
		},
		sendRestoreVMJob: func(_ *harvesterv1.Upgrade, node *corev1.Node, _ *repoinfo.RepoInfo) error {
			w.restored = append(w.restored, node.Name)
			return nil
		},
		finalCheck: func(upgrade *harvesterv1.Upgrade) ([]string, error) {
			states := map[string]string{}
			for name, status := range upgrade.Status.NodeStatuses {
				states[name] = status.State
			}
			w.checked = append(w.checked, states)
			return w.violations, w.checkErr
		},
	}
}

// sync runs one reconcile of the node phase and returns its error.
func (w *phaseWorld) sync() error {
	w.t.Helper()
	_, err := w.upgrader().sync(w.upgrade())
	return err
}

func (w *phaseWorld) mustSync() {
	w.t.Helper()
	require.NoError(w.t, w.sync())
}

func (w *phaseWorld) upgrade() *harvesterv1.Upgrade {
	w.t.Helper()
	upgrade, err := w.clientset.HarvesterhciV1beta1().Upgrades(harvesterSystemNamespace).Get(context.Background(), testUpgradeName, metav1.GetOptions{})
	require.NoError(w.t, err)
	return upgrade
}

func (w *phaseWorld) setUpgrade(mutate func(*harvesterv1.Upgrade)) {
	w.t.Helper()
	upgrade := w.upgrade()
	mutate(upgrade)
	_, err := w.clientset.HarvesterhciV1beta1().Upgrades(harvesterSystemNamespace).Update(context.Background(), upgrade, metav1.UpdateOptions{})
	require.NoError(w.t, err)
}

func (w *phaseWorld) state(nodeName string) string {
	w.t.Helper()
	return w.upgrade().Status.NodeStatuses[nodeName].State
}

func (w *phaseWorld) states() map[string]string {
	w.t.Helper()
	states := map[string]string{}
	for name, status := range w.upgrade().Status.NodeStatuses {
		states[name] = status.State
	}
	return states
}

func (w *phaseWorld) node(name string) *corev1.Node {
	w.t.Helper()
	node, err := w.clientset.CoreV1().Nodes().Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(w.t, err)
	return node
}

func (w *phaseWorld) setNode(name string, mutate func(*corev1.Node)) {
	w.t.Helper()
	node := w.node(name)
	mutate(node)
	_, err := w.clientset.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{})
	require.NoError(w.t, err)
}

func (w *phaseWorld) reboot(name, osImage string) {
	w.setNode(name, func(n *corev1.Node) { n.Status.NodeInfo.OSImage = osImage })
}

func (w *phaseWorld) job(jobType, nodeName string) *batchv1.Job {
	w.t.Helper()
	job, err := w.clientset.BatchV1().Jobs(harvesterSystemNamespace).Get(context.Background(), nodeJobName(w.upgrade(), jobType, nodeName), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(w.t, err)
	return job
}

func (w *phaseWorld) jobNames() []string {
	w.t.Helper()
	jobs, err := w.clientset.BatchV1().Jobs(harvesterSystemNamespace).List(context.Background(), metav1.ListOptions{})
	require.NoError(w.t, err)
	names := []string{}
	for _, job := range jobs.Items {
		names = append(names, job.Name)
	}
	return names
}

func (w *phaseWorld) finishJob(jobType, nodeName string, condition batchv1.JobCondition) {
	w.t.Helper()
	job := w.job(jobType, nodeName)
	require.NotNil(w.t, job, "%s job of %s", jobType, nodeName)
	condition.Status = corev1.ConditionTrue
	job.Status.Conditions = append(job.Status.Conditions, condition)
	if condition.Type == batchv1.JobComplete {
		job.Status.Succeeded = 1
	} else {
		job.Status.Failed = 1
	}
	_, err := w.clientset.BatchV1().Jobs(harvesterSystemNamespace).Update(context.Background(), job, metav1.UpdateOptions{})
	require.NoError(w.t, err)
}

func (w *phaseWorld) completeJob(jobType, nodeName string) {
	w.finishJob(jobType, nodeName, batchv1.JobCondition{Type: batchv1.JobComplete})
}

// busyNodes lists the nodes that are neither waiting nor done.
func (w *phaseWorld) busyNodes() []string {
	w.t.Helper()
	busy := []string{}
	for name, state := range w.states() {
		if state != nodeStateImagesPreloaded && state != StateSucceeded {
			busy = append(busy, name)
		}
	}
	return busy
}

func newPhaseUpgrade(t *testing.T, singleNode string, nodeNames ...string) *harvesterv1.Upgrade {
	t.Helper()
	info := &repoinfo.RepoInfo{Release: repoinfo.HarvesterRelease{Harvester: "v1.11.0", OS: phaseNewOS, Kubernetes: "v1.36.6+rke2r1"}}
	repoInfo, err := info.Marshall()
	require.NoError(t, err)

	upgrade := newTestUpgradeBuilder().
		WithLabel(upgradeStateLabel, StateUpgradingNodes).
		ChartUpgradeStatus(corev1.ConditionTrue, "", "").
		NodesUpgradedCondition(corev1.ConditionUnknown, "", "").
		Build()
	upgrade.Annotations = map[string]string{}
	upgrade.Status.RepoInfo = repoInfo
	upgrade.Status.SingleNode = singleNode
	for _, name := range nodeNames {
		setNodeUpgradeStatus(upgrade, name, nodeStateImagesPreloaded, "", "")
	}
	return upgrade
}

func serverNode(name string) *corev1.Node {
	return osNode(newNodeBuilder(name).Managed().ControlPlane().WithLabel(util.KubeEtcdNodeLabelKey, "true").Build())
}

func witnessNode(name string) *corev1.Node {
	return osNode(newNodeBuilder(name).Managed().WithLabel(util.KubeEtcdNodeLabelKey, "true").WithLabel(util.HarvesterWitnessNodeLabelKey, "true").Build())
}

func workerNode(name string) *corev1.Node {
	return osNode(newNodeBuilder(name).Managed().Build())
}

func osNode(node *corev1.Node) *corev1.Node {
	node.Status.NodeInfo.OSImage = phaseOldOS
	return node
}

// upgradeNode drives the current node from Images preloaded to Succeeded, with an OS reboot,
// and checks each step's side effects.
func (w *phaseWorld) upgradeNode(t *testing.T, name string) {
	t.Helper()
	drains := len(w.drained)

	w.mustSync()
	assert.Equal(t, nodeStatePreDraining, w.state(name))
	assert.True(t, w.node(name).Spec.Unschedulable, "%s is cordoned before its pre-drain Job", name)
	require.NotNil(t, w.job(upgradeJobTypePreDrain, name))
	assert.Nil(t, w.job(upgradeJobTypePostDrain, name))
	assert.Equal(t, []string{name}, w.busyNodes())

	w.mustSync()
	assert.Equal(t, nodeStatePreDraining, w.state(name), "waits for the pre-drain Job")

	w.completeJob(upgradeJobTypePreDrain, name)
	w.mustSync()
	assert.Equal(t, nodeStatePreDrained, w.state(name))
	assert.Len(t, w.drained, drains, "not drained before Pre-drained is persisted")

	w.mustSync()
	assert.Equal(t, nodeStatePostDraining, w.state(name))
	assert.Equal(t, name, w.drained[len(w.drained)-1])
	assert.Len(t, w.drained, drains+1)
	require.NotNil(t, w.job(upgradeJobTypePostDrain, name), "the post-drain Job starts after the drain")

	w.mustSync()
	assert.Equal(t, nodeStatePostDraining, w.state(name), "waits for the post-drain Job")
	assert.Len(t, w.drained, drains+1, "a drained node is not drained again")

	w.completeJob(upgradeJobTypePostDrain, name)
	w.mustSync()
	assert.Equal(t, nodeStateWaitingReboot, w.state(name))
	assert.Equal(t, phaseNewOS, w.node(name).Annotations[harvesterNodePendingOSImage])
	assert.True(t, w.node(name).Spec.Unschedulable)

	w.mustSync()
	assert.Equal(t, nodeStateWaitingReboot, w.state(name), "waits for the reboot")

	w.reboot(name, phaseNewOS)
	w.mustSync()
	assert.Equal(t, StateSucceeded, w.state(name))
	assert.False(t, w.node(name).Spec.Unschedulable, "%s is uncordoned when it succeeds", name)
	assert.NotContains(t, w.node(name).Annotations, harvesterNodePendingOSImage)
	assert.Equal(t, name, w.restored[len(w.restored)-1])
	assert.Len(t, w.drained, drains+1)
}

func TestNodePhaseMultiNodeOrder(t *testing.T) {
	// Names sort the worker first, so the order proves that servers go first.
	names := []string{"a-worker", "node-2", "node-1", "witness"}
	w := newPhaseWorld(t, newPhaseUpgrade(t, "", names...),
		workerNode("a-worker"), serverNode("node-2"), serverNode("node-1"), witnessNode("witness"))

	order := []string{"node-1", "node-2", "witness", "a-worker"}
	for i, name := range order {
		w.upgradeNode(t, name)
		for _, waiting := range order[i+1:] {
			assert.Equal(t, nodeStateImagesPreloaded, w.state(waiting), "%s waits while %s upgrades", waiting, name)
			assert.Nil(t, w.job(upgradeJobTypePreDrain, waiting))
		}
	}
	assert.Equal(t, order, w.drained)
	assert.Equal(t, order, w.restored)

	upgrade := w.upgrade()
	assert.True(t, harvesterv1.NodesUpgraded.IsTrue(upgrade))

	jobs := len(w.jobNames())
	w.mustSync()
	assert.Len(t, w.jobNames(), jobs, "a finished node phase creates nothing")
	assert.Equal(t, order, w.drained)
}

func TestNodePhaseSingleNode(t *testing.T) {
	w := newPhaseWorld(t, newPhaseUpgrade(t, "node-1", "node-1"), serverNode("node-1"))

	w.mustSync()
	assert.Equal(t, nodeStatePostDraining, w.state("node-1"))
	require.NotNil(t, w.job(upgradeJobTypeSingleNodeUpgrade, "node-1"))
	assert.Nil(t, w.job(upgradeJobTypePreDrain, "node-1"))
	assert.False(t, w.node("node-1").Spec.Unschedulable, "a single node is not cordoned")

	w.mustSync()
	assert.Equal(t, nodeStatePostDraining, w.state("node-1"))

	w.completeJob(upgradeJobTypeSingleNodeUpgrade, "node-1")
	w.mustSync()
	assert.Equal(t, nodeStateWaitingReboot, w.state("node-1"))

	w.reboot("node-1", phaseNewOS)
	w.mustSync()
	assert.Equal(t, StateSucceeded, w.state("node-1"))
	assert.True(t, harvesterv1.NodesUpgraded.IsTrue(w.upgrade()))
	assert.Empty(t, w.drained, "a single node is not drained")
	assert.Equal(t, []string{"node-1"}, w.restored)
	assert.ElementsMatch(t, []string{nodeJobName(w.upgrade(), upgradeJobTypeSingleNodeUpgrade, "node-1")}, w.jobNames())
}

func TestNodePhaseSameOSSucceedsWithoutReboot(t *testing.T) {
	w := newPhaseWorld(t, newPhaseUpgrade(t, "", "node-1", "node-2"), serverNode("node-1"), serverNode("node-2"))
	w.reboot("node-1", phaseNewOS)

	w.mustSync()
	w.completeJob(upgradeJobTypePreDrain, "node-1")
	w.mustSync()
	w.mustSync()
	w.completeJob(upgradeJobTypePostDrain, "node-1")
	w.mustSync()

	assert.Equal(t, StateSucceeded, w.state("node-1"))
	assert.False(t, w.node("node-1").Spec.Unschedulable)
	assert.NotContains(t, w.node("node-1").Annotations, harvesterNodePendingOSImage)
	assert.Equal(t, []string{"node-1"}, w.restored)
}

func TestNodePhasePauseAndResume(t *testing.T) {
	upgrade := newPhaseUpgrade(t, "", "node-1", "node-2")
	upgrade.Annotations[util.AnnotationNodeUpgradePauseMap] = `{"node-1":"pause"}`
	w := newPhaseWorld(t, upgrade, serverNode("node-1"), serverNode("node-2"))

	w.mustSync()
	assert.Equal(t, nodeStateUpgradePaused, w.state("node-1"))
	assert.Equal(t, "AdministrativelyPaused", w.upgrade().Status.NodeStatuses["node-1"].Reason)
	for i := 0; i < 3; i++ {
		w.mustSync()
	}
	assert.Equal(t, nodeStateUpgradePaused, w.state("node-1"))
	assert.Equal(t, nodeStateImagesPreloaded, w.state("node-2"), "a paused node holds the nodes after it")
	assert.Empty(t, w.jobNames())
	assert.False(t, w.node("node-1").Spec.Unschedulable, "a paused node is not cordoned")

	w.setUpgrade(func(u *harvesterv1.Upgrade) {
		u.Annotations[util.AnnotationNodeUpgradePauseMap] = `{"node-1":"unpause"}`
	})
	w.mustSync()
	assert.Equal(t, nodeStateImagesPreloaded, w.state("node-1"))
	assert.Empty(t, w.upgrade().Status.NodeStatuses["node-1"].Reason)

	w.upgradeNode(t, "node-1")
	w.upgradeNode(t, "node-2")
	assert.True(t, harvesterv1.NodesUpgraded.IsTrue(w.upgrade()))
}

func TestNodePhasePauseSingleNode(t *testing.T) {
	upgrade := newPhaseUpgrade(t, "node-1", "node-1")
	upgrade.Annotations[util.AnnotationNodeUpgradePauseMap] = `{"node-1":"pause"}`
	w := newPhaseWorld(t, upgrade, serverNode("node-1"))

	w.mustSync()
	w.mustSync()
	assert.Equal(t, nodeStateUpgradePaused, w.state("node-1"))
	assert.Empty(t, w.jobNames())

	w.setUpgrade(func(u *harvesterv1.Upgrade) {
		u.Annotations[util.AnnotationNodeUpgradePauseMap] = `{"node-1":"unpause"}`
	})
	w.mustSync()
	w.mustSync()
	assert.Equal(t, nodeStatePostDraining, w.state("node-1"))
	assert.NotNil(t, w.job(upgradeJobTypeSingleNodeUpgrade, "node-1"))
}

func TestNodePhaseFailedJob(t *testing.T) {
	for _, jobType := range []string{upgradeJobTypePreDrain, upgradeJobTypePostDrain} {
		t.Run(jobType, func(t *testing.T) {
			w := newPhaseWorld(t, newPhaseUpgrade(t, "", "node-1", "node-2"), serverNode("node-1"), serverNode("node-2"))
			w.mustSync()
			if jobType == upgradeJobTypePostDrain {
				w.completeJob(upgradeJobTypePreDrain, "node-1")
				w.mustSync()
				w.mustSync()
			}

			w.finishJob(jobType, "node-1", batchv1.JobCondition{Type: batchv1.JobFailed, Reason: "BackoffLimitExceeded", Message: "Job has reached the specified backoff limit"})
			w.mustSync()

			upgrade := w.upgrade()
			assert.Equal(t, harvesterv1.NodeUpgradeStatus{State: StateFailed, Reason: "BackoffLimitExceeded", Message: "Job has reached the specified backoff limit"}, upgrade.Status.NodeStatuses["node-1"])
			assert.True(t, harvesterv1.NodesUpgraded.IsFalse(upgrade))
			assert.True(t, harvesterv1.UpgradeCompleted.IsFalse(upgrade))
			assert.Equal(t, StateFailed, upgrade.Labels[upgradeStateLabel])

			jobs := w.jobNames()
			w.mustSync()
			assert.Equal(t, jobs, w.jobNames(), "a failed node stops the node phase")
			assert.Equal(t, nodeStateImagesPreloaded, w.state("node-2"))
		})
	}
}

func TestNodePhaseDrainFailure(t *testing.T) {
	w := newPhaseWorld(t, newPhaseUpgrade(t, "", "node-1"), serverNode("node-1"))
	w.mustSync()
	w.completeJob(upgradeJobTypePreDrain, "node-1")
	w.mustSync()

	w.drainErr = errors.New("cannot evict pod as it would violate the pod's disruption budget")
	require.Error(t, w.sync())
	status := w.upgrade().Status.NodeStatuses["node-1"]
	assert.Equal(t, harvesterv1.NodeUpgradeStatus{State: nodeStatePreDrained, Reason: "DrainFailed", Message: w.drainErr.Error()}, status)
	assert.Nil(t, w.job(upgradeJobTypePostDrain, "node-1"), "the post-drain Job waits for the drain")

	w.drainErr = nil
	w.mustSync()
	assert.Equal(t, harvesterv1.NodeUpgradeStatus{State: nodeStatePostDraining}, w.upgrade().Status.NodeStatuses["node-1"])
	assert.NotNil(t, w.job(upgradeJobTypePostDrain, "node-1"))
}

func TestNodePhaseWaitsForPreviousRestoreVMJob(t *testing.T) {
	upgrade := newPhaseUpgrade(t, "", "node-1", "node-2")
	setNodeUpgradeStatus(upgrade, "node-1", StateSucceeded, "", "")
	w := newPhaseWorld(t, upgrade, serverNode("node-1"), serverNode("node-2"))
	restore := applyRestoreVMJob(upgrade, &repoinfo.RepoInfo{}, "node-1")
	_, err := w.clientset.BatchV1().Jobs(harvesterSystemNamespace).Create(context.Background(), restore, metav1.CreateOptions{})
	require.NoError(t, err)

	require.Error(t, w.sync())
	assert.Equal(t, nodeStateImagesPreloaded, w.state("node-2"))
	assert.Nil(t, w.job(upgradeJobTypePreDrain, "node-2"))

	restore.Status.Succeeded = 1
	_, err = w.clientset.BatchV1().Jobs(harvesterSystemNamespace).Update(context.Background(), restore, metav1.UpdateOptions{})
	require.NoError(t, err)
	w.mustSync()
	assert.Equal(t, nodeStatePreDraining, w.state("node-2"))
}

// TestNodePhaseRestartInEachState starts a new controller in every state, including right after
// a side effect whose state change was lost, and checks that no finished step runs again.
func TestNodePhaseRestartInEachState(t *testing.T) {
	newWorld := func(t *testing.T, state string) *phaseWorld {
		upgrade := newPhaseUpgrade(t, "", "node-1", "node-2")
		setNodeUpgradeStatus(upgrade, "node-1", state, "", "")
		return newPhaseWorld(t, upgrade, serverNode("node-1"), serverNode("node-2"))
	}
	createJob := func(t *testing.T, w *phaseWorld, jobType string, complete bool) *batchv1.Job {
		job := applyNodeJob(w.upgrade(), &repoinfo.RepoInfo{}, "node-1", jobType)
		if complete {
			job.Status.Succeeded = 1
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		}
		created, err := w.clientset.BatchV1().Jobs(harvesterSystemNamespace).Create(context.Background(), job, metav1.CreateOptions{})
		require.NoError(t, err)
		return created
	}

	t.Run("pre-drain Job created, Pre-draining lost", func(t *testing.T) {
		w := newWorld(t, nodeStateImagesPreloaded)
		running := createJob(t, w, upgradeJobTypePreDrain, false)
		w.mustSync()
		assert.Equal(t, nodeStatePreDraining, w.state("node-1"))
		assert.Equal(t, running, w.job(upgradeJobTypePreDrain, "node-1"), "the running Job is kept, not recreated")
	})

	t.Run("Pre-draining", func(t *testing.T) {
		w := newWorld(t, nodeStatePreDraining)
		running := createJob(t, w, upgradeJobTypePreDrain, false)
		for i := 0; i < 3; i++ {
			w.mustSync()
		}
		assert.Equal(t, nodeStatePreDraining, w.state("node-1"))
		assert.Equal(t, running, w.job(upgradeJobTypePreDrain, "node-1"))
		assert.Empty(t, w.drained)
	})

	t.Run("Pre-drained", func(t *testing.T) {
		w := newWorld(t, nodeStatePreDrained)
		createJob(t, w, upgradeJobTypePreDrain, true)
		w.mustSync()
		assert.Equal(t, []string{"node-1"}, w.drained)
		assert.Equal(t, nodeStatePostDraining, w.state("node-1"))
	})

	t.Run("post-drain Job created, Post-draining lost", func(t *testing.T) {
		w := newWorld(t, nodeStatePreDrained)
		createJob(t, w, upgradeJobTypePreDrain, true)
		running := createJob(t, w, upgradeJobTypePostDrain, false)
		w.mustSync()
		assert.Equal(t, nodeStatePostDraining, w.state("node-1"))
		assert.Empty(t, w.drained, "draining again would evict the running post-drain Job")
		assert.Equal(t, running, w.job(upgradeJobTypePostDrain, "node-1"))
	})

	t.Run("Post-draining", func(t *testing.T) {
		w := newWorld(t, nodeStatePostDraining)
		createJob(t, w, upgradeJobTypePreDrain, true)
		running := createJob(t, w, upgradeJobTypePostDrain, false)
		for i := 0; i < 3; i++ {
			w.mustSync()
		}
		assert.Equal(t, nodeStatePostDraining, w.state("node-1"))
		assert.Equal(t, running, w.job(upgradeJobTypePostDrain, "node-1"))
		assert.Empty(t, w.drained)
	})

	t.Run("node annotated, Waiting Reboot lost", func(t *testing.T) {
		w := newWorld(t, nodeStatePostDraining)
		createJob(t, w, upgradeJobTypePreDrain, true)
		createJob(t, w, upgradeJobTypePostDrain, true)
		w.setNode("node-1", func(n *corev1.Node) {
			n.Spec.Unschedulable = true
			n.Annotations = map[string]string{harvesterNodePendingOSImage: phaseNewOS}
		})
		w.mustSync()
		assert.Equal(t, nodeStateWaitingReboot, w.state("node-1"))
		assert.Empty(t, w.drained)
	})

	t.Run("Waiting Reboot", func(t *testing.T) {
		w := newWorld(t, nodeStateWaitingReboot)
		w.setNode("node-1", func(n *corev1.Node) {
			n.Spec.Unschedulable = true
			n.Annotations = map[string]string{harvesterNodePendingOSImage: phaseNewOS}
		})
		for i := 0; i < 3; i++ {
			w.mustSync()
		}
		assert.Equal(t, nodeStateWaitingReboot, w.state("node-1"))
		assert.Empty(t, w.jobNames(), "no Job runs again while the node reboots")
		assert.Empty(t, w.restored)
	})

	t.Run("node uncordoned, Succeeded lost", func(t *testing.T) {
		w := newWorld(t, nodeStateWaitingReboot)
		w.reboot("node-1", phaseNewOS)
		w.mustSync()
		assert.Equal(t, StateSucceeded, w.state("node-1"))
		assert.Empty(t, w.jobNames())
		assert.Empty(t, w.drained)
	})

	t.Run("Succeeded", func(t *testing.T) {
		w := newWorld(t, StateSucceeded)
		w.mustSync()
		assert.Equal(t, StateSucceeded, w.state("node-1"))
		assert.Equal(t, nodeStatePreDraining, w.state("node-2"), "the next node starts")
		assert.Nil(t, w.job(upgradeJobTypePreDrain, "node-1"))
		assert.Empty(t, w.restored)
	})
}

type upgradeEnqueuer struct {
	ctlharvesterv1.UpgradeController
}

func (upgradeEnqueuer) EnqueueAfter(string, string, time.Duration) {}

// TestNodePhaseTakeoverFromOldController starts from the Upgrade as the old controller leaves it when the
// apply-manifests Job replaces it: every node preloaded and the old manifests Job still running.
func TestNodePhaseTakeoverFromOldController(t *testing.T) {
	info := &repoinfo.RepoInfo{Release: repoinfo.HarvesterRelease{Harvester: "v1.11.0", OS: phaseNewOS}}
	repoInfo, err := info.Marshall()
	require.NoError(t, err)

	upgrade := newTestUpgradeBuilder().
		InitStatus().
		WithLabel(upgradeStateLabel, StateUpgradingSystemServices).
		LogReadyCondition(corev1.ConditionFalse, "Disabled", "Upgrade observability is administratively disabled").
		ImageReadyCondition(corev1.ConditionTrue, "", "").
		RepoProvisionedCondition(corev1.ConditionTrue, "", "").
		NodesPreparedCondition(corev1.ConditionTrue, "", "").
		ChartUpgradeStatus(corev1.ConditionUnknown, "", "").
		Build()
	upgrade.Status.RepoInfo = repoInfo
	for _, name := range []string{"node-1", "node-2", "node-3", "worker"} {
		setNodeUpgradeStatus(upgrade, name, nodeStateImagesPreloaded, "", "")
	}
	manifests := applyManifestsJob(upgrade, info)
	manifests.Status.Active = 1

	w := newPhaseWorld(t, upgrade, serverNode("node-1"), serverNode("node-2"), serverNode("node-3"), workerNode("worker"))
	for _, obj := range []runtime.Object{newLonghornSetting(replicaReplenishmentWaitIntervalSetting, "600")} {
		require.NoError(t, w.clientset.Tracker().Add(obj))
	}
	_, err = w.clientset.BatchV1().Jobs(harvesterSystemNamespace).Create(context.Background(), manifests, metav1.CreateOptions{})
	require.NoError(t, err)

	cs := w.clientset
	jobs := &jobHandler{
		namespace:      harvesterSystemNamespace,
		upgradeClient:  fakeclients.UpgradeClient(cs.HarvesterhciV1beta1().Upgrades),
		upgradeCache:   fakeclients.UpgradeCache(cs.HarvesterhciV1beta1().Upgrades),
		enqueueUpgrade: func(string, string) {},
	}
	upgrades := &upgradeHandler{
		ctx:               context.Background(),
		namespace:         harvesterSystemNamespace,
		nodeCache:         fakeclients.NodeCache(cs.CoreV1().Nodes),
		upgradeClient:     fakeclients.UpgradeClient(cs.HarvesterhciV1beta1().Upgrades),
		upgradeCache:      fakeclients.UpgradeCache(cs.HarvesterhciV1beta1().Upgrades),
		upgradeController: upgradeEnqueuer{},
		planClient:        fakeclients.PlanClient(cs.UpgradeV1().Plans),
		planCache:         fakeclients.PlanCache(cs.UpgradeV1().Plans),
		addonCache:        fakeclients.AddonCache(cs.HarvesterhciV1beta1().Addons),
		lhSettingClient:   fakeclients.LonghornSettingClient(cs.LonghornV1beta2().Settings),
		lhSettingCache:    fakeclients.LonghornSettingCache(cs.LonghornV1beta2().Settings),
		nodeUpgrader:      w.upgrader(),
		restartLease:      freeRestartLease(cs),
	}
	reconcileUpgrade := func() {
		t.Helper()
		_, err := upgrades.OnChanged(testUpgradeName, w.upgrade())
		require.NoError(t, err)
	}
	reconcileManifests := func() {
		t.Helper()
		job, err := cs.BatchV1().Jobs(harvesterSystemNamespace).Get(context.Background(), manifests.Name, metav1.GetOptions{})
		require.NoError(t, err)
		_, err = jobs.OnChanged(job.Name, job)
		require.NoError(t, err)
	}

	// The new controller recognizes the old release's running manifests Job and waits for it.
	reconcileManifests()
	reconcileUpgrade()
	assert.True(t, harvesterv1.SystemServicesUpgraded.IsUnknown(w.upgrade()))
	assert.Equal(t, []string{manifests.Name}, w.jobNames(), "nothing starts while the manifests Job runs")

	running, err := cs.BatchV1().Jobs(harvesterSystemNamespace).Get(context.Background(), manifests.Name, metav1.GetOptions{})
	require.NoError(t, err)
	running.Status.Active = 0
	running.Status.Succeeded = 1
	running.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	_, err = cs.BatchV1().Jobs(harvesterSystemNamespace).Update(context.Background(), running, metav1.UpdateOptions{})
	require.NoError(t, err)
	reconcileManifests()
	assert.True(t, harvesterv1.SystemServicesUpgraded.IsTrue(w.upgrade()))

	// The skip-manifests Plan runs first; the plan handler marks it completed.
	reconcileUpgrade()
	assert.Equal(t, StateUpgradingSystemServices, w.upgrade().Labels[upgradeStateLabel])
	_, err = cs.UpgradeV1().Plans(sucNamespace).Get(context.Background(), testUpgradeName+"-skip-manifests-apply", metav1.GetOptions{})
	require.NoError(t, err)
	w.setUpgrade(func(u *harvesterv1.Upgrade) {
		u.Annotations[skipManifestsApplyPlanCompletedAnnotation] = strconv.FormatBool(true)
	})

	reconcileUpgrade()
	taken := w.upgrade()
	assert.Equal(t, StateUpgradingNodes, taken.Labels[upgradeStateLabel])
	assert.True(t, harvesterv1.NodesUpgraded.IsUnknown(taken))
	assert.Equal(t, "1800", mustLonghornSetting(t, w, replicaReplenishmentWaitIntervalSetting))
	for name, status := range taken.Status.NodeStatuses {
		assert.Equal(t, nodeStateImagesPreloaded, status.State, name)
	}

	// The node phase starts from the old controller's statuses with the first server.
	reconcileUpgrade()
	assert.Equal(t, nodeStatePreDraining, w.state("node-1"))
	assert.NotNil(t, w.job(upgradeJobTypePreDrain, "node-1"))
	assert.Equal(t, []string{"node-1"}, w.busyNodes())

	// The manifests Job is not created again, and its completion does not move anything back.
	reconcileManifests()
	assert.True(t, harvesterv1.SystemServicesUpgraded.IsTrue(w.upgrade()))
	assert.Equal(t, nodeStatePreDraining, w.state("node-1"))
	assert.Len(t, w.jobNames(), 2)
}

// TestNodePhaseTakeoverAfterOldControllerStartedNodes covers the race where the old controller already moved the
// Upgrade into UpgradingNodes before the new controller replaced it. The old CAPR path never acts, so
// every node is still preloaded, and the new controller starts the first server.
func TestNodePhaseTakeoverAfterOldControllerStartedNodes(t *testing.T) {
	w := newPhaseWorld(t, newPhaseUpgrade(t, "", "node-1", "node-2", "node-3"), serverNode("node-1"), serverNode("node-2"), serverNode("node-3"))
	w.mustSync()
	assert.Equal(t, map[string]string{
		"node-1": nodeStatePreDraining,
		"node-2": nodeStateImagesPreloaded,
		"node-3": nodeStateImagesPreloaded,
	}, w.states())
}

func TestNodePhaseFinalCheckRunsOnceAfterTheLastNode(t *testing.T) {
	w := newPhaseWorld(t, newPhaseUpgrade(t, "", "node-1", "node-2", "node-3"),
		serverNode("node-1"), serverNode("node-2"), serverNode("node-3"))

	w.upgradeNode(t, "node-1")
	w.upgradeNode(t, "node-2")
	assert.Empty(t, w.checked, "no final check before the last node")

	w.upgradeNode(t, "node-3")
	assert.Equal(t, []map[string]string{{
		"node-1": StateSucceeded,
		"node-2": StateSucceeded,
		"node-3": nodeStateWaitingReboot,
	}}, w.checked)

	upgrade := w.upgrade()
	assert.True(t, harvesterv1.NodesUpgraded.IsTrue(upgrade))
	assert.True(t, harvesterv1.UpgradeCompleted.IsTrue(upgrade))
	assert.Equal(t, StateSucceeded, upgrade.Labels[upgradeStateLabel])

	w.mustSync()
	assert.Len(t, w.checked, 1, "a finished node phase does not check again")
}

func TestNodePhaseFinalCheckViolationsFailTheUpgrade(t *testing.T) {
	w := newPhaseWorld(t, newPhaseUpgrade(t, "", "node-1", "node-2"), serverNode("node-1"), serverNode("node-2"))
	w.upgradeNode(t, "node-1")

	w.violations = []string{"node node-1 has UID b, it had a before the upgrade", "pod cattle-system/rancher-6b9c is a Rancher pod"}
	w.upgradeNode(t, "node-2")

	want := "the Rancher-free check after the upgrade found 2 problem(s): " +
		"node node-1 has UID b, it had a before the upgrade; pod cattle-system/rancher-6b9c is a Rancher pod"
	upgrade := w.upgrade()
	assert.Equal(t, map[string]string{"node-1": StateSucceeded, "node-2": StateSucceeded}, w.states())
	assert.True(t, harvesterv1.NodesUpgraded.IsFalse(upgrade))
	assert.Equal(t, "RancherFreeCheckFailed", harvesterv1.NodesUpgraded.GetReason(upgrade))
	assert.Equal(t, want, harvesterv1.NodesUpgraded.GetMessage(upgrade))
	assert.True(t, harvesterv1.UpgradeCompleted.IsFalse(upgrade))
	assert.Equal(t, "RancherFreeCheckFailed", harvesterv1.UpgradeCompleted.GetReason(upgrade))
	assert.Equal(t, want, harvesterv1.UpgradeCompleted.GetMessage(upgrade))
	assert.Equal(t, StateFailed, upgrade.Labels[upgradeStateLabel])

	w.mustSync()
	assert.Len(t, w.checked, 1)
	assert.Equal(t, upgrade, w.upgrade(), "a failed upgrade stays failed")
}

func TestNodePhaseFinalCheckErrorRetries(t *testing.T) {
	w := newPhaseWorld(t, newPhaseUpgrade(t, "node-1", "node-1"), serverNode("node-1"))
	w.mustSync()
	w.completeJob(upgradeJobTypeSingleNodeUpgrade, "node-1")
	w.mustSync()
	w.reboot("node-1", phaseNewOS)

	w.checkErr = errors.New("no running etcd pod")
	require.ErrorIs(t, w.sync(), w.checkErr)
	assert.Equal(t, nodeStateWaitingReboot, w.state("node-1"), "the node is not marked while the check cannot run")
	assert.True(t, harvesterv1.NodesUpgraded.IsUnknown(w.upgrade()))

	w.checkErr = nil
	w.mustSync()
	assert.Equal(t, StateSucceeded, w.state("node-1"))
	assert.True(t, harvesterv1.UpgradeCompleted.IsTrue(w.upgrade()))
	assert.Len(t, w.checked, 2)
}

func mustLonghornSetting(t *testing.T, w *phaseWorld, name string) string {
	t.Helper()
	setting, err := w.clientset.LonghornV1beta2().Settings(util.LonghornSystemNamespaceName).Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return setting.Value
}
