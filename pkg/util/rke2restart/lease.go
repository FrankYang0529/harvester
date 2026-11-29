// Package rke2restart keeps RKE2 restarts to one node at a time. Restarting RKE2 on two
// servers at once can cost etcd its quorum, so every actor that restarts RKE2 holds one
// Lease while it may do so: an upgrade, a node promotion, and the settings Plans that write
// RKE2's node files. Only Harvester's controllers take and release the Lease. A settings
// Plan's job restarts RKE2 only while its Plan holds it.
package rke2restart

import (
	"context"
	"strings"
	"time"

	upgradeapiv1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/sirupsen/logrus"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	coordinationclient "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/utils/ptr"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/config"
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	upgradectlv1 "github.com/harvester/harvester/pkg/generated/controllers/upgrade.cattle.io/v1"
	"github.com/harvester/harvester/pkg/util"
)

const (
	LeaseName      = "harvester-rke2-restart"
	LeaseNamespace = util.HarvesterSystemNamespaceName

	// takeoverGracePeriod protects a new holder until its own state shows that it runs. The
	// promote controller writes the promote status, and the settings controller updates its
	// Plan, right after they take the Lease.
	takeoverGracePeriod = 2 * time.Minute

	upgradeHolderKind = "upgrade"
	promoteHolderKind = "promote"
	planHolderKind    = "plan"
)

// UpgradeHolder is the holder identity of an Upgrade, from the download of its ISO to its end.
func UpgradeHolder(upgrade string) string { return upgradeHolderKind + "/" + upgrade }

// PromoteHolder is the holder identity of a node's promotion.
func PromoteHolder(node string) string { return promoteHolderKind + "/" + node }

// PlanHolder is the holder identity of a settings Plan in cattle-system while it rolls out.
func PlanHolder(plan string) string { return planHolderKind + "/" + plan }

type Lease struct {
	leases   coordinationclient.LeaseInterface
	upgrades ctlharvesterv1.UpgradeCache
	nodes    ctlcorev1.NodeCache
	plans    upgradectlv1.PlanCache
	now      func() time.Time
}

// New returns the Lease. leases must be the Lease client of LeaseNamespace. The caches tell
// whether a holder still runs.
func New(leases coordinationclient.LeaseInterface, upgrades ctlharvesterv1.UpgradeCache, nodes ctlcorev1.NodeCache, plans upgradectlv1.PlanCache) *Lease {
	return &Lease{leases: leases, upgrades: upgrades, nodes: nodes, plans: plans, now: time.Now}
}

// NewForManagement returns the Lease with the clients and caches of management.
func NewForManagement(management *config.Management) *Lease {
	return New(management.ClientSet.CoordinationV1().Leases(LeaseNamespace),
		management.HarvesterFactory.Harvesterhci().V1beta1().Upgrade().Cache(),
		management.CoreFactory.Core().V1().Node().Cache(),
		management.UpgradeFactory.Upgrade().V1().Plan().Cache())
}

// TryAcquire takes the Lease for holder. It succeeds when nobody holds the Lease, when holder
// holds it already, or when the current holder no longer runs. Otherwise it returns false and
// the current holder, which is empty when another actor took the Lease at the same moment.
func (l *Lease) TryAcquire(holder string) (bool, string, error) {
	ctx := context.Background()
	now := metav1.NewMicroTime(l.now())
	current, err := l.leases.Get(ctx, LeaseName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		lease := &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{Name: LeaseName, Namespace: LeaseNamespace},
			Spec:       coordinationv1.LeaseSpec{HolderIdentity: ptr.To(holder), AcquireTime: &now},
		}
		if _, err := l.leases.Create(ctx, lease, metav1.CreateOptions{}); apierrors.IsAlreadyExists(err) {
			return false, "", nil
		} else if err != nil {
			return false, "", err
		}
		return true, holder, nil
	} else if err != nil {
		return false, "", err
	}

	currentHolder := ptr.Deref(current.Spec.HolderIdentity, "")
	if currentHolder == holder {
		return true, holder, nil
	}
	if l.isActive(currentHolder, current.Spec.AcquireTime) {
		return false, currentHolder, nil
	}
	toUpdate := current.DeepCopy()
	toUpdate.Spec.HolderIdentity = ptr.To(holder)
	toUpdate.Spec.AcquireTime = &now
	// The update carries the resourceVersion that was read, so only one taker wins.
	if _, err := l.leases.Update(ctx, toUpdate, metav1.UpdateOptions{}); apierrors.IsConflict(err) {
		return false, currentHolder, nil
	} else if err != nil {
		return false, "", err
	}
	logrus.Infof("%s took the RKE2 restart lease from %s, which no longer runs", holder, currentHolder)
	return true, holder, nil
}

// Release gives the Lease up if holder holds it.
func (l *Lease) Release(holder string) error {
	ctx := context.Background()
	current, err := l.leases.Get(ctx, LeaseName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}
	if ptr.Deref(current.Spec.HolderIdentity, "") != holder {
		return nil
	}
	err = l.leases.Delete(ctx, LeaseName, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &current.UID, ResourceVersion: &current.ResourceVersion},
	})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	return err
}

// isActive tells whether holder may still restart RKE2. A holder whose object is gone, or
// whose work has ended, is not.
func (l *Lease) isActive(holder string, acquired *metav1.MicroTime) bool {
	if acquired != nil && l.now().Sub(acquired.Time) < takeoverGracePeriod {
		return true
	}
	runs, err := l.holderRuns(holder)
	if apierrors.IsNotFound(err) {
		return false
	}
	// Keep a holder that cannot be checked.
	return err != nil || runs
}

func (l *Lease) holderRuns(holder string) (bool, error) {
	kind, name, _ := strings.Cut(holder, "/")
	switch kind {
	case upgradeHolderKind:
		upgrade, err := l.upgrades.Get(util.HarvesterSystemNamespaceName, name)
		if err != nil {
			return false, err
		}
		return UpgradeInProgress(upgrade), nil
	case promoteHolderKind:
		node, err := l.nodes.Get(name)
		if err != nil {
			return false, err
		}
		return util.IsPromoteStatusIn(node, util.PromoteStatusRunning), nil
	case planHolderKind:
		plan, err := l.plans.Get(util.CattleSystemNamespaceName, name)
		if err != nil {
			return false, err
		}
		return !PlanDone(plan), nil
	}
	return false, nil
}

// UpgradeInProgress tells whether an Upgrade has not ended yet.
func UpgradeInProgress(upgrade *harvesterv1.Upgrade) bool {
	status := harvesterv1.UpgradeCompleted.GetStatus(upgrade)
	return status == "" || status == "Unknown"
}

// AnyUpgradeInProgress tells whether any Upgrade has not ended yet.
func AnyUpgradeInProgress(upgrades ctlharvesterv1.UpgradeCache) (bool, error) {
	list, err := upgrades.List(util.HarvesterSystemNamespaceName, labels.Everything())
	if err != nil {
		return false, err
	}
	for _, upgrade := range list {
		if UpgradeInProgress(upgrade) {
			return true, nil
		}
	}
	return false, nil
}

// PlanDone tells whether the system-upgrade-controller has applied a Plan's current version on
// every node it selects, and runs no job for it.
func PlanDone(plan *upgradeapiv1.Plan) bool {
	return plan.Status.LatestVersion == strings.ReplaceAll(plan.Spec.Version, "+", "-") &&
		upgradeapiv1.PlanComplete.IsTrue(plan) &&
		len(plan.Status.Applying) == 0
}
