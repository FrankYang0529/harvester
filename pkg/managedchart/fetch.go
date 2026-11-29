package managedchart

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"
	"helm.sh/helm/v3/pkg/repo"
	"sigs.k8s.io/yaml"

	"github.com/harvester/harvester/pkg/util"
)

// chartFetcher returns the archive of a chart version from a named repo.
type chartFetcher interface {
	Chart(repoName, chartName, version string) (io.ReadCloser, error)
}

// repoFetcher reads charts from plain Helm repos. It replaces Rancher's
// catalogv2 content manager, which resolved repo names through ClusterRepos.
type repoFetcher struct {
	// repos maps a ManagedChart's spec.repoName to the repo's base URL.
	repos  map[string]string
	client *http.Client
}

func newRepoFetcher(repos map[string]string) *repoFetcher {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = proxyFromEnvironment()
	return &repoFetcher{
		repos:  repos,
		client: &http.Client{Transport: transport, Timeout: 5 * time.Minute},
	}
}

// proxyFromEnvironment honors HTTP_PROXY, HTTPS_PROXY and NO_PROXY, and always
// adds Harvester's built-in NO_PROXY entries (cattle-system, .svc,
// .cluster.local and others), so the in-cluster repo never goes through a proxy.
func proxyFromEnvironment() func(*http.Request) (*url.URL, error) {
	config := httpproxy.FromEnvironment()
	config.NoProxy = util.AddBuiltInNoProxy(config.NoProxy)
	proxy := config.ProxyFunc()
	return func(req *http.Request) (*url.URL, error) {
		return proxy(req.URL)
	}
}

func (f *repoFetcher) Chart(repoName, chartName, version string) (io.ReadCloser, error) {
	repoURL, ok := f.repos[repoName]
	if !ok {
		return nil, fmt.Errorf("repo %q has no URL, map it with --repo %s=<url>", repoName, repoName)
	}

	indexURL, err := url.JoinPath(repoURL, "index.yaml")
	if err != nil {
		return nil, err
	}
	data, err := f.get(indexURL)
	if err != nil {
		return nil, err
	}
	index := &repo.IndexFile{}
	if err := yaml.Unmarshal(data, index); err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w", indexURL, err)
	}
	index.SortEntries()

	chart, err := index.Get(chartName, version)
	if err != nil {
		return nil, fmt.Errorf("failed to find chart %s version %q in %s: %w", chartName, version, indexURL, err)
	}
	if len(chart.URLs) == 0 {
		return nil, fmt.Errorf("chart %s version %s in %s has no URL", chartName, chart.Version, indexURL)
	}
	chartURL, err := resolveChartURL(repoURL, chart.URLs[0])
	if err != nil {
		return nil, err
	}
	data, err = f.get(chartURL)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

// resolveChartURL resolves a chart URL from an index against the repo URL,
// the same way Rancher's catalogv2 http.Chart does.
func resolveChartURL(repoURL, chartURL string) (string, error) {
	u, err := url.Parse(chartURL)
	if err != nil {
		return "", err
	}
	if u.IsAbs() {
		return u.String(), nil
	}
	base, err := url.Parse(repoURL)
	if err != nil {
		return "", err
	}
	// Prevent ResolveReference from stripping the last path element.
	base.Path = strings.TrimSuffix(base.Path, "/") + "/"
	u = base.ResolveReference(u)
	// Keep the repo URL's query string, which may carry a credential.
	u.RawQuery = base.RawQuery
	return u.String(), nil
}

func (f *repoFetcher) get(u string) ([]byte, error) {
	resp, err := f.client.Get(u)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to download %s: %s", u, resp.Status)
	}
	return io.ReadAll(resp.Body)
}
