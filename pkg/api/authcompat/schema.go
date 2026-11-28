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

// createOnlySchemas are the ext.cattle.io types the UI creates. Routes serves the POSTs; the
// schemas only advertise them, because the UI decides from a schema's collectionMethods
// whether it may create one, and posts to its collection link.
var createOnlySchemas = []string{
	"ext.cattle.io.selfuser",
	"ext.cattle.io.passwordchangerequest",
}

// RegisterSchema adds the schemas the UI looks for in /v1/schemas, and fills an empty setting
// value from its default, as Rancher's steve does.
func RegisterSchema(_ *config.Scaled, server *server.Server, _ config.Options) error {
	for _, id := range createOnlySchemas {
		server.BaseSchemas.MustAddSchema(types.APISchema{
			Schema: &schemas.Schema{
				ID:                id,
				CollectionMethods: []string{http.MethodPost},
				ResourceMethods:   []string{},
			},
			Store: &empty.Store{},
		})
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
