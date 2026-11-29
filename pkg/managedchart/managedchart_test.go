package managedchart

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/rancher/fleet/pkg/apis/fleet.cattle.io/v1alpha1"
	v3 "github.com/rancher/rancher/pkg/apis/management.cattle.io/v3"
	fleetcontrollers "github.com/rancher/rancher/pkg/generated/controllers/fleet.cattle.io/v1alpha1"
	"github.com/rancher/wrangler/v3/pkg/genericcondition"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type fakeFetcher struct {
	archive []byte
	err     error
	asked   []string
}

func (f *fakeFetcher) Chart(repoName, chartName, version string) (io.ReadCloser, error) {
	f.asked = append(f.asked, repoName, chartName, version)
	if f.err != nil {
		return nil, f.err
	}
	return io.NopCloser(bytes.NewReader(f.archive)), nil
}

type fakeBundleCache struct {
	fleetcontrollers.BundleCache
	bundles map[string]*v1alpha1.Bundle
}

func (c fakeBundleCache) Get(namespace, name string) (*v1alpha1.Bundle, error) {
	if b, ok := c.bundles[namespace+"/"+name]; ok {
		return b, nil
	}
	return nil, apierrors.NewNotFound(v1alpha1.SchemeGroupVersion.WithResource("bundles").GroupResource(), name)
}

// chartArchive packs testdata/<dir> as <chart>/... in a .tgz, with a directory
// entry that the conversion must skip.
func chartArchive(t *testing.T, dir, chart string) []byte {
	t.Helper()
	var files []string
	require.NoError(t, filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			files = append(files, p)
		}
		return err
	}))
	sort.Strings(files)

	buf := &bytes.Buffer{}
	gz := gzip.NewWriter(buf)
	tw := tar.NewWriter(gz)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: chart + "/", Typeflag: tar.TypeDir, Mode: 0755}))
	for _, p := range files {
		data, err := os.ReadFile(p)
		require.NoError(t, err)
		rel, err := filepath.Rel(dir, p)
		require.NoError(t, err)
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: chart + "/" + rel, Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(data))}))
		_, err = tw.Write(data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

// demoManagedChart is the ManagedChart that testdata/bundle.json was built from.
func demoManagedChart() *v3.ManagedChart {
	return &v3.ManagedChart{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "fleet-local"},
		Spec: v3.ManagedChartSpec{
			Chart:            "demo",
			RepoName:         "harvester-charts",
			ReleaseName:      "demo",
			Version:          "0.1.0",
			TimeoutSeconds:   600,
			Values:           &v1alpha1.GenericMap{Data: map[string]interface{}{"message": "from-managedchart", "replicas": 2}},
			TakeOwnership:    true,
			MaxHistory:       10,
			DefaultNamespace: "demo-system",
			Diff: &v1alpha1.DiffOptions{ComparePatches: []v1alpha1.ComparePatch{{
				APIVersion: "v1", Kind: "ConfigMap", Name: "demo", JsonPointers: []string{"/data"},
			}}},
			Targets: []v1alpha1.BundleTarget{{
				ClusterName: "local",
				ClusterSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key: "provisioning.cattle.io/unmanaged-system-agent", Operator: metav1.LabelSelectorOpDoesNotExist,
				}}},
			}},
		},
	}
}

func onChange(t *testing.T, mcc *v3.ManagedChart, fetcher chartFetcher, bundles map[string]*v1alpha1.Bundle) (*v1alpha1.Bundle, v3.ManagedChartStatus) {
	t.Helper()
	h := &handler{charts: fetcher, bundleCache: fakeBundleCache{bundles: bundles}}
	objs, status, err := h.OnChange(mcc, mcc.Status)
	require.NoError(t, err)
	require.Len(t, objs, 1)
	bundle, ok := objs[0].(*v1alpha1.Bundle)
	require.True(t, ok, "OnChange returned %T", objs[0])
	return bundle, status
}

// TestOnChangeMatchesRancher checks the Bundle against testdata/bundle.json,
// which Rancher v2.15.3's handler produced with fleet v0.16.3 types for the
// same ManagedChart and chart files.
func TestOnChangeMatchesRancher(t *testing.T) {
	fetcher := &fakeFetcher{archive: chartArchive(t, "testdata/demo", "demo")}
	bundle, _ := onChange(t, demoManagedChart(), fetcher, nil)

	assert.Equal(t, []string{"harvester-charts", "demo", "0.1.0"}, fetcher.asked)

	data, err := json.Marshal(bundle)
	require.NoError(t, err)
	got := map[string]interface{}{}
	require.NoError(t, json.Unmarshal(data, &got))
	// The vendored fleet v0.12.3 types also write a null creationTimestamp and
	// an empty "ignore" into the spec and each target, which v0.16.3 omits.
	// Neither reaches a Bundle that Rancher created: wrangler's three-way merge
	// compares against the cached object, which the same types decode with
	// these fields.
	delete(got["metadata"].(map[string]interface{}), "creationTimestamp")
	spec := got["spec"].(map[string]interface{})
	assert.Equal(t, map[string]interface{}{}, spec["ignore"])
	delete(spec, "ignore")
	for _, target := range spec["targets"].([]interface{}) {
		assert.Equal(t, map[string]interface{}{}, target.(map[string]interface{})["ignore"])
		delete(target.(map[string]interface{}), "ignore")
	}
	gotJSON, err := json.Marshal(got)
	require.NoError(t, err)
	want, err := os.ReadFile("testdata/bundle.json")
	require.NoError(t, err)
	assert.JSONEq(t, string(want), string(gotJSON))
}

func TestOnChangeBundleName(t *testing.T) {
	mcc := demoManagedChart()
	mcc.Name = "a-managed-chart-name-that-is-long-enough-to-be-hashed"
	mcc.Spec.ReleaseName = "a-release-name-that-is-longer-than-helm-allows-for-releases"

	bundle, _ := onChange(t, mcc, &fakeFetcher{archive: chartArchive(t, "testdata/demo", "demo")}, nil)

	assert.Equal(t, SafeConcatName(MaxHelmReleaseNameLength, "mcc", mcc.Name), bundle.Name)
	assert.Equal(t, "fleet-local", bundle.Namespace)
	assert.Len(t, bundle.Name, MaxHelmReleaseNameLength)
	assert.Len(t, bundle.Spec.Helm.ReleaseName, MaxHelmReleaseNameLength)
}

func TestOnChangeCopiesBundleStatus(t *testing.T) {
	bundleStatus := v1alpha1.BundleStatus{
		Summary:    v1alpha1.BundleSummary{Ready: 1, DesiredReady: 1},
		Conditions: []genericcondition.GenericCondition{{Type: "Ready", Status: "True"}},
		Display:    v1alpha1.BundleDisplay{ReadyClusters: "1/1"},
	}
	bundles := map[string]*v1alpha1.Bundle{
		"fleet-local/mcc-demo": {Status: bundleStatus},
	}

	_, status := onChange(t, demoManagedChart(), &fakeFetcher{archive: chartArchive(t, "testdata/demo", "demo")}, bundles)

	assert.Equal(t, bundleStatus, status.BundleStatus)
}

func TestOnChangeWithoutBundleKeepsStatus(t *testing.T) {
	mcc := demoManagedChart()
	mcc.Status.Display.ReadyClusters = "0/1"

	_, status := onChange(t, mcc, &fakeFetcher{archive: chartArchive(t, "testdata/demo", "demo")}, nil)

	assert.Equal(t, mcc.Status, status)
}

func TestOnChangeFetchError(t *testing.T) {
	fetchErr := errors.New("index unavailable")
	h := &handler{charts: &fakeFetcher{err: fetchErr}, bundleCache: fakeBundleCache{}}

	objs, _, err := h.OnChange(demoManagedChart(), v3.ManagedChartStatus{})

	assert.ErrorIs(t, err, fetchErr)
	assert.Empty(t, objs)
}
