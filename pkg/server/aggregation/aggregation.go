// Package aggregation connects Harvester to the steve aggregation server that the
// harvester-aggregation Secret names, so that Rancher can serve Harvester's API under
// /k8s/clusters/<id>/v1/harvester. It does what steve's pkg/aggregation does, except
// for how it verifies the server's certificate (see newDialer) and how many sessions
// it keeps (see Watch).
package aggregation

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	neturl "net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rancher/remotedialer"
	steveaggregation "github.com/rancher/steve/pkg/aggregation"
	"github.com/rancher/steve/pkg/auth"
	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	ctldiscoveryv1 "github.com/harvester/harvester/pkg/generated/controllers/discovery.k8s.io/v1"
)

// Watch serves httpHandler to the aggregation server that the Secret namespace/name
// names. The Secret holds the server's url, a bearer token, and an optional ca.crt.
// The client restarts whenever one of them changes.
//
// The aggregation server never dials Harvester. Harvester opens a websocket session to
// it, and the server sends requests for Harvester back through that session. When the
// url's host is the ClusterIP of a Service, the client opens a session to every ready
// endpoint of that Service, not one to the url. The url can name cattle-cluster-agent,
// whose two replicas do not share their sessions, so a replica reaches Harvester only
// through a session opened to that replica. One session through the ClusterIP reaches
// only the replica that kube-proxy picks, and the other replica answers 503.
func Watch(ctx context.Context, secrets ctlcorev1.SecretController, services ctlcorev1.ServiceController,
	endpointSlices ctldiscoveryv1.EndpointSliceController, namespace, name string, httpHandler http.Handler) {
	if namespace == "" || name == "" {
		return
	}
	h := &handler{
		ctx:            ctx,
		handler:        httpHandler,
		namespace:      namespace,
		name:           name,
		services:       services.Cache(),
		endpointSlices: endpointSlices.Cache(),
	}
	secrets.OnChange(ctx, "aggregation-controller", h.OnSecret)
	services.OnChange(ctx, "aggregation-controller", h.OnService)
	endpointSlices.OnChange(ctx, "aggregation-controller", h.OnEndpointSlice)
}

type handler struct {
	ctx             context.Context
	handler         http.Handler
	namespace, name string
	services        ctlcorev1.ServiceCache
	endpointSlices  ctldiscoveryv1.EndpointSliceCache

	// lock guards the fields below, because the Secret, Service and EndpointSlice
	// handlers run on different goroutines.
	lock   sync.Mutex
	url    string
	caCert []byte
	token  string
	dialer websocket.Dialer
	// sessions holds the cancel func of every open session, by the url it dials. It
	// is nil until a Secret starts the client.
	sessions map[string]context.CancelFunc
}

func (h *handler) OnSecret(_ string, secret *corev1.Secret) (*corev1.Secret, error) {
	if secret == nil || secret.Namespace != h.namespace || secret.Name != h.name {
		return secret, nil
	}

	url := string(secret.Data["url"])
	token := string(secret.Data["token"])
	caCert := secret.Data["ca.crt"]
	if url == "" || token == "" {
		return secret, nil
	}

	h.lock.Lock()
	defer h.lock.Unlock()
	if url == h.url && token == h.token && bytes.Equal(caCert, h.caCert) {
		return secret, nil
	}

	if h.sessions != nil {
		logrus.Info("Restarting steve aggregation client")
		for _, cancel := range h.sessions {
			cancel()
		}
	} else {
		logrus.Info("Starting steve aggregation client")
	}

	h.url = url
	h.caCert = caCert
	h.token = token
	h.dialer = newDialer(url, caCert)
	h.sessions = map[string]context.CancelFunc{}
	h.syncSessions()
	return secret, nil
}

// OnService and OnEndpointSlice resync the sessions, since any Service or EndpointSlice
// change may add or remove a backend.
func (h *handler) OnService(_ string, service *corev1.Service) (*corev1.Service, error) {
	h.resync()
	return service, nil
}

func (h *handler) OnEndpointSlice(_ string, slice *discoveryv1.EndpointSlice) (*discoveryv1.EndpointSlice, error) {
	h.resync()
	return slice, nil
}

func (h *handler) resync() {
	h.lock.Lock()
	defer h.lock.Unlock()
	if h.sessions != nil {
		h.syncSessions()
	}
}

// syncSessions opens a session to each backend that has none, and closes each session
// whose url is no longer a backend. The caller holds h.lock.
func (h *handler) syncSessions() {
	backends := h.backends()
	for url, cancel := range h.sessions {
		if !backends.Has(url) {
			logrus.Infof("Closing steve aggregation session to %s", url)
			cancel()
			delete(h.sessions, url)
		}
	}
	for url := range backends {
		if _, ok := h.sessions[url]; ok {
			continue
		}
		logrus.Infof("Opening steve aggregation session to %s", url)
		ctx, cancel := context.WithCancel(h.ctx)
		go listenAndServe(ctx, h.dialer, url, h.token, h.handler)
		h.sessions[url] = cancel
	}
}

// backends returns the urls to keep a session to. They are the url at each ready
// endpoint of the Service whose ClusterIP is the url's host. When the host is no such
// ClusterIP, or that Service has no ready endpoint, backends returns the url itself.
func (h *handler) backends() sets.Set[string] {
	u, err := neturl.Parse(h.url)
	if err != nil {
		return sets.New(h.url)
	}
	if urls := h.endpointURLs(u); urls.Len() > 0 {
		return urls
	}
	return sets.New(h.url)
}

// endpointURLs resolves u as kube-proxy resolves a connection to a ClusterIP. It takes
// the Service port whose number is u's port. Each ready endpoint of u's IP family
// serves that port on the EndpointSlice port with the same name, whose number is the
// Service's targetPort, resolved by name or number.
func (h *handler) endpointURLs(u *neturl.URL) sets.Set[string] {
	urls := sets.New[string]()
	service, servicePort := h.servicePort(u)
	if servicePort == nil {
		return urls
	}
	family := discoveryv1.AddressTypeIPv6
	if net.ParseIP(u.Hostname()).To4() != nil {
		family = discoveryv1.AddressTypeIPv4
	}

	list, err := h.endpointSlices.List(service.Namespace, labels.SelectorFromSet(labels.Set{discoveryv1.LabelServiceName: service.Name}))
	if err != nil {
		return urls
	}
	for _, slice := range list {
		i := slices.IndexFunc(slice.Ports, func(p discoveryv1.EndpointPort) bool {
			return ptr.Deref(p.Name, "") == servicePort.Name && ptr.Deref(p.Protocol, corev1.ProtocolTCP) == corev1.ProtocolTCP && p.Port != nil
		})
		if slice.AddressType != family || i < 0 {
			continue
		}
		port := strconv.Itoa(int(*slice.Ports[i].Port))
		for _, endpoint := range slice.Endpoints {
			// An unknown readiness counts as ready, as in kube-proxy.
			if !ptr.Deref(endpoint.Conditions.Ready, true) || len(endpoint.Addresses) == 0 {
				continue
			}
			backend := *u
			backend.Host = net.JoinHostPort(endpoint.Addresses[0], port)
			urls.Insert(backend.String())
		}
	}
	return urls
}

// servicePort returns the Service whose ClusterIP is u's host, and its TCP port whose
// number is u's port. It returns nil when there is none.
func (h *handler) servicePort(u *neturl.URL) (*corev1.Service, *corev1.ServicePort) {
	ip := net.ParseIP(u.Hostname())
	if ip == nil {
		return nil, nil
	}
	port, err := strconv.Atoi(cmp.Or(u.Port(), map[string]string{"http": "80", "https": "443"}[u.Scheme]))
	if err != nil {
		return nil, nil
	}
	services, err := h.services.List("", labels.Everything())
	if err != nil {
		return nil, nil
	}
	for _, service := range services {
		if !slices.ContainsFunc(service.Spec.ClusterIPs, func(clusterIP string) bool { return ip.Equal(net.ParseIP(clusterIP)) }) {
			continue
		}
		for i, p := range service.Spec.Ports {
			if int(p.Port) == port && cmp.Or(p.Protocol, corev1.ProtocolTCP) == corev1.ProtocolTCP {
				return service, &service.Spec.Ports[i]
			}
		}
		return nil, nil
	}
	return nil, nil
}

func listenAndServe(ctx context.Context, dialer websocket.Dialer, url, token string, handler http.Handler) {
	handler = auth.ToMiddleware(auth.AuthenticatorFunc(auth.Impersonation))(handler)

	headers := http.Header{}
	headers.Add("Authorization", "Bearer "+token)

	for {
		if err := serve(ctx, dialer, url, headers, handler); err != nil {
			logrus.Errorf("Failed to dial steve aggregation server: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// newDialer verifies the server's certificate against url, the url in the Secret, also
// when a session dials an endpoint address instead.
func newDialer(url string, caCert []byte) websocket.Dialer {
	dialer := websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: steveaggregation.HandshakeTimeOut,
	}

	var host string
	// serve fails on a url that does not parse before it opens a connection.
	if u, err := neturl.Parse(url); err == nil {
		host = u.Hostname()
	}
	switch {
	case caCert == nil:
		// As in steve: Go's default check, a chain to the system roots that names the url's host.
		dialer.TLSClientConfig = &tls.Config{ServerName: host}
	case len(caCert) == 0:
		// As in steve: no verification at all.
		dialer.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	default:
		// steve also requires the certificate to name the url's host. The ca.crt that
		// Rancher writes is its private tls-rancher-internal-ca, which signs only the
		// certificate of Rancher's internal listener. When cattle-cluster-agent serves
		// the aggregation, the url is the agent's Service ClusterIP, which that
		// certificate never names. A chain to this CA identifies the server at least as
		// well as a name would. A publicly trusted certificate that names the host still
		// passes, as in steve.
		roots := x509.NewCertPool()
		roots.AppendCertsFromPEM(caCert)
		dialer.TLSClientConfig = &tls.Config{
			// VerifyConnection does the whole check.
			InsecureSkipVerify: true,
			VerifyConnection: func(cs tls.ConnectionState) error {
				return verifyChain(cs.PeerCertificates, host, roots)
			},
		}
	}
	return dialer
}

func verifyChain(certs []*x509.Certificate, host string, roots *x509.CertPool) error {
	intermediates := x509.NewCertPool()
	for _, cert := range certs[1:] {
		intermediates.AddCert(cert)
	}
	leaf := certs[0]

	_, systemErr := leaf.Verify(x509.VerifyOptions{DNSName: host, Intermediates: intermediates})
	if systemErr == nil {
		return nil
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates}); err != nil {
		return fmt.Errorf("certificate does not verify to the system roots (%w) or to ca.crt (%w)", systemErr, err)
	}
	return nil
}

func serve(ctx context.Context, dialer websocket.Dialer, url string, headers http.Header, handler http.Handler) error {
	url = strings.Replace(url, "http://", "ws://", 1)
	url = strings.Replace(url, "https://", "wss://", 1)

	// ensure we clean up everything on exit
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	dialCtx, dialCancel := context.WithTimeout(ctx, 5*time.Second)
	defer dialCancel()
	conn, _, err := dialer.DialContext(dialCtx, url, headers)
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx = context.WithValue(ctx, remotedialer.ContextKeyCaller, fmt.Sprintf("steve server: url:%s", url))

	go func() {
		<-ctx.Done()
		conn.Close()
	}()

	listener := steveaggregation.NewListener("steve")
	server := http.Server{ //nolint:gosec // G112: steve's server too; it reads only from the tunnel
		Handler: handler,
		BaseContext: func(_ net.Listener) context.Context {
			return ctx
		},
	}
	go server.Serve(listener)                   //nolint:errcheck
	defer server.Shutdown(context.Background()) //nolint:errcheck

	session := remotedialer.NewClientSessionWithDialer(allowAll, conn, listener.Dial)
	defer session.Close()

	_, err = session.Serve(ctx)
	return err
}

func allowAll(_, _ string) bool {
	return true
}
