package mcmsettings

import (
	"context"

	ctlcatalogv1 "github.com/rancher/rancher/pkg/generated/controllers/catalog.cattle.io/v1"

	"github.com/harvester/harvester/pkg/config"
)

const (
	clusterRepoHandler = "cluster-repo-handler"
)

type mcmSettingsHandler struct {
	clusterRepoClient ctlcatalogv1.ClusterRepoClient
}

func Register(ctx context.Context, management *config.Management, _ config.Options) error {
	clusterRepoController := management.CatalogFactory.Catalog().V1().ClusterRepo()
	h := &mcmSettingsHandler{
		clusterRepoClient: clusterRepoController,
	}

	clusterRepoController.OnChange(ctx, clusterRepoHandler, h.patchClusterRepos)
	return nil
}
