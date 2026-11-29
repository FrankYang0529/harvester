package aggregation

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rancher/remotedialer"
	"github.com/rancher/wrangler/v3/pkg/generic"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/client-go/tools/cache"
)

const (
	// internalName is the only name on the agent's certificate that the tests use.
	internalName = "rancher-internal.cattle-system.svc"
	tokenA       = "token-a"
	tokenB       = "token-b"
	clientKey    = "steve"
	// clientKeyB is the key of a session that tokenB opened.
	clientKeyB = "steve-b"
)

var (
	internalCA = newCA("tls-rancher-internal-ca")
	otherCA    = newCA("other-ca")
	// publicCA stands in for a public CA. TestMain puts it in the system roots.
	publicCA = newCA("public-ca")
)

func TestMain(m *testing.M) {
	// Go reads SSL_CERT_FILE once, the first time it needs the system roots.
	dir, err := os.MkdirTemp("", "aggregation-test")
	if err != nil {
		panic(err)
	}
	file := filepath.Join(dir, "roots.pem")
	if err := os.WriteFile(file, publicCA.pem, 0o600); err != nil {
		panic(err)
	}
	if err := os.Setenv("SSL_CERT_FILE", file); err != nil {
		panic(err)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func TestVerifyServerCertificate(t *testing.T) {
	tests := []struct {
		name string
		// systemRoots marks a case that needs publicCA in the system roots.
		systemRoots bool
		cert        tls.Certificate
		caCert      []byte
		// wantErr points to the x509 error type that a refused certificate yields. It is
		// nil when the certificate is accepted.
		wantErr any
	}{
		{
			name:   "ca.crt signed a certificate that does not name the url's host",
			cert:   internalCA.issue(internalName),
			caCert: internalCA.pem,
		},
		{
			name:    "ca.crt holds another CA",
			cert:    internalCA.issue(internalName),
			caCert:  otherCA.pem,
			wantErr: &x509.UnknownAuthorityError{},
		},
		{
			name:    "certificate is self-signed",
			cert:    selfSigned(internalName),
			caCert:  internalCA.pem,
			wantErr: &x509.UnknownAuthorityError{},
		},
		{
			name:        "system roots trust a certificate that names the host",
			systemRoots: true,
			cert:        publicCA.issue("127.0.0.1"),
			caCert:      internalCA.pem,
		},
		{
			name:        "system roots trust a certificate that does not name the host",
			systemRoots: true,
			cert:        publicCA.issue(internalName),
			caCert:      internalCA.pem,
			wantErr:     &x509.HostnameError{},
		},
		{
			name:   "empty ca.crt skips verification, as in steve",
			cert:   selfSigned(internalName),
			caCert: []byte{},
		},
		{
			name:    "missing ca.crt refuses an unknown CA, as in steve",
			cert:    internalCA.issue("127.0.0.1"),
			wantErr: &x509.UnknownAuthorityError{},
		},
		{
			name:        "missing ca.crt accepts the system roots and the host, as in steve",
			systemRoots: true,
			cert:        publicCA.issue("127.0.0.1"),
		},
		{
			name:        "missing ca.crt refuses a certificate that does not name the host, as in steve",
			systemRoots: true,
			cert:        publicCA.issue(internalName),
			wantErr:     &x509.HostnameError{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.systemRoots && runtime.GOOS != "linux" {
				t.Skip("SSL_CERT_FILE sets the system roots only on Linux here")
			}
			s := startServer(t, tt.cert)

			err := connectOnce(t, s, tt.caCert)

			if tt.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.True(t, errors.As(err, tt.wantErr), "got %v", err)
			assert.Zero(t, s.connects.Load(), "the client must not reach the server's handler")
		})
	}
}

// TestOnSecretServesHandler drives the whole path: the Secret starts the client, the
// client opens a tunnel to the server, and a request sent through the tunnel reaches
// the handler as the impersonated user.
func TestOnSecretServesHandler(t *testing.T) {
	s := startServer(t, internalCA.issue(internalName))
	whoami := http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		user, _ := request.UserFrom(req.Context())
		fmt.Fprintf(rw, "hello %s", user.GetName())
	})
	h, _ := newTestHandler(t, whoami)

	_, err := h.OnSecret("", aggregationSecret(s.url, tokenA, internalCA.pem))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return s.tunnel.HasSession(clientKey) }, 10*time.Second, 10*time.Millisecond)

	client := &http.Client{
		Transport: &http.Transport{DialContext: s.tunnel.Dialer(clientKey)},
		Timeout:   10 * time.Second,
	}
	t.Cleanup(client.CloseIdleConnections)
	req, err := http.NewRequest(http.MethodGet, "http://steve/v1/harvester/ping", nil)
	require.NoError(t, err)
	req.Header.Set("Impersonate-User", "admin")
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "hello admin", string(body))
}

func TestOnSecretRestartsOnChange(t *testing.T) {
	tests := []struct {
		name        string
		change      func(secret *corev1.Secret, s *testServer)
		wantRestart bool
	}{
		{
			name:   "unchanged Secret",
			change: func(*corev1.Secret, *testServer) {},
		},
		{
			name: "changed ca.crt",
			change: func(secret *corev1.Secret, _ *testServer) {
				secret.Data["ca.crt"] = append(append([]byte{}, internalCA.pem...), otherCA.pem...)
			},
			wantRestart: true,
		},
		{
			name:        "changed token",
			change:      func(secret *corev1.Secret, _ *testServer) { secret.Data["token"] = []byte(tokenB) },
			wantRestart: true,
		},
		{
			name:        "changed url",
			change:      func(secret *corev1.Secret, s *testServer) { secret.Data["url"] = []byte(s.base) },
			wantRestart: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := startServer(t, internalCA.issue(internalName))
			h, _ := newTestHandler(t, http.NotFoundHandler())
			_, err := h.OnSecret("", aggregationSecret(s.url, tokenA, internalCA.pem))
			require.NoError(t, err)
			require.Eventually(t, func() bool { return s.connects.Load() == 1 }, 10*time.Second, 10*time.Millisecond)

			next := aggregationSecret(s.url, tokenA, internalCA.pem)
			tt.change(next, s)
			_, err = h.OnSecret("", next)
			require.NoError(t, err)

			if tt.wantRestart {
				require.Eventually(t, func() bool { return s.connects.Load() == 2 }, 10*time.Second, 10*time.Millisecond)
			} else {
				assert.Never(t, func() bool { return s.connects.Load() != 1 }, time.Second, 50*time.Millisecond)
			}
		})
	}
}

// testServer is an aggregation server: a remotedialer server behind TLS that
// accepts the bearer tokens tokenA and tokenB.
type testServer struct {
	base     string // https://127.0.0.1:<port>
	url      string // the url that Rancher writes into the Secret
	tunnel   *remotedialer.Server
	connects atomic.Int32
}

func startServer(t *testing.T, cert tls.Certificate) *testServer {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	return startServerOn(t, cert, listener)
}

func startServerOn(t *testing.T, cert tls.Certificate, listener net.Listener) *testServer {
	s := &testServer{}
	s.tunnel = remotedialer.New(func(req *http.Request) (string, bool, error) {
		switch req.Header.Get("Authorization") {
		case "Bearer " + tokenA:
			s.connects.Add(1)
			return clientKey, true, nil
		case "Bearer " + tokenB:
			s.connects.Add(1)
			return clientKeyB, true, nil
		}
		return "", false, nil
	}, remotedialer.DefaultErrorWriter)

	server := httptest.NewUnstartedServer(s.tunnel)
	server.Listener.Close()
	server.Listener = listener
	server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	server.StartTLS()
	t.Cleanup(server.Close)
	s.base = server.URL
	s.url = server.URL + "/v3/connect"
	return s
}

// connectOnce makes one client attempt against s. It returns nil once the tunnel is up,
// or the error that ended the attempt.
func connectOnce(t *testing.T, s *testServer, caCert []byte) error {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	headers := http.Header{"Authorization": {"Bearer " + tokenA}}
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, newDialer(s.url, caCert), s.url, headers, http.NotFoundHandler())
	}()

	timeout := time.After(15 * time.Second)
	for {
		select {
		case err := <-done:
			if err == nil {
				err = errors.New("session ended")
			}
			return err
		case <-timeout:
			t.Fatal("the client neither connected nor failed")
		case <-time.After(10 * time.Millisecond):
			if s.tunnel.HasSession(clientKey) {
				return nil
			}
		}
	}
}

// newTestHandler returns a client whose Service and EndpointSlice caches hold what the
// returned fakeCluster holds.
func newTestHandler(t *testing.T, httpHandler http.Handler) (*handler, *fakeCluster) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c := &fakeCluster{
		services:       cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc}),
		endpointSlices: cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc}),
	}
	c.h = &handler{
		ctx:            ctx,
		handler:        httpHandler,
		namespace:      "harvester-system",
		name:           "harvester-aggregation",
		services:       generic.NewCache[*corev1.Service](c.services, corev1.Resource("services")),
		endpointSlices: generic.NewCache[*discoveryv1.EndpointSlice](c.endpointSlices, discoveryv1.Resource("endpointslices")),
	}
	return c.h, c
}

func aggregationSecret(url, token string, caCert []byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "harvester-system", Name: "harvester-aggregation"},
		Data: map[string][]byte{
			"url":    []byte(url),
			"token":  []byte(token),
			"ca.crt": caCert,
		},
	}
}

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newCA(name string) *testCA {
	key := must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der := must(x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key))
	return &testCA{
		cert: must(x509.ParseCertificate(der)),
		key:  key,
		pem:  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
}

// issue returns a server certificate, signed by ca, that names only hosts.
func (ca *testCA) issue(hosts ...string) tls.Certificate {
	return newServerCert(ca.cert, ca.key, hosts)
}

func selfSigned(hosts ...string) tls.Certificate {
	return newServerCert(nil, nil, hosts)
}

func newServerCert(parent *x509.Certificate, parentKey *ecdsa.PrivateKey, hosts []string) tls.Certificate {
	key := must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: hosts[0]},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, host := range hosts {
		if ip := net.ParseIP(host); ip != nil {
			template.IPAddresses = append(template.IPAddresses, ip)
		} else {
			template.DNSNames = append(template.DNSNames, host)
		}
	}
	if parent == nil {
		parent, parentKey = template, key
	}
	der := must(x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, parentKey))
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
