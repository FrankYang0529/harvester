package data

import (
	"testing"

	rancherv3 "github.com/rancher/rancher/pkg/apis/management.cattle.io/v3"
	mgmtv3 "github.com/rancher/rancher/pkg/generated/controllers/management.cattle.io/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/harvester/harvester/pkg/auth"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

type settingStore struct {
	mgmtv3.SettingClient
	objects map[string]*rancherv3.Setting
}

func (s *settingStore) Create(o *rancherv3.Setting) (*rancherv3.Setting, error) {
	if _, ok := s.objects[o.Name]; ok {
		return nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "settings"}, o.Name)
	}
	s.objects[o.Name] = o
	return o, nil
}

type featureStore struct {
	mgmtv3.FeatureClient
	objects map[string]*rancherv3.Feature
}

func (s *featureStore) Create(o *rancherv3.Feature) (*rancherv3.Feature, error) {
	if _, ok := s.objects[o.Name]; ok {
		return nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "features"}, o.Name)
	}
	s.objects[o.Name] = o
	return o, nil
}

type userStore struct {
	mgmtv3.UserClient
	objects []rancherv3.User
}

func (s *userStore) List(opts metav1.ListOptions) (*rancherv3.UserList, error) {
	selector, err := labels.Parse(opts.LabelSelector)
	if err != nil {
		return nil, err
	}
	list := &rancherv3.UserList{}
	for _, u := range s.objects {
		if selector.Matches(labels.Set(u.Labels)) {
			list.Items = append(list.Items, u)
		}
	}
	return list, nil
}

type authObjectsFixture struct {
	clientset *fake.Clientset
	settings  *settingStore
	features  *featureStore
	users     *userStore
	dynamic   *dynamicfake.FakeDynamicClient
	clients   authObjectClients
}

func newAuthObjectsFixture(objects ...runtime.Object) *authObjectsFixture {
	f := &authObjectsFixture{
		clientset: fake.NewSimpleClientset(objects...),
		settings:  &settingStore{objects: map[string]*rancherv3.Setting{}},
		features:  &featureStore{objects: map[string]*rancherv3.Feature{}},
		users:     &userStore{},
		dynamic: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{managementClusterGVR: "ClusterList"}),
	}
	f.clients = authObjectClients{
		secrets:  fakeclients.SecretClient(f.clientset.CoreV1().Secrets),
		settings: f.settings,
		features: f.features,
		users:    f.users,
		clusters: f.dynamic.Resource(managementClusterGVR),
	}
	return f
}

func TestAddAuthObjectsOnAFreshCluster(t *testing.T) {
	f := newAuthObjectsFixture()
	require.NoError(t, addAuthObjects(t.Context(), f.clients, "harvester-system"))

	secret, err := f.clientset.CoreV1().Secrets("harvester-system").Get(t.Context(), auth.CredentialSecretName, metav1.GetOptions{})
	require.NoError(t, err)
	c, err := auth.ParseCredential(secret)
	require.NoError(t, err)
	assert.True(t, c.Verify("admin"))
	assert.True(t, c.MustChangePassword)

	values := map[string]string{}
	for name, s := range f.settings.objects {
		values[name] = s.Value
	}
	assert.Equal(t, map[string]string{
		"first-login": "true",
		"ui-pl":       "Harvester",
		"ui-brand":    "harvester",
		"ui-banners":  "{}",
		"server-url":  "",
	}, values)

	mcm := f.features.objects["multi-cluster-management"]
	require.NotNil(t, mcm)
	require.NotNil(t, mcm.Spec.Value)
	assert.False(t, *mcm.Spec.Value)

	local, err := f.clients.clusters.Get(t.Context(), "local", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "harvester", local.GetLabels()["provider.cattle.io"])
	conditions, _, _ := unstructured.NestedSlice(local.Object, "status", "conditions")
	assert.Equal(t, []any{map[string]any{"type": "Ready", "status": "True"}}, conditions)
}

func TestAddAuthObjectsKeepsWhatExists(t *testing.T) {
	migrated, err := auth.NewCredentialSecret("harvester-system", "Migrated-Pass-1", false)
	require.NoError(t, err)
	f := newAuthObjectsFixture(migrated)
	f.settings.objects["first-login"] = &rancherv3.Setting{ObjectMeta: metav1.ObjectMeta{Name: "first-login"}, Value: "false"}

	require.NoError(t, addAuthObjects(t.Context(), f.clients, "harvester-system"))
	require.NoError(t, addAuthObjects(t.Context(), f.clients, "harvester-system"))

	secret, err := f.clientset.CoreV1().Secrets("harvester-system").Get(t.Context(), auth.CredentialSecretName, metav1.GetOptions{})
	require.NoError(t, err)
	c, err := auth.ParseCredential(secret)
	require.NoError(t, err)
	assert.True(t, c.Verify("Migrated-Pass-1"), "the migrated credential must not be replaced")
	assert.False(t, c.MustChangePassword)
	assert.Equal(t, "false", f.settings.objects["first-login"].Value)
	assert.Len(t, f.settings.objects, len(uiSettings))
	assert.Len(t, f.features.objects, 1)

	clusters, err := f.clients.clusters.List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, clusters.Items, 1)
}

func TestAddAuthObjectsLeavesTheCredentialToTheUpgrade(t *testing.T) {
	f := newAuthObjectsFixture()
	f.users.objects = []rancherv3.User{
		{ObjectMeta: metav1.ObjectMeta{Name: "user-abcde", Labels: map[string]string{"authz.management.cattle.io/bootstrapping": "admin-user"}}},
	}
	require.NoError(t, addAuthObjects(t.Context(), f.clients, "harvester-system"))

	_, err := f.clientset.CoreV1().Secrets("harvester-system").Get(t.Context(), auth.CredentialSecretName, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "no admin/admin credential where Rancher's admin exists, got %v", err)
	assert.Len(t, f.settings.objects, len(uiSettings), "the UI objects are still created")
}
