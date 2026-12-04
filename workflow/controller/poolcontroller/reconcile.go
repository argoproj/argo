package poolcontroller

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	errorsutil "github.com/argoproj/argo-workflows/v4/util/errors"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/indexes"
	"github.com/argoproj/argo-workflows/v4/workflow/dispatch"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
)

// reconcile brings the pool with key towards its desired state: a Deployment
// while it has TaskSets or is within its retention, none otherwise. It
// returns how long to wait before reconciling the pool again, if nothing
// else requeues it first.
func (c *Controller) reconcile(ctx context.Context, key string) (time.Duration, error) {
	namespace, hash, _ := cache.SplitMetaNamespaceKey(key)
	ctx, _ = logging.RequireLoggerFromContext(ctx).WithFields(logging.Fields{"namespace": namespace, "poolHash": hash}).InContext(ctx)
	taskSets, err := c.TaskSets.GetIndexer().ByIndex(indexes.PoolIndex, key)
	if err != nil {
		return 0, err
	}
	deploy, err := c.cachedDeployment(key)
	if err != nil {
		return 0, err
	}
	if len(taskSets) == 0 {
		return c.reconcileIdle(ctx, key, deploy)
	}
	return c.reconcileBusy(ctx, key, taskSets, deploy)
}

// cachedDeployment is the pool's Deployment in the cache, or nil.
func (c *Controller) cachedDeployment(key string) (*appsv1.Deployment, error) {
	objs, err := c.Deployments.GetIndexer().ByIndex(indexes.PoolIndex, key)
	if err != nil || len(objs) == 0 {
		return nil, err
	}
	// Only a Deployment someone else labelled with the pool's hash makes two.
	first := slices.MinFunc(objs, func(a, b any) int {
		return cmp.Compare(a.(*appsv1.Deployment).Name, b.(*appsv1.Deployment).Name)
	})
	return first.(*appsv1.Deployment), nil
}

// reconcileIdle handles a pool with no TaskSets: it deletes its Deployment
// once the pool has been idle for its retention, and forgets a pool with no
// Deployment.
func (c *Controller) reconcileIdle(ctx context.Context, key string, deploy *appsv1.Deployment) (time.Duration, error) {
	if deploy == nil {
		c.forget(key)
		return 0, nil
	}
	p := c.state(key)
	// An idle pool's workers still watch for tasks, so its token is kept
	// fresh, but a token that can't be refreshed doesn't keep the pool.
	refresh, tokenErr := c.keepDeployment(ctx, key, p, deploy)
	if deploy.DeletionTimestamp != nil {
		// Its deletion requeues the pool.
		return 0, nil
	}
	now := c.now()
	if p.idleSince.IsZero() {
		p.idleSince = now
	}
	if left := p.idleSince.Add(c.retention(deploy)).Sub(now); left > 0 {
		if refresh > 0 {
			left = min(left, refresh)
		}
		return left, tokenErr
	}
	// A TaskSet the cache hasn't seen yet loses the pool to this deletion:
	// its event requeues the pool, which gets a new Deployment, at the cost
	// of a cold start.
	err := c.KubeClient.AppsV1().Deployments(deploy.Namespace).Delete(ctx, deploy.Name, metav1.DeleteOptions{
		Preconditions:     &metav1.Preconditions{UID: &deploy.UID},
		PropagationPolicy: new(metav1.DeletePropagationBackground),
	})
	switch {
	case apierr.IsNotFound(err), apierr.IsConflict(err):
		// Gone already, or replaced by one the cache will bring.
		return 0, nil
	case err != nil:
		return 0, err
	}
	logging.RequireLoggerFromContext(ctx).WithField("deployment", deploy.Name).Info(ctx, "Deleted idle pool")
	return 0, nil
}

// retention is how long the pool may be idle before its Deployment is
// deleted: the annotation on the Deployment, or the controller's default.
func (c *Controller) retention(deploy *appsv1.Deployment) time.Duration {
	if s, err := strconv.ParseInt(deploy.Annotations[common.AnnotationKeyPoolRetentionSeconds], 10, 64); err == nil && s >= 0 {
		return Retention(s)
	}
	return c.DefaultRetention()
}

// maxRetentionSeconds is the longest retention a time.Duration holds.
const maxRetentionSeconds = math.MaxInt64 / int64(time.Second)

// Retention is a retention of seconds, which is never negative: one longer
// than a time.Duration holds is held as the longest, rather than overflowing
// to a negative one, which would delete an idle pool at once.
func Retention(seconds int64) time.Duration {
	return time.Duration(min(seconds, maxRetentionSeconds)) * time.Second
}

// reconcileBusy handles a pool with TaskSets: it creates the pool's
// Deployment if there is none, and otherwise keeps its retention annotation
// that of the pool's spec, the most recently dispatched task's. A pool the
// controller has no spec for, found with no dispatch since it started, has
// its newest TaskSet's spec read. The Deployment of a pool another
// controller version wrote is left as it is.
func (c *Controller) reconcileBusy(ctx context.Context, key string, taskSets []any, deploy *appsv1.Deployment) (time.Duration, error) {
	p := c.state(key)
	p.idleSince = time.Time{}
	if deploy != nil && deploy.DeletionTimestamp != nil {
		// A pool used again while its Deployment is being deleted gets a new
		// one once the old one is gone; its deletion requeues the pool.
		return 0, nil
	}
	newest := newestTaskSet(taskSets)
	if newest == nil {
		return 0, nil
	}
	taskSet := taskSetRef(newest)
	spec := c.spec(p)
	if spec == nil {
		read, found, err := c.readSpec(ctx, key, newest)
		if err != nil || !found {
			return 0, err
		}
		spec = c.keepReadSpec(p, read)
	}
	if deploy == nil {
		return 0, c.create(ctx, key, spec, taskSet)
	}
	// Another version's Deployment keeps its token fresh too, while it serves
	// its claimed tasks.
	refresh, err := c.keepDeployment(ctx, key, p, deploy)
	if err != nil {
		return 0, err
	}
	if !c.ownVersion(spec) {
		return refresh, nil
	}
	return refresh, c.recordRetention(ctx, deploy, spec)
}

// ownVersion reports whether this controller's version wrote spec.
func (c *Controller) ownVersion(spec *wfv1.PoolSpec) bool {
	return spec != nil && spec.ControllerVersion == c.ControllerVersion
}

// newestTaskSet is the most recently created of the TaskSets.
func newestTaskSet(taskSets []any) metav1.Object {
	var newest metav1.Object
	for _, obj := range taskSets {
		m, err := meta.Accessor(obj)
		if err != nil {
			continue
		}
		if newest == nil {
			newest = m
			continue
		}
		if c := m.GetCreationTimestamp().Compare(newest.GetCreationTimestamp().Time); c > 0 || (c == 0 && m.GetName() > newest.GetName()) {
			newest = m
		}
	}
	return newest
}

// readSpec reads the spec.pool of the TaskSet live, which may be nil. It
// reports not found, with no error, if the TaskSet has gone, which requeues
// the pool.
func (c *Controller) readSpec(ctx context.Context, key string, taskSet metav1.Object) (*wfv1.PoolSpec, bool, error) {
	_, hash, _ := cache.SplitMetaNamespaceKey(key)
	live, err := c.WfClient.ArgoprojV1alpha1().WorkflowTaskSets(taskSet.GetNamespace()).Get(ctx, taskSet.GetName(), metav1.GetOptions{})
	switch {
	case apierr.IsNotFound(err):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	case live.Labels[common.LabelKeyPoolHash] != hash:
		// Replaced by a TaskSet of another pool since it was cached.
		return nil, false, nil
	}
	return live.Spec.Pool, true, nil
}

// taskSetRef refers to the TaskSet, for events.
func taskSetRef(taskSet metav1.Object) *apiv1.ObjectReference {
	return &apiv1.ObjectReference{
		Kind:       workflow.WorkflowTaskSetKind,
		APIVersion: workflow.APIVersion,
		Namespace:  taskSet.GetNamespace(),
		Name:       taskSet.GetName(),
		UID:        taskSet.GetUID(),
	}
}

// create creates the pool's Deployment from spec, the pool's, with any event
// on taskSet, its newest TaskSet. The pool is unbuildable if the spec is
// missing, another instance's or can't be built, if the API server rejects
// the Deployment as invalid, or if a Deployment of the same name isn't the
// pool's. A spec another controller version wrote is never built, and the
// pool is degraded: the operator enqueues its unclaimed tasks again for this
// version, and a task a worker released waits for its own version's pool. A
// transient error is returned with the pool's health unchanged; any other
// create failure, such as Forbidden (RBAC, admission or quota, though the
// API treats exceeded quota as transient), makes the pool degraded and is
// returned to be retried. None ever leaves another Deployment serving the
// pool.
func (c *Controller) create(ctx context.Context, key string, spec *wfv1.PoolSpec, taskSet *apiv1.ObjectReference) error {
	namespace, hash, _ := cache.SplitMetaNamespaceKey(key)
	switch {
	case spec == nil:
		c.setHealth(ctx, key, unbuildable("the WorkflowTaskSet %s has no spec.pool; install the current CRDs", taskSet.Name), taskSet)
		return nil
	case spec.InstanceID != c.InstanceID:
		c.setHealth(ctx, key, unbuildable("the pool spec is for controller instance %q, not %q", spec.InstanceID, c.InstanceID), taskSet)
		return nil
	case !c.ownVersion(spec):
		c.setHealth(ctx, key, dispatch.Health{State: dispatch.HealthDegraded, Reason: fmt.Sprintf(
			"the pool spec is for controller version %q, and this controller, %q, builds pools only for its own version", spec.ControllerVersion, c.ControllerVersion)}, taskSet)
		return nil
	}
	built, err := c.Build(namespace, hash, spec)
	if err != nil {
		c.setHealth(ctx, key, unbuildable("can't build pool %q: %v", spec.Name, err), taskSet)
		return nil
	}
	if built.Annotations == nil {
		built.Annotations = map[string]string{}
	}
	built.Annotations[common.AnnotationKeyPoolRetentionSeconds] = strconv.FormatInt(spec.RetentionSeconds, 10)
	if spec.ExecutorServiceAccountName != "" {
		built.Annotations[common.AnnotationKeyPoolExecutorServiceAccount] = spec.ExecutorServiceAccountName
	}
	deployments := c.KubeClient.AppsV1().Deployments(namespace)
	created, err := deployments.Create(ctx, built, metav1.CreateOptions{})
	switch {
	case err == nil:
		logging.RequireLoggerFromContext(ctx).WithFields(logging.Fields{"deployment": built.Name, "replicas": spec.InitialReplicas}).Info(ctx, "Created pool")
		c.setHealth(ctx, key, dispatch.Health{State: dispatch.HealthOK}, taskSet)
		// Mint the token now, so the pods find it when they start. The
		// Deployment's event requeues the pool, which schedules the refresh,
		// or reports the pool degraded if minting keeps failing.
		_, err = c.refreshToken(ctx, c.state(key), created)
		return err
	case apierr.IsAlreadyExists(err):
		return c.adopt(ctx, key, spec, taskSet, built.Name)
	case apierr.IsInvalid(err):
		c.setHealth(ctx, key, unbuildable("the Deployment of pool %q is invalid: %v", spec.Name, err), taskSet)
		return nil
	case !apierr.IsForbidden(err) && errorsutil.IsTransientErr(ctx, err):
		// Exceeded quota is Forbidden, and transient, but waits for an
		// administrator, so the pool's nodes show it.
		return err
	}
	// Including Forbidden: missing RBAC, admission or quota, which an
	// administrator can fix.
	c.setHealth(ctx, key, dispatch.Health{State: dispatch.HealthDegraded, Reason: fmt.Sprintf("can't create the Deployment of pool %q: %v", spec.Name, err)}, taskSet)
	return err
}

// adopt checks a Deployment of the pool's Deployment name that already exists
// but isn't cached. It is the pool's if it has the pool's hash and this
// instance's ID; the cache will bring it. Otherwise the name is taken.
func (c *Controller) adopt(ctx context.Context, key string, spec *wfv1.PoolSpec, taskSet *apiv1.ObjectReference, name string) error {
	namespace, hash, _ := cache.SplitMetaNamespaceKey(key)
	existing, err := c.KubeClient.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierr.IsNotFound(err):
		return fmt.Errorf("the Deployment %s was deleted while it was created", name)
	case err != nil:
		return err
	case c.owns(existing, hash):
		return nil
	}
	c.setHealth(ctx, key, unbuildable("the Deployment %s exists and isn't this pool's: pool names %q differ only after their first 10 hash characters, or another controller made it", name, spec.Name), taskSet)
	// Try again later, in case the other Deployment goes.
	return fmt.Errorf("the Deployment %s isn't pool %s's", name, hash)
}

// owns reports whether a Deployment is that of this instance's pool with hash.
func (c *Controller) owns(deploy *appsv1.Deployment, hash string) bool {
	instanceIDReq := util.InstanceIDRequirement(c.InstanceID)
	return deploy.Labels[common.LabelKeyPoolHash] == hash && instanceIDReq.Matches(labels.Set(deploy.Labels))
}

// recordRetention sets the Deployment's retention annotation to the spec's.
func (c *Controller) recordRetention(ctx context.Context, deploy *appsv1.Deployment, spec *wfv1.PoolSpec) error {
	if spec == nil {
		return nil
	}
	want := strconv.FormatInt(spec.RetentionSeconds, 10)
	if deploy.Annotations[common.AnnotationKeyPoolRetentionSeconds] == want {
		return nil
	}
	// The UID makes the patch fail, as Invalid (the UID can't change), on a
	// Deployment that replaced this one.
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"uid":         deploy.UID,
		"annotations": map[string]string{common.AnnotationKeyPoolRetentionSeconds: want},
	}})
	if err != nil {
		return err
	}
	_, err = c.KubeClient.AppsV1().Deployments(deploy.Namespace).Patch(ctx, deploy.Name, types.MergePatchType, patch, metav1.PatchOptions{})
	if apierr.IsNotFound(err) || apierr.IsInvalid(err) {
		// Gone or replaced: the cache will bring the change, which requeues
		// the pool.
		return nil
	}
	return err
}

// keepDeployment refreshes the executor token of the pool's Deployment, if it
// has one, and records the pool's health: its pods', or degraded if the token
// can't be refreshed for a reason an administrator must fix, such as missing
// RBAC. It returns when the token needs refreshing next, or 0.
func (c *Controller) keepDeployment(ctx context.Context, key string, p *pool, deploy *appsv1.Deployment) (time.Duration, error) {
	health := podHealth(deploy, c.cachedPods(key))
	refresh, err := c.refreshToken(ctx, p, deploy)
	if err != nil && (apierr.IsForbidden(err) || !errorsutil.IsTransientErr(ctx, err)) {
		health = dispatch.Health{State: dispatch.HealthDegraded, Reason: fmt.Sprintf("can't refresh the executor token of the Deployment %s: %v", deploy.Name, err)}
	}
	c.setHealth(ctx, key, health, deploymentRef(deploy))
	return refresh, err
}

func unbuildable(format string, args ...any) dispatch.Health {
	return dispatch.Health{State: dispatch.HealthUnbuildable, Reason: fmt.Sprintf(format, args...)}
}

// cachedPods are the pool's cached pods.
func (c *Controller) cachedPods(key string) []*apiv1.Pod {
	objs, _ := c.Pods.GetIndexer().ByIndex(indexes.PoolIndex, key)
	pods := make([]*apiv1.Pod, 0, len(objs))
	for _, obj := range objs {
		if pod, ok := obj.(*apiv1.Pod); ok {
			pods = append(pods, pod)
		}
	}
	return pods
}

func deploymentRef(deploy *appsv1.Deployment) *apiv1.ObjectReference {
	return &apiv1.ObjectReference{
		Kind:       "Deployment",
		APIVersion: appsv1.SchemeGroupVersion.String(),
		Namespace:  deploy.Namespace,
		Name:       deploy.Name,
		UID:        deploy.UID,
	}
}

// setHealth records the pool's health. On a change it emits a warning event
// on involved if the pool isn't OK, and calls OnHealthChange.
func (c *Controller) setHealth(ctx context.Context, key string, health dispatch.Health, involved *apiv1.ObjectReference) {
	c.mu.Lock()
	p, ok := c.pools[key]
	if !ok {
		c.mu.Unlock()
		return
	}
	old := p.health
	p.health = health
	c.mu.Unlock()
	if old == health {
		return
	}
	namespace, hash, _ := cache.SplitMetaNamespaceKey(key)
	logging.RequireLoggerFromContext(ctx).WithFields(logging.Fields{"health": health.State, "reason": health.Reason, "was": old.State}).Info(ctx, "Pool health changed")
	if health.State != dispatch.HealthOK && involved != nil {
		c.Events.Get(ctx, namespace).Event(involved, apiv1.EventTypeWarning, "Pool"+string(health.State), health.Reason)
	}
	if c.OnHealthChange != nil {
		c.OnHealthChange(namespace, hash)
	}
}
