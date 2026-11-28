// Package aggregation connects Harvester to the steve aggregation server that the
// harvester-aggregation Secret names, so that Rancher can serve Harvester's API under
// /k8s/clusters/<id>/v1/harvester. It does what steve's pkg/aggregation does, except
// for how it verifies the server's certificate. See newDialer.
package aggregation

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	neturl "net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rancher/remotedialer"
	steveaggregation "github.com/rancher/steve/pkg/aggregation"
	"github.com/rancher/steve/pkg/auth"
	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
)

// Watch serves httpHandler to the aggregation server that the Secret namespace/name
// names. The Secret holds the server's url, a bearer token, and an optional ca.crt.
// The client restarts whenever one of them changes.
func Watch(ctx context.Context, secrets ctlcorev1.SecretController, namespace, name string, httpHandler http.Handler) {
	if namespace == "" || name == "" {
		return
	}
	h := &handler{
		ctx:       ctx,
		handler:   httpHandler,
		namespace: namespace,
		name:      name,
	}
	secrets.OnChange(ctx, "aggregation-controller", h.OnSecret)
}

type handler struct {
	ctx             context.Context
	handler         http.Handler
	namespace, name string

	url    string
	caCert []byte
	token  string
	cancel context.CancelFunc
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
	if url == h.url && token == h.token && bytes.Equal(caCert, h.caCert) {
		return secret, nil
	}

	if h.cancel != nil {
		logrus.Info("Restarting steve aggregation client")
		h.cancel()
	} else {
		logrus.Info("Starting steve aggregation client")
	}

	ctx, cancel := context.WithCancel(h.ctx)
	go listenAndServe(ctx, url, caCert, token, h.handler)

	h.url = url
	h.caCert = caCert
	h.token = token
	h.cancel = cancel
	return secret, nil
}

func listenAndServe(ctx context.Context, url string, caCert []byte, token string, handler http.Handler) {
	dialer := newDialer(url, caCert)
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

func newDialer(url string, caCert []byte) websocket.Dialer {
	dialer := websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: steveaggregation.HandshakeTimeOut,
	}

	switch {
	case caCert == nil:
		// As in steve: Go's default check, a chain to the system roots that names the url's host.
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
		var host string
		// serve fails on a url that does not parse before it opens a connection.
		if u, err := neturl.Parse(url); err == nil {
			host = u.Hostname()
		}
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
