package poolcontroller

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/dispatch"
)

// tokenLifetime is how long the executor tokens the controller requests last.
// The controller mints the next once half of a token's lifetime has passed,
// which leaves the kubelet plenty of time to update the pods' copy.
const tokenLifetime = time.Hour

// refreshToken keeps the executor token of a Deployment whose worker runs as
// the executor's service account fresh: it mints a token for that account
// into the Deployment's token Secret (tokenSecret) when it has none yet, or
// once half the last token's lifetime has passed. The token is bound to the
// Secret, so it is revoked when the Secret is deleted, as the garbage
// collector does after the Deployment. It returns how long until the next
// refresh, or 0 for a Deployment without an executor service account.
func (c *Controller) refreshToken(ctx context.Context, p *pool, deploy *appsv1.Deployment) (time.Duration, error) {
	serviceAccount := deploy.Annotations[common.AnnotationKeyPoolExecutorServiceAccount]
	if serviceAccount == "" || deploy.DeletionTimestamp != nil {
		return 0, nil
	}
	now := c.now()
	if p.tokenDeployment == deploy.UID && now.Before(p.tokenRefresh) {
		return p.tokenRefresh.Sub(now), nil
	}
	secret, err := c.tokenSecret(ctx, deploy)
	if err != nil {
		return 0, err
	}
	expirationSeconds := int64(tokenLifetime / time.Second)
	token, err := c.KubeClient.CoreV1().ServiceAccounts(deploy.Namespace).CreateToken(ctx, serviceAccount, &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{
			ExpirationSeconds: &expirationSeconds,
			BoundObjectRef:    &authenticationv1.BoundObjectReference{Kind: "Secret", APIVersion: "v1", Name: secret.Name, UID: secret.UID},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return 0, fmt.Errorf("can't mint a token for service account %s: %w", serviceAccount, err)
	}
	secret.Data = map[string][]byte{apiv1.ServiceAccountTokenKey: []byte(token.Status.Token)}
	if _, err := c.KubeClient.CoreV1().Secrets(deploy.Namespace).Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		return 0, err
	}
	p.tokenDeployment = deploy.UID
	p.tokenRefresh = now.Add(token.Status.ExpirationTimestamp.Sub(now) / 2)
	logging.RequireLoggerFromContext(ctx).WithFields(logging.Fields{"secret": secret.Name, "refresh": p.tokenRefresh}).Debug(ctx, "Refreshed executor token")
	return p.tokenRefresh.Sub(now), nil
}

// tokenSecret is the Deployment's token Secret (dispatch.PoolExecutorTokenSecretName),
// created, empty and controlled by the Deployment, if there is none. One left
// by an earlier Deployment of the same name, which the garbage collector
// hasn't deleted yet, is replaced, as the garbage collector would revoke a
// token bound to it. A Secret of that name that no such Deployment controls
// isn't touched.
func (c *Controller) tokenSecret(ctx context.Context, deploy *appsv1.Deployment) (*apiv1.Secret, error) {
	secrets := c.KubeClient.CoreV1().Secrets(deploy.Namespace)
	name := dispatch.PoolExecutorTokenSecretName(deploy.Name)
	secret, err := secrets.Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierr.IsNotFound(err):
	case err != nil:
		return nil, err
	case metav1.IsControlledBy(secret, deploy):
		return secret, nil
	default:
		owner := metav1.GetControllerOf(secret)
		if owner == nil || owner.Kind != "Deployment" || owner.Name != deploy.Name {
			return nil, fmt.Errorf("the Secret %s exists and isn't the executor token Secret of the Deployment %s", name, deploy.Name)
		}
		err := secrets.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &secret.UID}})
		if err != nil && !apierr.IsNotFound(err) {
			return nil, err
		}
	}
	return secrets.Create(ctx, &apiv1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: deploy.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: appsv1.SchemeGroupVersion.String(),
				Kind:       "Deployment",
				Name:       deploy.Name,
				UID:        deploy.UID,
				Controller: new(true),
			}},
		},
		Type: apiv1.SecretTypeOpaque,
	}, metav1.CreateOptions{})
}
