package rancher

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"

	ctlnetworkingv1 "github.com/harvester/harvester/pkg/generated/controllers/networking.k8s.io/v1"
	"github.com/harvester/harvester/pkg/util"
)

type ingressStore struct {
	ctlnetworkingv1.IngressClient
	objects map[string]*networkingv1.Ingress
}

func (s *ingressStore) Get(namespace, name string, _ metav1.GetOptions) (*networkingv1.Ingress, error) {
	if o, ok := s.objects[namespace+"/"+name]; ok {
		return o.DeepCopy(), nil
	}
	return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "ingresses"}, name)
}

func (s *ingressStore) Update(o *networkingv1.Ingress) (*networkingv1.Ingress, error) {
	s.objects[o.Namespace+"/"+o.Name] = o.DeepCopy()
	return o, nil
}

func rancherExpose(className *string) *networkingv1.Ingress {
	return &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Namespace: util.CattleSystemNamespaceName, Name: util.RancherExposeIngressName},
		Spec:       networkingv1.IngressSpec{IngressClassName: className},
	}
}

func TestEnsureTraefikIngressClass(t *testing.T) {
	key := util.CattleSystemNamespaceName + "/" + util.RancherExposeIngressName
	tests := map[string]struct {
		existing    *networkingv1.Ingress
		wantChanged bool
	}{
		"fresh install without rancher-expose": {nil, false},
		"rancher-expose without a class":       {rancherExpose(nil), true},
		"rancher-expose on nginx":              {rancherExpose(ptr.To("nginx")), true},
		"rancher-expose on traefik":            {rancherExpose(ptr.To(util.TraefikIngressClassName)), false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			store := &ingressStore{objects: map[string]*networkingv1.Ingress{}}
			if tt.existing != nil {
				store.objects[key] = tt.existing
			}
			changed, err := (&Handler{ingresses: store}).ensureTraefikIngressClass()
			require.NoError(t, err)
			assert.Equal(t, tt.wantChanged, changed)
			if tt.existing != nil {
				assert.Equal(t, util.TraefikIngressClassName, *store.objects[key].Spec.IngressClassName)
			} else {
				assert.Empty(t, store.objects)
			}
		})
	}
}
