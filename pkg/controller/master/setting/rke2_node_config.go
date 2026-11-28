package setting

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	upgradeapiv1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/rancher/wrangler/v3/pkg/relatedresource"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/kustomize/kyaml/yaml"

	"github.com/harvester/harvester/pkg/config"
	"github.com/harvester/harvester/pkg/containerd"
	"github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	upgradectlv1 "github.com/harvester/harvester/pkg/generated/controllers/upgrade.cattle.io/v1"
	"github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/util"
	utilHelm "github.com/harvester/harvester/pkg/util/helm"
	"github.com/harvester/harvester/pkg/util/rke2restart"
)

// The containerd-registry and http-proxy settings reach RKE2 on the nodes through two SUC
// Plans in cattle-system. Each Plan mounts a Secret of the same name that holds the rendered
// file, and runs rke2_node_config.sh on one node at a time. The Plan's version is a hash of the
// file, the image and the script, so a new version runs on every node. The script restarts
// RKE2 only on a node whose file changed. A rollout holds the RKE2 restart lease, so that no
// upgrade or promotion restarts another node meanwhile, and it never starts during an upgrade.

//go:embed rke2_node_config.sh
var rke2NodeConfigScript string

const (
	rke2NodeConfigControllerName = "harvester-rke2-node-config"
	registriesPlanName           = "sync-rke2-registries"
	proxyPlanName                = "sync-rke2-proxy"
	rke2NodeConfigDir            = "/run/harvester-rke2-node-config"
	rke2NodeConfigJobDeadline    = int64(1800)
	restartLeaseRetryInterval    = 15 * time.Second
)

// rke2NodeConfig is a settings Plan that writes one RKE2 node file. The Plan's Secret holds the
// file under key.
type rke2NodeConfig struct {
	name string
	key  string
	mode string
	// render returns the file. Empty content means that the setting has nothing for RKE2.
	render func(h *rke2NodeConfigHandler) ([]byte, error)
}

var rke2NodeConfigs = map[string]rke2NodeConfig{
	registriesPlanName: {name: registriesPlanName, key: util.ContainerdRegistryFileName, mode: "registries", render: (*rke2NodeConfigHandler).registries},
	proxyPlanName:      {name: proxyPlanName, key: "proxy.env", mode: "proxy", render: (*rke2NodeConfigHandler).proxy},
}

type rke2NodeConfigHandler struct {
	settingCache    v1beta1.SettingCache
	secrets         ctlcorev1.SecretClient
	secretCache     ctlcorev1.SecretCache
	plans           upgradectlv1.PlanClient
	upgradeCache    v1beta1.UpgradeCache
	restartLease    *rke2restart.Lease
	generalJobImage func() (string, error)
	enqueueAfter    func(namespace, name string, after time.Duration)
}

func registerRKE2NodeConfig(ctx context.Context, management *config.Management) {
	plans := management.UpgradeFactory.Upgrade().V1().Plan()
	upgrades := management.HarvesterFactory.Harvesterhci().V1beta1().Upgrade()
	settingController := management.HarvesterFactory.Harvesterhci().V1beta1().Setting()
	secrets := management.CoreFactory.Core().V1().Secret()

	h := &rke2NodeConfigHandler{
		settingCache: settingController.Cache(),
		secrets:      secrets,
		secretCache:  secrets.Cache(),
		plans:        plans,
		upgradeCache: upgrades.Cache(),
		restartLease: rke2restart.NewForManagement(management),
		generalJobImage: func() (string, error) {
			image, err := utilHelm.FetchImageFromHelmValues(management.ClientSet, util.HarvesterSystemNamespaceName,
				util.HarvesterChartReleaseName, []string{"generalJob", "image"})
			if err != nil {
				return "", err
			}
			if image.ImageName() == "" {
				return "", fmt.Errorf("the harvester chart has no generalJob image")
			}
			return image.ImageName(), nil
		},
		enqueueAfter: plans.EnqueueAfter,
	}

	plans.OnChange(ctx, rke2NodeConfigControllerName, h.OnPlanChanged)
	planKey := func(name string) []relatedresource.Key {
		return []relatedresource.Key{relatedresource.NewKey(util.CattleSystemNamespaceName, name)}
	}
	relatedresource.Watch(ctx, rke2NodeConfigControllerName+"-setting", func(_, name string, _ runtime.Object) ([]relatedresource.Key, error) {
		if name == settings.HTTPProxySettingName {
			return planKey(proxyPlanName), nil
		}
		return nil, nil
	}, plans, settingController)
	relatedresource.Watch(ctx, rke2NodeConfigControllerName+"-secret", func(namespace, name string, _ runtime.Object) ([]relatedresource.Key, error) {
		if namespace == util.CattleSystemNamespaceName && name == util.ContainerdRegistrySecretName {
			return planKey(registriesPlanName), nil
		}
		return nil, nil
	}, plans, secrets)
	// No rollout starts during an upgrade, so the end of one may start a rollout.
	relatedresource.Watch(ctx, rke2NodeConfigControllerName+"-upgrade", func(_, _ string, _ runtime.Object) ([]relatedresource.Key, error) {
		return append(planKey(registriesPlanName), planKey(proxyPlanName)...), nil
	}, plans, upgrades)
}

func (h *rke2NodeConfigHandler) OnPlanChanged(key string, plan *upgradeapiv1.Plan) (*upgradeapiv1.Plan, error) {
	namespace, name, _ := strings.Cut(key, "/")
	nodeConfig, ok := rke2NodeConfigs[name]
	if !ok || namespace != util.CattleSystemNamespaceName || (plan != nil && plan.DeletionTimestamp != nil) {
		return plan, nil
	}

	holder := rke2restart.PlanHolder(name)
	if plan != nil && rke2restart.PlanDone(plan) {
		// Nothing of this Plan runs, so others may restart RKE2. A new rollout takes the lease again.
		if err := h.restartLease.Release(holder); err != nil {
			return plan, err
		}
	}

	upgrading, err := rke2restart.AnyUpgradeInProgress(h.upgradeCache)
	if err != nil {
		return plan, err
	}
	if upgrading {
		// Nothing starts during an upgrade, even with a free lease. A rollout that holds the
		// lease from before keeps it until it is done, and the upgrade waits for it.
		return plan, nil
	}

	content, err := nodeConfig.render(h)
	if err != nil {
		return plan, err
	}
	if plan == nil && len(content) == 0 {
		// The setting was never configured, so the nodes have nothing to change.
		return nil, nil
	}
	image, err := h.generalJobImage()
	if err != nil {
		return plan, err
	}
	desired := newRKE2NodeConfigPlan(nodeConfig, content, image)

	if plan == nil || plan.Spec.Version != desired.Spec.Version {
		acquired, err := h.acquireRestartLease(name)
		if err != nil || !acquired {
			return plan, err
		}
		if err := h.applySecret(nodeConfig, content); err != nil {
			return plan, err
		}
		logrus.Infof("Rolling out version %s of Plan %s/%s", desired.Spec.Version, desired.Namespace, desired.Name)
		if plan == nil {
			_, err := h.plans.Create(desired)
			return nil, err
		}
		toUpdate := plan.DeepCopy()
		toUpdate.Spec = desired.Spec
		return h.plans.Update(toUpdate)
	}

	if err := h.applySecret(nodeConfig, content); err != nil {
		return plan, err
	}
	if !rke2restart.PlanDone(plan) {
		// A node joined, or a job is retried. The Plan's jobs restart RKE2 only while the Plan
		// holds the lease.
		_, err := h.acquireRestartLease(name)
		return plan, err
	}
	return plan, nil
}

func (h *rke2NodeConfigHandler) acquireRestartLease(planName string) (bool, error) {
	acquired, holder, err := h.restartLease.TryAcquire(rke2restart.PlanHolder(planName))
	if err != nil {
		return false, err
	}
	if !acquired {
		logrus.Infof("Plan %s/%s waits for the RKE2 restart lease, held by %q", util.CattleSystemNamespaceName, planName, holder)
		h.enqueueAfter(util.CattleSystemNamespaceName, planName, restartLeaseRetryInterval)
	}
	return acquired, nil
}

// applySecret writes the Plan's Secret. The Plan ignores updates of the Secret, so only a new
// Plan version runs the jobs again.
func (h *rke2NodeConfigHandler) applySecret(nodeConfig rke2NodeConfig, content []byte) error {
	secret, err := h.secretCache.Get(util.CattleSystemNamespaceName, nodeConfig.name)
	if apierrors.IsNotFound(err) {
		_, err = h.secrets.Create(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: nodeConfig.name, Namespace: util.CattleSystemNamespaceName},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{nodeConfig.key: content},
		})
		return err
	} else if err != nil {
		return err
	}
	if data, ok := secret.Data[nodeConfig.key]; ok && len(secret.Data) == 1 && bytes.Equal(data, content) {
		return nil
	}
	toUpdate := secret.DeepCopy()
	toUpdate.Data = map[string][]byte{nodeConfig.key: content}
	_, err = h.secrets.Update(toUpdate)
	return err
}

func newRKE2NodeConfigPlan(nodeConfig rke2NodeConfig, content []byte, image string) *upgradeapiv1.Plan {
	hash := sha256.New()
	for _, part := range []string{nodeConfig.mode, image, rke2NodeConfigScript, string(content)} {
		fmt.Fprintf(hash, "%d:%s", len(part), part)
	}
	return &upgradeapiv1.Plan{
		ObjectMeta: metav1.ObjectMeta{Name: nodeConfig.name, Namespace: util.CattleSystemNamespaceName},
		Spec: upgradeapiv1.PlanSpec{
			Concurrency:           1,
			JobActiveDeadlineSecs: rke2NodeConfigJobDeadline,
			NodeSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{util.HarvesterManagedNodeLabelKey: "true"},
			},
			ServiceAccountName: "system-upgrade-controller",
			// Every node needs the file, the witness and cordoned nodes too.
			Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			Secrets: []upgradeapiv1.SecretSpec{{
				Name:          nodeConfig.name,
				Path:          rke2NodeConfigDir,
				IgnoreUpdates: true,
			}},
			// A label value holds at most 63 characters.
			Version: fmt.Sprintf("%x", hash.Sum(nil))[:32],
			Upgrade: &upgradeapiv1.ContainerSpec{
				Image:   image,
				Command: []string{"sh", "-ec", rke2NodeConfigScript},
				Args:    []string{"rke2-node-config", nodeConfig.mode},
				Env: []corev1.EnvVar{
					{Name: "CONFIG_DIR", Value: rke2NodeConfigDir},
					{Name: "RESTART_LEASE_NAMESPACE", Value: rke2restart.LeaseNamespace},
					{Name: "RESTART_LEASE_NAME", Value: rke2restart.LeaseName},
					{Name: "RESTART_LEASE_HOLDER", Value: rke2restart.PlanHolder(nodeConfig.name)},
				},
			},
		},
	}
}

// registries renders /etc/rancher/rke2/registries.yaml from the Secret
// cattle-system/harvester-containerd-registry, which holds the registries with their
// credentials. The output is the file that Rancher's CAPR wrote from the same Secret, through
// rkeConfig.registries and the fleet-local auth Secrets (rancher v2.15.3
// pkg/capr/planner/registry.go), so a node that CAPR set up needs no change.
func (h *rke2NodeConfigHandler) registries() ([]byte, error) {
	// A missing Secret is an error and never an empty file: the credentials live only there.
	secret, err := h.secretCache.Get(util.CattleSystemNamespaceName, util.ContainerdRegistrySecretName)
	if err != nil {
		return nil, err
	}
	return renderRegistries(secret.Data[util.ContainerdRegistryFileName])
}

type caprMirror struct {
	Endpoints []string          `json:"endpoint,omitempty"`
	Rewrites  map[string]string `json:"rewrite,omitempty"`
}

type caprRegistryConfig struct {
	Auth *caprAuthConfig `json:"auth"`
	TLS  *caprTLSConfig  `json:"tls"`
}

type caprTLSConfig struct {
	CAFile             string `json:"ca_file"`
	CertFile           string `json:"cert_file"`
	KeyFile            string `json:"key_file"`
	InsecureSkipVerify bool   `json:"insecure_skip_verify"`
}

type caprAuthConfig struct {
	Username      string `json:"username"`
	Password      string `json:"password"`
	Auth          string `json:"auth"`
	IdentityToken string `json:"identity_token"`
}

func renderRegistries(raw []byte) ([]byte, error) {
	var registry containerd.Registry
	if err := yaml.Unmarshal(raw, &registry); err != nil {
		return nil, err
	}
	if reflect.DeepEqual(registry, containerd.Registry{}) {
		return []byte{}, nil
	}

	var mirrors map[string]caprMirror
	if len(registry.Mirrors) > 0 {
		mirrors = make(map[string]caprMirror, len(registry.Mirrors))
		for name, mirror := range registry.Mirrors {
			mirrors[name] = caprMirror{Endpoints: mirror.Endpoints, Rewrites: mirror.Rewrites}
		}
	}
	configs := make(map[string]caprRegistryConfig, len(registry.Configs))
	for host, registryConfig := range registry.Configs {
		// Every host had an auth Secret, so CAPR always wrote an auth block. CAPR base64-encodes
		// the auth value once more.
		auth := &caprAuthConfig{}
		if registryConfig.Auth != nil {
			auth = &caprAuthConfig{
				Username:      registryConfig.Auth.Username,
				Password:      registryConfig.Auth.Password,
				Auth:          base64.StdEncoding.EncodeToString([]byte(registryConfig.Auth.Auth)),
				IdentityToken: registryConfig.Auth.IdentityToken,
			}
		}
		rendered := caprRegistryConfig{Auth: auth}
		if registryConfig.TLS != nil && registryConfig.TLS.InsecureSkipVerify {
			rendered.TLS = &caprTLSConfig{InsecureSkipVerify: true}
		}
		configs[host] = rendered
	}
	return json.Marshal(map[string]interface{}{"mirrors": mirrors, "configs": configs})
}

// proxy renders the proxy variables for /etc/default/rke2-server and rke2-agent from the
// http-proxy setting, as CAPR passed them to RKE2. With neither HTTP_PROXY nor HTTPS_PROXY,
// RKE2 gets no proxy variable.
func (h *rke2NodeConfigHandler) proxy() ([]byte, error) {
	setting, err := h.settingCache.Get(settings.HTTPProxySettingName)
	if err != nil {
		return nil, err
	}
	httpProxyConfig, err := parseHTTPProxy(setting)
	if err != nil {
		return nil, err
	}
	if httpProxyConfig.HTTPProxy == "" && httpProxyConfig.HTTPSProxy == "" {
		return []byte{}, nil
	}

	var b strings.Builder
	for _, env := range []struct{ name, value string }{
		{util.HTTPProxyEnv, httpProxyConfig.HTTPProxy},
		{util.HTTPSProxyEnv, httpProxyConfig.HTTPSProxy},
		{util.NoProxyEnv, util.AddBuiltInNoProxy(httpProxyConfig.NoProxy)},
	} {
		if env.value == "" {
			continue
		}
		if strings.ContainsAny(env.value, "\r\n") {
			return nil, fmt.Errorf("%s of setting %s contains a line break", env.name, settings.HTTPProxySettingName)
		}
		fmt.Fprintf(&b, "%s=%s\n", env.name, env.value)
	}
	return []byte(b.String()), nil
}
