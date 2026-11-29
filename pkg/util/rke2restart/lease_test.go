package rke2restart

import (
	"context"
	"testing"
	"time"

	upgradeapiv1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

type testLease struct {
	*Lease
	k8s *k8sfake.Clientset
	now time.Time
}

func newTestLease(objects ...runtime.Object) *testLease {
	cs := fake.NewSimpleClientset(objects...)
	k8s := k8sfake.NewSimpleClientset()
	l := &testLease{
		Lease: New(k8s.CoordinationV1().Leases(LeaseNamespace),
			fakeclients.UpgradeCache(cs.HarvesterhciV1beta1().Upgrades),
			fakeclients.NodeCache(cs.CoreV1().Nodes),
			fakeclients.PlanCache(cs.UpgradeV1().Plans)),
		k8s: k8s,
		now: time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC),
	}
	l.Lease.now = func() time.Time { return l.now }
	return l
}

func (l *testLease) holder(t *testing.T) string {
	t.Helper()
	lease, err := l.k8s.CoordinationV1().Leases(LeaseNamespace).Get(context.Background(), LeaseName, metav1.GetOptions{})
	if err != nil {
		require.True(t, apierrors.IsNotFound(err), err)
		return ""
	}
	return ptr.Deref(lease.Spec.HolderIdentity, "")
}

func (l *testLease) mustAcquire(t *testing.T, holder string) {
	t.Helper()
	acquired, current, err := l.TryAcquire(holder)
	require.NoError(t, err)
	require.True(t, acquired, "held by %s", current)
}

func TestTryAcquire(t *testing.T) {
	l := newTestLease()

	l.mustAcquire(t, PlanHolder("sync-rke2-registries"))
	assert.Equal(t, "plan/sync-rke2-registries", l.holder(t))

	// The holder may take it again, for example after a controller restart.
	l.mustAcquire(t, PlanHolder("sync-rke2-registries"))

	// A new holder is protected before its own state shows that it runs.
	acquired, current, err := l.TryAcquire(PromoteHolder("node-2"))
	require.NoError(t, err)
	assert.False(t, acquired)
	assert.Equal(t, "plan/sync-rke2-registries", current)
	assert.Equal(t, "plan/sync-rke2-registries", l.holder(t))
}

func TestTryAcquireTakesTheLeaseOnlyFromHoldersThatEnded(t *testing.T) {
	upgrade := func(name, completed string) *harvesterv1.Upgrade {
		u := &harvesterv1.Upgrade{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: util.HarvesterSystemNamespaceName}}
		if completed != "" {
			harvesterv1.UpgradeCompleted.SetStatus(u, completed)
		}
		return u
	}
	node := func(name, promoteStatus string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: map[string]string{util.HarvesterPromoteStatusAnnotationKey: promoteStatus},
		}}
	}
	plan := func(name string, mutate func(*upgradeapiv1.Plan)) *upgradeapiv1.Plan {
		p := &upgradeapiv1.Plan{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: util.CattleSystemNamespaceName},
			Spec:       upgradeapiv1.PlanSpec{Version: "v1"},
			Status:     upgradeapiv1.PlanStatus{LatestVersion: "v1"},
		}
		upgradeapiv1.PlanComplete.True(p)
		if mutate != nil {
			mutate(p)
		}
		return p
	}

	tests := []struct {
		name      string
		holder    string
		objects   []runtime.Object
		takenOver bool
	}{
		{name: "upgrade in progress", holder: UpgradeHolder("u1"), objects: []runtime.Object{upgrade("u1", "Unknown")}},
		{name: "upgrade not initialized yet", holder: UpgradeHolder("u1"), objects: []runtime.Object{upgrade("u1", "")}},
		{name: "upgrade succeeded", holder: UpgradeHolder("u1"), objects: []runtime.Object{upgrade("u1", "True")}, takenOver: true},
		{name: "upgrade failed", holder: UpgradeHolder("u1"), objects: []runtime.Object{upgrade("u1", "False")}, takenOver: true},
		{name: "upgrade deleted", holder: UpgradeHolder("u1"), takenOver: true},
		{name: "promotion running", holder: PromoteHolder("node-2"), objects: []runtime.Object{node("node-2", util.PromoteStatusRunning)}},
		{name: "promotion complete", holder: PromoteHolder("node-2"), objects: []runtime.Object{node("node-2", util.PromoteStatusComplete)}, takenOver: true},
		{name: "promotion failed", holder: PromoteHolder("node-2"), objects: []runtime.Object{node("node-2", util.PromoteStatusFailed)}, takenOver: true},
		{name: "promoted node deleted", holder: PromoteHolder("node-2"), takenOver: true},
		{name: "plan runs a job", holder: PlanHolder("p"), objects: []runtime.Object{plan("p", func(p *upgradeapiv1.Plan) {
			p.Status.Applying = []string{"node-1"}
			upgradeapiv1.PlanComplete.False(p)
		})}},
		{name: "plan updated but not resolved yet", holder: PlanHolder("p"), objects: []runtime.Object{plan("p", func(p *upgradeapiv1.Plan) {
			p.Spec.Version = "v2"
		})}},
		{name: "plan job failed and waits for a retry", holder: PlanHolder("p"), objects: []runtime.Object{plan("p", func(p *upgradeapiv1.Plan) {
			p.Status.Applying = []string{"node-1"}
			upgradeapiv1.PlanComplete.SetStatus(p, "False")
		})}},
		{name: "plan done", holder: PlanHolder("p"), objects: []runtime.Object{plan("p", nil)}, takenOver: true},
		{name: "plan deleted", holder: PlanHolder("p"), takenOver: true},
		{name: "unknown holder", holder: "someone/else", takenOver: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			l := newTestLease(tc.objects...)
			l.mustAcquire(t, tc.holder)
			l.now = l.now.Add(takeoverGracePeriod)

			acquired, current, err := l.TryAcquire(UpgradeHolder("next"))
			require.NoError(t, err)
			assert.Equal(t, tc.takenOver, acquired)
			if tc.takenOver {
				assert.Equal(t, "upgrade/next", l.holder(t))
			} else {
				assert.Equal(t, tc.holder, current)
				assert.Equal(t, tc.holder, l.holder(t))
			}
		})
	}
}

func TestRelease(t *testing.T) {
	l := newTestLease()
	require.NoError(t, l.Release(PromoteHolder("node-2")), "releasing a missing lease is a no-op")

	l.mustAcquire(t, PromoteHolder("node-2"))
	require.NoError(t, l.Release(UpgradeHolder("u1")))
	assert.Equal(t, "promote/node-2", l.holder(t), "only the holder releases the lease")

	require.NoError(t, l.Release(PromoteHolder("node-2")))
	assert.Equal(t, "", l.holder(t))
	l.mustAcquire(t, UpgradeHolder("u1"))
}

func TestPlanDone(t *testing.T) {
	p := &upgradeapiv1.Plan{
		Spec:   upgradeapiv1.PlanSpec{Version: "v1.0+abc"},
		Status: upgradeapiv1.PlanStatus{LatestVersion: "v1.0-abc"},
	}
	assert.False(t, PlanDone(p), "no Complete condition yet")
	upgradeapiv1.PlanComplete.True(p)
	assert.True(t, PlanDone(p))
	p.Status.Applying = []string{"node-1"}
	assert.False(t, PlanDone(p))
}
