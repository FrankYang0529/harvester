package data

import (
	"context"
	"fmt"

	rancherv3 "github.com/rancher/rancher/pkg/apis/management.cattle.io/v3"
	mgmtv3 "github.com/rancher/rancher/pkg/generated/controllers/management.cattle.io/v3"
	"github.com/rancher/wrangler/v3/pkg/apply"
	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/harvester/harvester/pkg/auth"
	"github.com/harvester/harvester/pkg/config"
)

// The password a fresh cluster starts with. The UI logs in with it on first login and then
// makes the user change it.
const initialAdminPassword = "admin"

// unauthenticatedSettings are the management.cattle.io settings the login page reads before
// anyone logs in, the same list Rancher grants in its cattle-unauthenticated ClusterRole.
var unauthenticatedSettings = []string{
	"first-login", "ui-pl", "ui-banners", "ui-brand", "ui-favicon",
	"ui-login-background-light", "ui-login-background-dark", "ui-primary-color", "ui-link-color",
	"ui-banner-header", "ui-banner-footer", "ui-banner-login-consent",
}

// uiSettings are the management.cattle.io settings a fresh cluster needs for the UI to load,
// with their values. The UI reads value, and several pages fail when a setting is missing:
// the login page parses ui-banners and reads ui-pl, the Account page reads server-url.
var uiSettings = []rancherv3.Setting{
	{ObjectMeta: metav1.ObjectMeta{Name: "first-login"}, Value: "true", Default: "true"},
	{ObjectMeta: metav1.ObjectMeta{Name: "ui-pl"}, Value: "Harvester", Default: "Harvester"},
	{ObjectMeta: metav1.ObjectMeta{Name: "ui-brand"}, Value: "harvester", Default: "harvester"},
	{ObjectMeta: metav1.ObjectMeta{Name: "ui-banners"}, Value: "{}", Default: "{}"},
	{ObjectMeta: metav1.ObjectMeta{Name: "server-url"}, Value: "", Default: ""},
}

// managementClusterGVR is Rancher's cluster type. The UI treats the cluster as a single
// Harvester cluster only when object local exists and marks itself as Harvester.
var managementClusterGVR = schema.GroupVersionResource{Group: "management.cattle.io", Version: "v3", Resource: "clusters"}

// authObjectClients are the clients addAuthObjects writes with.
type authObjectClients struct {
	secrets  ctlcorev1.SecretClient
	settings mgmtv3.SettingClient
	features mgmtv3.FeatureClient
	users    mgmtv3.UserClient
	clusters dynamic.ResourceInterface
}

// addAuthData creates what admin and the UI need on a cluster that never ran Rancher. It runs
// on every start and leaves an existing object as it is: on an upgraded cluster the migration
// has already written the credential, and Rancher left its settings and its local cluster.
func addAuthData(ctx context.Context, mgmt *config.Management, namespace string) error {
	client, err := dynamic.NewForConfig(mgmt.RestConfig)
	if err != nil {
		return err
	}
	if err := addAuthObjects(ctx, authObjectClients{
		secrets:  mgmt.CoreFactory.Core().V1().Secret(),
		settings: mgmt.RancherManagementFactory.Management().V3().Setting(),
		features: mgmt.RancherManagementFactory.Management().V3().Feature(),
		users:    mgmt.RancherManagementFactory.Management().V3().User(),
		clusters: client.Resource(managementClusterGVR),
	}, namespace); err != nil {
		return err
	}
	return addAuthRoles(mgmt.Apply, namespace)
}

func addAuthObjects(ctx context.Context, c authObjectClients, namespace string) error {
	if err := addAdminCredential(c, namespace); err != nil {
		return err
	}
	for i := range uiSettings {
		if _, err := c.settings.Create(uiSettings[i].DeepCopy()); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("creating setting %s: %w", uiSettings[i].Name, err)
		}
	}
	mcm := &rancherv3.Feature{
		ObjectMeta: metav1.ObjectMeta{Name: "multi-cluster-management"},
		Spec:       rancherv3.FeatureSpec{Value: new(bool)},
	}
	if _, err := c.features.Create(mcm); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating feature %s: %w", mcm.Name, err)
	}
	if _, err := c.clusters.Create(ctx, localCluster(), metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating management cluster local: %w", err)
	}
	return nil
}

// addAuthRoles binds admin, and the ServiceAccount that downloaded kubeconfigs use, to
// cluster-admin, and lets anonymous users read the settings the login page shows.
func addAuthRoles(apply apply.Apply, namespace string) error {
	return apply.
		WithDynamicLookup().
		WithSetID("harvester-auth").
		ApplyObjects(
			&corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: auth.KubeconfigServiceAccount, Namespace: namespace},
			},
			&rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: auth.KubeconfigServiceAccount},
				Subjects: []rbacv1.Subject{{
					Kind:      rbacv1.ServiceAccountKind,
					Name:      auth.KubeconfigServiceAccount,
					Namespace: namespace,
				}},
				RoleRef: rbacv1.RoleRef{
					APIGroup: rbacv1.GroupName,
					Kind:     "ClusterRole",
					Name:     "cluster-admin",
				},
			},
			&rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: auth.AdminUserID},
				Subjects: []rbacv1.Subject{{
					Kind:     rbacv1.UserKind,
					APIGroup: rbacv1.GroupName,
					Name:     auth.AdminUserID,
				}},
				RoleRef: rbacv1.RoleRef{
					APIGroup: rbacv1.GroupName,
					Kind:     "ClusterRole",
					Name:     "cluster-admin",
				},
			},
			&rbacv1.ClusterRole{
				ObjectMeta: metav1.ObjectMeta{Name: "harvester-unauthenticated"},
				Rules: []rbacv1.PolicyRule{{
					Verbs:         []string{"get"},
					APIGroups:     []string{"management.cattle.io"},
					Resources:     []string{"settings"},
					ResourceNames: unauthenticatedSettings,
				}},
			},
			&rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "harvester-unauthenticated"},
				Subjects: []rbacv1.Subject{{
					Kind:     rbacv1.GroupKind,
					APIGroup: rbacv1.GroupName,
					Name:     "system:unauthenticated",
				}},
				RoleRef: rbacv1.RoleRef{
					APIGroup: rbacv1.GroupName,
					Kind:     "ClusterRole",
					Name:     "harvester-unauthenticated",
				},
			},
		)
}

// rancherAdminSelector finds the admin user Rancher creates.
const rancherAdminSelector = "authz.management.cattle.io/bootstrapping=admin-user"

// addAdminCredential creates the credential with password admin, on a cluster that has none
// and never ran Rancher. Where Rancher's admin user exists, the upgrade writes the credential
// from Rancher's admin password instead; an admin/admin credential created first would let
// anyone log in, and would win if the upgrade only filled a missing one.
func addAdminCredential(c authObjectClients, namespace string) error {
	_, err := c.secrets.Get(namespace, auth.CredentialSecretName, metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		return err
	}
	users, err := c.users.List(metav1.ListOptions{LabelSelector: rancherAdminSelector})
	if err != nil {
		return fmt.Errorf("looking for Rancher's admin user: %w", err)
	}
	if len(users.Items) > 0 {
		logrus.Infof("Rancher's admin user exists, so secret %s/%s comes from the upgrade", namespace, auth.CredentialSecretName)
		return nil
	}
	secret, err := auth.NewCredentialSecret(namespace, initialAdminPassword, true)
	if err != nil {
		return err
	}
	if _, err := c.secrets.Create(secret); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating secret %s/%s: %w", namespace, auth.CredentialSecretName, err)
	}
	return nil
}

// localCluster carries what the UI reads: the Harvester provider label and status, and a
// Ready condition, without which the UI picks no default cluster.
func localCluster() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "management.cattle.io/v3",
		"kind":       "Cluster",
		"metadata": map[string]any{
			"name":   "local",
			"labels": map[string]any{"provider.cattle.io": "harvester"},
		},
		"spec": map[string]any{
			"displayName": "local",
			"internal":    true,
		},
		"status": map[string]any{
			"provider":   "harvester",
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
		},
	}}
}
