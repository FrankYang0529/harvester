package aggregation

import (
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
)

// The tests below model cattle-cluster-agent as it runs on a cluster: Service port 443,
// named https-internal, in front of two agent pods. The pods are two aggregation
// servers on the same port, at 127.0.0.1 and 127.0.0.2.
const (
	agentClusterIP = "10.53.141.47"
	agentURL       = "https://" + agentClusterIP + "/v3/connect"
	// agentClusterIPv6 is the Service's second ClusterIP in the dual-stack test.
	agentClusterIPv6 = "fd00:10:53::2f"
)

// TestOnSecretOpensSessionPerEndpoint checks that the client opens one session to each
// agent pod, and that a request through either pod reaches the handler.
func TestOnSecretOpensSessionPerEndpoint(t *testing.T) {
	agents, port := startAgents(t, internalCA.issue(internalName), "127.0.0.1", "127.0.0.2")
	whoami := http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		user, _ := request.UserFrom(req.Context())
		fmt.Fprintf(rw, "hello %s", user.GetName())
	})
	h, c := newTestHandler(t, whoami)
	c.setService(t, agentService(port))
	c.setEndpointSlice(t, agentSlice(port, ready("127.0.0.1"), ready("127.0.0.2")))

	_, err := h.OnSecret("", aggregationSecret(agentURL, tokenA, internalCA.pem))
	require.NoError(t, err)

	for _, agent := range agents {
		require.Eventually(t, func() bool { return agent.tunnel.HasSession(clientKey) }, 10*time.Second, 10*time.Millisecond, agent.base)
		assert.Equal(t, "hello admin", get(t, agent), agent.base)
		assert.EqualValues(t, 1, agent.connects.Load(), agent.base)
	}
}

// TestSessionsFollowEndpoints checks that the client closes the session to an endpoint
// that goes away, opens one when it comes back, and leaves the other session alone.
func TestSessionsFollowEndpoints(t *testing.T) {
	tests := []struct {
		name string
		gone endpoint
	}{
		{name: "endpoint removed"},
		{name: "endpoint not ready", gone: endpoint{address: "127.0.0.2", ready: false}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agents, port := startAgents(t, internalCA.issue(internalName), "127.0.0.1", "127.0.0.2")
			stays, goes := agents[0], agents[1]
			h, c := newTestHandler(t, http.NotFoundHandler())
			c.setService(t, agentService(port))
			c.setEndpointSlice(t, agentSlice(port, ready("127.0.0.1"), ready("127.0.0.2")))
			_, err := h.OnSecret("", aggregationSecret(agentURL, tokenA, internalCA.pem))
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				return stays.tunnel.HasSession(clientKey) && goes.tunnel.HasSession(clientKey)
			}, 10*time.Second, 10*time.Millisecond)

			endpoints := []endpoint{ready("127.0.0.1")}
			if tt.gone.address != "" {
				endpoints = append(endpoints, tt.gone)
			}
			c.setEndpointSlice(t, agentSlice(port, endpoints...))
			require.Eventually(t, func() bool { return !goes.tunnel.HasSession(clientKey) }, 10*time.Second, 10*time.Millisecond)

			c.setEndpointSlice(t, agentSlice(port, ready("127.0.0.1"), ready("127.0.0.2")))
			require.Eventually(t, func() bool { return goes.tunnel.HasSession(clientKey) }, 10*time.Second, 10*time.Millisecond)

			assert.EqualValues(t, 2, goes.connects.Load())
			assert.EqualValues(t, 1, stays.connects.Load(), "the session to the endpoint that stayed must stay open")
			assert.True(t, stays.tunnel.HasSession(clientKey))
		})
	}
}

// TestOnSecretKeepsOneSessionToURL checks that the client keeps a single session to the
// url when the url's host is not the ClusterIP of a Service with a ready endpoint.
func TestOnSecretKeepsOneSessionToURL(t *testing.T) {
	tests := []struct {
		name string
		host string
		// The Service has this ClusterIP and serves the agents' port. Its one endpoint
		// is at endpoint, and it has none when endpoint is empty.
		clusterIP string
		endpoint  string
	}{
		{name: "IP of no Service", host: "127.0.0.1", clusterIP: agentClusterIP, endpoint: "127.0.0.2"},
		{name: "DNS name", host: "localhost", clusterIP: agentClusterIP, endpoint: "127.0.0.2"},
		{name: "ClusterIP of a Service with no ready endpoint", host: "127.0.0.1", clusterIP: "127.0.0.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agents, port := startAgents(t, internalCA.issue(internalName), "127.0.0.1", "127.0.0.2")
			url, other := agents[0], agents[1]
			h, c := newTestHandler(t, http.NotFoundHandler())
			service := agentService(port)
			service.Spec.ClusterIPs = []string{tt.clusterIP}
			service.Spec.Ports[1].Port = port
			c.setService(t, service)
			if tt.endpoint != "" {
				c.setEndpointSlice(t, agentSlice(port, ready(tt.endpoint)))
			}

			_, err := h.OnSecret("", aggregationSecret(fmt.Sprintf("https://%s/v3/connect", net.JoinHostPort(tt.host, strconv.Itoa(int(port)))), tokenA, internalCA.pem))
			require.NoError(t, err)

			require.Eventually(t, func() bool { return url.tunnel.HasSession(clientKey) }, 10*time.Second, 10*time.Millisecond)
			assert.Never(t, func() bool { return other.connects.Load() != 0 }, time.Second, 50*time.Millisecond)
			assert.EqualValues(t, 1, url.connects.Load())
		})
	}
}

// TestNoReadyEndpointThenOne checks that the client moves from the url to the endpoints
// once the Service has a ready endpoint, which happens when the EndpointSlice cache
// fills after the Secret.
func TestNoReadyEndpointThenOne(t *testing.T) {
	agents, port := startAgents(t, internalCA.issue(internalName), "127.0.0.1", "127.0.0.2")
	url, endpoint := agents[0], agents[1]
	h, c := newTestHandler(t, http.NotFoundHandler())
	service := agentService(port)
	service.Spec.ClusterIPs = []string{"127.0.0.1"}
	service.Spec.Ports[1].Port = port
	c.setService(t, service)
	_, err := h.OnSecret("", aggregationSecret(url.url, tokenA, internalCA.pem))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return url.tunnel.HasSession(clientKey) }, 10*time.Second, 10*time.Millisecond)

	c.setEndpointSlice(t, agentSlice(port, ready("127.0.0.2")))

	require.Eventually(t, func() bool {
		return endpoint.tunnel.HasSession(clientKey) && !url.tunnel.HasSession(clientKey)
	}, 10*time.Second, 10*time.Millisecond)
}

// TestOnSecretRestartsEverySession checks that a Secret change closes the session to
// every endpoint and opens new ones.
func TestOnSecretRestartsEverySession(t *testing.T) {
	agents, port := startAgents(t, internalCA.issue(internalName), "127.0.0.1", "127.0.0.2")
	h, c := newTestHandler(t, http.NotFoundHandler())
	c.setService(t, agentService(port))
	c.setEndpointSlice(t, agentSlice(port, ready("127.0.0.1"), ready("127.0.0.2")))
	_, err := h.OnSecret("", aggregationSecret(agentURL, tokenA, internalCA.pem))
	require.NoError(t, err)
	for _, agent := range agents {
		require.Eventually(t, func() bool { return agent.tunnel.HasSession(clientKey) }, 10*time.Second, 10*time.Millisecond, agent.base)
	}

	_, err = h.OnSecret("", aggregationSecret(agentURL, tokenB, internalCA.pem))
	require.NoError(t, err)

	for _, agent := range agents {
		require.Eventually(t, func() bool {
			return agent.tunnel.HasSession(clientKeyB) && !agent.tunnel.HasSession(clientKey)
		}, 10*time.Second, 10*time.Millisecond, agent.base)
	}
}

// TestEndpointsOfURLFamily checks that the client dials only the endpoints of the IP
// family of the url's host when the Service is dual-stack.
func TestEndpointsOfURLFamily(t *testing.T) {
	tests := []struct {
		name string
		url  string
		// want tells which of the agents at 127.0.0.1, 127.0.0.2 and ::1 get a session.
		want []bool
	}{
		{name: "IPv4 ClusterIP", url: agentURL, want: []bool{true, true, false}},
		{name: "IPv6 ClusterIP", url: "https://[" + agentClusterIPv6 + "]/v3/connect", want: []bool{false, false, true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agents, port := startAgents(t, internalCA.issue(internalName), "127.0.0.1", "127.0.0.2", "::1")
			h, c := newTestHandler(t, http.NotFoundHandler())
			service := agentService(port)
			service.Spec.ClusterIPs = append(service.Spec.ClusterIPs, agentClusterIPv6)
			c.setService(t, service)
			c.setEndpointSlice(t, agentSlice(port, ready("127.0.0.1"), ready("127.0.0.2")))
			v6 := agentSlice(port, ready("::1"))
			v6.Name = "cattle-cluster-agent-v6"
			v6.AddressType = discoveryv1.AddressTypeIPv6
			c.setEndpointSlice(t, v6)

			_, err := h.OnSecret("", aggregationSecret(tt.url, tokenA, internalCA.pem))
			require.NoError(t, err)

			for i, agent := range agents {
				if tt.want[i] {
					require.Eventually(t, func() bool { return agent.tunnel.HasSession(clientKey) }, 10*time.Second, 10*time.Millisecond, agent.base)
				}
			}
			assert.Never(t, func() bool {
				for i, agent := range agents {
					if !tt.want[i] && agent.connects.Load() != 0 {
						return true
					}
				}
				return false
			}, time.Second, 50*time.Millisecond)
		})
	}
}

// TestEndpointSessionVerifiesURLHost checks that a session to an endpoint verifies the
// certificate against the url's host, the ClusterIP, as a session to the url would.
func TestEndpointSessionVerifiesURLHost(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("SSL_CERT_FILE sets the system roots only on Linux here")
	}
	tests := []struct {
		name        string
		certHost    string
		wantConnect bool
	}{
		{name: "certificate names the ClusterIP", certHost: agentClusterIP, wantConnect: true},
		{name: "certificate names only the endpoint", certHost: "127.0.0.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agents, port := startAgents(t, publicCA.issue(tt.certHost), "127.0.0.1")
			h, c := newTestHandler(t, http.NotFoundHandler())
			c.setService(t, agentService(port))
			c.setEndpointSlice(t, agentSlice(port, ready("127.0.0.1")))

			// No ca.crt, so only the system roots and the host decide.
			_, err := h.OnSecret("", aggregationSecret(agentURL, tokenA, nil))
			require.NoError(t, err)

			if tt.wantConnect {
				require.Eventually(t, func() bool { return agents[0].tunnel.HasSession(clientKey) }, 10*time.Second, 10*time.Millisecond)
			} else {
				assert.Never(t, func() bool { return agents[0].connects.Load() != 0 }, time.Second, 50*time.Millisecond)
			}
		})
	}
}

// startAgents starts an aggregation server at each address, all on the same port. It
// skips the test when it cannot.
func startAgents(t *testing.T, cert tls.Certificate, addresses ...string) ([]*testServer, int32) {
	for range 10 {
		listeners, port := listenOnSamePort(addresses)
		if listeners == nil {
			continue
		}
		var agents []*testServer
		for _, listener := range listeners {
			agents = append(agents, startServerOn(t, cert, listener))
		}
		return agents, port
	}
	t.Skipf("cannot listen on one port at all of %v", addresses)
	return nil, 0
}

// listenOnSamePort returns a listener at each address, all on one free port, or nil
// when that port is taken at one of the addresses.
func listenOnSamePort(addresses []string) ([]net.Listener, int32) {
	port := "0"
	var listeners []net.Listener
	for _, address := range addresses {
		listener, err := net.Listen("tcp", net.JoinHostPort(address, port))
		if err != nil {
			for _, l := range listeners {
				l.Close()
			}
			return nil, 0
		}
		listeners = append(listeners, listener)
		port = strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	}
	return listeners, int32(listeners[0].Addr().(*net.TCPAddr).Port)
}

// agentService is the cattle-cluster-agent Service. The tests' endpoints listen on
// port, which stands in for its targetPort 444.
func agentService(port int32) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "cattle-system", Name: "cattle-cluster-agent"},
		Spec: corev1.ServiceSpec{
			ClusterIP:  agentClusterIP,
			ClusterIPs: []string{agentClusterIP},
			Ports: []corev1.ServicePort{
				{Name: "http", Port: 80, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(80)},
				{Name: "https-internal", Port: 443, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(port)},
			},
		},
	}
}

type endpoint struct {
	address string
	ready   bool
}

func ready(address string) endpoint {
	return endpoint{address: address, ready: true}
}

// agentSlice is the EndpointSlice of agentService, with its ports in the same order.
func agentSlice(port int32, endpoints ...endpoint) *discoveryv1.EndpointSlice {
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "cattle-system",
			Name:      "cattle-cluster-agent-x7k2p",
			Labels:    map[string]string{discoveryv1.LabelServiceName: "cattle-cluster-agent"},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports: []discoveryv1.EndpointPort{
			{Name: ptr.To("http"), Port: ptr.To[int32](80), Protocol: ptr.To(corev1.ProtocolTCP)},
			{Name: ptr.To("https-internal"), Port: ptr.To(port), Protocol: ptr.To(corev1.ProtocolTCP)},
		},
	}
	for _, e := range endpoints {
		slice.Endpoints = append(slice.Endpoints, discoveryv1.Endpoint{
			Addresses:  []string{e.address},
			Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(e.ready)},
		})
	}
	return slice
}

// fakeCluster holds the objects in the client's Service and EndpointSlice caches, and
// calls the client's handler on each change, as the controllers would.
type fakeCluster struct {
	h              *handler
	services       cache.Indexer
	endpointSlices cache.Indexer
}

func (c *fakeCluster) setService(t *testing.T, service *corev1.Service) {
	require.NoError(t, c.services.Update(service))
	_, err := c.h.OnService(service.Namespace+"/"+service.Name, service)
	require.NoError(t, err)
}

func (c *fakeCluster) setEndpointSlice(t *testing.T, slice *discoveryv1.EndpointSlice) {
	require.NoError(t, c.endpointSlices.Update(slice))
	_, err := c.h.OnEndpointSlice(slice.Namespace+"/"+slice.Name, slice)
	require.NoError(t, err)
}

// get sends GET /v1/harvester/ping with Impersonate-User admin through the agent's
// session, and returns the body of a 200.
func get(t *testing.T, agent *testServer) string {
	client := &http.Client{
		Transport: &http.Transport{DialContext: agent.tunnel.Dialer(clientKey)},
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
	require.Equal(t, http.StatusOK, resp.StatusCode)
	return string(body)
}
