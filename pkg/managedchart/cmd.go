package managedchart

import (
	"context"
	"flag"
	"fmt"
	"net/url"
	"sort"
	"strings"

	v3 "github.com/rancher/rancher/pkg/apis/management.cattle.io/v3"
	"github.com/rancher/rancher/pkg/generated/controllers/fleet.cattle.io"
	"github.com/rancher/rancher/pkg/generated/controllers/management.cattle.io"
	"github.com/rancher/wrangler/v3/pkg/apply"
	"github.com/rancher/wrangler/v3/pkg/kubeconfig"
	"github.com/rancher/wrangler/v3/pkg/leader"
	"github.com/rancher/wrangler/v3/pkg/signals"
	"github.com/rancher/wrangler/v3/pkg/start"
	"github.com/sirupsen/logrus"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/harvester/harvester/pkg/util/crd"
)

const (
	// Subcommand is the harvester argument that runs this controller.
	Subcommand = "managedchart-controller"

	leaseName = "harvester-managedchart-controller"
)

// defaultRepos maps the repo name of Harvester's ManagedCharts to the
// in-cluster harvester-cluster-repo.
var defaultRepos = map[string]string{
	"harvester-charts": "http://harvester-cluster-repo.cattle-system/charts",
}

type options struct {
	kubeconfig              string
	threadiness             int
	leaderElectionNamespace string
	repos                   repoFlag
}

// repoFlag collects --repo name=url pairs on top of defaultRepos.
type repoFlag map[string]string

func (r repoFlag) String() string {
	pairs := make([]string, 0, len(r))
	for name, u := range r {
		pairs = append(pairs, name+"="+u)
	}
	sort.Strings(pairs)
	return strings.Join(pairs, ",")
}

func (r repoFlag) Set(value string) error {
	name, repoURL, ok := strings.Cut(value, "=")
	if !ok || name == "" {
		return fmt.Errorf("want name=url, got %q", value)
	}
	u, err := url.Parse(repoURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("repo %s: want an http or https URL, got %q", name, repoURL)
	}
	r[name] = repoURL
	return nil
}

func parseFlags(args []string) (*options, error) {
	opts := &options{repos: repoFlag{}}
	for name, u := range defaultRepos {
		opts.repos[name] = u
	}

	fs := flag.NewFlagSet(Subcommand, flag.ContinueOnError)
	fs.StringVar(&opts.kubeconfig, "kubeconfig", "", "Path to a kubeconfig. Empty uses $KUBECONFIG or the in-cluster config")
	fs.IntVar(&opts.threadiness, "threadiness", 5, "Number of ManagedCharts reconciled in parallel")
	fs.StringVar(&opts.leaderElectionNamespace, "leader-election-namespace", "kube-system", "Namespace of the leader election lease")
	fs.Var(opts.repos, "repo", "Map a ManagedChart spec.repoName to a Helm repo URL, as name=url. Repeatable")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected arguments %v", fs.Args())
	}
	return opts, nil
}

// Run runs the ManagedChart controller until the process is signalled. It
// turns each management.cattle.io ManagedChart into a fleet Bundle, as
// Rancher's controller did.
func Run(args []string) error {
	opts, err := parseFlags(args)
	if err != nil {
		return err
	}

	ctx := signals.SetupSignalContext()
	restConfig, err := kubeconfig.GetNonInteractiveClientConfig(opts.kubeconfig).ClientConfig()
	if err != nil {
		return fmt.Errorf("failed to load kubeconfig: %w", err)
	}

	// Fresh installs have no Rancher to create the CRD. Existing clusters
	// already have Rancher's, which this updates in place.
	if err := ensureCRD(ctx, restConfig); err != nil {
		return fmt.Errorf("failed to create the ManagedChart CRD: %w", err)
	}

	k8s, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return err
	}
	mgmt, err := management.NewFactoryFromConfig(restConfig)
	if err != nil {
		return err
	}
	fleetFactory, err := fleet.NewFactoryFromConfig(restConfig)
	if err != nil {
		return err
	}
	applier, err := apply.NewForConfig(restConfig)
	if err != nil {
		return err
	}

	logrus.Infof("Starting %s with repos %s", Subcommand, opts.repos)
	leader.RunOrDie(ctx, opts.leaderElectionNamespace, leaseName, k8s, func(ctx context.Context) {
		Register(ctx,
			mgmt.Management().V3().ManagedChart(),
			fleetFactory.Fleet().V1alpha1().Bundle(),
			applier,
			newRepoFetcher(opts.repos))
		if err := start.All(ctx, opts.threadiness, mgmt, fleetFactory); err != nil {
			logrus.Fatalf("Failed to start %s: %v", Subcommand, err)
		}
	})
	return nil
}

func ensureCRD(ctx context.Context, restConfig *rest.Config) error {
	factory, err := crd.NewFactoryFromClient(ctx, restConfig)
	if err != nil {
		return err
	}
	_, err = factory.CreateCRDs(ctx, true,
		crd.FromGV(v3.SchemeGroupVersion, "ManagedChart", v3.ManagedChart{}).WithStatus())
	return err
}
