package forkliftproxy

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httputil"
	"os"

	"github.com/gorilla/mux"
	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/sirupsen/logrus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	authorizationv1client "k8s.io/client-go/kubernetes/typed/authorization/v1"

	"github.com/harvester/harvester/pkg/config"
	"github.com/harvester/harvester/pkg/util"
)

const (
	satoken                      = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	OriginHeader                 = "Origin"
	forkliftInventoryServiceName = "forklift-inventory"
	forkliftInventoryNamespace   = "forklift"
)

var (
	forkliftInventoryEndpoint = fmt.Sprintf("%s.%s:8443", forkliftInventoryServiceName, forkliftInventoryNamespace)
)

type ForkliftProxyHandler struct {
	sar      authorizationv1client.SubjectAccessReviewInterface
	services ctlcorev1.ServiceController
}

func NewForkliftProxyHandler(scaled *config.Scaled) *ForkliftProxyHandler {
	return &ForkliftProxyHandler{
		sar:      scaled.Management.ClientSet.AuthorizationV1().SubjectAccessReviews(),
		services: scaled.CoreFactory.Core().V1().Service(),
	}
}

func (f *ForkliftProxyHandler) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	// Extract the path variables map from the request
	vars := mux.Vars(req)
	providerId := vars["providerId"]
	object := vars["object"]

	authUser, ok := util.AuthenticatedUser(req.Context())
	if !ok {
		http.Error(rw, "Unauthorized", http.StatusUnauthorized)
		return
	}
	//validate object to ensure it is one of datastores, networks or vms
	if object != "datastores" && object != "networks" && object != "vms" {
		http.Error(rw, "Invalid object type", http.StatusBadRequest)
		return
	}

	err := f.checkServiceAccess(req.Context(), authUser)
	if err != nil {
		logrus.Errorf("failed to verify service access with user impersonation: %v", err)
		http.Error(rw, "error verifying access to service: "+err.Error(), http.StatusForbidden)
		return
	}

	_, err = f.services.Get(forkliftInventoryNamespace, forkliftInventoryServiceName, metav1.GetOptions{})
	if err != nil {
		logrus.Errorf("failed to fetch service: %v", err)
		http.Error(rw, "error fetching service: "+err.Error(), http.StatusForbidden)
		return
	}

	director := func(r *http.Request) {
		r.URL.Scheme = "https"
		r.URL.Host = forkliftInventoryEndpoint
		r.URL.Path = fmt.Sprintf("/providers/vsphere/%s/%s", providerId, object)
		r.Header.Set(OriginHeader, fmt.Sprintf("%s://%s", GetOriginScheme(r.URL.Scheme), r.Host))
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}

	httpProxy := &httputil.ReverseProxy{
		Director:  director,
		Transport: transport,
	}

	token, err := getToken()
	if err != nil {
		http.Error(rw, "Failed to get token for forklift inventory", http.StatusInternalServerError)
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	httpProxy.ServeHTTP(rw, req)
}

func getToken() (string, error) {
	tokenBytes, err := os.ReadFile(satoken)
	if err != nil {
		return "", err
	}
	return string(tokenBytes), nil
}

func GetOriginScheme(scheme string) string {
	switch scheme {
	case "ws":
		return "http"
	case "wss":
		return "https"
	default:
		return scheme
	}
}

// checkServiceAccess checks if the user can get the forklift-inventory service.
// Users need get access to this service in the forklift namespace to use the proxy API.
func (f *ForkliftProxyHandler) checkServiceAccess(ctx context.Context, authUser user.Info) error {
	allowed, err := util.CheckObjectAccess(ctx, util.ResourceAccessCheck{
		SAR:       f.sar,
		Username:  authUser.GetName(),
		Groups:    authUser.GetGroups(),
		Verb:      util.VerbGet,
		GVR:       util.ServiceGVR,
		Namespace: forkliftInventoryNamespace,
		Name:      forkliftInventoryServiceName,
	})
	if err != nil {
		return err
	}
	if !allowed {
		return fmt.Errorf("user %q is not permitted to get service %s/%s", authUser.GetName(), forkliftInventoryNamespace, forkliftInventoryServiceName)
	}
	return nil
}
