package managedchart

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testIndex = `apiVersion: v1
entries:
  demo:
  - name: demo
    version: 0.2.0
    urls:
    - demo-0.2.0.tgz
  - name: demo
    version: 0.1.0
    urls:
    - charts/demo-0.1.0.tgz
  absolute:
  - name: absolute
    version: 1.0.0
    urls:
    - %s/elsewhere/absolute-1.0.0.tgz
  missing:
  - name: missing
    version: 1.0.0
    urls:
    - missing-1.0.0.tgz
  nourl:
  - name: nourl
    version: 1.0.0
`

// newTestRepo serves testIndex under /repo and records each request.
func newTestRepo(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var requests []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.RequestURI())
		switch r.URL.Path {
		case "/repo/index.yaml":
			_, _ = fmt.Fprintf(w, testIndex, srv.URL)
		case "/repo/demo-0.2.0.tgz", "/repo/charts/demo-0.1.0.tgz", "/elsewhere/absolute-1.0.0.tgz":
			_, _ = io.WriteString(w, "archive "+r.URL.Path)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

func fetch(t *testing.T, f *repoFetcher, repoName, chart, version string) (string, error) {
	t.Helper()
	rc, err := f.Chart(repoName, chart, version)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	require.NoError(t, err)
	return string(data), nil
}

func TestRepoFetcherChart(t *testing.T) {
	srv, requests := newTestRepo(t)

	tests := []struct {
		name         string
		repoURL      string
		chart        string
		version      string
		want         string
		wantRequests []string
	}{
		{
			name:         "relative URL",
			repoURL:      srv.URL + "/repo",
			chart:        "demo",
			version:      "0.2.0",
			want:         "archive /repo/demo-0.2.0.tgz",
			wantRequests: []string{"/repo/index.yaml", "/repo/demo-0.2.0.tgz"},
		},
		{
			name:         "relative URL with a path, repo URL with a trailing slash",
			repoURL:      srv.URL + "/repo/",
			chart:        "demo",
			version:      "0.1.0",
			want:         "archive /repo/charts/demo-0.1.0.tgz",
			wantRequests: []string{"/repo/index.yaml", "/repo/charts/demo-0.1.0.tgz"},
		},
		{
			name:         "empty version picks the latest",
			repoURL:      srv.URL + "/repo",
			chart:        "demo",
			want:         "archive /repo/demo-0.2.0.tgz",
			wantRequests: []string{"/repo/index.yaml", "/repo/demo-0.2.0.tgz"},
		},
		{
			name:         "repo query string is kept for relative URLs",
			repoURL:      srv.URL + "/repo?token=x",
			chart:        "demo",
			version:      "0.2.0",
			want:         "archive /repo/demo-0.2.0.tgz",
			wantRequests: []string{"/repo/index.yaml?token=x", "/repo/demo-0.2.0.tgz?token=x"},
		},
		{
			name:         "absolute URL",
			repoURL:      srv.URL + "/repo",
			chart:        "absolute",
			version:      "1.0.0",
			want:         "archive /elsewhere/absolute-1.0.0.tgz",
			wantRequests: []string{"/repo/index.yaml", "/elsewhere/absolute-1.0.0.tgz"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			*requests = nil
			f := newRepoFetcher(map[string]string{"harvester-charts": tt.repoURL})

			got, err := fetch(t, f, "harvester-charts", tt.chart, tt.version)

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantRequests, *requests)
		})
	}
}

func TestRepoFetcherErrors(t *testing.T) {
	srv, _ := newTestRepo(t)
	repos := map[string]string{
		"harvester-charts": srv.URL + "/repo",
		"no-index":         srv.URL + "/nothing-here",
	}

	tests := []struct {
		name    string
		repo    string
		chart   string
		version string
		wantErr string
	}{
		{name: "unknown repo", repo: "rancher-charts", chart: "demo", wantErr: `repo "rancher-charts" has no URL`},
		{name: "index not found", repo: "no-index", chart: "demo", wantErr: "/nothing-here/index.yaml: 404 Not Found"},
		{name: "unknown chart", repo: "harvester-charts", chart: "other", wantErr: "failed to find chart other"},
		{name: "unknown version", repo: "harvester-charts", chart: "demo", version: "9.9.9", wantErr: `failed to find chart demo version "9.9.9"`},
		{name: "archive not found", repo: "harvester-charts", chart: "missing", version: "1.0.0", wantErr: "/repo/missing-1.0.0.tgz: 404 Not Found"},
		{name: "no archive URL", repo: "harvester-charts", chart: "nourl", version: "1.0.0", wantErr: "has no URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := fetch(t, newRepoFetcher(repos), tt.repo, tt.chart, tt.version)
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestProxyFromEnvironment(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://proxy.example.com:3128")
	t.Setenv("HTTPS_PROXY", "http://proxy.example.com:3128")
	t.Setenv("NO_PROXY", "internal.example.com")
	proxy := proxyFromEnvironment()

	tests := []struct {
		url       string
		wantProxy bool
	}{
		{url: "http://harvester-cluster-repo.cattle-system/charts/index.yaml"},
		{url: "http://harvester-cluster-repo.cattle-system.svc/charts/index.yaml"},
		{url: "http://harvester-cluster-repo.cattle-system.svc.cluster.local/charts/index.yaml"},
		{url: "https://charts.internal.example.com/index.yaml"},
		{url: "https://charts.example.com/index.yaml", wantProxy: true},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			u, err := url.Parse(tt.url)
			require.NoError(t, err)

			got, err := proxy(&http.Request{URL: u})

			require.NoError(t, err)
			if tt.wantProxy {
				require.NotNil(t, got)
				assert.Equal(t, "proxy.example.com:3128", got.Host)
			} else {
				assert.Nil(t, got)
			}
		})
	}
}
