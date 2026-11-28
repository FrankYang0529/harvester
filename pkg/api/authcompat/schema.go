package authcompat

import (
	"net/http"

	"github.com/rancher/apiserver/pkg/store/empty"
	"github.com/rancher/apiserver/pkg/types"
	steveschema "github.com/rancher/steve/pkg/schema"
	"github.com/rancher/steve/pkg/server"
	"github.com/rancher/wrangler/v3/pkg/schemas"

	"github.com/harvester/harvester/pkg/config"
)

// advertisedSchemas are the types Routes serves that the UI looks up in /v1/schemas: it
// decides from a schema's methods whether it may create or update one, and uses its links.
var advertisedSchemas = []schemas.Schema{
	{ID: "ext.cattle.io.selfuser", CollectionMethods: []string{http.MethodPost}, ResourceMethods: []string{}},
	{ID: "ext.cattle.io.passwordchangerequest", CollectionMethods: []string{http.MethodPost}, ResourceMethods: []string{}},
	{ID: "ext.cattle.io.kubeconfig", CollectionMethods: []string{http.MethodPost}, ResourceMethods: []string{}},
	{ID: "userpreference", CollectionMethods: []string{http.MethodGet}, ResourceMethods: []string{http.MethodGet, http.MethodPut}},
}

// RegisterSchema adds the schemas the UI looks for in /v1/schemas, and fills an empty setting
// value from its default, as Rancher's steve does.
func RegisterSchema(_ *config.Scaled, server *server.Server, _ config.Options) error {
	for i := range advertisedSchemas {
		server.BaseSchemas.MustAddSchema(types.APISchema{Schema: &advertisedSchemas[i], Store: &empty.Store{}})
	}
	server.SchemaFactory.AddTemplate(steveschema.Template{
		Group:     "management.cattle.io",
		Kind:      "Setting",
		Formatter: fillSettingValue,
	})
	return nil
}

// fillSettingValue is Rancher's settings formatter. The UI reads value, and Rancher leaves it
// empty for a setting that keeps its default.
func fillSettingValue(_ *types.APIRequest, resource *types.RawResource) {
	data := resource.APIObject.Data()
	if data.String("value") == "" {
		data.Set("value", data.String("default"))
	}
}
