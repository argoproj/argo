package controller

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// Each test in this file pins a behaviour of main (base 4389bbf96) that the
// Engine refactor changed. They are written to pass at base and fail at HEAD.

// operateUntilFulfilled drives the workflow through operate cycles, marking
// every pod with the given phase between cycles, until it is fulfilled or the
// cycle budget is spent.
func operateUntilFulfilled(t *testing.T, woc *wfOperationCtx, podPhase apiv1.PodPhase, cycles int) *wfOperationCtx {
	t.Helper()
	ctx := logging.TestContext(t.Context())
	for range cycles {
		woc.operate(ctx)
		if woc.wf.Status.Fulfilled() {
			return woc
		}
		makePodsPhase(ctx, woc, podPhase)
		woc = newWorkflowOperationCtx(ctx, woc.wf, woc.controller)
	}
	return woc
}

func nodeExists(woc *wfOperationCtx, name string) bool {
	_, err := woc.wf.GetNodeByName(name)
	return err == nil
}

// 1. Dependants must not be dispatched before a completed task's exit hook
// finishes (#12192), and a task that already succeeded must never get a second
// retry attempt.
func TestRegression_DependantWaitsForExitHookOfRetriedTask(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/engine_regression/dependant-waits-for-hook.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx) // creates z(0)
	makePodsPhase(ctx, woc, apiv1.PodSucceeded)
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx) // z(0) succeeded -> z succeeded -> z.onExit starts

	hook, err := woc.wf.GetNodeByName("reg-hook.z.onExit")
	require.NoError(t, err, "z.onExit must have been created")
	require.False(t, hook.Fulfilled(), "z.onExit must still be pending in this cycle")
	assert.False(t, nodeExists(woc, "reg-hook.b"), "b must not be dispatched while z.onExit is pending")
	assert.False(t, nodeExists(woc, "reg-hook.z(1)"), "z already succeeded; no second attempt may be created")
}

// 1b. The same hazard with no hook at all: a dependant that sorts before its
// retried dependency must not be dispatched in the pass that finalizes the
// retry node, or the retry node sees an unfulfilled descendant and starts a
// second attempt for a task that already succeeded.
func TestRegression_NoSecondAttemptAfterSuccessWithDependant(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/engine_regression/no-second-attempt.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx) // creates z(0)
	makePodsPhase(ctx, woc, apiv1.PodSucceeded)
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx) // z(0) succeeded -> z succeeded -> b dispatched

	z, err := woc.wf.GetNodeByName("reg-retry.z")
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeSucceeded, z.Phase)
	assert.True(t, nodeExists(woc, "reg-retry.b"), "b runs once z has succeeded")
	assert.False(t, nodeExists(woc, "reg-retry.z(1)"), "z already succeeded; no second attempt may be created")
}

// 2. A Steps template whose earlier group failed must end Failed even when a
// step in a later group carries continueOn.
func TestRegression_StepsFailedGroupIsNotExcusedByLaterContinueOn(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/engine_regression/steps-failed-group-then-continue-on.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := operateUntilFulfilled(t, newWorkflowOperationCtx(ctx, wf, controller), apiv1.PodFailed, 6)
	assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
	sg0, err := woc.wf.GetNodeByName("reg-steps-cont[0]")
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeFailed, sg0.Phase)
}

// 3. With failFast: false, one task's hard error must not end the DAG while a
// sibling branch is still running.
func TestRegression_TaskErrorDoesNotAbortDAGWithFailFastFalse(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/engine_regression/task-error-keeps-siblings-running.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)                            // A pod
	makePodsPhase(ctx, woc, apiv1.PodSucceeded) // A succeeds but reports no artifact
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx) // B cannot resolve its artifact; C must still be dispatched

	c, err := woc.wf.GetNodeByName("reg-ff.C")
	require.NoError(t, err, "C must be dispatched")
	assert.False(t, c.Fulfilled(), "C should still be running")
	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase, "DAG must keep running while C is in flight")
	dag, err := woc.wf.GetNodeByName("reg-ff")
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeRunning, dag.Phase)
}

// 4. An exit hook on an expanded task runs once per item, on the item node.
func TestRegression_ExitHookRunsPerExpandedItem(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/engine_regression/exit-hook-per-item.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := operateUntilFulfilled(t, newWorkflowOperationCtx(ctx, wf, controller), apiv1.PodSucceeded, 10)
	assert.Equal(t, wfv1.WorkflowSucceeded, woc.wf.Status.Phase)
	assert.True(t, nodeExists(woc, "reg-items.A(0:alpha).onExit"), "exit hook for item alpha")
	assert.True(t, nodeExists(woc, "reg-items.A(1:beta).onExit"), "exit hook for item beta")
	assert.False(t, nodeExists(woc, "reg-items.A.onExit"), "no group-level exit hook")
}

// 5. An inline template on an expanded step must still be executed.
func TestRegression_InlineTemplateOnExpandedStep(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/engine_regression/inline-with-items.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	pods, err := listPods(ctx, woc)
	require.NoError(t, err)
	assert.Len(t, pods.Items, 2, "one pod per item")
	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)
}

// 6. spec.volumes may reference a step's output parameter (docs/variables.md).
func TestRegression_VolumesSubstitutedFromStepOutput(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/engine_regression/volume-from-step-output.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx) // gen pod
	makePodsPhase(ctx, woc, apiv1.PodSucceeded, withOutputs(ctx, wfv1.Outputs{
		Parameters: []wfv1.Parameter{{Name: "pvc", Value: wfv1.AnyStringPtr("my-claim")}},
	}))
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx) // use pod

	pods, err := listPods(ctx, woc)
	require.NoError(t, err)
	var found bool
	for _, pod := range pods.Items {
		for _, v := range pod.Spec.Volumes {
			if v.Name == "work" && v.PersistentVolumeClaim != nil {
				found = true
				assert.Equal(t, "my-claim", v.PersistentVolumeClaim.ClaimName)
			}
		}
	}
	assert.True(t, found, "the consuming pod must mount the substituted claim")
}

// 7. {{steps.name}} inside an expanded step is the expanded step name, without
// the engine's internal group prefix.
func TestRegression_StepsNameForExpandedStep(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/engine_regression/steps-name-expanded.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	pods, err := listPods(ctx, woc)
	require.NoError(t, err)
	require.Len(t, pods.Items, 1)
	var args []string
	for _, c := range pods.Items[0].Spec.Containers {
		if c.Name == "main" {
			args = c.Args
		}
	}
	assert.Equal(t, []string{"A(0:alpha)"}, args)
}

// 9. A task whose only dependency is omitted in the same pass must still be
// linked under that dependency's (Omitted) node, not left with no parent.
func TestRegression_DependantOfOmittedTaskIsLinked(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/engine_regression/orphaned-dependant.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx) // A pod
	makePodsPhase(ctx, woc, apiv1.PodFailed)
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx) // A failed -> B omitted -> C skipped

	b, err := woc.wf.GetNodeByName("reg-orphan.B")
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeOmitted, b.Phase)
	c, err := woc.wf.GetNodeByName("reg-orphan.C")
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeSkipped, c.Phase)
	assert.Contains(t, b.Children, c.ID, "C must hang off its dependency B")
}

// 10. A StepGroup stays Running until every step in it has finished, even
// after one step has failed; it is only then marked Failed.
func TestRegression_StepGroupWaitsForRunningSiblings(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/engine_regression/step-group-waits-for-siblings.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx) // A and B pods
	setPodPhases(ctx, woc, func(node *wfv1.NodeStatus) apiv1.PodPhase {
		if node.Name == "reg-sg[0].A" {
			return apiv1.PodFailed
		}
		return apiv1.PodRunning // B keeps running
	})
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)

	sg0, err := woc.wf.GetNodeByName("reg-sg[0]")
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeRunning, sg0.Phase, "group must wait for B before it is Failed")
	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)
	b, err := woc.wf.GetNodeByName("reg-sg[0].B")
	require.NoError(t, err)
	if sg1, getErr := woc.wf.GetNodeByName("reg-sg[1]"); getErr == nil {
		assert.NotContains(t, b.Children, sg1.ID, "the next group must not be linked under a still-running step")
	}

	setPodPhases(ctx, woc, func(node *wfv1.NodeStatus) apiv1.PodPhase {
		if node.Name == "reg-sg[0].B" {
			return apiv1.PodSucceeded // B finishes
		}
		return ""
	})
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)
	sg0, err = woc.wf.GetNodeByName("reg-sg[0]")
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeFailed, sg0.Phase)
	assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
}

// 11. A throttle (parallelism reached) while starting an exit hook is not an
// error of the task or the boundary; the hook is simply tried again later.
func TestRegression_ThrottledExitHookIsNotAnError(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/engine_regression/hook-throttled.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx) // a-long and c-x take both slots; b-nested completes at once and its hook is throttled

	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)
	nested, err := woc.wf.GetNodeByName("reg-throttle.b-nested")
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeSucceeded, nested.Phase)
	root, err := woc.wf.GetNodeByName("reg-throttle")
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeRunning, root.Phase, "a throttled hook must not error the boundary")

	woc = operateUntilFulfilled(t, woc, apiv1.PodSucceeded, 8)
	assert.Equal(t, wfv1.WorkflowSucceeded, woc.wf.Status.Phase)
	hook, err := woc.wf.GetNodeByName("reg-throttle.b-nested.onExit")
	require.NoError(t, err, "the hook runs once a slot is free")
	assert.Equal(t, wfv1.NodeSucceeded, hook.Phase)
}

// 12. Item expansion must see workflow-level globals (#14718): an expression
// tag that mixes {{item}} with a workflow parameter is resolved at expansion.
func TestRegression_ExpansionSeesWorkflowParameters(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/engine_regression/expansion-globals.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	item, err := woc.wf.GetNodeByName("reg-glob.a(0:alpha)")
	require.NoError(t, err)
	require.NotNil(t, item.Inputs)
	require.Len(t, item.Inputs.Parameters, 1)
	assert.Equal(t, "alpha-x", item.Inputs.Parameters[0].Value.String())
}

// 13a. A {{item.<key>}} reference against an item that turns out to be a
// plain string is an expansion error (#7950), not a literal that reaches the
// pod. Only withParam can carry this past validation, which cannot see the
// items' shape.
func TestRegression_UnresolvedItemKeyIsAnError(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/engine_regression/item-key-on-string.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	items := `["alpha","beta"]`
	makePodsPhase(ctx, woc, apiv1.PodSucceeded, withOutputs(ctx, wfv1.Outputs{Result: &items}))
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)

	a, err := woc.wf.GetNodeByName("reg-itemkey.a")
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeError, a.Phase)
	assert.Contains(t, a.Message, "item.name")
	pods, err := listPods(ctx, woc)
	require.NoError(t, err)
	assert.Len(t, pods.Items, 1, "no pod is created for an unresolvable item reference")
}

// 13b. A reference to a dependency output that is not (yet) in scope requeues
// the workflow (#15513) instead of running the task with the literal tag. A
// container's result passes validation but is only present once captured.
func TestRegression_MissingDependencyOutputRequeues(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/engine_regression/missing-output-requeues.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc = operateUntilFulfilled(t, woc, apiv1.PodSucceeded, 4)

	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)
	assert.False(t, nodeExists(woc, "reg-requeue.b"), "b must not run with an unresolved dependency reference")
}

// 14. A lifecycle hook is not an item: it must not make the group
// AnySucceeded when every item failed. An expanded task's lifecycle hook runs
// once per item, on the item node, so the group has no hook child;
// main ran a DAG task's on the TaskGroup and counted it as an item, a bug
// fixed here, not a regression.
func TestRegression_HookChildIsNotAnItem(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/engine_regression/hook-not-an-item.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc = operateUntilFulfilled(t, woc, apiv1.PodFailed, 6)

	for _, item := range []string{"reg-hookitem.a(0:alpha)", "reg-hookitem.a(1:beta)"} {
		hook, err := woc.wf.GetNodeByName(item + ".hooks.running")
		require.NoError(t, err, "the running hook fires on each item")
		assert.Equal(t, wfv1.NodeSucceeded, hook.Phase)
	}
	assert.False(t, nodeExists(woc, "reg-hookitem.a.hooks.running"), "the group has no hook of its own")
	b, err := woc.wf.GetNodeByName("reg-hookitem.b")
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeOmitted, b.Phase, "no item succeeded")
	c, err := woc.wf.GetNodeByName("reg-hookitem.c")
	require.NoError(t, err)
	assert.NotEqual(t, wfv1.NodeOmitted, c.Phase, "every item failed")
}

// 15. A partially failed group is a real outcome: "a.Failed && a.AnySucceeded"
// waits for the group and then runs, rather than being omitted up front.
func TestRegression_PartiallyFailedGroupCanSatisfyDepends(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/engine_regression/partial-group.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	if b, err := woc.wf.GetNodeByName("reg-partial.b"); err == nil {
		assert.NotEqual(t, wfv1.NodeOmitted, b.Phase, "b waits while a runs")
	}

	setPodPhases(ctx, woc, func(node *wfv1.NodeStatus) apiv1.PodPhase {
		if node.Name == "reg-partial.a(0:alpha)" {
			return apiv1.PodFailed
		}
		return apiv1.PodSucceeded
	})
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)

	a, err := woc.wf.GetNodeByName("reg-partial.a")
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeFailed, a.Phase)
	b, err := woc.wf.GetNodeByName("reg-partial.b")
	require.NoError(t, err, "b runs once a is partially failed")
	assert.NotEqual(t, wfv1.NodeOmitted, b.Phase)
}

// 17. The failure message on a boundary is deterministic: for Steps it names
// the failing child of the group that stopped execution, and a DAG never
// names a retry attempt.
func TestRegression_BoundaryFailureMessageIsDeterministic(t *testing.T) {
	runToFailure := func(manifest string) *wfOperationCtx {
		ctx := logging.TestContext(t.Context())
		wf := wfv1.MustUnmarshalWorkflow(manifest)
		cancel, controller := newController(ctx, wf)
		defer cancel()
		woc := operateUntilFulfilled(t, newWorkflowOperationCtx(ctx, wf, controller), apiv1.PodFailed, 8)
		require.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
		return woc
	}
	messageRE := regexp.MustCompile(`^child '(.+)' failed$`)

	for range 6 {
		woc := runToFailure("@testdata/engine_regression/steps-message.yaml")
		assert.Equal(t, fmt.Sprintf("child '%s' failed", woc.wf.NodeID("reg-msg[1].b")), woc.wf.Status.Message,
			"the group that stopped the Steps template names its failing child")
	}

	var seen []string
	for range 6 {
		woc := runToFailure("@testdata/engine_regression/dag-message.yaml")
		msg := woc.wf.Status.Message
		seen = append(seen, msg)
		if m := messageRE.FindStringSubmatch(msg); m != nil {
			named, err := woc.wf.Status.Nodes.Get(m[1])
			require.NoError(t, err)
			assert.False(t, named.NodeFlag != nil && named.NodeFlag.Retried, "a retry attempt is never named: %s", msg)
		}
	}
	for _, msg := range seen[1:] {
		assert.Equal(t, seen[0], msg, "the DAG failure message does not vary between runs")
	}
}

// A depends expression is only evaluated once every task it references has
// finished, as on main: "a || b" does not run while b is still running although
// a has succeeded, and "a.Failed && b" is not omitted early either.
func TestRegression_DependsWaitsForEveryReferencedTask(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow("@testdata/engine_regression/depends-waits-for-all.yaml")
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf)
	defer cancel()

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	setPodPhases(ctx, woc, func(node *wfv1.NodeStatus) apiv1.PodPhase {
		if node.Name == "reg-waitall.a" {
			return apiv1.PodSucceeded
		}
		return apiv1.PodRunning
	})
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)

	assert.False(t, nodeExists(woc, "reg-waitall.either"), "either waits for b")
	assert.False(t, nodeExists(woc, "reg-waitall.never"), "never is not omitted before b finishes")

	setPodPhases(ctx, woc, func(node *wfv1.NodeStatus) apiv1.PodPhase {
		if node.Name == "reg-waitall.b" {
			return apiv1.PodSucceeded
		}
		return ""
	})
	woc = newWorkflowOperationCtx(ctx, woc.wf, controller)
	woc.operate(ctx)

	assert.True(t, nodeExists(woc, "reg-waitall.either"), "either runs once a and b have finished")
	never, err := woc.wf.GetNodeByName("reg-waitall.never")
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeOmitted, never.Phase)
}
