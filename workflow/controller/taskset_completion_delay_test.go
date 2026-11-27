package controller

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	syncpkg "github.com/argoproj/pkg/sync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/telemetry"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/metrics"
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
						synctest.Wait()
						require.Zero(t, queue.Len())
						time.Sleep(wantDelay - time.Nanosecond)
						synctest.Wait()
						require.Zero(t, queue.Len(), "must not enqueue before the requested delay")
						time.Sleep(time.Nanosecond)
						synctest.Wait()
						require.Equal(t, 1, queue.Len())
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
		synctest.Wait()
		require.Zero(t, queue.Len())
		time.Sleep(250*time.Millisecond - time.Nanosecond)
		synctest.Wait()
		require.Zero(t, queue.Len(), "completion must wait for the positive delay")
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		require.Equal(t, 1, queue.Len())
		key, quit := queue.Get()
		require.False(t, quit)
		queue.Done(key)
		require.Zero(t, queue.Len())
		time.Sleep(9 * time.Second)
		synctest.Wait()
		require.Zero(t, queue.Len(), "the original rate-limited deadline must not enqueue again")
	})
}

// TestTaskSetCompletionDelayRejectsStaleWorkflow verifies that delayed completion
// events still pass through stale-version rejection and the normal delayed retry.
func TestTaskSetCompletionDelayRejectsStaleWorkflow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		controller, _ := newCompletionDelayController(t, 10*time.Second, new(250*time.Millisecond))
		queue := controller.wfQueue
		informer := cache.NewSharedIndexInformer(&cache.ListWatch{}, &unstructured.Unstructured{}, 0, cache.Indexers{})
		workflow := &unstructured.Unstructured{}
		workflow.SetNamespace("default")
		workflow.SetName("workflow")
		workflow.SetUID("workflow-uid")
		workflow.SetResourceVersion("1")
		require.NoError(t, informer.GetIndexer().Add(workflow))
		controller.wfInformer = informer
		controller.workflowKeyLock = syncpkg.NewKeyLock()
		controller.lastWrittenVersions = lastWrittenVersions{versions: map[types.UID]lastWrittenVersion{
			"workflow-uid": {resourceVersion: "2"},
		}}
		controller.onWorkflowTaskSetUpdate(logging.TestContext(t.Context()), completionDelayTaskSet(), completionDelayTaskSet(wfv1.NodeSucceeded))
		synctest.Wait()
		require.Zero(t, queue.Len())
		time.Sleep(250 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, 1, queue.Len())
		// No API clients are installed: proceeding past the stale-version guard
		// would fail rather than silently reconciling the stale workflow.
		require.True(t, controller.processNextItem(logging.TestContext(t.Context())))
		synctest.Wait()
		require.Zero(t, queue.Len())
		time.Sleep(10 * time.Second)
		synctest.Wait()
		require.Equal(t, 1, queue.Len(), "stale workflow falls back to the normal delayed retry")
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

// TestReconcileTaskSetCompletion checks that reconcileTaskSet records a node it
// completes from a task set result, so processNextItem can requeue the workflow,
// and records nothing for a result that is still running or a node that had
// already finished.
func TestReconcileTaskSetCompletion(t *testing.T) {
	for _, tt := range []struct {
		name          string
		nodePhase     wfv1.NodePhase
		result        wfv1.NodePhase
		wantPhase     wfv1.NodePhase
		wantCompleted bool
		otherRunning  bool // a second node whose result is still running
	}{
		{name: "succeeded", nodePhase: wfv1.NodePending, result: wfv1.NodeSucceeded, wantPhase: wfv1.NodeSucceeded, wantCompleted: true},
		{name: "failed", nodePhase: wfv1.NodePending, result: wfv1.NodeFailed, wantPhase: wfv1.NodeFailed, wantCompleted: true},
		{name: "still running", nodePhase: wfv1.NodePending, result: wfv1.NodeRunning, wantPhase: wfv1.NodeRunning},
		{name: "already finished", nodePhase: wfv1.NodeError, result: wfv1.NodeSucceeded, wantPhase: wfv1.NodeError},
		// Map order is random, so either order of the two results must keep the completion.
		{name: "succeeded beside running", nodePhase: wfv1.NodePending, result: wfv1.NodeSucceeded, wantPhase: wfv1.NodeSucceeded, wantCompleted: true, otherRunning: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			woc, _ := newReconcileTaskSetWoc(t, func(wf *wfv1.Workflow, ts *wfv1.WorkflowTaskSet) {
				node := wf.Status.Nodes[reconcileTaskSetNodeID]
				node.Phase = tt.nodePhase
				node.MemoizationStatus = nil
				wf.Status.Nodes[reconcileTaskSetNodeID] = node
				ts.Status.Nodes[reconcileTaskSetNodeID] = wfv1.NodeResult{Phase: tt.result}
				if tt.otherRunning {
					other := node
					other.ID, other.Name = "other", node.Name+"-other"
					wf.Status.Nodes[other.ID] = other
					ts.Spec.Tasks[other.ID] = ts.Spec.Tasks[reconcileTaskSetNodeID]
					ts.Status.Nodes[other.ID] = wfv1.NodeResult{Phase: wfv1.NodeRunning}
				}
			})
			require.NoError(t, woc.reconcileTaskSet(logging.TestContext(t.Context())))
			assert.Equal(t, tt.wantPhase, woc.wf.Status.Nodes[reconcileTaskSetNodeID].Phase)
			assert.Equal(t, tt.wantCompleted, woc.taskSetNodeCompleted)
		})
	}
}

// TestEnqueueTaskSetCompletion checks the requeue processNextItem makes after a
// reconcile that completed an HTTP or plugin node: it takes the duty-cycled
// delay of that workflow, measured from the recorded end of the reconcile, and
// nothing is enqueued when COMPLETED_REQUEUE_TIME_MS is unset or the workflow
// has completed.
func TestEnqueueTaskSetCompletion(t *testing.T) {
	const (
		key          = "default/workflow"
		uid          = types.UID("uid")
		routine      = 10 * time.Second
		floor        = 500 * time.Millisecond
		reconcile    = time.Second
		dutyCycleGap = 4 * reconcile // 20% duty cycle
	)
	newWorkflow := func(completed bool) *wfv1.Workflow {
		wf := &wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{Name: "workflow", Namespace: "default", UID: uid}}
		if completed {
			wf.Labels = map[string]string{common.LabelKeyCompleted: "true"}
		}
		return wf
	}
	for _, tt := range []struct {
		name      string
		floor     *time.Duration
		completed bool
		timed     bool
		want      time.Duration
	}{
		{name: "no timing", floor: new(floor), want: floor},
		{name: "duty cycle", floor: new(floor), timed: true, want: dutyCycleGap},
		{name: "unset", timed: true},
		{name: "workflow completed", floor: new(floor), completed: true, timed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := logging.TestContext(t.Context())
				controller, exporter := newCompletionDelayController(t, routine, tt.floor)
				controller.lastWrittenVersions.versions = map[types.UID]lastWrittenVersion{}
				wf := newWorkflow(tt.completed)
				if tt.timed {
					// Two reconciles, so the second records the smoothed duration.
					start := time.Now()
					controller.recordWorkflowReconcile(ctx, newWorkflow(false), start, start.Add(reconcile))
					time.Sleep(2 * reconcile)
					start = time.Now()
					time.Sleep(reconcile)
					controller.recordWorkflowReconcile(ctx, newWorkflow(false), start, time.Now())
				}
				controller.enqueueTaskSetCompletion(ctx, key, wf)
				if tt.want == 0 {
					synctest.Wait()
					time.Sleep(routine)
					synctest.Wait()
					assert.Zero(t, controller.wfQueue.Len(), "nothing is enqueued")
					return
				}
				assertEnqueuedAfter(t, controller, exporter, tt.want, true)
			})
		})
	}
}

// completionRequeueDelays returns the count and sum of the completion delays
// recorded so far; zero if none has been recorded.
func completionRequeueDelays(ctx context.Context, t *testing.T) (uint64, float64) {
	t.Helper()
	attrs := attribute.NewSet()
	data, err := testExporter.GetFloat64HistogramData(ctx, telemetry.InstrumentWorkflowCompletionRequeueDelay.Name(), &attrs)
	if err != nil {
		return 0, 0
	}
	return data.Count, data.Sum
}

// TestProcessNextItemTaskSetCompletion runs the reconcile that merges a
// completed HTTP node through processNextItem, checking that it requests the
// duty-cycled completion delay measured from the end of that reconcile when
// COMPLETED_REQUEUE_TIME_MS is set, and none when it is unset. Its routine
// informer enqueues make the queue unsuitable for timing, so the delay is read
// from the metric; TestEnqueueTaskSetCompletion checks the queue timing.
func TestProcessNextItemTaskSetCompletion(t *testing.T) {
	const (
		key       = "default/taskset-wiring"
		reconcile = time.Second     // every reconcile writes the workflow once, which takes this long
		idle      = 2 * time.Second // between the two reconciles
		// The 20% duty cycle asks for four times the reconcile as idle time after
		// the end of the reconcile. Measured from the previous reconcile's end it
		// would be 4*reconcile - idle - reconcile.
		want = 4 * reconcile
	)
	for _, tt := range []struct {
		name  string
		floor *time.Duration
	}{
		{name: "enabled", floor: new(100 * time.Millisecond)},
		{name: "unset"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := logging.TestContext(t.Context())
				wf := wfv1.MustUnmarshalWorkflow(`
metadata:
  name: taskset-wiring
  namespace: default
spec:
  entrypoint: main
  templates:
    - name: main
      dag:
        tasks:
          - name: driver
            template: http
          - name: component
            template: wait
            depends: driver
    - name: http
      http:
        url: http://localhost
    - name: wait
      suspend: {}
`)
				cancel, controller := newController(ctx, wf, defaultServiceAccount, func(controller *WorkflowController) {
					controller.minCompletionRequeueDelay = tt.floor
				})
				defer cancel()
				defer controller.wfArchiveQueue.ShutDown()
				defer func() { assert.NoError(t, controller.ShutdownMetrics(ctx)) }()
				defer func() { assert.NoError(t, controller.ShutdownTracing(ctx)) }()
				controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("update", "workflows", func(k8stesting.Action) (bool, runtime.Object, error) {
					time.Sleep(reconcile)
					return false, nil, nil
				})

				// The first reconcile dispatches the driver to the task set.
				require.True(t, controller.processNextItem(ctx))
				synctest.Wait()
				taskSets := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets("default")
				ts, err := taskSets.Get(ctx, "taskset-wiring", metav1.GetOptions{})
				require.NoError(t, err)
				require.Len(t, ts.Spec.Tasks, 1)
				var driverID string
				for id := range ts.Spec.Tasks {
					driverID = id
				}

				// The agent reports the driver done.
				ts.Status.Nodes = map[string]wfv1.NodeResult{driverID: {Phase: wfv1.NodeSucceeded}}
				_, err = taskSets.UpdateStatus(ctx, ts, metav1.UpdateOptions{})
				require.NoError(t, err)
				time.Sleep(idle)
				synctest.Wait()

				// The second reconcile merges the result; only the requeue under
				// test records a completion delay from here on.
				count, sum := completionRequeueDelays(ctx, t)
				controller.wfQueue.Add(key)
				require.True(t, controller.processNextItem(ctx))
				synctest.Wait()
				expectNamespacedWorkflow(ctx, controller, "default", "taskset-wiring", func(wf *wfv1.Workflow) {
					assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes[driverID].Phase)
					assert.Nil(t, wf.Status.Nodes.FindByDisplayName("component"), "the dependant starts in the next reconcile")
				})
				gotCount, gotSum := completionRequeueDelays(ctx, t)
				if tt.floor == nil {
					assert.Equal(t, count, gotCount, "no completion delay is requested")
					return
				}
				assert.Equal(t, count+1, gotCount, "the reconcile requeues the workflow once")
				assert.InDelta(t, want.Seconds(), gotSum-sum, 0.000001)
			})
		})
	}
}
