package controller

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/telemetry"
	"github.com/argoproj/argo-workflows/v4/workflow/metrics"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
)

// newCompletionDelayController keeps the controller and queue requeue delays in
// sync, exposes its metrics exporter, and shuts down the queue and metrics after use.
func newCompletionDelayController(t *testing.T, requeueTime time.Duration, delay *time.Duration) (*WorkflowController, *telemetry.TestMetricsExporter) {
	t.Helper()
	queue := workqueue.NewTypedRateLimitingQueue(&fixedItemIntervalRateLimiter{requeueTime: requeueTime})
	t.Cleanup(queue.ShutDown)
	ctx := logging.TestContext(t.Context())
	m, exporter, err := metrics.CreateDefaultTestMetrics(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, m.Shutdown(context.WithoutCancel(ctx))) })
	return &WorkflowController{wfQueue: queue, requeueTime: requeueTime, minCompletionRequeueDelay: delay, completionDutyCyclePercent: 20, metrics: m}, exporter
}

// completionDelayTaskSet builds a taskset fixture with stable node IDs so tests
// can compare phase transitions for the same workflow across informer updates.
func completionDelayTaskSet(phases ...wfv1.NodePhase) *wfv1.WorkflowTaskSet {
	ts := &wfv1.WorkflowTaskSet{
		ObjectMeta: metav1.ObjectMeta{Name: "workflow", Namespace: "default", ResourceVersion: "1"},
		Status:     wfv1.WorkflowTaskSetStatus{Nodes: make(map[string]wfv1.NodeResult)},
	}
	for i, phase := range phases {
		ts.Status.Nodes[fmt.Sprint(i)] = wfv1.NodeResult{Phase: phase}
	}
	return ts
}

// TestTaskSetCompletionDelay checks exact queue timing across result transitions,
// preserving the normal delay unless a newly terminal result has an override.
func TestTaskSetCompletionDelay(t *testing.T) {
	for _, delay := range []*time.Duration{nil, new(time.Millisecond), new(250 * time.Millisecond), new(time.Second), new(20 * time.Second)} {
		name := "unset"
		if delay != nil {
			name = delay.String()
		}
		t.Run(name, func(t *testing.T) {
			for _, tt := range []struct {
				name     string
				before   []wfv1.NodePhase
				after    []wfv1.NodePhase
				terminal bool
			}{
				{name: "empty"},
				{name: "pending", after: []wfv1.NodePhase{wfv1.NodePending}},
				{name: "running", before: []wfv1.NodePhase{wfv1.NodePending}, after: []wfv1.NodePhase{wfv1.NodeRunning}},
				{name: "success", before: []wfv1.NodePhase{wfv1.NodeRunning}, after: []wfv1.NodePhase{wfv1.NodeSucceeded}, terminal: true},
				{name: "failure", before: []wfv1.NodePhase{wfv1.NodeRunning}, after: []wfv1.NodePhase{wfv1.NodeFailed}, terminal: true},
				{name: "error", after: []wfv1.NodePhase{wfv1.NodeError}, terminal: true},
				{name: "skipped", after: []wfv1.NodePhase{wfv1.NodeSkipped}, terminal: true},
				{name: "omitted", after: []wfv1.NodePhase{wfv1.NodeOmitted}, terminal: true},
				{name: "first observation already succeeded", after: []wfv1.NodePhase{wfv1.NodeSucceeded}, terminal: true},
				{name: "repeated completion", before: []wfv1.NodePhase{wfv1.NodeSucceeded}, after: []wfv1.NodePhase{wfv1.NodeSucceeded}},
				{name: "terminal to terminal", before: []wfv1.NodePhase{wfv1.NodeFailed}, after: []wfv1.NodePhase{wfv1.NodeSucceeded}},
				{name: "status cleanup", before: []wfv1.NodePhase{wfv1.NodeSucceeded}},
				{name: "new retry node", before: []wfv1.NodePhase{wfv1.NodeFailed}, after: []wfv1.NodePhase{wfv1.NodeFailed, wfv1.NodeSucceeded}, terminal: true},
			} {
				t.Run(tt.name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						const normalDelay = 7 * time.Second
						controller, _ := newCompletionDelayController(t, normalDelay, delay)
						queue := controller.wfQueue
						before, after := completionDelayTaskSet(tt.before...), completionDelayTaskSet(tt.after...)
						after.ResourceVersion = "2"
						// Metadata, spec and output-only changes must not make an already
						// terminal result eligible for the completion delay again.
						after.Annotations = map[string]string{"changed": "true"}
						after.Spec.Tasks = map[string]wfv1.Template{"next": {Name: "next"}}
						if result, ok := after.Status.Nodes["0"]; ok {
							result.Message = "updated"
							result.Outputs = &wfv1.Outputs{Result: new("result")}
							after.Status.Nodes["0"] = result
						}
						wantDelay := normalDelay
						if tt.terminal && delay != nil {
							wantDelay = min(*delay, normalDelay)
						}
						start := time.Now()
						controller.onWorkflowTaskSetUpdate(logging.TestContext(t.Context()), before, after)
						assertReadyAfter(t, queue, wantDelay)
						key, quit := queue.Get()
						require.False(t, quit)
						assert.Equal(t, "default/workflow", key)
						queue.Done(key)
						assert.Equal(t, wantDelay, time.Since(start))
					})
				})
			}
		})
	}
}

// TestTaskSetCompletionDelayInvalidObject verifies that updates lacking metadata
// neither panic nor enqueue immediate or delayed work, regardless of the override.
func TestTaskSetCompletionDelayInvalidObject(t *testing.T) {
	for i, delay := range []*time.Duration{nil, new(time.Millisecond), new(time.Second)} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				controller, _ := newCompletionDelayController(t, time.Second, delay)
				queue := controller.wfQueue
				require.NotPanics(t, func() {
					controller.onWorkflowTaskSetUpdate(logging.TestContext(t.Context()), completionDelayTaskSet(), struct{}{})
				})
				synctest.Wait()
				require.Zero(t, queue.Len())
				time.Sleep(time.Second)
				synctest.Wait()
				require.Zero(t, queue.Len())
			})
		})
	}
}

// TestTaskSetCompletionDelayCoalesces verifies that completion bursts share one
// queued workflow key and cannot cause concurrent processing of an in-flight key.
func TestTaskSetCompletionDelayCoalesces(t *testing.T) {
	for _, delay := range []time.Duration{time.Millisecond, time.Second} {
		t.Run(delay.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				controller, _ := newCompletionDelayController(t, time.Hour, &delay)
				queue := controller.wfQueue
				for range 100 {
					controller.onWorkflowTaskSetUpdate(logging.TestContext(t.Context()), completionDelayTaskSet(), completionDelayTaskSet(wfv1.NodeSucceeded))
				}
				synctest.Wait()
				time.Sleep(delay)
				synctest.Wait()
				require.Equal(t, 1, queue.Len(), "pending completions coalesce by workflow key")
				key, quit := queue.Get()
				require.False(t, quit)
				for range 100 {
					controller.onWorkflowTaskSetUpdate(logging.TestContext(t.Context()), completionDelayTaskSet(), completionDelayTaskSet(wfv1.NodeFailed))
				}
				synctest.Wait()
				time.Sleep(delay)
				synctest.Wait()
				require.Zero(t, queue.Len(), "an in-flight workflow cannot be dequeued concurrently")
				queue.Done(key)
				require.Equal(t, 1, queue.Len(), "in-flight completions produce one follow-up")
				key, quit = queue.Get()
				require.False(t, quit)
				queue.Done(key)
				require.Zero(t, queue.Len())
			})
		})
	}
}

// TestTaskSetCompletionDelayDoesNotPostponeEarlierEvent confirms that an override
// is a scheduling delay, not a minimum interval that blocks an earlier enqueue.
func TestTaskSetCompletionDelayDoesNotPostponeEarlierEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		controller, _ := newCompletionDelayController(t, time.Second, new(10*time.Second))
		queue := controller.wfQueue
		running := completionDelayTaskSet(wfv1.NodeRunning)
		controller.onWorkflowTaskSetUpdate(logging.TestContext(t.Context()), completionDelayTaskSet(), running)
		synctest.Wait()
		time.Sleep(500 * time.Millisecond)
		controller.onWorkflowTaskSetUpdate(logging.TestContext(t.Context()), running, completionDelayTaskSet(wfv1.NodeSucceeded))
		synctest.Wait()
		require.Zero(t, queue.Len())
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, 1, queue.Len(), "the completion delay is not a minimum reconciliation interval")
	})
}

// TestTaskSetCompletionDelayPromotesDelayedWorkflow verifies that a positive delay
// moves an existing delayed entry earlier without leaving a redundant wakeup.
func TestTaskSetCompletionDelayPromotesDelayedWorkflow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		controller, _ := newCompletionDelayController(t, 10*time.Second, new(250*time.Millisecond))
		queue := controller.wfQueue
		running := completionDelayTaskSet(wfv1.NodeRunning)
		controller.onWorkflowTaskSetUpdate(logging.TestContext(t.Context()), completionDelayTaskSet(), running)
		synctest.Wait()
		require.Zero(t, queue.Len())
		time.Sleep(time.Second)
		controller.onWorkflowTaskSetUpdate(logging.TestContext(t.Context()), running, completionDelayTaskSet(wfv1.NodeSucceeded))
		assertReadyAfter(t, queue, 250*time.Millisecond)
		key, quit := queue.Get()
		require.False(t, quit)
		queue.Done(key)
		require.Zero(t, queue.Len())
		time.Sleep(9 * time.Second)
		synctest.Wait()
		require.Zero(t, queue.Len(), "the original rate-limited deadline must not enqueue again")
	})
}

// TestTaskSetCompletionDelayInformer verifies the actual informer wiring: a
// terminal status update delivered through the fake API enqueues its workflow.
func TestTaskSetCompletionDelayInformer(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	initial := completionDelayTaskSet(wfv1.NodeRunning)
	client := fakewfclientset.NewClientset(initial)
	controller, _ := newCompletionDelayController(t, time.Hour, new(time.Millisecond))
	controller.wfclientset = client
	queue := controller.wfQueue
	informer := controller.newWorkflowTaskSetInformer(ctx).Informer()
	go informer.Run(ctx.Done())
	require.True(t, cache.WaitForCacheSync(ctx.Done(), informer.HasSynced))
	completed := initial.DeepCopy()
	completed.ResourceVersion = "2"
	completed.Status.Nodes["0"] = wfv1.NodeResult{Phase: wfv1.NodeSucceeded}
	_, err := client.ArgoprojV1alpha1().WorkflowTaskSets("default").UpdateStatus(ctx, completed, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return queue.Len() == 1 }, 5*time.Second, time.Millisecond)
	key, quit := queue.Get()
	require.False(t, quit)
	assert.Equal(t, "default/workflow", key)
	queue.Done(key)
}

// completionRequeueDelays returns the count of the completion delays recorded
// so far; zero if none has been recorded.
func completionRequeueDelays(ctx context.Context, t *testing.T) uint64 {
	t.Helper()
	attrs := attribute.NewSet()
	data, err := testExporter.GetFloat64HistogramData(ctx, telemetry.InstrumentWorkflowCompletionRequeueDelay.Name(), &attrs)
	if err != nil {
		return 0
	}
	return data.Count
}

// TestProcessNextItemTaskSetCompletion runs the reconcile that merges a
// completed HTTP node's result through processNextItem, with
// COMPLETED_REQUEUE_TIME_MS set: that reconcile also starts the node's dependant
// and requests no further completion requeue, so one reconcile handles the
// completion.
func TestProcessNextItemTaskSetCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		wf := wfv1.MustUnmarshalWorkflow(taskSetChainWf)
		key := wf.Namespace + "/" + wf.Name
		cancel, controller := newController(ctx, wf, defaultServiceAccount, func(controller *WorkflowController) {
			controller.minCompletionRequeueDelay = new(100 * time.Millisecond)
		})
		defer cancel()
		defer controller.wfArchiveQueue.ShutDown()
		defer func() { assert.NoError(t, controller.ShutdownMetrics(ctx)) }()
		defer func() { assert.NoError(t, controller.ShutdownTracing(ctx)) }()

		// The first reconcile dispatches the driver to the task set.
		require.True(t, controller.processNextItem(ctx))
		synctest.Wait()

		// The agent reports the driver done.
		driverID := reportTaskSetResult(ctx, t, controller, wf.Name, wfv1.NodeSucceeded)
		time.Sleep(time.Second)
		synctest.Wait()

		// The fake clientset sets no resource versions, so the controller
		// cannot tell a stale informer copy from a current one: hand the
		// informer the workflow the first reconcile wrote.
		written, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
		require.NoError(t, err)
		writtenUn, err := util.ToUnstructured(written)
		require.NoError(t, err)
		require.NoError(t, controller.wfInformer.GetIndexer().Update(writtenUn))

		// The second reconcile merges the result and starts the dependant.
		count := completionRequeueDelays(ctx, t)
		controller.wfQueue.Add(key)
		require.True(t, controller.processNextItem(ctx))
		synctest.Wait()
		expectNamespacedWorkflow(ctx, controller, wf.Namespace, wf.Name, func(wf *wfv1.Workflow) {
			assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes[driverID].Phase)
			component := wf.Status.Nodes.FindByDisplayName("component")
			require.NotNil(t, component, "the dependant starts in the reconcile that merges the result")
			assert.Equal(t, wfv1.NodeRunning, component.Phase)
		})
		assert.Equal(t, count, completionRequeueDelays(ctx, t), "the merging reconcile requests no completion requeue")
	})
}
