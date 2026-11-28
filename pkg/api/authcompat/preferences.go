package authcompat

import (
	"net/http"

	"github.com/gorilla/mux"
	"github.com/rancher/wrangler/v3/pkg/schemas/validation"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/harvester/harvester/pkg/auth"
)

// preferencesConfigMap keeps admin's UI preferences, such as the theme and the namespace
// filter, as string values the UI encodes itself.
const preferencesConfigMap = "harvester-admin-preferences"

func preferenceObject(data map[string]string) map[string]any {
	if data == nil {
		data = map[string]string{}
	}
	link := "/v1/userpreferences/" + auth.AdminUserID
	return map[string]any{
		"id":    auth.AdminUserID,
		"type":  "userpreference",
		"data":  data,
		"links": map[string]any{"self": link, "update": link},
	}
}

// loadPreferences returns the preferences ConfigMap, or a new one and false when there is none.
func (h *Handler) loadPreferences(req *http.Request) (*corev1.ConfigMap, bool, error) {
	cm, err := h.kube.CoreV1().ConfigMaps(h.namespace).Get(req.Context(), preferencesConfigMap, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: preferencesConfigMap, Namespace: h.namespace}}, false, nil
	}
	return cm, err == nil, err
}

// preferences lists admin's preferences. The UI reads the first item.
func (h *Handler) preferences(rw http.ResponseWriter, req *http.Request) {
	cm, _, err := h.loadPreferences(req)
	if err != nil {
		writeServerError(rw, err)
		return
	}
	writeJSON(rw, http.StatusOK, map[string]any{
		"type":         "collection",
		"resourceType": "userpreference",
		"data":         []map[string]any{preferenceObject(cm.Data)},
	})
}

func (h *Handler) preference(rw http.ResponseWriter, req *http.Request) {
	if mux.Vars(req)["id"] != auth.AdminUserID {
		auth.WriteError(rw, validation.NotFound, "preference not found")
		return
	}
	cm, _, err := h.loadPreferences(req)
	if err != nil {
		writeServerError(rw, err)
		return
	}
	writeJSON(rw, http.StatusOK, preferenceObject(cm.Data))
}

type preferenceRequest struct {
	Data map[string]string `json:"data"`
}

// updatePreference replaces admin's preferences. The UI reads them, sets one, and writes them
// all back.
func (h *Handler) updatePreference(rw http.ResponseWriter, req *http.Request) {
	if mux.Vars(req)["id"] != auth.AdminUserID {
		auth.WriteError(rw, validation.NotFound, "preference not found")
		return
	}
	var in preferenceRequest
	if !decode(rw, req, &in) {
		return
	}
	cm, exists, err := h.loadPreferences(req)
	if err != nil {
		writeServerError(rw, err)
		return
	}
	cm = cm.DeepCopy()
	cm.Data = in.Data
	configMaps := h.kube.CoreV1().ConfigMaps(h.namespace)
	if !exists {
		cm, err = configMaps.Create(req.Context(), cm, metav1.CreateOptions{})
	} else {
		cm, err = configMaps.Update(req.Context(), cm, metav1.UpdateOptions{})
	}
	if err != nil {
		writeServerError(rw, err)
		return
	}
	writeJSON(rw, http.StatusOK, preferenceObject(cm.Data))
}
