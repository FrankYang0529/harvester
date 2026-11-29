// Package authcompat serves the Rancher API paths that the Harvester UI calls, for Harvester's
// only user, admin, so the UI works without the embedded Rancher. Each handler answers in the
// shape that @rancher/shell reads.
package authcompat

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/gorilla/mux"
	rancherv3 "github.com/rancher/rancher/pkg/apis/management.cattle.io/v3"
	mgmtv3 "github.com/rancher/rancher/pkg/generated/controllers/management.cattle.io/v3"
	"github.com/rancher/wrangler/v3/pkg/schemas/validation"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/harvester/harvester/pkg/auth"
	harvsettings "github.com/harvester/harvester/pkg/settings"
)

var badRequest = validation.ErrorCode{Code: "BadRequest", Status: http.StatusBadRequest}

// Handler serves the Rancher-compatible endpoints.
type Handler struct {
	auth *auth.Manager
	// settings are Rancher's management.cattle.io settings, which keep the UI's options.
	settings  mgmtv3.SettingClient
	kube      kubernetes.Interface
	namespace string
	// kubeconfigTTL returns the kubeconfig-default-token-ttl-minutes setting.
	kubeconfigTTL func() string
}

// NewHandler returns the handler. namespace is the Harvester namespace.
func NewHandler(authManager *auth.Manager, settings mgmtv3.SettingClient, kube kubernetes.Interface, namespace string) *Handler {
	return &Handler{
		auth:          authManager,
		settings:      settings,
		kube:          kube,
		namespace:     namespace,
		kubeconfigTTL: harvsettings.KubeconfigTTL.Get,
	}
}

// Routes registers the endpoints on m. k8sResource serves a user other than admin from the
// users CRD, as steve would. k8sProxy is steve's proxy to the Kubernetes API, which
// impersonates the request's user.
func (h *Handler) Routes(m *mux.Router, k8sResource, k8sProxy http.Handler) {
	m.Path("/v1-public/authproviders").Methods(http.MethodGet).HandlerFunc(h.authProviders)
	m.Path("/v1-public/login").Methods(http.MethodPost).HandlerFunc(h.login)
	m.Path("/v1/logout").Methods(http.MethodPost).HandlerFunc(h.logout)
	// The UI posts to the collection link of each ext.cattle.io schema, which is the singular
	// type: /v1/ext.cattle.io.selfuser. Scripts written against Rancher's ext API use the plural.
	m.Path("/v1/{type:ext\\.cattle\\.io\\.selfusers?}").Methods(http.MethodPost).HandlerFunc(h.selfUser)
	m.Path("/v1/{type:ext\\.cattle\\.io\\.passwordchangerequests?}").Methods(http.MethodPost).HandlerFunc(h.changePassword)
	m.Path("/v1/{type:management\\.cattle\\.io\\.users}/{nameorns}").Methods(http.MethodGet).Handler(h.user(k8sResource))
	// Rancher's v3 login and password change, for scripts and the documented API.
	m.Path("/v3-public/localProviders/local").Methods(http.MethodPost).HandlerFunc(h.v3Login)
	m.Path("/v3/users").Methods(http.MethodPost).HandlerFunc(h.v3ChangePassword)
	m.Path("/v3/principals").Methods(http.MethodGet).HandlerFunc(h.principals)
	m.Path("/v3/principals/{id}").Methods(http.MethodGet).HandlerFunc(h.principal)

	m.Path("/rancherversion").Methods(http.MethodGet).HandlerFunc(h.rancherVersion)
	m.Path("/v1/{type:ext\\.cattle\\.io\\.kubeconfigs?}").Methods(http.MethodPost).HandlerFunc(h.kubeconfig)
	m.Path("/v1/userpreferences").Methods(http.MethodGet).HandlerFunc(h.preferences)
	m.Path("/v1/userpreferences/{id}").Methods(http.MethodGet).HandlerFunc(h.preference)
	m.Path("/v1/userpreferences/{id}").Methods(http.MethodPut).HandlerFunc(h.updatePreference)
	m.Path("/v3/schemas").Methods(http.MethodGet).HandlerFunc(h.schemas)
	m.Path("/v3/subscribe").Methods(http.MethodGet).HandlerFunc(h.subscribe)
	m.Path("/v3/tokens").Methods(http.MethodGet).HandlerFunc(h.tokens)
	m.Path("/v3/tokens").Methods(http.MethodPost).HandlerFunc(h.createToken)
	m.Path("/v3/tokens/{id}").Methods(http.MethodGet).HandlerFunc(h.token)
	m.Path("/v3/tokens/{id}").Methods(http.MethodDelete).HandlerFunc(h.deleteToken)
	// Rancher's path to the local cluster's API. The UI's Longhorn link uses it.
	m.PathPrefix("/k8s/clusters/local/").Handler(http.StripPrefix("/k8s/clusters/local", k8sProxy))
}

// settingValue returns a Rancher setting's value, its default when the value is empty, and
// fallback when the setting is missing.
func (h *Handler) settingValue(name, fallback string) string {
	s, err := h.settings.Get(name, metav1.GetOptions{})
	switch {
	case err != nil:
		return fallback
	case s.Value != "":
		return s.Value
	case s.Default != "":
		return s.Default
	}
	return fallback
}

func (h *Handler) settingInt(name string, fallback int64) int64 {
	v, err := strconv.ParseInt(h.settingValue(name, ""), 10, 64)
	if err != nil {
		return fallback
	}
	return v
}

func (h *Handler) setSetting(name, value string) error {
	s, err := h.settings.Get(name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = h.settings.Create(&rancherv3.Setting{ObjectMeta: metav1.ObjectMeta{Name: name}, Value: value})
		return err
	}
	if err != nil || s.Value == value {
		return err
	}
	s = s.DeepCopy()
	s.Value = value
	_, err = h.settings.Update(s)
	return err
}

func writeJSON(rw http.ResponseWriter, status int, body any) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(status)
	_ = json.NewEncoder(rw).Encode(body)
}

func writeServerError(rw http.ResponseWriter, err error) {
	auth.WriteError(rw, validation.ServerError, err.Error())
}

// hasAction reports whether req asks for the norman action name, and answers 404 when it
// does not.
func hasAction(rw http.ResponseWriter, req *http.Request, name string) bool {
	if req.URL.Query().Get("action") == name {
		return true
	}
	auth.WriteError(rw, validation.NotFound, "action not found")
	return false
}

func decode(rw http.ResponseWriter, req *http.Request, into any) bool {
	if err := json.NewDecoder(req.Body).Decode(into); err != nil {
		auth.WriteError(rw, validation.InvalidBodyContent, "invalid request body")
		return false
	}
	return true
}
