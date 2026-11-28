package managedchart

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseFlags(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    options
		wantErr string
	}{
		{
			name: "defaults",
			want: options{
				threadiness:             5,
				leaderElectionNamespace: "kube-system",
				repos:                   repoFlag{"harvester-charts": "http://harvester-cluster-repo.cattle-system/charts"},
			},
		},
		{
			name: "repos add to and override the default",
			args: []string{
				"--kubeconfig=/tmp/kubeconfig",
				"--threadiness=2",
				"--leader-election-namespace=harvester-system",
				"--repo=harvester-charts=http://127.0.0.1:8080/charts",
				"--repo", "extra=https://charts.example.com",
			},
			want: options{
				kubeconfig:              "/tmp/kubeconfig",
				threadiness:             2,
				leaderElectionNamespace: "harvester-system",
				repos: repoFlag{
					"harvester-charts": "http://127.0.0.1:8080/charts",
					"extra":            "https://charts.example.com",
				},
			},
		},
		{name: "repo without a URL", args: []string{"--repo=harvester-charts"}, wantErr: "want name=url"},
		{name: "repo without a name", args: []string{"--repo==http://x/charts"}, wantErr: "want name=url"},
		{name: "repo with a relative URL", args: []string{"--repo=x=charts"}, wantErr: "want an http or https URL"},
		{name: "positional argument", args: []string{"extra"}, wantErr: "unexpected arguments"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseFlags(tt.args)
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, *got)
		})
	}
}
