// Package authtoken deletes token Secrets that can no longer authenticate: expired ones, and
// ones issued before the last admin password change.
package authtoken

import (
	"context"
	"time"

	ctlcorev1 "github.com/rancher/wrangler/v3/pkg/generated/controllers/core/v1"
	"github.com/rancher/wrangler/v3/pkg/relatedresource"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"

	"github.com/harvester/harvester/pkg/auth"
	"github.com/harvester/harvester/pkg/config"
)

const controllerName = "harvester-auth-token-purge"

type handler struct {
	namespace    string
	secretCache  ctlcorev1.SecretCache
	secrets      ctlcorev1.SecretClient
	enqueueAfter func(namespace, name string, after time.Duration)
	now          func() time.Time
}

func Register(ctx context.Context, management *config.Management, options config.Options) error {
	secrets := management.CoreFactory.Core().V1().Secret()
	h := &handler{
		namespace:    options.Namespace,
		secretCache:  secrets.Cache(),
		secrets:      secrets,
		enqueueAfter: secrets.EnqueueAfter,
		now:          time.Now,
	}
	secrets.OnChange(ctx, controllerName, h.OnChange)
	relatedresource.Watch(ctx, controllerName, h.resolve, secrets, secrets)
	return nil
}

// resolve maps a change of the admin credential to every token Secret.
func (h *handler) resolve(namespace, name string, _ runtime.Object) ([]relatedresource.Key, error) {
	if namespace != h.namespace || name != auth.CredentialSecretName {
		return nil, nil
	}
	req, err := labels.NewRequirement(auth.KindLabel, selection.Exists, nil)
	if err != nil {
		return nil, err
	}
	tokens, err := h.secretCache.List(h.namespace, labels.NewSelector().Add(*req))
	if err != nil {
		return nil, err
	}
	keys := make([]relatedresource.Key, 0, len(tokens))
	for _, t := range tokens {
		keys = append(keys, relatedresource.NewKey(t.Namespace, t.Name))
	}
	return keys, nil
}

func (h *handler) OnChange(_ string, secret *corev1.Secret) (*corev1.Secret, error) {
	if secret == nil || secret.DeletionTimestamp != nil || secret.Namespace != h.namespace {
		return secret, nil
	}
	token, err := auth.ParseToken(secret)
	if err != nil {
		return secret, nil
	}
	now := h.now()
	if !token.Expired(now) {
		live, err := h.issuedUnderCurrentCredential(token)
		if err != nil || live {
			if err == nil && !token.ExpiresAt.IsZero() {
				h.enqueueAfter(secret.Namespace, secret.Name, token.ExpiresAt.Sub(now))
			}
			return secret, err
		}
	}
	err = h.secrets.Delete(secret.Namespace, secret.Name, &metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return nil, err
}

// issuedUnderCurrentCredential reports false only when the credential is readable and the
// token predates it. Without a readable credential no token authenticates, so it keeps them.
func (h *handler) issuedUnderCurrentCredential(token *auth.Token) (bool, error) {
	secret, err := h.secretCache.Get(h.namespace, auth.CredentialSecretName)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	c, err := auth.ParseCredential(secret)
	if err != nil {
		return true, nil
	}
	return token.IssuedUnder(c), nil
}
