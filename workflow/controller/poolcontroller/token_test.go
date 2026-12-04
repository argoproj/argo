package poolcontroller

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/dispatch"
)

const (
	testDeployment  = "my-pool-0123456789"
	testTokenSecret = testDeployment + "-executor-token"
)

// tokenRequest is a token the harness minted: for which service account,
// with what spec.
type tokenRequest struct {
	serviceAccount string
	spec           authenticationv1.TokenRequestSpec
}

// tokenHarness is a harness whose created Deployments and Secrets get a UID,
// a Deployment the one cacheCreated gives it, and whose token requests mint
// token-1, token-2 and so on, each lasting tokenLifetime from the harness's
// now. Requests it minted are in *minted; a request fails with *mintErr when
// that is set.
func tokenHarness(t *testing.T) (h *harness, minted *[]tokenRequest, mintErr *error) {
	h = newHarness(t, "")
	minted = &[]tokenRequest{}
	mintErr = new(error)
	withUID := func(action k8stesting.Action) (bool, runtime.Object, error) {
		if m, ok := action.(k8stesting.CreateAction).GetObject().(metav1.Object); ok && m.GetUID() == "" {
			m.SetUID(types.UID("uid-" + m.GetName()))
		}
		return false, nil, nil
	}
	h.kube.PrependReactor("create", "deployments", withUID)
	h.kube.PrependReactor("create", "secrets", withUID)
	h.kube.PrependReactor("create", "serviceaccounts", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "token" {
			return false, nil, nil
		}
		if *mintErr != nil {
			return true, nil, *mintErr
		}
		create := action.(k8stesting.CreateAction)
		request := create.GetObject().(*authenticationv1.TokenRequest)
		*minted = append(*minted, tokenRequest{serviceAccount: create.(k8stesting.CreateActionImpl).Name, spec: request.Spec})
		return true, &authenticationv1.TokenRequest{Status: authenticationv1.TokenRequestStatus{
			Token:               fmt.Sprintf("token-%d", len(*minted)),
			ExpirationTimestamp: metav1.NewTime(h.now.Add(tokenLifetime)),
		}}, nil
	})
	return h, minted, mintErr
}

func executorPoolSpec(retention int64) *wfv1.PoolSpec {
	spec := poolSpec("my-pool", 1, retention)
	spec.ExecutorServiceAccountName = "exec"
	return spec
}

func (h *harness) tokenSecret() *apiv1.Secret {
	h.t.Helper()
	secret, err := h.kube.CoreV1().Secrets(testNamespace).Get(h.ctx(), testTokenSecret, metav1.GetOptions{})
	require.NoError(h.t, err)
	return secret
}

// secretActions are the API calls made on Secrets, as verbs.
func (h *harness) secretActions() []string {
	var out []string
	for _, action := range h.kube.Actions() {
		if action.GetResource().Resource == "secrets" {
			out = append(out, action.GetVerb())
		}
	}
	return out
}

// TestExecutorTokenMintedWithThePool checks that the Deployment of a pool with
// an executor service account records the account, that its token Secret,
// controlled by the Deployment, gets a token bound to it as soon as the
// Deployment is created, and that the token is refreshed once half its
// lifetime has passed.
func TestExecutorTokenMintedWithThePool(t *testing.T) {
	h, minted, _ := tokenHarness(t)
	h.dispatch("node-1", executorPoolSpec(120))
	h.mustReconcile(testNamespace)

	created := h.createdDeployments()
	require.Len(t, created, 1)
	assert.Equal(t, "exec", created[0].Annotations[common.AnnotationKeyPoolExecutorServiceAccount])
	secret := h.tokenSecret()
	assert.Equal(t, []metav1.OwnerReference{{
		APIVersion: "apps/v1",
		Kind:       "Deployment",
		Name:       testDeployment,
		UID:        "uid-" + testDeployment,
		Controller: new(true),
	}}, secret.OwnerReferences)
	assert.Equal(t, map[string][]byte{"token": []byte("token-1")}, secret.Data)
	assert.Equal(t, []tokenRequest{{serviceAccount: "exec", spec: authenticationv1.TokenRequestSpec{
		ExpirationSeconds: new(int64(3600)),
		BoundObjectRef:    &authenticationv1.BoundObjectReference{Kind: "Secret", APIVersion: "v1", Name: testTokenSecret, UID: "uid-" + testTokenSecret},
	}}}, *minted)
	assert.Equal(t, dispatch.Health{State: dispatch.HealthOK}, h.health(testNamespace))

	// The Deployment's event schedules the refresh, and mints nothing.
	h.cacheCreated()
	h.kube.ClearActions()
	assert.Equal(t, 30*time.Minute, h.mustReconcile(testNamespace))
	h.now = h.now.Add(29 * time.Minute)
	assert.Equal(t, time.Minute, h.mustReconcile(testNamespace))
	assert.Len(t, *minted, 1)
	assert.Empty(t, h.secretActions())

	h.now = h.now.Add(time.Minute)
	assert.Equal(t, 30*time.Minute, h.mustReconcile(testNamespace))
	require.Len(t, *minted, 2)
	assert.Equal(t, types.UID("uid-"+testTokenSecret), (*minted)[1].spec.BoundObjectRef.UID, "bound to the same Secret")
	assert.Equal(t, []string{"get", "update"}, h.secretActions())
	assert.Equal(t, map[string][]byte{"token": []byte("token-2")}, h.tokenSecret().Data)
}

// TestExecutorTokenOfAnIdlePool checks that an idle pool's token is refreshed
// until its Deployment is deleted, and that a token that can't be refreshed
// doesn't keep the pool.
func TestExecutorTokenOfAnIdlePool(t *testing.T) {
	h, minted, mintErr := tokenHarness(t)
	taskSet := h.addTaskSet(testNamespace, "node-1", executorPoolSpec(3600))
	h.mustReconcile(testNamespace)
	h.cacheCreated()
	h.deleteTaskSet(taskSet)

	assert.Equal(t, 30*time.Minute, h.mustReconcile(testNamespace), "the refresh comes before the retention ends")
	h.now = h.now.Add(30 * time.Minute)
	assert.Equal(t, 30*time.Minute, h.mustReconcile(testNamespace))
	assert.Len(t, *minted, 2)

	h.now = h.now.Add(30 * time.Minute)
	*mintErr = apierr.NewForbidden(schema.GroupResource{Resource: "serviceaccounts/token"}, "exec", fmt.Errorf("RBAC"))
	h.kube.ClearActions()
	assert.Zero(t, h.mustReconcile(testNamespace))
	assert.Equal(t, []string{"delete " + testDeployment}, h.deploymentActions())
}

// TestExecutorTokenAfterRestart checks that a restarted controller mints a
// pool's token afresh into the Secret the Deployment already has.
func TestExecutorTokenAfterRestart(t *testing.T) {
	h, minted, _ := tokenHarness(t)
	deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Namespace:   testNamespace,
		Name:        testDeployment,
		UID:         "uid-" + testDeployment,
		Labels:      map[string]string{common.LabelKeyPoolName: "my-pool", common.LabelKeyPoolHash: testHash},
		Annotations: map[string]string{common.AnnotationKeyPoolExecutorServiceAccount: "exec", common.AnnotationKeyPoolRetentionSeconds: "3600"},
	}}
	require.NoError(t, h.c.Deployments.GetIndexer().Add(deploy))
	_, err := h.kube.CoreV1().Secrets(testNamespace).Create(h.ctx(), &apiv1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name:            testTokenSecret,
		UID:             "uid-existing",
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: testDeployment, UID: deploy.UID, Controller: new(true)}},
	}}, metav1.CreateOptions{})
	require.NoError(t, err)
	h.kube.ClearActions()

	assert.Equal(t, 30*time.Minute, h.mustReconcile(testNamespace))
	require.Len(t, *minted, 1)
	assert.Equal(t, types.UID("uid-existing"), (*minted)[0].spec.BoundObjectRef.UID)
	assert.Equal(t, []string{"get", "update"}, h.secretActions())
	assert.Equal(t, map[string][]byte{"token": []byte("token-1")}, h.tokenSecret().Data)
}

// TestExecutorTokenSecretOfAnotherOwner checks that a token Secret left by an
// earlier Deployment of the same name is replaced, and that a Secret of that
// name the pool doesn't own is left alone and degrades the pool.
func TestExecutorTokenSecretOfAnotherOwner(t *testing.T) {
	for _, tt := range []struct {
		name    string
		owners  []metav1.OwnerReference
		actions []string
	}{
		{
			name:    "earlier Deployment",
			owners:  []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: testDeployment, UID: "uid-earlier", Controller: new(true)}},
			actions: []string{"get", "delete", "create", "update"},
		},
		{name: "no owner", actions: []string{"get"}},
		{
			name:    "another kind",
			owners:  []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: testDeployment, UID: "uid-cm", Controller: new(true)}},
			actions: []string{"get"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, minted, _ := tokenHarness(t)
			_, err := h.kube.CoreV1().Secrets(testNamespace).Create(h.ctx(), &apiv1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name:            testTokenSecret,
				UID:             "uid-other",
				OwnerReferences: tt.owners,
				Labels:          map[string]string{"mine": "yes"},
			}}, metav1.CreateOptions{})
			require.NoError(t, err)
			h.kube.ClearActions()
			h.dispatch("node-1", executorPoolSpec(120))
			_, err = h.reconcile(testNamespace)
			assert.Equal(t, tt.actions, h.secretActions())
			if tt.owners != nil && tt.owners[0].Kind == "Deployment" {
				require.NoError(t, err)
				secret := h.tokenSecret()
				assert.Equal(t, types.UID("uid-"+testTokenSecret), secret.UID)
				assert.Equal(t, types.UID("uid-"+testDeployment), secret.OwnerReferences[0].UID)
				for _, action := range h.kube.Actions() {
					if deleted, ok := action.(k8stesting.DeleteAction); ok {
						assert.Equal(t, types.UID("uid-other"), *deleted.GetDeleteOptions().Preconditions.UID)
					}
				}
				return
			}
			require.ErrorContains(t, err, "isn't the executor token Secret")
			assert.Empty(t, *minted)
			assert.Equal(t, map[string]string{"mine": "yes"}, h.tokenSecret().Labels, "left alone")

			// The Deployment's event reports the pool degraded.
			h.cacheCreated()
			_, err = h.reconcile(testNamespace)
			require.Error(t, err)
			health := h.health(testNamespace)
			assert.Equal(t, dispatch.HealthDegraded, health.State)
			assert.Contains(t, health.Reason, "can't refresh the executor token of the Deployment "+testDeployment)
		})
	}
}

// TestExecutorTokenForbidden checks that a pool whose token can't be minted
// for want of RBAC is degraded, and recovers once it can be.
func TestExecutorTokenForbidden(t *testing.T) {
	h, minted, mintErr := tokenHarness(t)
	*mintErr = apierr.NewForbidden(schema.GroupResource{Resource: "serviceaccounts/token"}, "exec", fmt.Errorf("RBAC"))
	h.dispatch("node-1", executorPoolSpec(120))
	_, err := h.reconcile(testNamespace)
	require.Error(t, err, "retried")
	h.cacheCreated()
	_, err = h.reconcile(testNamespace)
	require.Error(t, err)
	health := h.health(testNamespace)
	assert.Equal(t, dispatch.HealthDegraded, health.State)
	assert.Contains(t, health.Reason, "can't mint a token for service account exec")

	*mintErr = nil
	assert.Equal(t, 30*time.Minute, h.mustReconcile(testNamespace))
	assert.Len(t, *minted, 1)
	assert.Equal(t, dispatch.Health{State: dispatch.HealthOK}, h.health(testNamespace))
}

// TestNoExecutorTokenWithoutExecutorAccount checks that a pool without an
// executor service account, or whose executor runs as the pod's account, has
// no token Secret.
func TestNoExecutorTokenWithoutExecutorAccount(t *testing.T) {
	podAccount := poolSpec("my-pool", 1, 120)
	podAccount.ExecutorUsesPodServiceAccount = true
	for name, spec := range map[string]*wfv1.PoolSpec{"none": poolSpec("my-pool", 1, 120), "pod account": podAccount} {
		t.Run(name, func(t *testing.T) {
			h, minted, _ := tokenHarness(t)
			h.dispatch("node-1", spec)
			h.mustReconcile(testNamespace)
			h.cacheCreated()
			assert.Zero(t, h.mustReconcile(testNamespace))
			assert.NotContains(t, h.createdDeployments()[0].Annotations, common.AnnotationKeyPoolExecutorServiceAccount)
			assert.Empty(t, h.secretActions())
			assert.Empty(t, *minted)
		})
	}
}
