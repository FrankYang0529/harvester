package upgrade

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/util"
)

const (
	finalCheckFailedReason = "RancherFreeCheckFailed"
	// maxReportedViolations bounds the violations that the Upgrade's conditions list.
	maxReportedViolations = 20

	// migrationRecordName is the ConfigMap in which package/upgrade/migrate_rancher.sh records
	// the upgrade that migrated the cluster off the embedded Rancher, and the baseline it took.
	migrationRecordName = "harvester-rancher-migration"
	etcdExecTimeout     = 30 * time.Second
	nodeRemoveFinalizer = "wrangler.cattle.io/node-remove-controller"
	etcdRemoveAnno      = "etcd.rke2.cattle.io/remove"
)

var (
	apiServiceGVR = schema.GroupVersionResource{Group: "apiregistration.k8s.io", Version: "v1", Resource: "apiservices"}
	crdGVR        = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	vmiGVR        = schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"}
	vmGVR         = schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}

	etcdMemberListCommand = []string{"etcdctl", "--endpoints=https://127.0.0.1:2379",
		"--cacert=/var/lib/rancher/rke2/server/tls/etcd/server-ca.crt",
		"--cert=/var/lib/rancher/rke2/server/tls/etcd/server-client.crt",
		"--key=/var/lib/rancher/rke2/server/tls/etcd/server-client.key",
		"member", "list"}

	capiNamespaces = sets.New("cattle-turtles-system", "cattle-capi-system", "cattle-provisioning-capi-system")
	capiCRDGroups  = sets.New("cluster.x-k8s.io", "rke.cattle.io", "rke-machine.cattle.io",
		"rke-machine-config.cattle.io", "provisioning.cattle.io", "turtles-capi.cattle.io")
)

// rancherFreeGate is the final check of an upgrade, run when the last node finishes. It checks
// that nothing of the embedded Rancher and its CAPI stack is left, and that the migration off
// it kept every node, etcd member and VM that the baseline recorded.
type rancherFreeGate struct {
	client  kubernetes.Interface
	dynamic dynamic.Interface
	// exec runs command in the pod and returns its stdout.
	exec func(ctx context.Context, namespace, pod string, command []string) (string, error)
}

func newRancherFreeGate(client kubernetes.Interface, restConfig *rest.Config) (*rancherFreeGate, error) {
	dynamicClient, err := dynamic.NewForConfig(restConfig)
	if err != nil {
		return nil, err
	}
	exec := func(ctx context.Context, namespace, pod string, command []string) (string, error) {
		req := client.CoreV1().RESTClient().Post().Namespace(namespace).Resource("pods").Name(pod).SubResource("exec").
			VersionedParams(&corev1.PodExecOptions{Command: command, Stdout: true, Stderr: true}, scheme.ParameterCodec)
		executor, err := remotecommand.NewSPDYExecutor(restConfig, http.MethodPost, req.URL())
		if err != nil {
			return "", err
		}
		var stdout, stderr bytes.Buffer
		if err := executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &stdout, Stderr: &stderr}); err != nil {
			return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
		}
		return stdout.String(), nil
	}
	return &rancherFreeGate{client: client, dynamic: dynamicClient, exec: exec}, nil
}

// check returns the violations in the cluster, sorted. An error means the check could not
// read the cluster and should run again.
func (g *rancherFreeGate) check(ctx context.Context, upgrade *harvesterv1.Upgrade) ([]string, error) {
	facts, err := g.gather(ctx, upgrade)
	if err != nil {
		return nil, err
	}
	return evaluate(facts), nil
}

// finalCheckFacts is what the final check reads from the cluster.
type finalCheckFacts struct {
	objects []clusterObject
	// imported is true when an external Rancher imported the cluster. Its agent-mode Rancher
	// runs rancher-webhook and registers v1.ext.cattle.io.
	imported bool
	// baseline is nil when the upgrade recorded no baseline, as on a cluster that had no
	// embedded Rancher to migrate off.
	baseline *baselineComparison
}

// clusterObject is the part of an object that the invariants look at.
type clusterObject struct {
	kind        string // as a message names it, such as "pod" or "CRD"
	namespace   string
	name        string
	labels      map[string]string
	annotations map[string]string
	finalizers  []string
	group       string // the API group of a CRD
}

func (o clusterObject) ref() string {
	if o.namespace == "" {
		return o.name
	}
	return o.namespace + "/" + o.name
}

func newClusterObject(kind string, meta metav1.Object) clusterObject {
	return clusterObject{
		kind:        kind,
		namespace:   meta.GetNamespace(),
		name:        meta.GetName(),
		labels:      meta.GetLabels(),
		annotations: meta.GetAnnotations(),
		finalizers:  meta.GetFinalizers(),
	}
}

// invariant is an object that must be gone once the upgrade is done. check returns what is
// wrong with o, or "" when o does not break the invariant.
type invariant struct {
	// importedExempt marks what the agent-mode Rancher of an imported cluster runs too.
	importedExempt bool
	check          func(o clusterObject) string
}

func problemIf(broken bool, problem string) string {
	if broken {
		return problem
	}
	return ""
}

func isWebhookConfiguration(o clusterObject) bool {
	return o.kind == "ValidatingWebhookConfiguration" || o.kind == "MutatingWebhookConfiguration"
}

var invariants = []invariant{
	{check: func(o clusterObject) string {
		return problemIf(o.kind == "pod" && o.labels["app"] == "rancher", "is a Rancher pod")
	}},
	{importedExempt: true, check: func(o clusterObject) string {
		return problemIf(o.kind == "pod" && o.labels["app"] == "rancher-webhook", "is a rancher-webhook pod")
	}},
	{check: func(o clusterObject) string {
		return problemIf(o.kind == "pod" && capiNamespaces.Has(o.namespace), "is a Rancher Turtles or CAPI pod")
	}},
	{importedExempt: true, check: func(o clusterObject) string {
		return problemIf(isWebhookConfiguration(o) && o.name == "rancher.cattle.io", "remains")
	}},
	{check: func(o clusterObject) string {
		_, provider := o.labels["cluster.x-k8s.io/provider"]
		return problemIf(isWebhookConfiguration(o) && (strings.HasPrefix(o.name, "capi-") || provider), "is a CAPI webhook configuration")
	}},
	{importedExempt: true, check: func(o clusterObject) string {
		return problemIf(o.kind == "APIService" && o.name == "v1.ext.cattle.io", "remains")
	}},
	{check: func(o clusterObject) string {
		capi := capiCRDGroups.Has(o.group) || strings.HasSuffix(o.group, ".cluster.x-k8s.io")
		return problemIf(o.kind == "CRD" && capi, "of group "+o.group+" remains")
	}},
	{check: func(o clusterObject) string {
		return problemIf(o.kind == "node" && slices.Contains(o.finalizers, nodeRemoveFinalizer), "has finalizer "+nodeRemoveFinalizer)
	}},
	{check: func(o clusterObject) string {
		_, removing := o.annotations[etcdRemoveAnno]
		return problemIf(o.kind == "node" && removing, "has annotation "+etcdRemoveAnno)
	}},
}

// baselineKey names one baseline entry, such as node/<name>/uid in the recorded text.
type baselineKey struct {
	kind    string // node, vmi or etcd
	subject string // the node name, the VMI's namespace/name or the etcd member name
}

// baselineKinds describes each kind of baseline entry: the field that ends its key, and the
// violation when the entry is gone or has another value. The changed message takes the subject,
// the value now and the value before.
var baselineKinds = map[string]struct{ field, gone, changed string }{
	"node": {"uid", "node %s is gone, it was in the cluster before the upgrade", "node %s has UID %s, it had %s before the upgrade"},
	"etcd": {"id", "etcd member %s is gone, it was a member before the upgrade", "etcd member %s has ID %s, it had %s before the upgrade"},
	"vmi":  {"uid", "VMI %s stopped during the upgrade", "VMI %s restarted during the upgrade (UID %s, before %s)"},
}

// baselineComparison is the baseline that the migration recorded and the same entries now.
type baselineComparison struct {
	before map[baselineKey]string
	now    map[baselineKey]string
	// unreadable are the baseline lines that are no entry the check knows.
	unreadable []string
	// restoredVMs are the VMs, as namespace/name, that the upgrade stopped on a node and starts
	// again, so their VMIs come back with new UIDs or are still starting.
	restoredVMs sets.Set[string]
	// haltedVMs are the VMs, as namespace/name, that are asked to stay stopped. The upgrade
	// stops paused VMs that cannot migrate, and VMs whose migration failed when
	// shutdownVMOnMigrationFailure is on, without restoring them.
	haltedVMs sets.Set[string]
}

// parseBaseline reads the sorted "key<TAB>value" lines of the migration record.
func parseBaseline(text string) (map[baselineKey]string, []string) {
	entries := map[baselineKey]string{}
	var unreadable []string
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		key, value, _ := strings.Cut(line, "\t")
		kind, rest, _ := strings.Cut(key, "/")
		spec, known := baselineKinds[kind]
		subject, hasField := strings.CutSuffix(rest, "/"+spec.field)
		if !known || !hasField || subject == "" || value == "" {
			unreadable = append(unreadable, line)
			continue
		}
		entries[baselineKey{kind: kind, subject: subject}] = value
	}
	return entries, unreadable
}

func (b *baselineComparison) violations() []string {
	var violations []string
	for _, line := range b.unreadable {
		violations = append(violations, fmt.Sprintf("the baseline line %q is not an entry the check knows", line))
	}
	for key, before := range b.before {
		now, exists := b.now[key]
		if exists && now == before {
			continue
		}
		if key.kind == "vmi" && (b.restoredVMs.Has(key.subject) || (!exists && b.haltedVMs.Has(key.subject))) {
			continue
		}
		spec := baselineKinds[key.kind]
		if exists {
			violations = append(violations, fmt.Sprintf(spec.changed, key.subject, now, before))
		} else {
			violations = append(violations, fmt.Sprintf(spec.gone, key.subject))
		}
	}
	return violations
}

// evaluate returns the violations in facts, sorted.
func evaluate(facts finalCheckFacts) []string {
	var violations []string
	for _, o := range facts.objects {
		for _, rule := range invariants {
			if rule.importedExempt && facts.imported {
				continue
			}
			if problem := rule.check(o); problem != "" {
				violations = append(violations, fmt.Sprintf("%s %s %s", o.kind, o.ref(), problem))
			}
		}
	}
	if facts.baseline != nil {
		violations = append(violations, facts.baseline.violations()...)
	}
	sort.Strings(violations)
	return violations
}

// finalCheckMessage is the message of the Upgrade's conditions when the final check fails.
func finalCheckMessage(violations []string) string {
	shown, more := violations, ""
	if len(violations) > maxReportedViolations {
		shown = violations[:maxReportedViolations]
		more = fmt.Sprintf("; and %d more", len(violations)-maxReportedViolations)
	}
	return fmt.Sprintf("the Rancher-free check after the upgrade found %d problem(s): %s%s", len(violations), strings.Join(shown, "; "), more)
}

// gather reads the cluster with direct API calls, since the check runs once.
func (g *rancherFreeGate) gather(ctx context.Context, upgrade *harvesterv1.Upgrade) (finalCheckFacts, error) {
	var facts finalCheckFacts

	pods, err := g.client.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return facts, fmt.Errorf("failed to list pods: %w", err)
	}
	for i := range pods.Items {
		// A finished pod runs nothing.
		if phase := pods.Items[i].Status.Phase; phase != corev1.PodSucceeded && phase != corev1.PodFailed {
			facts.objects = append(facts.objects, newClusterObject("pod", &pods.Items[i]))
		}
	}
	validating, err := g.client.AdmissionregistrationV1().ValidatingWebhookConfigurations().List(ctx, metav1.ListOptions{})
	if err != nil {
		return facts, fmt.Errorf("failed to list validating webhook configurations: %w", err)
	}
	for i := range validating.Items {
		facts.objects = append(facts.objects, newClusterObject("ValidatingWebhookConfiguration", &validating.Items[i]))
	}
	mutating, err := g.client.AdmissionregistrationV1().MutatingWebhookConfigurations().List(ctx, metav1.ListOptions{})
	if err != nil {
		return facts, fmt.Errorf("failed to list mutating webhook configurations: %w", err)
	}
	for i := range mutating.Items {
		facts.objects = append(facts.objects, newClusterObject("MutatingWebhookConfiguration", &mutating.Items[i]))
	}
	apiServices, err := g.dynamic.Resource(apiServiceGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return facts, fmt.Errorf("failed to list APIServices: %w", err)
	}
	for i := range apiServices.Items {
		facts.objects = append(facts.objects, newClusterObject("APIService", &apiServices.Items[i]))
	}
	crds, err := g.dynamic.Resource(crdGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return facts, fmt.Errorf("failed to list CRDs: %w", err)
	}
	for i := range crds.Items {
		crd := newClusterObject("CRD", &crds.Items[i])
		crd.group, _, _ = unstructured.NestedString(crds.Items[i].Object, "spec", "group")
		facts.objects = append(facts.objects, crd)
	}
	nodes, err := g.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return facts, fmt.Errorf("failed to list nodes: %w", err)
	}
	for i := range nodes.Items {
		facts.objects = append(facts.objects, newClusterObject("node", &nodes.Items[i]))
	}

	_, err = g.client.AppsV1().Deployments("cattle-system").Get(ctx, "cattle-cluster-agent", metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return facts, fmt.Errorf("failed to get deployment cattle-system/cattle-cluster-agent: %w", err)
	}
	facts.imported = err == nil

	record, err := g.client.CoreV1().ConfigMaps(util.HarvesterSystemNamespaceName).Get(ctx, migrationRecordName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return facts, nil
	}
	if err != nil {
		return facts, fmt.Errorf("failed to get the migration record %s/%s: %w", util.HarvesterSystemNamespaceName, migrationRecordName, err)
	}
	// A record of another upgrade belongs to an earlier migration, such as the one before an
	// upgrade between two releases without Rancher, and its baseline is stale.
	if record.Data["upgrade"] != upgrade.Name {
		return facts, nil
	}
	baseline, err := g.gatherBaseline(ctx, upgrade, record.Data["baseline"], nodes.Items, pods.Items)
	if err != nil {
		return facts, err
	}
	facts.baseline = baseline
	return facts, nil
}

func (g *rancherFreeGate) gatherBaseline(ctx context.Context, upgrade *harvesterv1.Upgrade, text string, nodes []corev1.Node, pods []corev1.Pod) (*baselineComparison, error) {
	b := &baselineComparison{now: map[baselineKey]string{}, restoredVMs: sets.New[string](), haltedVMs: sets.New[string]()}
	b.before, b.unreadable = parseBaseline(text)

	for _, node := range nodes {
		b.now[baselineKey{kind: "node", subject: node.Name}] = string(node.UID)
	}
	vmis, err := g.dynamic.Resource(vmiGVR).Namespace("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list VMIs: %w", err)
	}
	for _, vmi := range vmis.Items {
		b.now[baselineKey{kind: "vmi", subject: vmi.GetNamespace() + "/" + vmi.GetName()}] = string(vmi.GetUID())
	}
	vms, err := g.dynamic.Resource(vmGVR).Namespace("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list VMs: %w", err)
	}
	for _, vm := range vms.Items {
		strategy, _, _ := unstructured.NestedString(vm.Object, "spec", "runStrategy")
		running, hasRunning, _ := unstructured.NestedBool(vm.Object, "spec", "running")
		if strategy == "Halted" || (hasRunning && !running) {
			b.haltedVMs.Insert(vm.GetNamespace() + "/" + vm.GetName())
		}
	}

	// The restore-VM ConfigMap maps each node to the comma-separated namespace/name of the VMs
	// that the upgrade stopped on it, as pkg/upgradehelper/vmlivemigratedetector writes it.
	restoreName := util.GetRestoreVMConfigMapName(upgrade.Name)
	restore, err := g.client.CoreV1().ConfigMaps(util.HarvesterSystemNamespaceName).Get(ctx, restoreName, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get ConfigMap %s/%s: %w", util.HarvesterSystemNamespaceName, restoreName, err)
	}
	if err == nil {
		for _, vmNames := range restore.Data {
			for _, vm := range strings.Split(vmNames, ",") {
				if vm = strings.TrimSpace(vm); vm != "" {
					b.restoredVMs.Insert(vm)
				}
			}
		}
	}

	// The migration lists the etcd members only when etcdctl worked then.
	hasEtcd := false
	for key := range b.before {
		hasEtcd = hasEtcd || key.kind == "etcd"
	}
	if hasEtcd {
		members, err := g.etcdMembers(ctx, pods)
		if err != nil {
			return nil, err
		}
		for key, id := range members {
			b.now[key] = id
		}
	}
	return b, nil
}

// etcdMembers lists the etcd members with etcdctl in the first running etcd pod, by name, that
// answers.
func (g *rancherFreeGate) etcdMembers(ctx context.Context, pods []corev1.Pod) (map[baselineKey]string, error) {
	var names []string
	for _, pod := range pods {
		if pod.Namespace == "kube-system" && pod.Labels["component"] == "etcd" && pod.Status.Phase == corev1.PodRunning {
			names = append(names, pod.Name)
		}
	}
	sort.Strings(names)

	var errs []error
	for _, name := range names {
		attemptCtx, cancel := context.WithTimeout(ctx, etcdExecTimeout)
		out, err := g.exec(attemptCtx, "kube-system", name, etcdMemberListCommand)
		cancel()
		if err == nil {
			return parseEtcdMembers(out), nil
		}
		errs = append(errs, fmt.Errorf("pod kube-system/%s: %w", name, err))
	}
	if len(errs) == 0 {
		return nil, errors.New("failed to list the etcd members: no running etcd pod")
	}
	return nil, fmt.Errorf("failed to list the etcd members: %w", errors.Join(errs...))
}

// parseEtcdMembers reads the simple output of etcdctl member list, whose fields are ID, STATUS,
// NAME, PEER ADDRS, CLIENT ADDRS and IS LEARNER. A member that has not started has no name, and
// is keyed unstarted-<ID>, as etcd_member_lines in package/upgrade/migrate_rancher.sh keys it.
func parseEtcdMembers(out string) map[baselineKey]string {
	members := map[baselineKey]string{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Split(line, ", ")
		if len(fields) < 3 {
			continue
		}
		name := fields[2]
		if name == "" {
			name = "unstarted-" + fields[0]
		}
		members[baselineKey{kind: "etcd", subject: name}] = fields[0]
	}
	return members
}
