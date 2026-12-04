package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/argoproj/argo-workflows/v4/util/logging"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

func TestCreateTaskSet(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/taskset/create-task-set-workflow.yaml")
	ctx := logging.TestContext(t.Context())
	var ts wfv1.WorkflowTaskSet
	wfv1.MustUnmarshal("@testdata/taskset/create-task-set-taskset.yaml", &ts)

	t.Run("CreateTaskSet", func(t *testing.T) {
		cancel, controller := newController(ctx, wf, ts, defaultServiceAccount)
		defer cancel()
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)
		tslist, err := woc.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets("default").List(ctx, v1.ListOptions{})
		require.NoError(t, err)
		assert.NotEmpty(t, tslist.Items)
		assert.Len(t, tslist.Items, 1)
		for _, ts := range tslist.Items {
			assert.NotNil(t, ts)
			assert.Equal(t, ts.Name, wf.Name)
			assert.Equal(t, ts.Namespace, wf.Namespace)
			assert.Len(t, ts.Spec.Tasks, 1)
		}
		pods, err := woc.controller.kubeclientset.CoreV1().Pods("default").List(ctx, v1.ListOptions{})
		require.NoError(t, err)
		assert.NotEmpty(t, pods.Items)
		assert.Len(t, pods.Items, 1)
		for _, pod := range pods.Items {
			assert.NotNil(t, pod)
			assert.True(t, strings.HasSuffix(pod.Name, "-agent"))
		}
	})
	t.Run("CreateTaskSetWithInstanceID", func(t *testing.T) {
		cancel, controller := newController(ctx, wf, ts, defaultServiceAccount)
		defer cancel()
		controller.Config.InstanceID = "testID"
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)
		tslist, err := woc.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets("default").List(ctx, v1.ListOptions{})
		require.NoError(t, err)
		assert.NotEmpty(t, tslist.Items)
		assert.Len(t, tslist.Items, 1)
		for _, ts := range tslist.Items {
			assert.NotNil(t, ts)
			assert.Equal(t, ts.Name, wf.Name)
			assert.Equal(t, ts.Namespace, wf.Namespace)
			assert.Len(t, ts.Spec.Tasks, 1)
			assert.Equal(t, "testID", ts.Labels[common.LabelKeyControllerInstanceID], "WorkflowTaskSet should have instanceID label")
		}
		pods, err := woc.controller.kubeclientset.CoreV1().Pods("default").List(ctx, v1.ListOptions{})
		require.NoError(t, err)
		assert.NotEmpty(t, pods.Items)
		assert.Len(t, pods.Items, 1)
		for _, pod := range pods.Items {
			assert.NotNil(t, pod)
			assert.True(t, strings.HasSuffix(pod.Name, "-agent"))
			assert.Equal(t, "testID", pod.Labels[common.LabelKeyControllerInstanceID])
		}
	})
}

// TestCreateTaskSetLeavesAPooledTaskSet checks that a workflow named like a
// pooled task's TaskSet doesn't patch its agent tasks into that TaskSet.
func TestCreateTaskSetLeavesAPooledTaskSet(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/taskset/create-task-set-workflow.yaml")
	ctx := logging.TestContext(t.Context())
	pooled := &wfv1.WorkflowTaskSet{
		ObjectMeta: v1.ObjectMeta{
			Namespace: wf.Namespace,
			Name:      wf.Name,
			Labels:    map[string]string{common.LabelKeyWorkflow: "victim", common.LabelKeyPoolHash: "hash-1"},
		},
		Spec: wfv1.WorkflowTaskSetSpec{Tasks: map[string]wfv1.Template{"victim-1": {Name: "work"}}},
	}
	cancel, controller := newController(ctx, wf.DeepCopy(), pooled, defaultServiceAccount)
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wf.DeepCopy(), controller)
	woc.operate(ctx)
	// The write fails on every reconcile, so the tasks fail rather than wait.
	node, err := woc.wf.GetNodeByName("http-template[0].good")
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeError, node.Phase)
	assert.Contains(t, node.Message, "is a pooled task's")
	// Nor does removing the finished tasks' status, which would also label
	// the TaskSet completed.
	woc.wf.Status.Phase = wfv1.WorkflowError
	require.ErrorIs(t, woc.removeCompletedTaskSetStatus(ctx, woc.wf.Status.Nodes), errPooledTaskSetName)
	got, err := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(wf.Namespace).Get(ctx, wf.Name, v1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, pooled.Spec.Tasks, got.Spec.Tasks)
	assert.Equal(t, pooled.Labels, got.Labels)
	assert.Empty(t, got.Status.Nodes)
}

// TestPatchTaskSetReadsNoTaskSet checks that guarding a workflow's own agent
// TaskSet against a pooled task's name reads nothing from the API server,
// even when the agent TaskSet isn't cached yet.
func TestPatchTaskSetReadsNoTaskSet(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/taskset/create-task-set-workflow.yaml")
	ctx := logging.TestContext(t.Context())
	own := &wfv1.WorkflowTaskSet{ObjectMeta: v1.ObjectMeta{Namespace: wf.Namespace, Name: wf.Name}}
	cancel, controller := newController(ctx, wf.DeepCopy(), own, defaultServiceAccount)
	defer cancel()
	// As just after the agent TaskSet was created.
	require.NoError(t, controller.wfTaskSetInformer.Informer().GetStore().Delete(own))
	clientset := controller.wfclientset.(*fakewfclientset.Clientset)
	clientset.ClearActions()

	woc := newWorkflowOperationCtx(ctx, wf.DeepCopy(), controller)
	woc.operate(ctx)
	var patched bool
	for _, action := range clientset.Actions() {
		if action.GetResource().Resource != "workflowtasksets" {
			continue
		}
		assert.NotEqual(t, "get", action.GetVerb(), "the guard reads the pooled TaskSet cache")
		patched = patched || action.GetVerb() == "patch"
	}
	assert.True(t, patched, "the agent tasks were patched in")
}

func TestRemoveCompletedTaskSetStatus(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/taskset/remove-completed-task-set-status-workflow.yaml")
	ctx := logging.TestContext(t.Context())
	var ts wfv1.WorkflowTaskSet
	wfv1.MustUnmarshal("@testdata/taskset/remove-completed-task-set-status-taskset.yaml", &ts)
	t.Run("RemoveCompletedTaskSetStatus", func(t *testing.T) {
		cancel, controller := newController(ctx, wf, ts)
		defer cancel()
		_, err := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets("default").Create(ctx, &ts, v1.CreateOptions{})
		require.NoError(t, err)
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		err = woc.removeCompletedTaskSetStatus(ctx, woc.wf.Status.Nodes)
		require.NoError(t, err)
		tslist, err := woc.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets("default").List(ctx, v1.ListOptions{})
		require.NoError(t, err)
		assert.NotEmpty(t, tslist.Items)
		assert.Len(t, tslist.Items, 1)

		for _, ts := range tslist.Items {
			assert.NotNil(t, ts)
			assert.Equal(t, ts.Name, wf.Name)
			assert.Equal(t, ts.Namespace, wf.Namespace)
			assert.Empty(t, ts.Spec.Tasks)
			assert.Empty(t, ts.Status.Nodes)
		}
	})
}

func TestNonHTTPTemplateScenario(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	wf := wfv1.MustUnmarshalWorkflow(helloWorldWf)
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	t.Run("mergeTaskSetResults", func(t *testing.T) {
		woc.operate(ctx)
		err := woc.mergeTaskSetResults(ctx)
		require.NoError(t, err)
	})
	t.Run("removeCompletedTaskSetStatus", func(t *testing.T) {
		woc.operate(ctx)
		err := woc.removeCompletedTaskSetStatus(ctx, woc.wf.Status.Nodes)
		require.NoError(t, err)
	})
}

// reconcileTaskSetNodeID is the ID of the HTTP node in the reconcile-task-set
// fixtures (testdata/taskset/reconcile-task-set-with-memoization-*.yaml): the
// key of the node in the workflow's status.nodes and of its task in the task
// set's spec.tasks and status.nodes. Node IDs are the workflow name plus a hash
// of the node name, so it must match those files.
const reconcileTaskSetNodeID = "http-template-fqgsf-2338098285"

// newReconcileTaskSetWoc builds an operation context for the reconcile-task-set
// workflow and its task set, after mutate (if any) adjusts them. The task set is
// created, and the helper waits until the informer holds it with its results.
func newReconcileTaskSetWoc(t *testing.T, mutate func(wf *wfv1.Workflow, ts *wfv1.WorkflowTaskSet)) (*wfOperationCtx, *WorkflowController) {
	t.Helper()
	wf := wfv1.MustUnmarshalWorkflow("@testdata/taskset/reconcile-task-set-with-memoization-workflow.yaml")
	var ts wfv1.WorkflowTaskSet
	wfv1.MustUnmarshal("@testdata/taskset/reconcile-task-set-with-memoization-taskset.yaml", &ts)
	if mutate != nil {
		mutate(wf, &ts)
	}
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf, ts)
	t.Cleanup(cancel)
	_, err := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets("default").Create(ctx, &ts, v1.CreateOptions{})
	require.NoError(t, err)
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	require.Eventually(t, func() bool {
		got, getErr := woc.getWorkflowTaskSet()
		return getErr == nil && got != nil && len(got.Status.Nodes) == len(ts.Status.Nodes)
	}, 5*time.Second, 10*time.Millisecond)
	return woc, controller
}

func TestReconcileTaskSetWithMemoization(t *testing.T) {
	t.Run("MemoizeOnTaskSetSucceeded", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		woc, controller := newReconcileTaskSetWoc(t, nil)
		err := woc.mergeTaskSetResults(ctx)
		require.NoError(t, err)
		memo, err := controller.kubeclientset.CoreV1().ConfigMaps("default").Get(ctx, "cache-demo-1", v1.GetOptions{})
		require.NoError(t, err)
		assert.NotEmpty(t, memo.Data["cache-demo-1"])
	})
}

var taskSetTooLargeWf = `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: taskset-too-large
  namespace: default
spec:
  entrypoint: main
  templates:
    - name: main
      steps:
        - - name: running
            template: http
          - name: new
            template: http
    - name: http
      http:
        url: https://www.google.com/
`

func TestTaskSetRequestEntityTooLarge(t *testing.T) {
	tooLarge := apierr.NewRequestEntityTooLargeError("limit is 3145728")

	t.Run("Create", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		wf := wfv1.MustUnmarshalWorkflow(httpwf)
		cancel, controller := newController(ctx, wf, defaultServiceAccount)
		defer cancel()
		creates := 0
		controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("create", "workflowtasksets", func(k8stesting.Action) (bool, runtime.Object, error) {
			creates++
			return true, nil, tooLarge
		})
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)

		node := woc.wf.Status.Nodes[wf.Name]
		assert.Equal(t, wfv1.NodeError, node.Phase)
		assert.Contains(t, node.Message, "size limit")
		assert.Contains(t, node.Message, "limit is 3145728")
		_, err := controller.kubeclientset.CoreV1().Pods(wf.Namespace).Get(ctx, woc.getAgentPodName(), v1.GetOptions{})
		assert.True(t, apierr.IsNotFound(err), "no agent pod is created for a taskset that was never written")

		woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
		woc.operate(ctx)
		assert.Equal(t, wfv1.WorkflowError, woc.wf.Status.Phase)
		assert.Equal(t, 1, creates, "the errored task is not written again")
	})

	t.Run("Patch", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		wf := wfv1.MustUnmarshalWorkflow(taskSetTooLargeWf)
		runningID := wf.NodeID(wf.Name + "[0].running")
		newID := wf.NodeID(wf.Name + "[0].new")
		ts := &wfv1.WorkflowTaskSet{
			ObjectMeta: v1.ObjectMeta{Name: wf.Name, Namespace: wf.Namespace},
			Spec: wfv1.WorkflowTaskSetSpec{
				Tasks: map[string]wfv1.Template{runningID: *wf.GetTemplateByName("http")},
			},
		}
		cancel, controller := newController(ctx, wf, ts, defaultServiceAccount)
		defer cancel()
		controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("patch", "workflowtasksets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, tooLarge
		})
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		woc.operate(ctx)

		running := woc.wf.Status.Nodes[runningID]
		assert.Equal(t, wfv1.NodePending, running.Phase, "a task already in the taskset is left to the agent")
		added := woc.wf.Status.Nodes[newID]
		assert.Equal(t, wfv1.NodeError, added.Phase)
		assert.Contains(t, added.Message, "size limit")
	})

	// newPatchTooLarge returns an operation context over a workflow whose
	// taskset, as the informer has it, holds the running task only, with
	// patches rejected as too large and gets answered by get.
	newPatchTooLarge := func(ctx context.Context, t *testing.T, get k8stesting.ReactionFunc) (*wfOperationCtx, string) {
		t.Helper()
		wf := wfv1.MustUnmarshalWorkflow(taskSetTooLargeWf)
		runningID := wf.NodeID(wf.Name + "[0].running")
		ts := &wfv1.WorkflowTaskSet{
			ObjectMeta: v1.ObjectMeta{Name: wf.Name, Namespace: wf.Namespace},
			Spec: wfv1.WorkflowTaskSetSpec{
				Tasks: map[string]wfv1.Template{runningID: *wf.GetTemplateByName("http")},
			},
		}
		cancel, controller := newController(ctx, wf, ts, defaultServiceAccount)
		t.Cleanup(cancel)
		fake := controller.wfclientset.(*fakewfclientset.Clientset)
		fake.PrependReactor("patch", "workflowtasksets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, tooLarge
		})
		fake.PrependReactor("get", "workflowtasksets", get)
		return newWorkflowOperationCtx(ctx, wf, controller), wf.NodeID(wf.Name + "[0].new")
	}

	t.Run("TaskSetNewerThanInformer", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		woc, newID := newPatchTooLarge(ctx, t, func(k8stesting.Action) (bool, runtime.Object, error) {
			// an earlier write the informer has not seen yet holds both tasks
			wf := wfv1.MustUnmarshalWorkflow(taskSetTooLargeWf)
			return true, &wfv1.WorkflowTaskSet{
				ObjectMeta: v1.ObjectMeta{Name: wf.Name, Namespace: wf.Namespace},
				Spec: wfv1.WorkflowTaskSetSpec{Tasks: map[string]wfv1.Template{
					wf.NodeID(wf.Name + "[0].running"): *wf.GetTemplateByName("http"),
					wf.NodeID(wf.Name + "[0].new"):     *wf.GetTemplateByName("http"),
				}},
			}, nil
		})
		woc.operate(ctx)
		assert.Equal(t, wfv1.NodePending, woc.wf.Status.Nodes[newID].Phase, "a task the API server has is left to the agent")
	})

	t.Run("TaskSetUnreadable", func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		woc, newID := newPatchTooLarge(ctx, t, func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierr.NewInternalError(errors.New("unavailable"))
		})
		woc.operate(ctx)
		assert.Equal(t, wfv1.NodePending, woc.wf.Status.Nodes[newID].Phase, "nothing is errored until the taskset can be read")
	})
}

// A node that has already finished, such as one errored because its agent
// pod failed, keeps its phase and message when the task set still holds a
// stale result for it (#14200).
func TestReconcileTaskSetKeepsFinishedNode(t *testing.T) {
	const message = `agent pod failed with reason:"The node was low on resource: ephemeral-storage."`
	woc, _ := newReconcileTaskSetWoc(t, func(wf *wfv1.Workflow, ts *wfv1.WorkflowTaskSet) {
		node := wf.Status.Nodes[reconcileTaskSetNodeID]
		node.Phase = wfv1.NodeError
		node.Message = message
		wf.Status.Nodes[reconcileTaskSetNodeID] = node
		ts.Status.Nodes[reconcileTaskSetNodeID] = wfv1.NodeResult{Phase: wfv1.NodePending, Message: "Queuing"}
	})
	require.NoError(t, woc.mergeTaskSetResults(logging.TestContext(t.Context())))
	assert.Equal(t, wfv1.NodeError, woc.wf.Status.Nodes[reconcileTaskSetNodeID].Phase)
	assert.Equal(t, message, woc.wf.Status.Nodes[reconcileTaskSetNodeID].Message)
}

var taskSetChainWf = `
metadata:
  name: taskset-chain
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
`

// reportTaskSetResult acts as the agent for a task set holding one task: it
// reports that task's node as phase and returns the node's ID.
func reportTaskSetResult(ctx context.Context, t *testing.T, controller *WorkflowController, name string, phase wfv1.NodePhase) string {
	t.Helper()
	taskSets := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets("default")
	ts, err := taskSets.Get(ctx, name, v1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, ts.Spec.Tasks, 1)
	var nodeID string
	for id := range ts.Spec.Tasks {
		nodeID = id
	}
	ts.Status.Nodes = map[string]wfv1.NodeResult{nodeID: {Phase: phase}}
	_, err = taskSets.UpdateStatus(ctx, ts, v1.UpdateOptions{})
	require.NoError(t, err)
	return nodeID
}

// dispatchTaskSetChain runs the first operation of taskSetChainWf, which hands
// the driver to the agent, then has the agent report the driver as phase and
// waits for the informer to see it. It returns a fresh operation context and
// the driver's node ID.
func dispatchTaskSetChain(ctx context.Context, t *testing.T, mutate func(wf *wfv1.Workflow), phase wfv1.NodePhase) (*wfOperationCtx, string) {
	t.Helper()
	wf := wfv1.MustUnmarshalWorkflow(taskSetChainWf)
	cancel, controller := newController(ctx, wf, defaultServiceAccount)
	t.Cleanup(cancel)
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	require.Nil(t, woc.wf.Status.Nodes.FindByDisplayName("component"))

	driverID := reportTaskSetResult(ctx, t, controller, wf.Name, phase)
	require.Eventually(t, func() bool {
		got, err := woc.getWorkflowTaskSet()
		return err == nil && got != nil && got.Status.Nodes[driverID].Phase == phase
	}, 5*time.Second, 10*time.Millisecond)

	next := woc.wf.DeepCopy()
	if mutate != nil {
		mutate(next)
	}
	return newWorkflowOperationCtx(ctx, next, controller), driverID
}

// The operation that merges an HTTP or plugin node's result starts the nodes
// that depend on it, as for pod nodes, rather than leaving them to the next
// reconcile.
func TestTaskSetResultStartsDependantsInSameOperation(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	woc, driverID := dispatchTaskSetChain(ctx, t, nil, wfv1.NodeSucceeded)
	woc.operate(ctx)
	assert.Equal(t, wfv1.NodeSucceeded, woc.wf.Status.Nodes[driverID].Phase)
	component := woc.wf.Status.Nodes.FindByDisplayName("component")
	require.NotNil(t, component, "the dependant starts in the operation that merges the result")
	assert.Equal(t, wfv1.NodeRunning, component.Phase)
}

// A result that has arrived when the workflow is shut down is merged, as a pod
// node's task result is, rather than the node being failed as stopped, and the
// workflow still stops.
func TestTaskSetResultMergedOnShutdown(t *testing.T) {
	for _, strategy := range []wfv1.ShutdownStrategy{wfv1.ShutdownStrategyStop, wfv1.ShutdownStrategyTerminate} {
		t.Run(string(strategy), func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			woc, driverID := dispatchTaskSetChain(ctx, t, func(wf *wfv1.Workflow) {
				wf.Spec.Shutdown = strategy
			}, wfv1.NodeSucceeded)
			woc.operate(ctx)
			assert.Equal(t, wfv1.NodeSucceeded, woc.wf.Status.Nodes[driverID].Phase, "the arrived result is merged")
			assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
			assert.Equal(t, "Stopped with strategy '"+string(strategy)+"'", woc.wf.Status.Message)
		})
	}
}

// A result that has arrived when the workflow has passed its deadline is
// merged, as a pod node's task result is, rather than the node being failed for
// the deadline, and the workflow still fails.
func TestTaskSetResultMergedAfterDeadline(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	woc, driverID := dispatchTaskSetChain(ctx, t, func(wf *wfv1.Workflow) {
		wf.Spec.ActiveDeadlineSeconds = new(int64(1))
		wf.Status.StartedAt = v1.NewTime(time.Now().Add(-time.Hour))
	}, wfv1.NodeSucceeded)
	woc.operate(ctx)
	assert.Equal(t, wfv1.NodeSucceeded, woc.wf.Status.Nodes[driverID].Phase, "the arrived result is merged")
	require.NotNil(t, woc.wf.Status.Nodes.FindByDisplayName("component"), "the dependant starts in the merging operation")

	// The next operation, which the dependant's suspend node requeues at the
	// deadline, fails it and the workflow.
	woc = newWorkflowOperationCtx(ctx, woc.wf.DeepCopy(), woc.controller)
	woc.operate(ctx)
	component := woc.wf.Status.Nodes.FindByDisplayName("component")
	require.NotNil(t, component)
	assert.Equal(t, wfv1.NodeFailed, component.Phase)
	assert.Equal(t, "Step exceeded its deadline", component.Message)
	assert.Equal(t, wfv1.NodeSucceeded, woc.wf.Status.Nodes[driverID].Phase)
	assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
}

// A task set result that matches no node makes the merge fail. The error is
// logged, and the HTTP and plugin nodes started in the same operation are still
// handed to the agent.
func TestTaskSetMergeErrorDoesNotBlockDispatch(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(taskSetChainWf)
	cancel, controller := newController(ctx, wf, defaultServiceAccount)
	t.Cleanup(cancel)
	taskSets := controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(wf.Namespace)
	_, err := taskSets.Create(ctx, &wfv1.WorkflowTaskSet{
		ObjectMeta: v1.ObjectMeta{Name: wf.Name, Namespace: wf.Namespace},
		Status:     wfv1.WorkflowTaskSetStatus{Nodes: map[string]wfv1.NodeResult{"no-such-node": {Phase: wfv1.NodeSucceeded}}},
	}, v1.CreateOptions{})
	require.NoError(t, err)
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	require.Eventually(t, func() bool {
		ts, getErr := woc.getWorkflowTaskSet()
		return getErr == nil && ts != nil
	}, 5*time.Second, 10*time.Millisecond)
	require.Error(t, woc.mergeTaskSetResults(ctx), "the result for no node makes the merge fail")

	woc.operate(ctx)
	driver := woc.wf.Status.Nodes.FindByDisplayName("driver")
	require.NotNil(t, driver)
	ts, err := taskSets.Get(ctx, wf.Name, v1.GetOptions{})
	require.NoError(t, err)
	assert.Contains(t, ts.Spec.Tasks, driver.ID, "the driver is dispatched despite the merge error")
}
