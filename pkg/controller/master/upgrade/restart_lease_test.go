package upgrade

import (
	"context"
	"testing"
	"time"

	upgradeapiv1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	coordinationclient "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/utils/ptr"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/controller/master/upgrade/repoinfo"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
	"github.com/harvester/harvester/pkg/util/rke2restart"
)

// newTestRestartLease returns a free RKE2 restart lease whose holders are checked against cs.
func newTestRestartLease(cs *fake.Clientset) (*rke2restart.Lease, coordinationclient.LeaseInterface) {
	leases := k8sfake.NewSimpleClientset().CoordinationV1().Leases(rke2restart.LeaseNamespace)
	return rke2restart.New(leases,
		fakeclients.UpgradeCache(cs.HarvesterhciV1beta1().Upgrades),
		fakeclients.NodeCache(cs.CoreV1().Nodes),
		fakeclients.PlanCache(cs.UpgradeV1().Plans)), leases
}

func freeRestartLease(cs *fake.Clientset) *rke2restart.Lease {
	lease, _ := newTestRestartLease(cs)
	return lease
}

func restartLeaseHolder(t *testing.T, leases coordinationclient.LeaseInterface) string {
	t.Helper()
	lease, err := leases.Get(context.Background(), rke2restart.LeaseName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ""
	}
	require.NoError(t, err)
	return ptr.Deref(lease.Spec.HolderIdentity, "")
}

// holdRestartLease makes holder the lease's holder since an hour, past any grace period.
func holdRestartLease(t *testing.T, leases coordinationclient.LeaseInterface, holder string) {
	t.Helper()
	acquired := metav1.NewMicroTime(time.Now().Add(-time.Hour))
	_, err := leases.Create(context.Background(), &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: rke2restart.LeaseName, Namespace: rke2restart.LeaseNamespace},
		Spec:       coordinationv1.LeaseSpec{HolderIdentity: ptr.To(holder), AcquireTime: &acquired},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
}

type recordingUpgradeEnqueuer struct {
	ctlharvesterv1.UpgradeController
	enqueued []string
}

func (e *recordingUpgradeEnqueuer) EnqueueAfter(_, name string, _ time.Duration) {
	e.enqueued = append(e.enqueued, name)
}

// TestUpgradeHoldsRestartLease: an upgrade waits while a settings Plan rolls out, then holds
// the lease until it ends.
func TestUpgradeHoldsRestartLease(t *testing.T) {
	info := &repoinfo.RepoInfo{Release: repoinfo.HarvesterRelease{Harvester: "v1.11.0", OS: phaseNewOS}}
	repoInfo, err := info.Marshall()
	require.NoError(t, err)
	upgrade := newTestUpgradeBuilder().
		InitStatus().
		LogReadyCondition(corev1.ConditionFalse, "Disabled", "").
		ImageReadyCondition(corev1.ConditionTrue, "", "").
		RepoProvisionedCondition(corev1.ConditionTrue, "", "").
		NodesPreparedCondition(corev1.ConditionTrue, "", "").
		Build()
	upgrade.Status.RepoInfo = repoInfo
	rollingPlan := &upgradeapiv1.Plan{
		ObjectMeta: metav1.ObjectMeta{Name: "sync-rke2-registries", Namespace: util.CattleSystemNamespaceName},
		Spec:       upgradeapiv1.PlanSpec{Version: "v2"},
		Status:     upgradeapiv1.PlanStatus{LatestVersion: "v2", Applying: []string{"node-2"}},
	}
	cs := fake.NewSimpleClientset(upgrade, rollingPlan)
	lease, leases := newTestRestartLease(cs)
	holdRestartLease(t, leases, rke2restart.PlanHolder(rollingPlan.Name))
	enqueuer := &recordingUpgradeEnqueuer{}
	h := &upgradeHandler{
		namespace:         harvesterSystemNamespace,
		upgradeClient:     fakeclients.UpgradeClient(cs.HarvesterhciV1beta1().Upgrades),
		upgradeCache:      fakeclients.UpgradeCache(cs.HarvesterhciV1beta1().Upgrades),
		upgradeController: enqueuer,
		jobClient:         fakeclients.JobClient(cs.BatchV1().Jobs),
		jobCache:          fakeclients.JobCache(cs.BatchV1().Jobs),
		restartLease:      lease,
	}
	reconcile := func() *harvesterv1.Upgrade {
		t.Helper()
		current, err := cs.HarvesterhciV1beta1().Upgrades(harvesterSystemNamespace).Get(context.Background(), upgrade.Name, metav1.GetOptions{})
		require.NoError(t, err)
		_, err = h.OnChanged(current.Name, current)
		require.NoError(t, err)
		current, err = cs.HarvesterhciV1beta1().Upgrades(harvesterSystemNamespace).Get(context.Background(), upgrade.Name, metav1.GetOptions{})
		require.NoError(t, err)
		return current
	}
	manifestsJobs := func() int {
		t.Helper()
		jobs, err := cs.BatchV1().Jobs(harvesterSystemNamespace).List(context.Background(), metav1.ListOptions{})
		require.NoError(t, err)
		return len(jobs.Items)
	}

	current := reconcile()
	assert.Equal(t, "", harvesterv1.SystemServicesUpgraded.GetStatus(current), "the upgrade must wait for the Plan")
	assert.Zero(t, manifestsJobs())
	assert.Equal(t, "plan/sync-rke2-registries", restartLeaseHolder(t, leases))
	assert.Equal(t, []string{upgrade.Name}, enqueuer.enqueued)

	// The Plan is done on every node but its controller has not released the lease yet.
	rollingPlan.Status.Applying = nil
	upgradeapiv1.PlanComplete.True(rollingPlan)
	_, err = cs.UpgradeV1().Plans(util.CattleSystemNamespaceName).Update(context.Background(), rollingPlan, metav1.UpdateOptions{})
	require.NoError(t, err)

	current = reconcile()
	assert.Equal(t, "upgrade/"+upgrade.Name, restartLeaseHolder(t, leases))
	assert.True(t, harvesterv1.SystemServicesUpgraded.IsUnknown(current))
	assert.Equal(t, 1, manifestsJobs())

	// The upgrade keeps the lease while it runs.
	reconcile()
	assert.Equal(t, "upgrade/"+upgrade.Name, restartLeaseHolder(t, leases))

	// It gives the lease up when it ends.
	current.Labels[upgradeCleanupLabel] = StateSucceeded
	setUpgradeCompletedCondition(current, StateFailed, corev1.ConditionFalse, "failed", "")
	_, err = cs.HarvesterhciV1beta1().Upgrades(harvesterSystemNamespace).Update(context.Background(), current, metav1.UpdateOptions{})
	require.NoError(t, err)
	reconcile()
	assert.Equal(t, "", restartLeaseHolder(t, leases))
}
