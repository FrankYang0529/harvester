package authcompat

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/rancher/apiserver/pkg/types"
	rancherv3 "github.com/rancher/rancher/pkg/apis/management.cattle.io/v3"
	mgmtv3 "github.com/rancher/rancher/pkg/generated/controllers/management.cattle.io/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/harvester/harvester/pkg/auth"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	"github.com/harvester/harvester/pkg/util/fakeclients"
)

const namespace = "harvester-system"

// settingStore is Rancher's settings, in memory.
type settingStore struct {
	mgmtv3.SettingClient
	objects map[string]*rancherv3.Setting
}

func (s *settingStore) Get(name string, _ metav1.GetOptions) (*rancherv3.Setting, error) {
	if o, ok := s.objects[name]; ok {
		return o.DeepCopy(), nil
	}
	return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "settings"}, name)
}

func (s *settingStore) Create(o *rancherv3.Setting) (*rancherv3.Setting, error) {
	s.objects[o.Name] = o.DeepCopy()
	return o, nil
}

func (s *settingStore) Update(o *rancherv3.Setting) (*rancherv3.Setting, error) {
	s.objects[o.Name] = o.DeepCopy()
	return o, nil
}

type testServer struct {
	t        *testing.T
	handler  http.Handler
	settings *settingStore
	secrets  *fake.Clientset
	kube     *k8sfake.Clientset
	// steve and proxy record the request that Routes handed to steve's resource handler and
	// to its Kubernetes proxy.
	steve, proxy *http.Request
	// tokenRequests records the TokenRequests the kubeconfig handler made.
	tokenRequests []*authenticationv1.TokenRequest
	kubeconfigTTL string
}

func newServer(t *testing.T) *testServer {
	t.Helper()
	credential, err := auth.NewCredentialSecret(namespace, "admin", true)
	require.NoError(t, err)
	credential.UID = "c1-uid" // the API server sets it; the fake does not
	clientset := fake.NewSimpleClientset(credential)
	manager := auth.NewManager(namespace,
		fakeclients.SecretClient(clientset.CoreV1().Secrets),
		fakeclients.SecretCache(clientset.CoreV1().Secrets))
	s := &testServer{t: t, secrets: clientset, kubeconfigTTL: "0", settings: &settingStore{objects: map[string]*rancherv3.Setting{
		"first-login": {ObjectMeta: metav1.ObjectMeta{Name: "first-login"}, Value: "true"},
	}}}
	s.kube = k8sfake.NewSimpleClientset(
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "vip", Namespace: namespace}, Data: map[string]string{"ip": "10.0.0.10"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "kube-root-ca.crt", Namespace: "kube-system"}, Data: map[string]string{"ca.crt": testCA}},
	)
	s.kube.PrependReactor("create", "serviceaccounts", func(action k8stesting.Action) (bool, runtime.Object, error) {
		create, ok := action.(k8stesting.CreateActionImpl)
		if !ok || action.GetSubresource() != "token" {
			return false, nil, nil
		}
		tr := create.GetObject().(*authenticationv1.TokenRequest).DeepCopy()
		tr.Name = create.Name
		s.tokenRequests = append(s.tokenRequests, tr)
		tr.Status.Token = "sa-token-" + strconv.Itoa(len(s.tokenRequests))
		return true, tr, nil
	})
	h := NewHandler(manager, s.settings, s.kube, namespace)
	h.kubeconfigTTL = func() string { return s.kubeconfigTTL }
	m := mux.NewRouter()
	m.UseEncodedPath()
	h.Routes(m,
		http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
			s.steve = req
			rw.WriteHeader(http.StatusTeapot)
		}),
		http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
			s.proxy = req
			rw.WriteHeader(http.StatusTeapot)
		}))
	s.handler = manager.Middleware(m)
	return s
}

const testCA = "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"

// browser is a browser session: it keeps cookies and sends the CSRF header like the UI does.
type browser struct {
	s       *testServer
	cookies map[string]*http.Cookie
}

func (s *testServer) browser() *browser { return &browser{s: s, cookies: map[string]*http.Cookie{}} }

func (b *browser) do(method, target, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for _, c := range b.cookies {
		req.AddCookie(c)
	}
	if c, ok := b.cookies["CSRF"]; ok {
		req.Header.Set("X-API-CSRF", c.Value)
	}
	rw := httptest.NewRecorder()
	b.s.handler.ServeHTTP(rw, req)
	for _, c := range rw.Result().Cookies() {
		if c.MaxAge < 0 {
			delete(b.cookies, c.Name)
		} else {
			b.cookies[c.Name] = c
		}
	}
	return rw
}

func decodeBody(t *testing.T, rw *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	out := map[string]any{}
	require.NoError(t, json.Unmarshal(rw.Body.Bytes(), &out), rw.Body.String())
	return out
}

// The bodies are the ones @rancher/shell 3.0.14 sends.
const (
	uiLogin          = `{"configName":"local","type":"localProvider","description":"UI session","responseType":"cookie","username":"admin","password":"%s"}`
	uiPasswordChange = `{"spec":{"currentPassword":"%s","newPassword":"%s","userID":"harvester-admin"}}`
)

func login(password string) string       { return fmt.Sprintf(uiLogin, password) }
func change(current, next string) string { return fmt.Sprintf(uiPasswordChange, current, next) }

func TestAuthProviders(t *testing.T) {
	rw := newServer(t).browser().do(http.MethodGet, "/v1-public/authproviders", "")
	require.Equal(t, http.StatusOK, rw.Code)
	providers := decodeBody(t, rw)["data"].([]any)
	require.Len(t, providers, 1)
	p := providers[0].(map[string]any)
	assert.Equal(t, "local", p["id"])
	assert.Equal(t, "localProvider", p["type"])
}

func TestLoginWithCookie(t *testing.T) {
	b := newServer(t).browser()

	rw := b.do(http.MethodPost, "/v1-public/login", login("wrong"))
	assert.Equal(t, http.StatusUnauthorized, rw.Code)
	assert.Equal(t, "authentication failed", decodeBody(t, rw)["message"])
	assert.NotContains(t, b.cookies, auth.SessionCookie)

	rw = b.do(http.MethodPost, "/v1-public/login", login("admin"))
	require.Equal(t, http.StatusOK, rw.Code, "the first-login attempt checks for 200")
	assert.Empty(t, rw.Body.String())
	session := b.cookies[auth.SessionCookie]
	require.NotNil(t, session)
	assert.True(t, session.HttpOnly)
	assert.True(t, session.Secure)
	assert.Equal(t, "/", session.Path)
	assert.Equal(t, http.SameSiteLaxMode, session.SameSite)
	require.Contains(t, b.cookies, "CSRF")
	assert.False(t, b.cookies["CSRF"].HttpOnly, "the UI reads the CSRF cookie")

	rw = b.do(http.MethodPost, "/v1/ext.cattle.io.selfuser", `{}`)
	require.Equal(t, http.StatusCreated, rw.Code, rw.Body.String())
	self := decodeBody(t, rw)
	assert.Equal(t, "ext.cattle.io.selfuser", self["type"])
	assert.Equal(t, auth.AdminUserID, self["status"].(map[string]any)["userID"])
}

// TestExtTypesAnswerAtSingularAndPluralPaths covers the paths of the ext.cattle.io types: the
// UI posts to the singular collection link of each schema, and scripts use the plural.
func TestExtTypesAnswerAtSingularAndPluralPaths(t *testing.T) {
	b := newServer(t).browser()
	require.Equal(t, http.StatusOK, b.do(http.MethodPost, "/v1-public/login", login("admin")).Code)
	for _, path := range []string{"/v1/ext.cattle.io.selfuser", "/v1/ext.cattle.io.selfusers"} {
		rw := b.do(http.MethodPost, path, `{}`)
		assert.Equal(t, http.StatusCreated, rw.Code, path)
	}
	for _, path := range []string{"/v1/ext.cattle.io.kubeconfig", "/v1/ext.cattle.io.kubeconfigs"} {
		rw := b.do(http.MethodPost, path, uiKubeconfig)
		assert.NotEqual(t, http.StatusNotFound, rw.Code, path)
	}
	for _, path := range []string{"/v1/ext.cattle.io.passwordchangerequest", "/v1/ext.cattle.io.passwordchangerequests"} {
		rw := b.do(http.MethodPost, path, change("wrong", "Harvester-New-1"))
		assert.NotEqual(t, http.StatusNotFound, rw.Code, path)
	}
}

func TestLoginForAPIClients(t *testing.T) {
	s := newServer(t)
	s.settings.objects["auth-user-session-ttl-minutes"] = &rancherv3.Setting{
		ObjectMeta: metav1.ObjectMeta{Name: "auth-user-session-ttl-minutes"}, Value: "30"}
	b := s.browser()

	before := time.Now()
	rw := b.do(http.MethodPost, "/v1-public/login", `{"type":"localProvider","username":"admin","password":"admin"}`)
	require.Equal(t, http.StatusCreated, rw.Code)
	out := decodeBody(t, rw)
	assert.Equal(t, "token", out["type"])
	assert.NotContains(t, b.cookies, auth.SessionCookie)
	expiresAt, err := time.Parse(time.RFC3339, out["expiresAt"].(string))
	require.NoError(t, err)
	assert.WithinDuration(t, before.Add(30*time.Minute), expiresAt, 5*time.Second)

	req := httptest.NewRequest(http.MethodGet, "/v3/principals", nil)
	req.Header.Set("Authorization", "Bearer "+out["token"].(string))
	rw = httptest.NewRecorder()
	s.handler.ServeHTTP(rw, req)
	assert.Equal(t, http.StatusOK, rw.Code)
}

func TestLoginRejectsOtherProviders(t *testing.T) {
	rw := newServer(t).browser().do(http.MethodPost, "/v1-public/login",
		`{"type":"githubProvider","username":"admin","password":"admin","responseType":"cookie"}`)
	assert.Equal(t, http.StatusUnprocessableEntity, rw.Code)
}

func TestUser(t *testing.T) {
	s := newServer(t)
	b := s.browser()
	require.Equal(t, http.StatusOK, b.do(http.MethodPost, "/v1-public/login", login("admin")).Code)

	rw := b.do(http.MethodGet, "/v1/management.cattle.io.users/harvester-admin", "")
	require.Equal(t, http.StatusOK, rw.Code)
	u := decodeBody(t, rw)
	assert.Equal(t, auth.AdminUserID, u["id"])
	assert.Equal(t, "admin", u["username"])
	assert.Equal(t, true, u["mustChangePassword"])
	assert.Equal(t, "c1-uid", u["metadata"].(map[string]any)["uid"])

	rw = b.do(http.MethodGet, "/v1/management.cattle.io.users/user-abcde", "")
	assert.Equal(t, http.StatusTeapot, rw.Code)
	require.NotNil(t, s.steve)
	assert.Equal(t, "user-abcde", mux.Vars(s.steve)["nameorns"])
}

func TestFirstLoginPasswordChange(t *testing.T) {
	s := newServer(t)
	b := s.browser()
	require.Equal(t, http.StatusOK, b.do(http.MethodPost, "/v1-public/login", login("admin")).Code)
	oldSession := *b.cookies[auth.SessionCookie]

	for name, tt := range map[string]struct{ body, message string }{
		"wrong current password": {change("nope", "Harvester-New-1"), "invalid current password"},
		"too short":              {change("admin", "short"), "password must be at least 12 characters"},
		"other user": {strings.Replace(change("admin", "Harvester-New-1"), "harvester-admin", "user-abcde", 1),
			"user user-abcde not found"},
	} {
		rw := b.do(http.MethodPost, "/v1/ext.cattle.io.passwordchangerequest", tt.body)
		assert.Equal(t, http.StatusBadRequest, rw.Code, name)
		assert.Equal(t, tt.message, decodeBody(t, rw)["message"], name)
	}

	rw := b.do(http.MethodPost, "/v1/ext.cattle.io.passwordchangerequest", change("admin", "Harvester-New-1"))
	require.Equal(t, http.StatusCreated, rw.Code, rw.Body.String())
	assert.Equal(t, "Completed", decodeBody(t, rw)["status"].(map[string]any)["summary"])
	assert.Equal(t, "false", s.settings.objects["first-login"].Value)

	// The browser got a new session and stays logged in; the old session is dead.
	assert.NotEqual(t, oldSession.Value, b.cookies[auth.SessionCookie].Value)
	rw = b.do(http.MethodGet, "/v1/management.cattle.io.users/harvester-admin", "")
	require.Equal(t, http.StatusOK, rw.Code)
	assert.Equal(t, false, decodeBody(t, rw)["mustChangePassword"])

	stale := s.browser()
	stale.cookies[auth.SessionCookie] = &oldSession
	assert.Equal(t, http.StatusUnauthorized, stale.do(http.MethodGet, "/v3/principals", "").Code)

	again := s.browser()
	assert.Equal(t, http.StatusUnauthorized, again.do(http.MethodPost, "/v1-public/login", login("admin")).Code)
	assert.Equal(t, http.StatusOK, again.do(http.MethodPost, "/v1-public/login", login("Harvester-New-1")).Code)
}

func TestPasswordChangeRules(t *testing.T) {
	s := newServer(t)
	s.settings.objects["password-min-length"] = &rancherv3.Setting{
		ObjectMeta: metav1.ObjectMeta{Name: "password-min-length"}, Default: "4"}
	b := s.browser()
	require.Equal(t, http.StatusOK, b.do(http.MethodPost, "/v1-public/login", login("admin")).Code)

	rw := b.do(http.MethodPost, "/v1/ext.cattle.io.passwordchangerequest", change("admin", "admin"))
	assert.Equal(t, http.StatusBadRequest, rw.Code)
	assert.Equal(t, "password cannot be the same as the username", decodeBody(t, rw)["message"])

	rw = b.do(http.MethodPost, "/v1/ext.cattle.io.passwordchangerequest", change("admin", "abcd"))
	assert.Equal(t, http.StatusCreated, rw.Code, "password-min-length lowers the minimum")
}

func TestPrincipals(t *testing.T) {
	b := newServer(t).browser()
	assert.Equal(t, http.StatusUnauthorized, b.do(http.MethodGet, "/v3/principals", "").Code)
	require.Equal(t, http.StatusOK, b.do(http.MethodPost, "/v1-public/login", login("admin")).Code)

	rw := b.do(http.MethodGet, "/v3/principals", "")
	require.Equal(t, http.StatusOK, rw.Code)
	data := decodeBody(t, rw)["data"].([]any)
	require.Len(t, data, 1)
	me := data[0].(map[string]any)
	assert.Equal(t, true, me["me"])
	assert.Equal(t, "local", me["provider"])
	assert.Equal(t, "admin", me["loginName"])
	assert.Equal(t, "local://harvester-admin", me["id"])

	assert.Equal(t, http.StatusOK, b.do(http.MethodGet, "/v3/principals/local%3A%2F%2Fharvester-admin", "").Code)
	assert.Equal(t, http.StatusNotFound, b.do(http.MethodGet, "/v3/principals/local%3A%2F%2Fuser-abcde", "").Code)
}

func TestLogout(t *testing.T) {
	s := newServer(t)
	b := s.browser()
	require.Equal(t, http.StatusOK, b.do(http.MethodPost, "/v1-public/login", login("admin")).Code)
	session := *b.cookies[auth.SessionCookie]

	rw := b.do(http.MethodPost, "/v1/logout", `{}`)
	require.Equal(t, http.StatusOK, rw.Code)
	assert.NotContains(t, b.cookies, auth.SessionCookie, "logout clears the cookie")

	replay := s.browser()
	replay.cookies[auth.SessionCookie] = &session
	assert.Equal(t, http.StatusUnauthorized, replay.do(http.MethodGet, "/v3/principals", "").Code)
}

func TestFillSettingValue(t *testing.T) {
	for _, tt := range []struct{ value, def, want string }{
		{"", "{}", "{}"},
		{"Harvester", "rancher", "Harvester"},
	} {
		resource := &types.RawResource{APIObject: types.APIObject{Object: map[string]any{"value": tt.value, "default": tt.def}}}
		fillSettingValue(nil, resource)
		assert.Equal(t, tt.want, resource.APIObject.Data().String("value"))
	}
}
