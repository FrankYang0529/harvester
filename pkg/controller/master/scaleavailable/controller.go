package scaleavailable

import (
	"context"
	"strconv"

	ctlappsv1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/apps/v1"
	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/rancher/wrangler/v3/pkg/relatedresource"
	"github.com/sirupsen/logrus"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	corev1helpers "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"

	"github.com/harvester/harvester/pkg/config"
)

const (
	// annotation holds the replica count a Deployment wants when enough nodes can run its pods.
	annotation = "harvesterhci.io/scale-available"

	controllerName = "harvester-scale-available"
	nodeWatchName  = "harvester-scale-available-nodes"
)

type handler struct {
	nodeCache   ctlcorev1.NodeCache
	deployments ctlappsv1.DeploymentClient
}

func Register(ctx context.Context, management *config.Management, _ config.Options) error {
	deployments := management.AppsFactory.Apps().V1().Deployment()
	nodes := management.CoreFactory.Core().V1().Node()
	h := &handler{
		nodeCache:   nodes.Cache(),
		deployments: deployments,
	}

	deploymentCache := deployments.Cache()
	deploymentCache.AddIndexer(annotation, func(d *appsv1.Deployment) ([]string, error) {
		if _, ok := d.Annotations[annotation]; ok {
			return []string{annotation}, nil
		}
		return nil, nil
	})

	deployments.OnChange(ctx, controllerName, h.OnChange)
	relatedresource.Watch(ctx, nodeWatchName, func(_, _ string, _ runtime.Object) ([]relatedresource.Key, error) {
		annotated, err := deploymentCache.GetByIndex(annotation, annotation)
		if err != nil {
			return nil, err
		}
		keys := make([]relatedresource.Key, 0, len(annotated))
		for _, d := range annotated {
			keys = append(keys, relatedresource.NewKey(d.Namespace, d.Name))
		}
		return keys, nil
	}, deployments, nodes)
	return nil
}

func (h *handler) OnChange(_ string, deployment *appsv1.Deployment) (*appsv1.Deployment, error) {
	if deployment == nil || deployment.DeletionTimestamp != nil {
		return deployment, nil
	}
	value, ok := deployment.Annotations[annotation]
	if !ok {
		return deployment, nil
	}
	want, err := strconv.Atoi(value)
	if err != nil || want < 0 {
		logrus.WithField("deployment", deployment.Namespace+"/"+deployment.Name).
			Warnf("ignoring %s=%q: not a non-negative integer", annotation, value)
		return deployment, nil
	}

	nodes, err := h.nodeCache.List(labels.Everything())
	if err != nil {
		return deployment, err
	}

	replicas := desiredReplicas(want, &deployment.Spec.Template.Spec, nodes)
	if deployment.Spec.Replicas != nil && *deployment.Spec.Replicas == replicas {
		return deployment, nil
	}
	toUpdate := deployment.DeepCopy()
	toUpdate.Spec.Replicas = &replicas
	return h.deployments.Update(toUpdate)
}

// desiredReplicas is min(want, the number of nodes that can run a pod with spec), and at least 1.
func desiredReplicas(want int, spec *corev1.PodSpec, nodes []*corev1.Node) int32 {
	affinity := nodeaffinity.GetRequiredNodeAffinity(&corev1.Pod{Spec: *spec})
	eligible := 0
	for _, node := range nodes {
		if canRun(affinity, spec.Tolerations, node) {
			eligible++
		}
	}
	return int32(max(1, min(want, eligible)))
}

func canRun(affinity nodeaffinity.RequiredNodeAffinity, tolerations []corev1.Toleration, node *corev1.Node) bool {
	if match, err := affinity.Match(node); err != nil || !match {
		return false
	}
	_, untolerated := corev1helpers.FindMatchingUntoleratedTaint(node.Spec.Taints, tolerations, func(t *corev1.Taint) bool {
		return t.Effect == corev1.TaintEffectNoSchedule || t.Effect == corev1.TaintEffectNoExecute
	})
	return !untolerated
}
