package authcompat

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rancher/wrangler/v3/pkg/schemas/validation"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	clientcmdlatest "k8s.io/client-go/tools/clientcmd/api/latest"

	"github.com/harvester/harvester/pkg/auth"
	"github.com/harvester/harvester/pkg/util"
)

const (
	vipConfigMapName = "vip"
	rootCAConfigMap  = "kube-root-ca.crt"
	apiServerPort    = "6443"

	// A kubeconfig-default-token-ttl-minutes of 0 means the token should not expire. A
	// TokenRequest needs some expiration, so it gets this one.
	neverExpires = 10 * 365 * 24 * time.Hour
)

type kubeconfigRequest struct {
	Spec map[string]any `json:"spec"`
}

// kubeconfig answers the UI's Download KubeConfig. The file points at the VIP on port 6443
// and carries a token for the kubeconfig ServiceAccount, bound to a token Secret of its own.
// Deleting that Secret, which happens at expiry or after a password change, revokes the token.
func (h *Handler) kubeconfig(rw http.ResponseWriter, req *http.Request) {
	u, ok := util.AuthenticatedUser(req.Context())
	if !ok || u.GetName() != auth.AdminUserID {
		auth.WriteError(rw, validation.PermissionDenied, "only admin can download a kubeconfig")
		return
	}
	var in kubeconfigRequest
	if !decode(rw, req, &in) {
		return
	}
	server, ca, err := h.apiServer(req)
	if err != nil {
		writeServerError(rw, err)
		return
	}

	ttl := neverExpires
	if minutes, err := strconv.ParseInt(h.kubeconfigTTL(), 10, 64); err == nil && minutes > 0 {
		ttl = time.Duration(minutes) * time.Minute
	}
	binding, err := h.auth.NewBinding(auth.KindKubeconfig, "kubeconfig-", "Kubeconfig", ttl)
	if err != nil {
		writeServerError(rw, err)
		return
	}
	seconds := int64(ttl / time.Second)
	tokenRequest, err := h.kube.CoreV1().ServiceAccounts(h.namespace).CreateToken(req.Context(), auth.KubeconfigServiceAccount,
		&authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{
			ExpirationSeconds: &seconds,
			BoundObjectRef: &authenticationv1.BoundObjectReference{
				Kind: "Secret", APIVersion: "v1", Name: binding.Name, UID: binding.UID,
			},
		}}, metav1.CreateOptions{})
	if err != nil {
		_ = h.auth.Revoke(binding.Name)
		writeServerError(rw, fmt.Errorf("requesting a token for %s/%s: %w", h.namespace, auth.KubeconfigServiceAccount, err))
		return
	}

	value, err := kubeconfigYAML(server, ca, tokenRequest.Status.Token)
	if err != nil {
		writeServerError(rw, err)
		return
	}
	writeJSON(rw, http.StatusCreated, map[string]any{
		"id":         binding.Name,
		"type":       "ext.cattle.io.kubeconfig",
		"apiVersion": "ext.cattle.io/v1",
		"kind":       "Kubeconfig",
		"metadata":   map[string]any{"name": binding.Name},
		"spec":       in.Spec,
		"status":     map[string]any{"value": value},
	})
}

// apiServer returns the VIP's API server URL and the cluster CA.
func (h *Handler) apiServer(req *http.Request) (string, []byte, error) {
	vip, err := h.kube.CoreV1().ConfigMaps(h.namespace).Get(req.Context(), vipConfigMapName, metav1.GetOptions{})
	if err != nil {
		return "", nil, fmt.Errorf("reading the VIP: %w", err)
	}
	ip := strings.TrimSpace(vip.Data["ip"])
	if net.ParseIP(ip) == nil {
		return "", nil, fmt.Errorf("configmap %s/%s has no valid ip: %q", h.namespace, vipConfigMapName, ip)
	}
	root, err := h.kube.CoreV1().ConfigMaps(util.KubeSystemNamespace).Get(req.Context(), rootCAConfigMap, metav1.GetOptions{})
	if err != nil {
		return "", nil, fmt.Errorf("reading the cluster CA: %w", err)
	}
	ca := root.Data["ca.crt"]
	if ca == "" {
		return "", nil, fmt.Errorf("configmap %s/%s has no ca.crt", util.KubeSystemNamespace, rootCAConfigMap)
	}
	return "https://" + net.JoinHostPort(ip, apiServerPort), []byte(ca), nil
}

func kubeconfigYAML(server string, ca []byte, token string) (string, error) {
	const name = "local"
	config := clientcmdapi.NewConfig()
	config.Clusters[name] = &clientcmdapi.Cluster{Server: server, CertificateAuthorityData: ca}
	config.AuthInfos[name] = &clientcmdapi.AuthInfo{Token: token}
	config.Contexts[name] = &clientcmdapi.Context{Cluster: name, AuthInfo: name}
	config.CurrentContext = name
	var b strings.Builder
	if err := clientcmdlatest.Codec.Encode(config, &b); err != nil {
		return "", err
	}
	return b.String(), nil
}
