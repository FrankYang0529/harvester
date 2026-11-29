package cluster

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
	kubevirtv1 "kubevirt.io/api/core/v1"

	harvesterServer "github.com/harvester/harvester/pkg/server/http"
)

var (
	vm1 = &kubevirtv1.VirtualMachine{
		Spec: kubevirtv1.VirtualMachineSpec{
			Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
				Spec: kubevirtv1.VirtualMachineInstanceSpec{
					Domain: kubevirtv1.DomainSpec{
						Devices: kubevirtv1.Devices{
							HostDevices: []kubevirtv1.HostDevice{
								{
									Name:       "sample-vf1",
									DeviceName: "intel.com/X540_ETHERNET_CONTROLLER_VIRTUAL_FUNCTION",
								},
							},
						},
					},
				},
			},
		},
	}

	vm2 = &kubevirtv1.VirtualMachine{
		Spec: kubevirtv1.VirtualMachineSpec{
			Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
				Spec: kubevirtv1.VirtualMachineInstanceSpec{
					Domain: kubevirtv1.DomainSpec{
						Devices: kubevirtv1.Devices{
							HostDevices: []kubevirtv1.HostDevice{
								{
									Name:       "sample-vf1",
									DeviceName: "intel.com/X540_ETHERNET_CONTROLLER_VIRTUAL_FUNCTION",
								},
							},
						},
					},
				},
			},
		},
	}

	vm3 = &kubevirtv1.VirtualMachine{
		Spec: kubevirtv1.VirtualMachineSpec{
			Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
				Spec: kubevirtv1.VirtualMachineInstanceSpec{
					Domain: kubevirtv1.DomainSpec{
						Devices: kubevirtv1.Devices{
							GPUs: []kubevirtv1.GPU{
								{
									Name:       "sample-vgpu",
									DeviceName: "nvidia.com/GRID_A100-20C",
								},
							},
						},
					},
				},
			},
		},
	}

	vm4 = &kubevirtv1.VirtualMachine{
		Spec: kubevirtv1.VirtualMachineSpec{
			Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
				Spec: kubevirtv1.VirtualMachineInstanceSpec{
					Domain: kubevirtv1.DomainSpec{
						Devices: kubevirtv1.Devices{
							GPUs: []kubevirtv1.GPU{
								{
									Name:       "sample-vgpu",
									DeviceName: "nvidia.com/GRID_A100-10C",
								},
							},
						},
					},
				},
			},
		},
	}

	node1 = &corev1.Node{
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				"nvidia.com/GRID_A100-20C":                            *resource.NewQuantity(2, resource.DecimalSI),
				"intel.com/X540_ETHERNET_CONTROLLER_VIRTUAL_FUNCTION": *resource.NewQuantity(16, resource.DecimalSI),
			},
		},
	}

	node2 = &corev1.Node{
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				"nvidia.com/GRID_A100-10C":                            *resource.NewQuantity(4, resource.DecimalSI),
				"intel.com/X540_ETHERNET_CONTROLLER_VIRTUAL_FUNCTION": *resource.NewQuantity(16, resource.DecimalSI),
			},
		},
	}

	nodes = []*corev1.Node{node1, node2}
	vms   = []*kubevirtv1.VirtualMachine{vm1, vm2, vm3, vm4}
)

func Test_calculateAllocation(t *testing.T) {
	assert := require.New(t)
	nodeDeviceAvailability := calculateAllocation(nodes, vms)
	assert.Equal(nodeDeviceAvailability["nvidia.com/GRID_A100-20C"], *resource.NewQuantity(1, resource.DecimalSI), "expect to find 1 A100-20C device")
	assert.Equal(nodeDeviceAvailability["nvidia.com/GRID_A100-10C"], *resource.NewQuantity(3, resource.DecimalSI), "expect to find 3 A100-10C device")
	assert.Equal(nodeDeviceAvailability["intel.com/X540_ETHERNET_CONTROLLER_VIRTUAL_FUNCTION"], *resource.NewQuantity(30, resource.DecimalSI), "expect to find 30 X540_ETHERNET_CONTROLLER_VIRTUAL_FUNCTION VF's")
}

func TestHandlerRequiresAuthenticatedUser(t *testing.T) {
	unauthenticated := &user.DefaultInfo{Name: user.AllUnauthenticated, Groups: []string{user.AllUnauthenticated}}
	admin := &user.DefaultInfo{Name: "user-abcde", Groups: []string{user.AllAuthenticated}}

	tests := []struct {
		name       string
		user       user.Info
		forge      bool
		wantStatus int
	}{
		{name: "no user", wantStatus: http.StatusUnauthorized},
		{name: "unauthenticated user", user: unauthenticated, wantStatus: http.StatusUnauthorized},
		{name: "forged impersonation headers without credentials", user: unauthenticated, forge: true, wantStatus: http.StatusUnauthorized},
		{name: "authenticated user", user: admin, wantStatus: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/harvester/cluster/local?link=machineTypes", nil)
			req = mux.SetURLVars(req, map[string]string{"link": machineTypes})
			if tt.forge {
				req.Header.Set("Impersonate-User", "admin")
				req.Header.Set("Impersonate-Extra-Username", "admin")
			}
			if tt.user != nil {
				req = req.WithContext(request.WithUser(req.Context(), tt.user))
			}
			rec := httptest.NewRecorder()

			harvesterServer.NewHandler(Handler{}).ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			if tt.wantStatus == http.StatusOK {
				wantType := map[string]string{"amd64": "q35", "arm64": "virt"}[runtime.GOARCH]
				assert.Contains(t, rec.Body.String(), wantType)
			}
		})
	}
}
