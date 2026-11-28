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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	corev1helpers "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"

	"github.com/harvester/harvester/pkg/config"
	"github.com/harvester/harvester/pkg/util"
)

const (
	// annotation holds the replica count a Deployment wants when enough nodes can run its pods.
	annotation = "harvesterhci.io/scale-available"
	// rancherAnnotation is Rancher's name for the same request. The subcharts that Harvester deploys
	// into its own namespace still use it. Rancher's own Deployments, which use it too, are not
	// Harvester's to scale.
	rancherAnnotation = "management.cattle.io/scale-available"

	// Rancher runs its own scale-available controller in the embedded Rancher, while Service
	// cattle-system/rancher exists, and in the cattle-cluster-agent of an external Rancher, which
	// starts Rancher in agent mode once that Service is gone.
	rancherServiceName = "rancher"
	clusterAgentName   = "cattle-cluster-agent"

	controllerName   = "harvester-scale-available"
	nodeWatchName    = "harvester-scale-available-nodes"
	rancherWatchName = "harvester-scale-available-rancher"

	annotatedIndex      = "harvester-scale-available"
	annotatedIndexValue = "annotated"
)

type handler struct {
	namespace       string
	nodeCache       ctlcorev1.NodeCache
	serviceCache    ctlcorev1.ServiceCache
	deploymentCache ctlappsv1.DeploymentCache
	deployments     ctlappsv1.DeploymentClient
}

func Register(ctx context.Context, management *config.Management, options config.Options) error {
	deployments := management.AppsFactory.Apps().V1().Deployment()
	nodes := management.CoreFactory.Core().V1().Node()
	services := management.CoreFactory.Core().V1().Service()
	deploymentCache := deployments.Cache()
	h := &handler{
		namespace:       options.Namespace,
		nodeCache:       nodes.Cache(),
		serviceCache:    services.Cache(),
		deploymentCache: deploymentCache,
		deployments:     deployments,
	}

	deploymentCache.AddIndexer(annotatedIndex, func(d *appsv1.Deployment) ([]string, error) {
		_, ours := d.Annotations[annotation]
		_, rancher := d.Annotations[rancherAnnotation]
		if ours || rancher {
			return []string{annotatedIndexValue}, nil
		}
		return nil, nil
	})
	annotatedKeys := func() ([]relatedresource.Key, error) {
		annotated, err := deploymentCache.GetByIndex(annotatedIndex, annotatedIndexValue)
		if err != nil {
			return nil, err
		}
		keys := make([]relatedresource.Key, 0, len(annotated))
		for _, d := range annotated {
			keys = append(keys, relatedresource.NewKey(d.Namespace, d.Name))
		}
		return keys, nil
	}

	deployments.OnChange(ctx, controllerName, h.OnChange)
	relatedresource.Watch(ctx, nodeWatchName, func(_, _ string, _ runtime.Object) ([]relatedresource.Key, error) {
		return annotatedKeys()
	}, deployments, nodes)
	relatedresource.Watch(ctx, rancherWatchName, func(namespace, name string, _ runtime.Object) ([]relatedresource.Key, error) {
		if namespace != util.CattleSystemNamespaceName || (name != rancherServiceName && name != clusterAgentName) {
			return nil, nil
		}
		return annotatedKeys()
	}, deployments, services, deployments)
	return nil
}

func (h *handler) OnChange(_ string, deployment *appsv1.Deployment) (*appsv1.Deployment, error) {
	if deployment == nil || deployment.DeletionTimestamp != nil {
		return deployment, nil
	}
	key := annotation
	value, ok := deployment.Annotations[key]
	if !ok {
		key = rancherAnnotation
		if value, ok = deployment.Annotations[key]; !ok || deployment.Namespace != h.namespace {
			return deployment, nil
		}
		rancherScales, err := h.rancherScales()
		if err != nil || rancherScales {
			return deployment, err
		}
	}
	want, err := strconv.Atoi(value)
	if err != nil || want < 0 {
		logrus.WithField("deployment", deployment.Namespace+"/"+deployment.Name).
			Warnf("ignoring %s=%q: not a non-negative integer", key, value)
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

// rancherScales reports whether a Rancher scale-available controller runs in this cluster, so that
// Harvester leaves Deployments that carry only Rancher's annotation to it.
func (h *handler) rancherScales() (bool, error) {
	if _, err := h.serviceCache.Get(util.CattleSystemNamespaceName, rancherServiceName); !apierrors.IsNotFound(err) {
		return err == nil, err
	}
	if _, err := h.deploymentCache.Get(util.CattleSystemNamespaceName, clusterAgentName); !apierrors.IsNotFound(err) {
		return err == nil, err
	}
	return false, nil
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
