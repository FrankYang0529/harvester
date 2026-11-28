package authcompat

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/harvester/harvester/pkg/auth"
)

// loggedIn returns a browser after the UI's first login.
func loggedIn(t *testing.T, s *testServer) *browser {
	t.Helper()
	b := s.browser()
	require.Equal(t, http.StatusOK, b.do(http.MethodPost, "/v1-public/login", login("admin")).Code)
	return b
}

// The body the UI's Download KubeConfig button posts.
const uiKubeconfig = `{"type":"ext.cattle.io.kubeconfig","spec":{"clusters":["local"],"includeDefaultEntry":false}}`

func TestKubeconfig(t *testing.T) {
	s := newServer(t)
	b := loggedIn(t, s)

	rw := b.do(http.MethodPost, "/v1/ext.cattle.io.kubeconfig", uiKubeconfig)
	require.Equal(t, http.StatusCreated, rw.Code, rw.Body.String())
	out := decodeBody(t, rw)
	id := out["id"].(string)
	assert.True(t, strings.HasPrefix(id, "kubeconfig-"), id)
	assert.Equal(t, "ext.cattle.io.kubeconfig", out["type"])

	config, err := clientcmd.Load([]byte(out["status"].(map[string]any)["value"].(string)))
	require.NoError(t, err)
	ctx := config.Contexts[config.CurrentContext]
	require.NotNil(t, ctx)
	assert.Equal(t, "https://10.0.0.10:6443", config.Clusters[ctx.Cluster].Server)
	assert.Equal(t, testCA, string(config.Clusters[ctx.Cluster].CertificateAuthorityData))
	assert.Equal(t, "sa-token-1", config.AuthInfos[ctx.AuthInfo].Token)

	require.Len(t, s.tokenRequests, 1)
	tr := s.tokenRequests[0]
	assert.Equal(t, auth.KubeconfigServiceAccount, tr.Name)
	require.NotNil(t, tr.Spec.BoundObjectRef)
	assert.Equal(t, "Secret", tr.Spec.BoundObjectRef.Kind)
	assert.Equal(t, id, tr.Spec.BoundObjectRef.Name, "the token is bound to the token Secret")
	assert.Equal(t, int64(10*365*24*3600), *tr.Spec.ExpirationSeconds, "a TTL setting of 0 asks for a long-lived token")

	binding, err := s.secrets.CoreV1().Secrets(namespace).Get(t.Context(), id, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, string(auth.KindKubeconfig), binding.Labels[auth.KindLabel])
}

func TestKubeconfigTTLAndIPv6(t *testing.T) {
	s := newServer(t)
	s.kubeconfigTTL = "30"
	vip, err := s.kube.CoreV1().ConfigMaps(namespace).Get(t.Context(), "vip", metav1.GetOptions{})
	require.NoError(t, err)
	vip.Data["ip"] = "fd00::10"
	_, err = s.kube.CoreV1().ConfigMaps(namespace).Update(t.Context(), vip, metav1.UpdateOptions{})
	require.NoError(t, err)
	b := loggedIn(t, s)

	rw := b.do(http.MethodPost, "/v1/ext.cattle.io.kubeconfig", uiKubeconfig)
	require.Equal(t, http.StatusCreated, rw.Code, rw.Body.String())
	config, err := clientcmd.Load([]byte(decodeBody(t, rw)["status"].(map[string]any)["value"].(string)))
	require.NoError(t, err)
	assert.Equal(t, "https://[fd00::10]:6443", config.Clusters[config.Contexts[config.CurrentContext].Cluster].Server)
	assert.Equal(t, int64(1800), *s.tokenRequests[0].Spec.ExpirationSeconds)
}

func TestKubeconfigTokenRequestFailureLeavesNoBinding(t *testing.T) {
	s := newServer(t)
	s.kube.PrependReactor("create", "serviceaccounts", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("serviceaccount not found")
	})
	b := loggedIn(t, s)

	rw := b.do(http.MethodPost, "/v1/ext.cattle.io.kubeconfig", uiKubeconfig)
	assert.Equal(t, http.StatusInternalServerError, rw.Code)
	secrets, err := s.secrets.CoreV1().Secrets(namespace).List(t.Context(), metav1.ListOptions{LabelSelector: auth.KindLabel + "=kubeconfig"})
	require.NoError(t, err)
	assert.Empty(t, secrets.Items)
}

func TestLocalClusterProxy(t *testing.T) {
	s := newServer(t)
	const longhorn = "/api/v1/namespaces/longhorn-system/services/http:longhorn-frontend:80/proxy/"
	assert.Equal(t, http.StatusUnauthorized, s.browser().do(http.MethodGet, "/k8s/clusters/local"+longhorn, "").Code)

	rw := loggedIn(t, s).do(http.MethodGet, "/k8s/clusters/local"+longhorn, "")
	assert.Equal(t, http.StatusTeapot, rw.Code)
	require.NotNil(t, s.proxy)
	assert.Equal(t, longhorn, s.proxy.URL.Path)
}

func TestV3Schemas(t *testing.T) {
	rw := loggedIn(t, newServer(t)).do(http.MethodGet, "/v3/schemas", "")
	require.Equal(t, http.StatusOK, rw.Code)
	data := decodeBody(t, rw)["data"].([]any)
	require.Len(t, data, 1)
	token := data[0].(map[string]any)
	assert.Equal(t, "token", token["id"])
	assert.Equal(t, "/v3/tokens", token["links"].(map[string]any)["collection"])
}

func TestAPIKeys(t *testing.T) {
	s := newServer(t)
	b := loggedIn(t, s)

	rw := b.do(http.MethodGet, "/v3/tokens", "")
	require.Equal(t, http.StatusOK, rw.Code)
	list := decodeBody(t, rw)["data"].([]any)
	require.Len(t, list, 1)
	assert.Equal(t, true, list[0].(map[string]any)["current"], "the UI hides the session it runs in")
	assert.Equal(t, "UI session", list[0].(map[string]any)["description"])

	// The body the Account page's Create API Key form posts.
	rw = b.do(http.MethodPost, "/v3/tokens", `{"type":"token","description":"terraform","ttl":3600000}`)
	require.Equal(t, http.StatusCreated, rw.Code, rw.Body.String())
	created := decodeBody(t, rw)
	bearer := created["token"].(string)
	id := created["id"].(string)
	assert.True(t, strings.HasPrefix(bearer, id+":"), bearer)
	assert.Equal(t, float64(3600000), created["ttl"])
	assert.Equal(t, true, created["isDerived"])

	req := httptest.NewRequest(http.MethodGet, "/v3/tokens/"+id, nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	rw = httptest.NewRecorder()
	s.handler.ServeHTTP(rw, req)
	require.Equal(t, http.StatusOK, rw.Code)
	assert.Equal(t, true, decodeBody(t, rw)["current"])

	rw = b.do(http.MethodDelete, "/v3/tokens/"+id, "")
	assert.Equal(t, http.StatusNoContent, rw.Code)
	rw = httptest.NewRecorder()
	s.handler.ServeHTTP(rw, req)
	assert.Equal(t, http.StatusUnauthorized, rw.Code, "a deleted key stops working")

	rw = b.do(http.MethodDelete, "/v3/tokens/"+auth.CredentialSecretName, "")
	assert.Equal(t, http.StatusNotFound, rw.Code)
	_, err := s.secrets.CoreV1().Secrets(namespace).Get(t.Context(), auth.CredentialSecretName, metav1.GetOptions{})
	assert.NoError(t, err, "the token API must not delete the credential")
}

func TestV3SubscribePings(t *testing.T) {
	s := newServer(t)
	b := loggedIn(t, s)
	srv := httptest.NewServer(s.handler)
	defer srv.Close()

	header := http.Header{}
	header.Add("Cookie", (&http.Cookie{Name: auth.SessionCookie, Value: b.cookies[auth.SessionCookie].Value}).String())
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/v3/subscribe?sockId=1", header)
	require.NoError(t, err)
	defer resp.Body.Close()
	defer conn.Close()

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"resourceType":"principal"}`)))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
	var msg map[string]any
	require.NoError(t, conn.ReadJSON(&msg))
	assert.Equal(t, "ping", msg["name"])
}

func TestPreferences(t *testing.T) {
	s := newServer(t)
	b := loggedIn(t, s)

	rw := b.do(http.MethodGet, "/v1/userpreferences", "")
	require.Equal(t, http.StatusOK, rw.Code)
	pref := decodeBody(t, rw)["data"].([]any)[0].(map[string]any)
	assert.Equal(t, auth.AdminUserID, pref["id"])
	update := pref["links"].(map[string]any)["update"].(string)
	assert.Equal(t, "/v1/userpreferences/"+auth.AdminUserID, update)

	for _, theme := range []string{`\"ui-dark\"`, `\"ui-light\"`} {
		rw = b.do(http.MethodPut, update, `{"id":"harvester-admin","type":"userpreference","data":{"theme":"`+theme+`"}}`)
		require.Equal(t, http.StatusOK, rw.Code, rw.Body.String())
	}
	rw = b.do(http.MethodGet, update, "")
	require.Equal(t, http.StatusOK, rw.Code)
	assert.Equal(t, map[string]any{"theme": `"ui-light"`}, decodeBody(t, rw)["data"])

	cm, err := s.kube.CoreV1().ConfigMaps(namespace).Get(t.Context(), preferencesConfigMap, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"theme": `"ui-light"`}, cm.Data)
}

func TestRancherVersionIsPublic(t *testing.T) {
	rw := newServer(t).browser().do(http.MethodGet, "/rancherversion", "")
	require.Equal(t, http.StatusOK, rw.Code)
	assert.Equal(t, "v2.15.3", decodeBody(t, rw)["Version"])
}
