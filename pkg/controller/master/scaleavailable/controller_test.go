package scaleavailable

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

// witnessTaint is the taint promote.sh puts on a witness node.
var witnessTaint = corev1.Taint{Key: "node-role.kubernetes.io/etcd", Value: "true", Effect: corev1.TaintEffectNoExecute}

func node(name string, labels map[string]string, taints ...corev1.Taint) *corev1.Node {
	l := map[string]string{"kubernetes.io/os": "linux"}
	for k, v := range labels {
		l[k] = v
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: l},
		Spec:       corev1.NodeSpec{Taints: taints},
	}
}

func nodes(n int) []*corev1.Node {
	names := []string{"node-1", "node-2", "node-3", "node-4"}
	result := make([]*corev1.Node, 0, n)
	for _, name := range names[:n] {
		result = append(result, node(name, nil))
	}
	return result
}

// harvesterPodSpec has the node affinity that the harvester chart gives its apiserver and webhook.
func harvesterPodSpec() corev1.PodSpec {
	return corev1.PodSpec{
		Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{
					MatchExpressions: []corev1.NodeSelectorRequirement{{
						Key: "kubernetes.io/os", Operator: corev1.NodeSelectorOpIn, Values: []string{"linux"},
					}},
				}},
			},
		}},
	}
}

func TestDesiredReplicas(t *testing.T) {
	withSpec := func(f func(*corev1.PodSpec)) corev1.PodSpec {
		spec := harvesterPodSpec()
		f(&spec)
		return spec
	}

	tests := []struct {
		name  string
		want  int
		spec  corev1.PodSpec
		nodes []*corev1.Node
		exp   int32
	}{
		{name: "1 node", want: 3, spec: harvesterPodSpec(), nodes: nodes(1), exp: 1},
		{name: "2 nodes", want: 3, spec: harvesterPodSpec(), nodes: nodes(2), exp: 2},
		{name: "3 nodes", want: 3, spec: harvesterPodSpec(), nodes: nodes(3), exp: 3},
		{name: "4 nodes capped by the annotation", want: 3, spec: harvesterPodSpec(), nodes: nodes(4), exp: 3},
		{
			name:  "2 nodes plus a witness",
			want:  3,
			spec:  harvesterPodSpec(),
			nodes: append(nodes(2), node("witness", nil, witnessTaint)),
			exp:   2,
		},
		{
			name: "a pod that tolerates the witness taint counts the witness",
			want: 3,
			spec: withSpec(func(s *corev1.PodSpec) {
				s.Tolerations = []corev1.Toleration{{
					Key: "node-role.kubernetes.io/etcd", Operator: corev1.TolerationOpEqual, Value: "true", Effect: corev1.TaintEffectNoExecute,
				}}
			}),
			nodes: append(nodes(2), node("witness", nil, witnessTaint)),
			exp:   3,
		},
		{
			name: "an Exists toleration without a key tolerates every taint",
			want: 3,
			spec: withSpec(func(s *corev1.PodSpec) {
				s.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
			}),
			nodes: append(nodes(2), node("witness", nil, witnessTaint)),
			exp:   3,
		},
		{
			name: "a NoSchedule taint excludes the node",
			want: 3,
			spec: harvesterPodSpec(),
			nodes: append(nodes(2), node("cordoned", nil,
				corev1.Taint{Key: "node.kubernetes.io/unschedulable", Effect: corev1.TaintEffectNoSchedule})),
			exp: 2,
		},
		{
			name: "a PreferNoSchedule taint does not exclude the node",
			want: 3,
			spec: harvesterPodSpec(),
			nodes: append(nodes(2), node("soft", nil,
				corev1.Taint{Key: "example.com/soft", Effect: corev1.TaintEffectPreferNoSchedule})),
			exp: 3,
		},
		{
			name:  "the nodeSelector limits the nodes",
			want:  3,
			spec:  withSpec(func(s *corev1.PodSpec) { s.NodeSelector = map[string]string{"zone": "a"} }),
			nodes: append(nodes(2), node("node-a1", map[string]string{"zone": "a"}), node("node-a2", map[string]string{"zone": "a"})),
			exp:   2,
		},
		{
			name: "the required node affinity limits the nodes",
			want: 3,
			spec: corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{{
						MatchExpressions: []corev1.NodeSelectorRequirement{{
							Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"},
						}},
					}},
				},
			}}},
			nodes: append(nodes(3), node("node-a1", map[string]string{"zone": "a"})),
			exp:   1,
		},
		{
			name: "a node that matches the nodeSelector but not the affinity is excluded",
			want: 3,
			spec: withSpec(func(s *corev1.PodSpec) { s.NodeSelector = map[string]string{"zone": "a"} }),
			nodes: []*corev1.Node{
				node("node-a1", map[string]string{"zone": "a"}),
				node("node-a2-windows", map[string]string{"zone": "a", "kubernetes.io/os": "windows"}),
			},
			exp: 1,
		},
		{name: "no eligible node still keeps 1 replica", want: 3, spec: harvesterPodSpec(),
			nodes: []*corev1.Node{node("witness", nil, witnessTaint)}, exp: 1},
		{name: "an annotation of 0 keeps 1 replica", want: 0, spec: harvesterPodSpec(), nodes: nodes(3), exp: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.exp, desiredReplicas(tt.want, &tt.spec, tt.nodes))
		})
	}
}

func TestOnChange(t *testing.T) {
	deploymentIn := func(namespace, name string, annotations map[string]string, replicas *int32) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Annotations: annotations},
			Spec: appsv1.DeploymentSpec{
				Replicas: replicas,
				Template: corev1.PodTemplateSpec{Spec: harvesterPodSpec()},
			},
		}
	}
	deployment := func(name string, annotations map[string]string, replicas *int32) *appsv1.Deployment {
		return deploymentIn("harvester-system", name, annotations, replicas)
	}

	rancherService := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "rancher", Namespace: "cattle-system"}}
	clusterAgent := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "cattle-cluster-agent", Namespace: "cattle-system"}}

	tests := []struct {
		name         string
		deployment   *appsv1.Deployment
		others       []runtime.Object
		wantReplicas *int32
	}{
		{
			name:         "scales an annotated Deployment to the eligible nodes",
			deployment:   deployment("harvester", map[string]string{annotation: "3"}, ptr.To[int32](1)),
			wantReplicas: ptr.To[int32](2),
		},
		{
			name:         "sets replicas when the Deployment has none",
			deployment:   deployment("harvester-webhook", map[string]string{annotation: "3"}, nil),
			wantReplicas: ptr.To[int32](2),
		},
		{
			name:         "leaves a Deployment without the annotation alone",
			deployment:   deployment("other", nil, ptr.To[int32](5)),
			wantReplicas: ptr.To[int32](5),
		},
		{
			name:         "scales by Rancher's annotation when no Rancher runs",
			deployment:   deployment("harvester-network-webhook", map[string]string{rancherAnnotation: "3"}, ptr.To[int32](1)),
			wantReplicas: ptr.To[int32](2),
		},
		{
			name:         "leaves Rancher's annotation to the embedded Rancher",
			deployment:   deployment("harvester-network-webhook", map[string]string{rancherAnnotation: "3"}, ptr.To[int32](1)),
			others:       []runtime.Object{rancherService},
			wantReplicas: ptr.To[int32](1),
		},
		{
			name:         "leaves Rancher's annotation to the agent of an external Rancher",
			deployment:   deployment("harvester-network-webhook", map[string]string{rancherAnnotation: "3"}, ptr.To[int32](1)),
			others:       []runtime.Object{clusterAgent},
			wantReplicas: ptr.To[int32](1),
		},
		{
			name: "prefers Harvester's annotation while Rancher runs",
			deployment: deployment("harvester", map[string]string{annotation: "3", rancherAnnotation: "1"},
				ptr.To[int32](1)),
			others:       []runtime.Object{rancherService},
			wantReplicas: ptr.To[int32](2),
		},
		{
			name: "leaves Rancher's own Deployment alone after Rancher stops",
			deployment: deploymentIn("cattle-system", "rancher", map[string]string{rancherAnnotation: "3"},
				ptr.To[int32](0)),
			wantReplicas: ptr.To[int32](0),
		},
		{
			name:         "ignores Rancher's annotation that is not a number",
			deployment:   deployment("broken-rancher", map[string]string{rancherAnnotation: "three"}, ptr.To[int32](1)),
			wantReplicas: ptr.To[int32](1),
		},
		{
			name:         "ignores an annotation that is not a number",
			deployment:   deployment("broken", map[string]string{annotation: "three"}, ptr.To[int32](1)),
			wantReplicas: ptr.To[int32](1),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := append([]runtime.Object{tt.deployment}, tt.others...)
			for _, n := range append(nodes(2), node("witness", nil, witnessTaint)) {
				objects = append(objects, n)
			}
			clientset := fake.NewSimpleClientset(objects...)
			h := &handler{
				namespace:       "harvester-system",
				nodeCache:       fakeclients.NodeCache(clientset.CoreV1().Nodes),
				serviceCache:    fakeclients.ServiceCache(clientset.CoreV1().Services),
				deploymentCache: fakeclients.DeploymentCache(clientset.AppsV1().Deployments),
				deployments:     fakeclients.DeploymentClient(clientset.AppsV1().Deployments),
			}

			_, err := h.OnChange("", tt.deployment)
			require.NoError(t, err)

			got, err := clientset.AppsV1().Deployments(tt.deployment.Namespace).Get(context.TODO(), tt.deployment.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tt.wantReplicas, got.Spec.Replicas)
		})
	}
}
