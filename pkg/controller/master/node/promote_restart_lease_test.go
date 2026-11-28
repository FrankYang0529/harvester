package node

import (
	"context"
	"testing"
	"time"

	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/fakeclients"
	"github.com/harvester/harvester/pkg/util/rke2restart"
)

type promoteTestNodes struct {
	ctlcorev1.NodeController
	client   fakeclients.NodeClient
	enqueued []string
}

func (n *promoteTestNodes) Update(node *corev1.Node) (*corev1.Node, error) {
	return n.client.Update(node)
}

func (n *promoteTestNodes) EnqueueAfter(name string, _ time.Duration) {
	n.enqueued = append(n.enqueued, name)
}

// TestPromoteHoldsRestartLease: a promotion waits while an upgrade runs, and holds the RKE2
// restart lease until its Job ends.
func TestPromoteHoldsRestartLease(t *testing.T) {
	ready := corev1.NodeCondition{Type: corev1.NodeReady, Status: corev1.ConditionTrue}
	nodes := []*corev1.Node{
		NewDefaultNodeBuilder().Name("m-1").Harvester().Management(),
		NewDefaultNodeBuilder().Name("m-2").Harvester().Management(),
		NewDefaultNodeBuilder().Name("w-1").Harvester().Worker(),
	}
	for _, node := range nodes {
		node.TypeMeta = metav1.TypeMeta{Kind: "Node", APIVersion: "v1"}
		node.Status.Conditions = []corev1.NodeCondition{ready}
	}
	upgrade := &harvesterv1.Upgrade{ObjectMeta: metav1.ObjectMeta{Name: "u1", Namespace: util.HarvesterSystemNamespaceName}}
	harvesterv1.UpgradeCompleted.SetStatus(upgrade, "Unknown")
	cs := fake.NewSimpleClientset(nodes[0], nodes[1], nodes[2], upgrade)

	k8s := k8sfake.NewSimpleClientset()
	leases := k8s.CoordinationV1().Leases(rke2restart.LeaseNamespace)
	acquired := metav1.NewMicroTime(time.Now().Add(-time.Hour))
	_, err := leases.Create(context.Background(), &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: rke2restart.LeaseName, Namespace: rke2restart.LeaseNamespace},
		Spec:       coordinationv1.LeaseSpec{HolderIdentity: ptr.To(rke2restart.UpgradeHolder("u1")), AcquireTime: &acquired},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	nodeController := &promoteTestNodes{client: fakeclients.NodeClient(cs.CoreV1().Nodes)}
	h := &PromoteHandler{
		nodes:     nodeController,
		nodeCache: fakeclients.NodeCache(cs.CoreV1().Nodes),
		jobs:      fakeclients.JobClient(cs.BatchV1().Jobs),
		jobCache:  fakeclients.JobCache(cs.BatchV1().Jobs),
		recorder:  record.NewFakeRecorder(10),
		namespace: util.HarvesterSystemNamespaceName,
		clientset: k8s,
		restartLease: rke2restart.New(leases,
			fakeclients.UpgradeCache(cs.HarvesterhciV1beta1().Upgrades),
			fakeclients.NodeCache(cs.CoreV1().Nodes),
			fakeclients.PlanCache(cs.UpgradeV1().Plans)),
	}
	holder := func() string {
		t.Helper()
		lease, err := leases.Get(context.Background(), rke2restart.LeaseName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return ""
		}
		require.NoError(t, err)
		return ptr.Deref(lease.Spec.HolderIdentity, "")
	}
	worker := func() *corev1.Node {
		t.Helper()
		node, err := cs.CoreV1().Nodes().Get(context.Background(), "w-1", metav1.GetOptions{})
		require.NoError(t, err)
		return node
	}
	promoteJob := func() (*batchv1.Job, error) {
		return cs.BatchV1().Jobs(util.HarvesterSystemNamespaceName).Get(context.Background(), buildPromoteJobName("w-1"), metav1.GetOptions{})
	}

	_, err = h.OnNodeChanged("w-1", worker())
	require.NoError(t, err)
	assert.Empty(t, worker().Annotations[HarvesterPromoteStatusAnnotationKey], "no promotion during an upgrade")
	_, err = promoteJob()
	assert.True(t, apierrors.IsNotFound(err))
	assert.Equal(t, []string{"w-1"}, nodeController.enqueued)

	harvesterv1.UpgradeCompleted.SetStatus(upgrade, "True")
	_, err = cs.HarvesterhciV1beta1().Upgrades(util.HarvesterSystemNamespaceName).Update(context.Background(), upgrade, metav1.UpdateOptions{})
	require.NoError(t, err)

	// The promotion starts. The Job image comes from the harvester Helm release, which needs a
	// cluster, so the test creates the Job that the controller would.
	_, err = h.OnNodeChanged("w-1", worker())
	require.ErrorContains(t, err, "failed to get harvester image")
	assert.Equal(t, util.PromoteStatusRunning, worker().Annotations[HarvesterPromoteStatusAnnotationKey])
	assert.Equal(t, "promote/w-1", holder())
	job, err := h.jobs.Create(buildPromoteJob(util.HarvesterSystemNamespaceName, worker(), "image"))
	require.NoError(t, err)

	// While it runs, nothing else changes.
	_, err = h.OnNodeChanged("m-1", nodes[0])
	require.NoError(t, err)
	assert.Equal(t, "promote/w-1", holder())

	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	_, err = h.OnJobChanged(job.Name, job)
	require.NoError(t, err)
	assert.Equal(t, util.PromoteStatusComplete, worker().Annotations[HarvesterPromoteStatusAnnotationKey])
	assert.Equal(t, "", holder(), "the promotion releases the lease when its Job ends")
}
