package manifeststest

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/harvester/harvester/pkg/installer/config"
)

// The test binary doubles as kubectl, helm and curl for the scripts under test. TestMain runs the
// fake when the binary starts under one of those names with stateEnv set. The fake cluster keeps
// each object as a JSON file under the state directory, logs every change, and plays the
// controllers that the scripts wait for:
//   - SUC records a Plan's hash and labels each node that the Plan selects;
//   - while a ManagedChart controller runs (Rancher's in the app=rancher pods, or Harvester's),
//     fleet reports a ManagedChart as deployed, moves its mcc-* Bundle, and renders the Ingress of
//     the harvester chart;
//   - while Rancher runs, its catalog controller downloads a ClusterRepo that is forced to;
//   - Harvester's setting controller points the TLSStore at its certificate;
//   - a Deployment scaled to 0 loses its pods, unless Rancher's scale-available controller, which
//     runs while app=rancher pods do, scales it back to its management.cattle.io/scale-available
//     count;
//   - deletion follows the API server: an object with finalizers waits for them, the garbage
//     collector deletes or orphans its dependents, a CRD takes its objects with it and a
//     Namespace its content, and the CAPI conversion webhook stops with capi-controller-manager;
//   - helm-controller upgrades the release of a HelmChart whose spec changed, and the charts it
//     deploys act: the ManagedChart controller adopts the mcc-* Bundles, fleet with bootstrap on
//     takes over fleet-local/local, and SUC keeps running.
//
// The binary also stands in for harvester-installer, and renders with the installer's own code.
const stateEnv = "FAKE_CLUSTER_STATE"

var resourceAliases = map[string]string{
	"apiservice":                             "apiservices",
	"apiservices.apiregistration.k8s.io":     "apiservices",
	"cm":                                     "configmaps",
	"configmap":                              "configmaps",
	"crd":                                    "customresourcedefinitions",
	"clusterrole":                            "clusterroles",
	"clusterroles.rbac.authorization.k8s.io": "clusterroles",
	"clusterrolebinding":                     "clusterrolebindings",
	"clusterrolebindings.rbac.authorization.k8s.io": "clusterrolebindings",
	"priorityclass":                  "priorityclasses.scheduling.k8s.io",
	"deploy":                         "deployments",
	"deployment":                     "deployments",
	"deployments.apps":               "deployments",
	"helmchart":                      "helmcharts.helm.cattle.io",
	"helmcharts":                     "helmcharts.helm.cattle.io",
	"ingress":                        "ingresses",
	"ingresses.networking.k8s.io":    "ingresses",
	"managedchart":                   "managedcharts.management.cattle.io",
	"managedcharts":                  "managedcharts.management.cattle.io",
	"mutatingwebhookconfiguration":   "mutatingwebhookconfigurations",
	"namespace":                      "namespaces",
	"node":                           "nodes",
	"ns":                             "namespaces",
	"pod":                            "pods",
	"sc":                             "storageclasses",
	"secret":                         "secrets",
	"service":                        "services",
	"setting.harvesterhci.io":        "settings.harvesterhci.io",
	"setting.longhorn.io":            "settings.longhorn.io",
	"storageclass":                   "storageclasses",
	"svc":                            "services",
	"validatingwebhookconfiguration": "validatingwebhookconfigurations",
}

// kindResources maps "group/Kind" of a manifest to its resource.
var kindResources = map[string]string{
	"/ConfigMap":                        "configmaps",
	"/Secret":                           "secrets",
	"/Service":                          "services",
	"/Namespace":                        "namespaces",
	"scheduling.k8s.io/PriorityClass":   "priorityclasses.scheduling.k8s.io",
	"apps/Deployment":                   "deployments",
	"helm.cattle.io/HelmChart":          "helmcharts.helm.cattle.io",
	"management.cattle.io/ManagedChart": "managedcharts.management.cattle.io",
	"networking.k8s.io/Ingress":         "ingresses",
	"upgrade.cattle.io/Plan":            "plans.upgrade.cattle.io",
}

var clusterScoped = map[string]bool{
	"apiservices":                       true,
	"clusterrolebindings":               true,
	"clusterroles":                      true,
	"priorityclasses.scheduling.k8s.io": true,
	"clusters.management.cattle.io":     true,
	"customresourcedefinitions":         true,
	"mutatingwebhookconfigurations":     true,
	"namespaces":                        true,
	"nodes":                             true,
	"settings.harvesterhci.io":          true,
	"storageclasses":                    true,
	"users.management.cattle.io":        true,
	"validatingwebhookconfigurations":   true,
}

const (
	helmReleases  = "helmreleases"
	helmCharts    = "helmcharts.helm.cattle.io"
	fleetBundles  = "bundles.fleet.cattle.io"
	fleetClusters = "clusters.fleet.cattle.io"
	tlsStores     = "tlsstores.traefik.io"
	managedCharts = "managedcharts.management.cattle.io"
	plans         = "plans.upgrade.cattle.io"
)

type object = map[string]any

type fakeCluster struct {
	dir string
}

// mutation is one line of the change log.
type mutation struct {
	Tool      string          `json:"tool"`
	Verb      string          `json:"verb"`
	Resource  string          `json:"resource"`
	Namespace string          `json:"namespace,omitempty"`
	Name      string          `json:"name"`
	Args      []string        `json:"args"`
	Body      json.RawMessage `json:"body,omitempty"`
}

func canonical(resource string) string {
	if r, ok := resourceAliases[resource]; ok {
		return r
	}
	return resource
}

func (c *fakeCluster) objectPath(resource, namespace, name string) string {
	if clusterScoped[resource] || namespace == "" {
		namespace = "_"
	}
	return filepath.Join(c.dir, "objects", resource, namespace, name+".json")
}

func (c *fakeCluster) installed(resource string) bool {
	_, err := os.Stat(filepath.Join(c.dir, "types", resource))
	return err == nil
}

func (c *fakeCluster) install(resource string) {
	must(os.MkdirAll(filepath.Join(c.dir, "types"), 0o755))
	must(os.WriteFile(filepath.Join(c.dir, "types", resource), nil, 0o644))
}

func (c *fakeCluster) get(resource, namespace, name string) (object, bool) {
	b, err := os.ReadFile(c.objectPath(resource, namespace, name))
	if err != nil {
		return nil, false
	}
	obj := object{}
	must(json.Unmarshal(b, &obj))
	return obj, true
}

func (c *fakeCluster) put(resource string, obj object) {
	c.install(resource)
	meta := mapAt(obj, "metadata")
	p := c.objectPath(resource, str(meta["namespace"]), str(meta["name"]))
	must(os.MkdirAll(filepath.Dir(p), 0o755))
	b, err := json.MarshalIndent(obj, "", "  ")
	must(err)
	must(os.WriteFile(p, b, 0o644))
}

func (c *fakeCluster) remove(resource, namespace, name string) bool {
	return os.Remove(c.objectPath(resource, namespace, name)) == nil
}

func (c *fakeCluster) list(resource, namespace string) []object {
	root := filepath.Join(c.dir, "objects", resource)
	var dirs []string
	if namespace != "" && !clusterScoped[resource] {
		dirs = []string{filepath.Join(root, namespace)}
	} else {
		entries, _ := os.ReadDir(root)
		for _, e := range entries {
			dirs = append(dirs, filepath.Join(root, e.Name()))
		}
	}
	var items []object
	for _, d := range dirs {
		files, _ := filepath.Glob(filepath.Join(d, "*.json"))
		sort.Strings(files)
		for _, f := range files {
			b, err := os.ReadFile(f)
			must(err)
			obj := object{}
			must(json.Unmarshal(b, &obj))
			items = append(items, obj)
		}
	}
	return items
}

// record logs a change. It fails the change instead when the change is the one that the file
// fail-at names, counting from 1, which is how the tests crash a script at a chosen point.
func (c *fakeCluster) record(m mutation) error {
	countFile := filepath.Join(c.dir, "mutation-count")
	b, _ := os.ReadFile(countFile)
	count, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	count++
	must(os.WriteFile(countFile, []byte(strconv.Itoa(count)), 0o644))
	if b, err := os.ReadFile(filepath.Join(c.dir, "fail-at")); err == nil {
		if n, _ := strconv.Atoi(strings.TrimSpace(string(b))); n == count {
			return fmt.Errorf("injected failure at change %d", count)
		}
	}
	line, err := json.Marshal(m)
	must(err)
	f, err := os.OpenFile(filepath.Join(c.dir, "mutations.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	must(err)
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	must(err)
	return nil
}

func (c *fakeCluster) nodeAction(format string, args ...any) {
	f, err := os.OpenFile(filepath.Join(c.dir, "node-actions.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	must(err)
	defer f.Close()
	_, err = fmt.Fprintf(f, format+"\n", args...)
	must(err)
}

func (c *fakeCluster) flag(name string) bool {
	_, err := os.Stat(filepath.Join(c.dir, "flags", name))
	return err == nil
}

func (c *fakeCluster) setFlag(name, value string) {
	must(os.MkdirAll(filepath.Join(c.dir, "flags"), 0o755))
	must(os.WriteFile(filepath.Join(c.dir, "flags", name), []byte(value), 0o644))
}

func (c *fakeCluster) flagValue(name string) string {
	b, _ := os.ReadFile(filepath.Join(c.dir, "flags", name))
	return string(b)
}

// runFake is the entry point of the fake tools.
func runFake(dir, tool string, args []string) int {
	c := &fakeCluster{dir: dir}
	f, err := os.OpenFile(filepath.Join(dir, "calls.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err == nil {
		fmt.Fprintf(f, "%s %s\n", tool, strings.Join(args, " "))
		f.Close()
	}
	var out string
	switch tool {
	case "kubectl":
		out, err = c.kubectl(args)
	case "helm":
		out, err = c.helm(args)
	case "curl":
		return c.curl(args)
	case "harvester-installer":
		out, err = renderSystemCharts(args)
	default:
		err = fmt.Errorf("unknown tool %s", tool)
	}
	fmt.Print(out)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

type kubectlArgs struct {
	pos            []string
	namespace      string
	all            bool
	output         string
	ignoreNotFound bool
	files          []string
	patchType      string
	patch          string
	patchFile      string
	replicas       string
	dryRun         string
	cascade        string
}

func parseKubectl(args []string) (*kubectlArgs, error) {
	k := &kubectlArgs{}
	value := func(i *int, a string) string {
		if v, ok := strings.CutPrefix(a, "="); ok {
			return v
		}
		*i++
		if *i < len(args) {
			return args[*i]
		}
		return ""
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return k, nil
		case a == "-n" || strings.HasPrefix(a, "--namespace"):
			k.namespace = value(&i, strings.TrimPrefix(strings.TrimPrefix(a, "--namespace"), "-n"))
		case a == "-A" || a == "--all-namespaces":
			k.all = true
		case a == "-o" || strings.HasPrefix(a, "--output"):
			k.output = value(&i, strings.TrimPrefix(strings.TrimPrefix(a, "--output"), "-o"))
		case strings.HasPrefix(a, "-o"):
			k.output = strings.TrimPrefix(strings.TrimPrefix(a, "-o"), "=")
		case a == "--ignore-not-found" || a == "--ignore-not-found=true":
			k.ignoreNotFound = true
		case a == "-f" || strings.HasPrefix(a, "--filename"):
			k.files = append(k.files, value(&i, strings.TrimPrefix(strings.TrimPrefix(a, "--filename"), "-f")))
		case strings.HasPrefix(a, "--type"):
			k.patchType = value(&i, strings.TrimPrefix(a, "--type"))
		case strings.HasPrefix(a, "--patch-file"):
			k.patchFile = value(&i, strings.TrimPrefix(a, "--patch-file"))
		case a == "-p" || strings.HasPrefix(a, "--patch"):
			k.patch = value(&i, strings.TrimPrefix(strings.TrimPrefix(a, "--patch"), "-p"))
		case strings.HasPrefix(a, "--replicas"):
			k.replicas = value(&i, strings.TrimPrefix(a, "--replicas"))
		case strings.HasPrefix(a, "--dry-run"):
			k.dryRun = strings.TrimPrefix(a, "--dry-run=")
		case strings.HasPrefix(a, "--cascade="):
			k.cascade = strings.TrimPrefix(a, "--cascade=")
		case a == "--wait=false":
		case a == "--overwrite" || a == "--overwrite=true" || a == "--wait" || a == "--wait=true" || a == "-w" || strings.HasPrefix(a, "--watch"):
		case strings.HasPrefix(a, "-"):
			return nil, fmt.Errorf("fake kubectl: unsupported flag %s", a)
		default:
			k.pos = append(k.pos, a)
		}
	}
	return k, nil
}

// target splits "resource name..." or "resource/name" positional arguments.
func target(pos []string) (string, []string) {
	if len(pos) == 0 {
		return "", nil
	}
	if r, n, ok := strings.Cut(pos[0], "/"); ok {
		return canonical(r), []string{n}
	}
	return canonical(pos[0]), pos[1:]
}

func (c *fakeCluster) kubectl(args []string) (string, error) {
	k, err := parseKubectl(args)
	if err != nil {
		return "", err
	}
	if len(k.pos) == 0 {
		return "", fmt.Errorf("fake kubectl: no verb")
	}
	verb := k.pos[0]
	resource, names := target(k.pos[1:])
	if verb == "get" || verb == "patch" || verb == "delete" {
		if err := c.conversionDown(resource); err != nil {
			return "", err
		}
	}
	switch verb {
	case "get":
		return c.kubectlGet(k, k.pos[1], resource, names)
	case "create", "replace", "apply":
		return c.kubectlWrite(verb, k, args)
	case "patch":
		return c.kubectlPatch(k, resource, names, args)
	case "annotate", "label":
		if k.dryRun == "server" {
			return c.dryRunUpdate()
		}
		return c.kubectlMeta(verb, k, resource, names, args)
	case "delete":
		return c.kubectlDelete(k, resource, names, args)
	case "scale":
		return c.kubectlScale(k, resource, names, args)
	case "rollout":
		return "", nil
	case "exec":
		if _, ok := c.get("pods", k.namespace, k.pos[1]); !ok {
			return "", fmt.Errorf("Error from server (NotFound): pods %q not found", k.pos[1])
		}
		if c.flag("etcdctl-fails") {
			return "", fmt.Errorf("etcdctl: connection refused")
		}
		return c.flagValue("etcd-members"), nil
	}
	return "", fmt.Errorf("fake kubectl: unsupported verb %s", verb)
}

func (c *fakeCluster) kubectlGet(k *kubectlArgs, typed, resource string, names []string) (string, error) {
	if !c.installed(resource) {
		return "", fmt.Errorf("error: the server doesn't have a resource type %q", typed)
	}
	if len(names) == 0 {
		namespace := k.namespace
		if k.all {
			namespace = ""
		}
		items := c.list(resource, namespace)
		if resource == "apiservices" {
			items = append(items, c.localAPIServices(items)...)
		}
		if items == nil {
			items = []object{}
		}
		return format(k.output, object{"apiVersion": "v1", "kind": "List", "items": items}, resource)
	}
	obj, ok := c.get(resource, k.namespace, names[0])
	if !ok {
		if k.ignoreNotFound {
			return "", nil
		}
		return "", fmt.Errorf("Error from server (NotFound): %s %q not found", resource, names[0])
	}
	return format(k.output, obj, resource)
}

// localAPIServices are the Local APIServices that kube-apiserver registers for the group of each
// custom resource type, such as v1.helm.cattle.io. They have no service.
func (c *fakeCluster) localAPIServices(stored []object) []object {
	seen := map[string]bool{}
	for _, s := range stored {
		seen[str(mapAt(s, "metadata")["name"])] = true
	}
	types, _ := os.ReadDir(filepath.Join(c.dir, "types"))
	var local []object
	for _, t := range types {
		_, group, ok := strings.Cut(t.Name(), ".")
		if !ok || strings.HasSuffix(group, ".k8s.io") || seen["v1."+group] {
			continue
		}
		seen["v1."+group] = true
		local = append(local, object{"apiVersion": "apiregistration.k8s.io/v1", "kind": "APIService",
			"metadata": object{"name": "v1." + group},
			"spec":     object{"group": group, "version": "v1", "service": nil}})
	}
	return local
}

func format(output string, obj object, resource string) (string, error) {
	switch {
	case output == "json" || output == "yaml": // JSON is YAML too.
		b, err := json.MarshalIndent(obj, "", "  ")
		return string(b) + "\n", err
	case strings.HasPrefix(output, "jsonpath="):
		return jsonpath(obj, strings.Trim(strings.TrimPrefix(output, "jsonpath="), "'")), nil
	case output == "name":
		return resource + "/" + str(mapAt(obj, "metadata")["name"]) + "\n", nil
	case output == "":
		return "NAME\n" + str(mapAt(obj, "metadata")["name"]) + "\n", nil
	}
	return "", fmt.Errorf("fake kubectl: unsupported output %s", output)
}

// jsonpath evaluates the {.a.b} expressions of kubectl, without filters.
func jsonpath(obj object, expr string) string {
	path := strings.TrimSuffix(strings.TrimPrefix(expr, "{."), "}")
	var cur any = obj
	for _, key := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = m[key]
	}
	switch v := cur.(type) {
	case nil:
		return ""
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

func (c *fakeCluster) readManifest(file string) (object, string, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, "", err
	}
	j, err := yaml.YAMLToJSON(b)
	if err != nil {
		return nil, "", err
	}
	obj := object{}
	if err := json.Unmarshal(j, &obj); err != nil {
		return nil, "", err
	}
	group, _, _ := strings.Cut(str(obj["apiVersion"]), "/")
	if !strings.Contains(str(obj["apiVersion"]), "/") {
		group = ""
	}
	resource, ok := kindResources[group+"/"+str(obj["kind"])]
	if !ok {
		return nil, "", fmt.Errorf("fake kubectl: unknown kind %s %s", obj["apiVersion"], obj["kind"])
	}
	return obj, resource, nil
}

func (c *fakeCluster) kubectlWrite(verb string, k *kubectlArgs, args []string) (string, error) {
	if len(k.files) != 1 {
		return "", fmt.Errorf("fake kubectl %s: want one -f", verb)
	}
	obj, resource, err := c.readManifest(k.files[0])
	if err != nil {
		return "", err
	}
	if !c.installed(resource) {
		return "", fmt.Errorf("error: resource mapping not found for kind %q", obj["kind"])
	}
	meta := mapAt(obj, "metadata")
	namespace, name := str(meta["namespace"]), str(meta["name"])
	if namespace == "" && !clusterScoped[resource] {
		namespace = k.namespace
		meta["namespace"] = namespace
	}
	before, exists := c.get(resource, namespace, name)
	switch {
	case verb == "create" && exists:
		return "", fmt.Errorf("Error from server (AlreadyExists): %s %q already exists", resource, name)
	case verb == "replace" && !exists:
		return "", fmt.Errorf("Error from server (NotFound): %s %q not found", resource, name)
	}
	after := obj
	if exists {
		if verb == "apply" {
			after = mergePatch(deepCopy(before), obj).(object)
		} else if status, ok := before["status"]; ok {
			after["status"] = status
		}
		keepServerMeta(before, after)
	}
	body, _ := json.Marshal(obj)
	if err := c.record(mutation{Tool: "kubectl", Verb: verb, Resource: resource, Namespace: namespace, Name: name, Args: args, Body: body}); err != nil {
		return "", err
	}
	c.store(resource, before, after)
	return fmt.Sprintf("%s/%s %s\n", resource, name, map[string]string{"create": "created", "replace": "replaced", "apply": "configured"}[verb]), nil
}

func (c *fakeCluster) kubectlPatch(k *kubectlArgs, resource string, names []string, args []string) (string, error) {
	if len(names) != 1 {
		return "", fmt.Errorf("fake kubectl patch: want one name")
	}
	before, ok := c.get(resource, k.namespace, names[0])
	if !ok {
		return "", fmt.Errorf("Error from server (NotFound): %s %q not found", resource, names[0])
	}
	raw := []byte(k.patch)
	if k.patchFile != "" {
		var err error
		if raw, err = os.ReadFile(k.patchFile); err != nil {
			return "", err
		}
	}
	j, err := yaml.YAMLToJSON(raw)
	if err != nil {
		return "", err
	}
	var patch any
	if err := json.Unmarshal(j, &patch); err != nil {
		return "", err
	}
	var after object
	switch k.patchType {
	case "merge", "strategic":
		after = mergePatch(deepCopy(before), patch).(object)
	case "json":
		ops, _ := patch.([]any)
		if after, err = jsonPatch(deepCopy(before).(object), ops); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("fake kubectl patch: unsupported type %q", k.patchType)
	}
	if err := c.record(mutation{Tool: "kubectl", Verb: "patch", Resource: resource, Namespace: k.namespace, Name: names[0], Args: args, Body: j}); err != nil {
		return "", err
	}
	c.store(resource, before, after)
	c.finishDeletion(resource, after)
	return fmt.Sprintf("%s/%s patched\n", resource, names[0]), nil
}

func (c *fakeCluster) kubectlMeta(verb string, k *kubectlArgs, resource string, names []string, args []string) (string, error) {
	if len(names) < 2 {
		return "", fmt.Errorf("fake kubectl %s: want a name and key=value", verb)
	}
	before, ok := c.get(resource, k.namespace, names[0])
	if !ok {
		return "", fmt.Errorf("Error from server (NotFound): %s %q not found", resource, names[0])
	}
	field := map[string]string{"annotate": "annotations", "label": "labels"}[verb]
	values := object{}
	for _, kv := range names[1:] {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			values[strings.TrimSuffix(kv, "-")] = nil
			continue
		}
		values[key] = value
	}
	patch := object{"metadata": object{field: values}}
	body, _ := json.Marshal(patch)
	if err := c.record(mutation{Tool: "kubectl", Verb: verb, Resource: resource, Namespace: k.namespace, Name: names[0], Args: args, Body: body}); err != nil {
		return "", err
	}
	c.store(resource, before, mergePatch(deepCopy(before), patch).(object))
	return fmt.Sprintf("%s/%s %sed\n", resource, names[0], verb), nil
}

func (c *fakeCluster) kubectlDelete(k *kubectlArgs, resource string, names []string, args []string) (string, error) {
	if !c.installed(resource) {
		return "", fmt.Errorf("error: the server doesn't have a resource type %q", resource)
	}
	out := ""
	for _, name := range names {
		if _, ok := c.get(resource, k.namespace, name); !ok {
			if k.ignoreNotFound {
				continue
			}
			return out, fmt.Errorf("Error from server (NotFound): %s %q not found", resource, name)
		}
		if err := c.record(mutation{Tool: "kubectl", Verb: "delete", Resource: resource, Namespace: k.namespace, Name: name, Args: args}); err != nil {
			return out, err
		}
		obj, _ := c.get(resource, k.namespace, name)
		c.deleteObject(resource, obj, k.cascade)
		out += fmt.Sprintf("%s %q deleted\n", resource, name)
	}
	return out, nil
}

func (c *fakeCluster) kubectlScale(k *kubectlArgs, resource string, names []string, args []string) (string, error) {
	if resource != "deployments" || len(names) != 1 {
		return "", fmt.Errorf("fake kubectl scale: want one deployment")
	}
	before, ok := c.get(resource, k.namespace, names[0])
	if !ok {
		return "", fmt.Errorf("Error from server (NotFound): deployments %q not found", names[0])
	}
	replicas, err := strconv.Atoi(k.replicas)
	if err != nil {
		return "", fmt.Errorf("fake kubectl scale: bad --replicas %q", k.replicas)
	}
	if err := c.record(mutation{Tool: "kubectl", Verb: "scale", Resource: resource, Namespace: k.namespace, Name: names[0], Args: args, Body: []byte(k.replicas)}); err != nil {
		return "", err
	}
	after := deepCopy(before).(object)
	mapAt(after, "spec")["replicas"] = float64(replicas)
	if count, ok := mapAt(mapAt(after, "metadata"), "annotations")["management.cattle.io/scale-available"].(string); ok && c.rancherRuns() {
		// Rancher's controller (rancher@v2.15.3 pkg/controllers/dashboard/scaleavailable) puts the
		// replicas back before the pods go.
		n, _ := strconv.Atoi(count)
		mapAt(after, "spec")["replicas"] = float64(n)
		c.put(resource, after)
		return fmt.Sprintf("deployment.apps/%s scaled\n", names[0]), nil
	}
	c.put(resource, after)
	if replicas == 0 {
		for _, pod := range c.list("pods", k.namespace) {
			if mapAt(mapAt(pod, "metadata"), "labels")["app"] == names[0] {
				c.remove("pods", k.namespace, str(mapAt(pod, "metadata")["name"]))
			}
		}
	}
	return fmt.Sprintf("deployment.apps/%s scaled\n", names[0]), nil
}

// managedChartControllerRuns tells whether Rancher's or Harvester's ManagedChart controller runs.
func (c *fakeCluster) managedChartControllerRuns() bool {
	controller, _ := c.get("deployments", "harvester-system", "harvester-managedchart-controller")
	available, _ := mapAt(controller, "status")["availableReplicas"].(float64)
	return c.rancherRuns() || available > 0
}

// rancherRuns tells whether a Rancher pod runs, and with it Rancher's controllers.
func (c *fakeCluster) rancherRuns() bool {
	for _, pod := range c.list("pods", "cattle-system") {
		if mapAt(mapAt(pod, "metadata"), "labels")["app"] == "rancher" {
			return true
		}
	}
	return false
}

// dryRunUpdate answers a server-side dry run of a namespace update, which fails while a webhook
// configuration points at a rancher-webhook that is gone.
func (c *fakeCluster) dryRunUpdate() (string, error) {
	_, release := c.get(helmReleases, "cattle-system", "rancher-webhook")
	for _, resource := range []string{"validatingwebhookconfigurations", "mutatingwebhookconfigurations"} {
		if _, ok := c.get(resource, "", "rancher.cattle.io"); ok && !release {
			return "", fmt.Errorf("Error from server (InternalError): failed calling webhook \"rancher.cattle.io.namespaces\": service \"rancher-webhook\" not found")
		}
	}
	return "namespace/default labeled (server dry run)\n", nil
}

// store writes an object and lets the fake controllers react to the change.
func (c *fakeCluster) store(resource string, before, after object) {
	meta := mapAt(after, "metadata")
	if meta["uid"] == nil {
		meta["uid"] = fmt.Sprintf("uid-%s-%s", strings.ReplaceAll(resource, ".", "-"), meta["name"])
	}
	if !reflect.DeepEqual(before["spec"], after["spec"]) || before == nil {
		gen, _ := meta["generation"].(float64)
		meta["generation"] = gen + 1
	}
	c.put(resource, after)
	switch resource {
	case managedCharts:
		c.fleet(after)
	case plans:
		c.suc(after)
	case helmCharts:
		c.helmController(before, after)
	case "settings.harvesterhci.io":
		c.settingController(before, after)
	case "clusterrepos.catalog.cattle.io":
		if c.rancherRuns() {
			mapAt(after, "status")["downloadTime"] = mapAt(after, "spec")["forceUpdate"]
			c.put(resource, after)
		}
	}
}

// fleet deploys a ManagedChart at once. The harvester chart of the target version has the
// Ingress that its ingress.enabled value turns on, which is true by default.
func (c *fakeCluster) fleet(chart object) {
	if !c.managedChartControllerRuns() {
		return
	}
	meta := mapAt(chart, "metadata")
	status := mapAt(chart, "status")
	if status["observedGeneration"] != meta["generation"] {
		// The controller renders a new Bundle, and fleet deploys it.
		name := "mcc-" + str(meta["name"])
		if bundle, ok := c.get("bundles.fleet.cattle.io", "fleet-local", name); ok {
			bm := mapAt(bundle, "metadata")
			gen, _ := bm["generation"].(float64)
			bm["generation"] = gen + 1
			c.put("bundles.fleet.cattle.io", bundle)
			for _, bd := range c.list("bundledeployments.fleet.cattle.io", "") {
				if mapAt(mapAt(bd, "metadata"), "labels")["fleet.cattle.io/bundle-name"] == name {
					mapAt(bd, "spec")["deploymentID"] = fmt.Sprintf("s-%s:%v", name, gen+1)
					c.put("bundledeployments.fleet.cattle.io", bd)
				}
			}
		}
	}
	status["observedGeneration"] = meta["generation"]
	status["summary"] = object{"ready": float64(1)}
	status["unavailable"] = float64(0)
	c.put(managedCharts, chart)
	spec := mapAt(chart, "spec")
	if meta["name"] != "harvester" || spec["paused"] == true {
		return
	}
	enabled := false
	if spec["version"] == c.flagValue("target-chart-version") {
		c.ingressCertificate()
		enabled = true
		if v, ok := mapAt(mapAt(spec, "values"), "ingress")["enabled"].(bool); ok {
			enabled = v
		}
	}
	if !enabled {
		c.remove("ingresses", "harvester-system", "harvester")
		return
	}
	c.put("ingresses", object{
		"apiVersion": "networking.k8s.io/v1", "kind": "Ingress",
		"metadata": object{"name": "harvester", "namespace": "harvester-system"},
	})
}

// ingressCertificate plays the ingress certificate controller of the target version's Harvester,
// which issues tls-harvester-ingress from tls-harvester-ingress-ca and creates that CA when it is
// missing. The flag no-ingress-certificate stops it.
func (c *fakeCluster) ingressCertificate() {
	if c.flag("no-ingress-certificate") {
		return
	}
	if _, ok := c.get("secrets", "cattle-system", "tls-harvester-ingress-ca"); !ok {
		c.put("secrets", object{"apiVersion": "v1", "kind": "Secret", "type": "kubernetes.io/tls",
			"metadata": object{"name": "tls-harvester-ingress-ca", "namespace": "cattle-system"},
			"data":     object{"tls.crt": base64.StdEncoding.EncodeToString([]byte("harvester CA")), "tls.key": "a2V5"}})
	}
	if _, ok := c.get("secrets", "cattle-system", "tls-harvester-ingress"); !ok {
		c.put("secrets", object{"apiVersion": "v1", "kind": "Secret", "type": "kubernetes.io/tls",
			"metadata": object{"name": "tls-harvester-ingress", "namespace": "cattle-system"}})
	}
}

// suc runs a Plan on every node it selects that has not run this hash yet, unless the flag
// suc-stopped is set.
func (c *fakeCluster) suc(plan object) {
	if c.flag("suc-stopped") {
		return
	}
	meta, spec := mapAt(plan, "metadata"), mapAt(plan, "spec")
	b, _ := json.Marshal(spec)
	hash := fmt.Sprintf("%x", sha256.Sum256(b))[:16]
	status := mapAt(plan, "status")
	status["latestHash"] = hash
	status["latestVersion"] = spec["version"]
	c.put(plans, plan)
	label := "plan.upgrade.cattle.io/" + str(meta["name"])
	selector := mapAt(mapAt(spec, "nodeSelector"), "matchLabels")
	for _, node := range c.list("nodes", "") {
		labels := mapAt(mapAt(node, "metadata"), "labels")
		selected := true
		for k, v := range selector {
			if labels[k] != v {
				selected = false
			}
		}
		if !selected || labels[label] == hash {
			continue
		}
		name := str(mapAt(node, "metadata")["name"])
		c.nodeAction("%s ran on %s", meta["name"], name)
		labels[label] = hash
		c.put("nodes", node)
	}
}

// settingController reapplies the TLSStore when the ssl-certificates Setting changes. Only the
// target version's Harvester points it at tls-harvester-ingress.
func (c *fakeCluster) settingController(before, after object) {
	if str(mapAt(after, "metadata")["name"]) != "ssl-certificates" {
		return
	}
	key := "harvesterhci.io/upgrade-patched"
	if before != nil && mapAt(mapAt(before, "metadata"), "annotations")[key] == mapAt(mapAt(after, "metadata"), "annotations")[key] {
		return
	}
	chart, _ := c.get(managedCharts, "fleet-local", "harvester")
	if mapAt(chart, "spec")["version"] != c.flagValue("target-chart-version") {
		return
	}
	secret := "tls-harvester-ingress"
	if str(after["value"]) != "" {
		secret = "tls-ingress"
	}
	c.put(tlsStores, object{
		"apiVersion": "traefik.io/v1alpha1", "kind": "TLSStore",
		"metadata": object{"name": "default", "namespace": "cattle-system"},
		"spec":     object{"defaultCertificate": object{"secretName": secret}},
	})
}

func (c *fakeCluster) helm(args []string) (string, error) {
	var pos []string
	namespace := ""
	noHooks, jsonOut := false, false
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-n" || a == "--namespace":
			i++
			namespace = args[i]
		case a == "--no-hooks":
			noHooks = true
		case a == "-a" || a == "--all" || a == "-o" && i+1 < len(args) && args[i+1] == "json":
			if a == "-o" {
				i++
				jsonOut = true
			}
		case strings.HasPrefix(a, "-"):
			return "", fmt.Errorf("fake helm: unsupported flag %s", a)
		default:
			pos = append(pos, a)
		}
	}
	if len(pos) < 2 {
		return "", fmt.Errorf("fake helm: want a command and a release")
	}
	release := pos[len(pos)-1]
	obj, ok := c.get(helmReleases, namespace, release)
	switch strings.Join(pos[:len(pos)-1], " ") {
	case "status":
		if !ok {
			return "", fmt.Errorf("Error: release: not found")
		}
		revision, status, _ := releaseState(obj)
		if jsonOut {
			// helm v4, which the upgrade image ships, prints no chart here.
			b, _ := json.Marshal(object{"name": release, "namespace": namespace, "version": revision,
				"info": object{"status": status}, "manifest": "", "apply_method": "ssa"})
			return string(b) + "\n", nil
		}
		return "STATUS: " + status + "\n", nil
	case "get metadata":
		if !ok {
			return "", fmt.Errorf("Error: release: not found")
		}
		revision, status, version := releaseState(obj)
		b, _ := json.Marshal(object{"name": release, "chart": obj["chart"], "version": version, "appVersion": version,
			"namespace": namespace, "revision": revision, "status": status, "deployedAt": "2026-11-28T18:23:30Z"})
		return string(b) + "\n", nil
	case "get values":
		if !ok {
			return "", fmt.Errorf("Error: release: not found")
		}
		b, _ := json.Marshal(obj["values"])
		return string(b) + "\n", nil
	case "uninstall":
		if !ok {
			return "", fmt.Errorf("Error: uninstall: Release not loaded: %s: release: not found", release)
		}
		if err := c.record(mutation{Tool: "helm", Verb: "uninstall", Resource: helmReleases, Namespace: namespace, Name: release, Args: args}); err != nil {
			return "", err
		}
		if !noHooks {
			c.nodeAction("helm ran the hooks of %s/%s", namespace, release)
		}
		// The release takes the objects of its manifest with it.
		for _, r := range anyList(obj["resources"]) {
			ref, _ := r.(map[string]any)
			if o, ok := c.get(str(ref["resource"]), str(ref["namespace"]), str(ref["name"])); ok {
				c.deleteObject(str(ref["resource"]), o, "")
			}
		}
		c.remove(helmReleases, namespace, release)
		return fmt.Sprintf("release %q uninstalled\n", release), nil
	}
	return "", fmt.Errorf("fake helm: unsupported command %v", pos)
}

// curl answers https://<VIP>/... as traefik would: the backend is the harvester Ingress, else
// rancher-expose, and the certificate is the TLSStore's default.
func (c *fakeCluster) curl(args []string) int {
	var url, writeOut, caFile string
	insecure := false
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "-o", "--max-time", "--connect-timeout":
			i++
		case "-w", "--write-out":
			i++
			writeOut = args[i]
		case "--cacert":
			i++
			caFile = args[i]
		case "-k", "--insecure":
			insecure = true
		case "-s", "-S", "-f", "-L", "-sS", "-sf", "-sSf", "-sfL", "-sSfL":
		default:
			url = a
		}
	}
	code := "404"
	vipConfig, _ := c.get("configmaps", "harvester-system", "vip")
	vip := str(mapAt(vipConfig, "data")["ip"])
	path, onVIP := strings.CutPrefix(url, "https://"+vip)
	_, harvester := c.get("ingresses", "harvester-system", "harvester")
	_, rancher := c.get("ingresses", "cattle-system", "rancher-expose")
	if !onVIP || (!harvester && !rancher) {
		fmt.Print(strings.ReplaceAll(writeOut, "%{http_code}", "000"))
		return 7
	}
	if !insecure {
		store, ok := c.get(tlsStores, "cattle-system", "default")
		served := "tls-rancher-internal"
		if ok {
			served = str(mapAt(mapAt(store, "spec"), "defaultCertificate")["secretName"])
		}
		// Without the Secret, traefik serves its own self-signed certificate.
		_, leaf := c.get("secrets", "cattle-system", served)
		issuers := map[string]string{"tls-rancher-internal": "tls-rancher-internal-ca", "tls-harvester-ingress": "tls-harvester-ingress-ca"}
		ca, _ := c.get("secrets", "cattle-system", issuers[served])
		if !leaf {
			ca = nil
		}
		want, _ := base64.StdEncoding.DecodeString(str(mapAt(ca, "data")["tls.crt"]))
		got, err := os.ReadFile(caFile)
		if err != nil || len(want) == 0 || strings.TrimSpace(string(got)) != strings.TrimSpace(string(want)) {
			fmt.Print(strings.ReplaceAll(writeOut, "%{http_code}", "000"))
			return 60
		}
	}
	switch {
	case path == "/dashboard/" || strings.HasPrefix(path, "/dashboard/"):
		code = "200"
	case strings.HasPrefix(path, "/v1/harvester/"):
		code = "401"
	}
	fmt.Print(strings.ReplaceAll(writeOut, "%{http_code}", code))
	return 0
}

// mergePatch applies an RFC 7386 JSON merge patch.
func mergePatch(target, patch any) any {
	p, ok := patch.(map[string]any)
	if !ok {
		return patch
	}
	t, ok := target.(map[string]any)
	if !ok {
		t = map[string]any{}
	}
	for k, v := range p {
		if v == nil {
			delete(t, k)
			continue
		}
		t[k] = mergePatch(t[k], v)
	}
	return t
}

func keepServerMeta(before, after object) {
	bm, am := mapAt(before, "metadata"), mapAt(after, "metadata")
	for _, key := range []string{"uid", "generation", "creationTimestamp"} {
		if v, ok := bm[key]; ok {
			am[key] = v
		}
	}
}

func deepCopy(v any) any {
	b, err := json.Marshal(v)
	must(err)
	var out any
	must(json.Unmarshal(b, &out))
	if m, ok := out.(map[string]any); ok {
		return object(m)
	}
	return out
}

// mapAt returns m[key] as a map, adding an empty one when it is missing.
func mapAt(m map[string]any, key string) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	v, ok := m[key].(map[string]any)
	if !ok {
		v = map[string]any{}
		m[key] = v
	}
	return v
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

// releaseState returns the revision, status and chart version of a release. A release object
// without them is a deployed first revision.
func releaseState(release object) (float64, string, string) {
	revision, _ := release["revision"].(float64)
	if revision == 0 {
		revision = 1
	}
	status := str(release["status"])
	if status == "" {
		status = "deployed"
	}
	return revision, status, str(release["chartVersion"])
}

// helmController runs helm upgrade, or helm install, for a HelmChart whose spec changed. The flag
// helm-fails-<name> makes the revision fail, and helm-controller-stopped runs nothing.
func (c *fakeCluster) helmController(before, after object) {
	if before != nil && reflect.DeepEqual(before["spec"], after["spec"]) || c.flag("helm-controller-stopped") {
		return
	}
	name := str(mapAt(after, "metadata")["name"])
	spec := mapAt(after, "spec")
	namespace := str(spec["targetNamespace"])
	values := object{}
	if content := str(spec["valuesContent"]); content != "" {
		must(yaml.Unmarshal([]byte(content), &values))
	}
	release, ok := c.get(helmReleases, namespace, name)
	revision := float64(0)
	if ok {
		revision, _, _ = releaseState(release)
	} else {
		release = object{"apiVersion": "helm/v3", "kind": "Release", "metadata": object{"name": name, "namespace": namespace}}
	}
	release["revision"] = revision + 1
	release["chartVersion"] = spec["version"]
	release["values"] = values
	release["status"] = "deployed"
	if c.flag("helm-fails-" + name) {
		release["status"] = "failed"
		c.put(helmReleases, release)
		return
	}
	c.put(helmReleases, release)

	switch name {
	case "harvester-managedchart-controller":
		c.put("deployments", object{"apiVersion": "apps/v1", "kind": "Deployment",
			"metadata": object{"name": name, "namespace": namespace, "uid": "uid-" + name, "generation": float64(1)},
			"status":   object{"availableReplicas": float64(1)}})
		// It adopts Rancher's Bundles: wrangler rewrites the applied annotation once and leaves the
		// spec, unless the flag controller-changes-bundles makes it rewrite the spec too.
		for _, bundle := range c.list(fleetBundles, "fleet-local") {
			meta := mapAt(bundle, "metadata")
			if !strings.HasPrefix(str(meta["name"]), "mcc-") {
				continue
			}
			mapAt(meta, "annotations")["objectset.rio.cattle.io/applied"] = "harvester-managedchart-controller"
			if c.flag("controller-changes-bundles") {
				meta["generation"] = meta["generation"].(float64) + 1
			}
			c.put(fleetBundles, bundle)
		}
	case "fleet":
		cluster, ok := c.get(fleetClusters, "fleet-local", "local")
		if enabled, _ := mapAt(values, "bootstrap")["enabled"].(bool); enabled && ok {
			mapAt(cluster, "spec")["kubeConfigSecret"] = "local-cluster"
			if c.flag("fleet-new-client-id") {
				mapAt(cluster, "spec")["clientID"] = "a-new-client-id"
			}
			mapAt(cluster, "status")["conditions"] = []any{object{"type": "Ready", "status": "True"}}
			c.put(fleetClusters, cluster)
			// fleet-agent restarts once with its new kubeconfig.
			for _, pod := range c.list("pods", "cattle-fleet-local-system") {
				mapAt(pod, "metadata")["uid"] = "uid-restarted-" + str(mapAt(pod, "metadata")["name"])
				c.put("pods", pod)
			}
		}
		for _, d := range []string{"gitjob", "helmops"} {
			if enabled, _ := mapAt(values, map[string]string{"gitjob": "gitops", "helmops": "helmops"}[d])["enabled"].(bool); !enabled {
				c.remove("deployments", namespace, d)
			}
		}
	case "mcc-local-managed-system-upgrade-controller":
		// The Deployment changes, and its pod restarts, only when the rendered values change.
		suc, ok := c.get("deployments", "cattle-system", "system-upgrade-controller")
		if !ok {
			suc = object{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": object{
				"name": "system-upgrade-controller", "namespace": "cattle-system", "uid": "uid-system-upgrade-controller"}}
		}
		meta := mapAt(suc, "metadata")
		if prev, _ := suc["renderedValues"].(map[string]any); prev == nil || !reflect.DeepEqual(prev, map[string]any(values)) {
			gen, _ := meta["generation"].(float64)
			meta["generation"] = gen + 1
		}
		suc["renderedValues"] = values
		mapAt(suc, "status")["availableReplicas"] = float64(1)
		c.put("deployments", suc)
	}
}

// renderSystemCharts answers harvester-installer render-system-charts with the installer's code.
func renderSystemCharts(args []string) (string, error) {
	if len(args) == 0 || args[0] != "render-system-charts" {
		return "", fmt.Errorf("fake harvester-installer: unsupported command %v", args)
	}
	flags := map[string]string{}
	for i := 1; i+1 < len(args); i += 2 {
		flags[strings.TrimPrefix(args[i], "--")] = args[i+1]
	}
	return config.RenderSystemCharts(flags["harvester-chart-version"], flags["fleet-chart-version"],
		flags["suc-chart-version"], flags["system-default-registry"])
}

func anyList(v any) []any {
	l, _ := v.([]any)
	return l
}

func finalizers(obj object) []any {
	return anyList(mapAt(obj, "metadata")["finalizers"])
}

// deleteObject deletes an object as the API server does. With finalizers it only gets a
// deletionTimestamp, and the propagation waits for the last finalizer.
func (c *fakeCluster) deleteObject(resource string, obj object, cascade string) {
	meta := mapAt(obj, "metadata")
	if cascade == "" {
		cascade = "background"
	}
	if cascade == "orphan" {
		c.orphanDependents(str(meta["uid"]))
	}
	switch resource {
	case "customresourcedefinitions":
		c.deleteCRD(obj, cascade)
		return
	case "namespaces":
		c.deleteNamespace(obj, cascade)
		return
	}
	if len(finalizers(obj)) > 0 {
		if meta["deletionTimestamp"] == nil {
			meta["deletionTimestamp"] = "2026-11-27T00:00:00Z"
			meta["fakePropagation"] = cascade
			c.put(resource, obj)
		}
		return
	}
	c.remove(resource, str(meta["namespace"]), str(meta["name"]))
	if cascade != "orphan" {
		c.collectDependents(str(meta["uid"]))
	}
	c.crdGone(resource)
}

// finishDeletion removes an object that waited for its finalizers once the last one is gone.
func (c *fakeCluster) finishDeletion(resource string, obj object) {
	meta := mapAt(obj, "metadata")
	if meta["deletionTimestamp"] == nil || len(finalizers(obj)) > 0 {
		return
	}
	c.deleteObject(resource, obj, str(meta["fakePropagation"]))
}

// eachObject calls f for every stored object with its resource.
func (c *fakeCluster) eachObject(f func(resource string, obj object)) {
	types, _ := os.ReadDir(filepath.Join(c.dir, "objects"))
	for _, t := range types {
		for _, obj := range c.list(t.Name(), "") {
			f(t.Name(), obj)
		}
	}
}

func ownedBy(obj object, uid string) bool {
	for _, ref := range anyList(mapAt(obj, "metadata")["ownerReferences"]) {
		if r, _ := ref.(map[string]any); uid != "" && str(r["uid"]) == uid {
			return true
		}
	}
	return false
}

// collectDependents plays the garbage collector after a background deletion.
func (c *fakeCluster) collectDependents(uid string) {
	c.eachObject(func(resource string, obj object) {
		if ownedBy(obj, uid) {
			if _, ok := c.get(resource, str(mapAt(obj, "metadata")["namespace"]), str(mapAt(obj, "metadata")["name"])); ok {
				c.deleteObject(resource, obj, "background")
			}
		}
	})
}

// orphanDependents removes the owner reference from the dependents, as an orphan deletion does.
func (c *fakeCluster) orphanDependents(uid string) {
	c.eachObject(func(resource string, obj object) {
		if !ownedBy(obj, uid) {
			return
		}
		meta := mapAt(obj, "metadata")
		var refs []any
		for _, ref := range anyList(meta["ownerReferences"]) {
			if r, _ := ref.(map[string]any); str(r["uid"]) != uid {
				refs = append(refs, ref)
			}
		}
		if refs == nil {
			delete(meta, "ownerReferences")
		} else {
			meta["ownerReferences"] = refs
		}
		c.put(resource, obj)
	})
}

// deleteCRD deletes every object of the CRD. The CRD stays Terminating while an object waits for
// a finalizer, and goes with the last one.
func (c *fakeCluster) deleteCRD(crd object, cascade string) {
	meta := mapAt(crd, "metadata")
	name := str(meta["name"])
	for _, obj := range c.list(name, "") {
		c.deleteObject(name, obj, "background")
	}
	if meta["deletionTimestamp"] == nil {
		meta["deletionTimestamp"] = "2026-11-27T00:00:00Z"
		meta["fakePropagation"] = cascade
		c.put("customresourcedefinitions", crd)
	}
	c.crdGone(name)
}

// crdGone ends a Terminating CRD whose last object is gone.
func (c *fakeCluster) crdGone(resource string) {
	crd, ok := c.get("customresourcedefinitions", "", resource)
	if ok && mapAt(crd, "metadata")["deletionTimestamp"] != nil && len(c.list(resource, "")) == 0 {
		c.remove("customresourcedefinitions", "", resource)
		_ = os.Remove(filepath.Join(c.dir, "types", resource))
	}
}

// deleteNamespace deletes the Namespace's content. It stays Terminating while an object in it
// waits for a finalizer.
func (c *fakeCluster) deleteNamespace(ns object, cascade string) {
	meta := mapAt(ns, "metadata")
	name := str(meta["name"])
	left := false
	c.eachObject(func(resource string, obj object) {
		om := mapAt(obj, "metadata")
		if clusterScoped[resource] || str(om["namespace"]) != name {
			return
		}
		c.deleteObject(resource, obj, "background")
		if _, ok := c.get(resource, name, str(om["name"])); ok {
			left = true
		}
	})
	if !left {
		c.remove("namespaces", "", name)
		c.collectDependents(str(meta["uid"]))
		return
	}
	if meta["deletionTimestamp"] == nil {
		meta["deletionTimestamp"] = "2026-11-27T00:00:00Z"
		meta["fakePropagation"] = cascade
		mapAt(ns, "status")["conditions"] = []any{object{"type": "NamespaceFinalizersRemaining", "status": "True",
			"message": "Some content in the namespace has finalizers remaining"}}
		c.put("namespaces", ns)
	}
}

// conversionDown fails a request for a CAPI resource whose CRD converts through the webhook of
// capi-controller-manager while that Deployment runs no replica.
func (c *fakeCluster) conversionDown(resource string) error {
	crd, ok := c.get("customresourcedefinitions", "", resource)
	if !ok || str(mapAt(mapAt(crd, "spec"), "conversion")["strategy"]) != "Webhook" {
		return nil
	}
	if manager, ok := c.get("deployments", "cattle-capi-system", "capi-controller-manager"); ok {
		if replicas, ok := mapAt(manager, "spec")["replicas"].(float64); !ok || replicas > 0 {
			return nil
		}
	}
	return fmt.Errorf("Error from server: conversion webhook for %s failed: Post \"https://capi-webhook-service.cattle-capi-system.svc:443/convert\": no endpoints available", resource)
}

// jsonPatch applies the test and remove operations of an RFC 6902 patch.
func jsonPatch(obj object, ops []any) (object, error) {
	for _, o := range ops {
		op, _ := o.(map[string]any)
		parts := strings.Split(strings.TrimPrefix(str(op["path"]), "/"), "/")
		var parent any = map[string]any(obj)
		for _, p := range parts[:len(parts)-1] {
			parent = child(parent, p)
		}
		last := parts[len(parts)-1]
		switch op["op"] {
		case "test":
			if !reflect.DeepEqual(child(parent, last), op["value"]) {
				return nil, fmt.Errorf("The request is invalid: test failed at %s", op["path"])
			}
		case "remove":
			switch p := parent.(type) {
			case map[string]any:
				if _, ok := p[last]; !ok {
					return nil, fmt.Errorf("The request is invalid: remove of missing path %s", op["path"])
				}
				delete(p, last)
			case []any:
				i, err := strconv.Atoi(last)
				if err != nil || i >= len(p) {
					return nil, fmt.Errorf("The request is invalid: remove of missing path %s", op["path"])
				}
				setChild(map[string]any(obj), parts[:len(parts)-1], append(append([]any{}, p[:i]...), p[i+1:]...))
			default:
				return nil, fmt.Errorf("The request is invalid: remove of missing path %s", op["path"])
			}
		default:
			return nil, fmt.Errorf("fake kubectl patch: unsupported JSON patch op %v", op["op"])
		}
	}
	return obj, nil
}

func child(v any, key string) any {
	switch t := v.(type) {
	case map[string]any:
		return t[key]
	case []any:
		if i, err := strconv.Atoi(key); err == nil && i < len(t) {
			return t[i]
		}
	}
	return nil
}

func setChild(root map[string]any, path []string, value any) {
	var cur any = root
	for i, p := range path {
		if i == len(path)-1 {
			cur.(map[string]any)[p] = value
			return
		}
		cur = child(cur, p)
	}
}
