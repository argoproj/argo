package util

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/argoproj/argo-workflows/v4/util/logging"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-workflows/v4/server/auth"
	"github.com/argoproj/argo-workflows/v4/server/auth/types"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	argofake "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/creator"
	hydratorfake "github.com/argoproj/argo-workflows/v4/workflow/hydrator/fake"
)

// TestSubmitDryRun
func TestSubmitDryRun(t *testing.T) {
	workflowName := "test-dry-run"
	workflowYaml := `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
    name: ` + workflowName + `
spec:
    entrypoint: whalesay
    templates:
    - name: whalesay
      container:
        image: docker/whalesay:latest
        command: [cowsay]
        args: ["hello world"]
`
	wf := wfv1.MustUnmarshalWorkflow(workflowYaml)
	newWf := wf.DeepCopy()
	wfClientSet := argofake.NewClientset()
	ctx := logging.TestContext(t.Context())
	newWf, err := SubmitWorkflow(ctx, nil, wfClientSet, "test-namespace", newWf, nil, &wfv1.SubmitOpts{DryRun: true})
	require.NoError(t, err)
	assert.Equal(t, wf.Spec, newWf.Spec)
	assert.Equal(t, wf.Status, newWf.Status)
}

// TestResubmitWorkflowWithOnExit ensures we do not carry over the onExit node even if successful
func TestResubmitWorkflowWithOnExit(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wfName := "test-wf"
	onExitName := wfName + ".onExit"
	wf := wfv1.Workflow{
		ObjectMeta: metav1.ObjectMeta{
			Name: wfName,
		},
		Status: wfv1.WorkflowStatus{
			Phase: wfv1.WorkflowFailed,
			Nodes: map[string]wfv1.NodeStatus{},
		},
	}
	wf.Status.Nodes.Set(ctx, wfName, wfv1.NodeStatus{
		ID:    wfName,
		Name:  wfName,
		Type:  wfv1.NodeTypeSteps,
		Phase: wfv1.NodeFailed,
	})
	onExitID := wf.NodeID(onExitName)
	onExitNode := wfv1.NodeStatus{
		ID:    onExitID,
		Name:  onExitName,
		Phase: wfv1.NodeSucceeded,
	}
	wf.Status.Nodes.Set(ctx, onExitID, onExitNode)
	newWF, err := FormulateResubmitWorkflow(ctx, &wf, true, nil)
	require.NoError(t, err)
	newWFOnExitName := newWF.Name + ".onExit"
	newWFOneExitID := newWF.NodeID(newWFOnExitName)
	_, ok := newWF.Status.Nodes[newWFOneExitID]
	assert.False(t, ok)
}

// memoizedResubmitFixture is a failed DAG fan-out: gen succeeded, fan(0:a) and fan(2:c) succeeded,
// fan(1:b) is a retry node that exhausted two attempts, and the dependant "after" was omitted.
// The nested "inner" DAG under fan(0:a) has its leaf pod pointing at "after", the shape that used
// to leave a memoized resubmit Running forever.
const memoizedResubmitFixture = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: wf
spec:
  entrypoint: main
  arguments:
    parameters:
    - name: items
      value: "[a, b, c]"
  templates:
  - name: main
    dag:
      tasks:
      - name: gen
        template: run
      - name: fan
        template: inner
        dependencies: [gen]
        withParam: "{{workflow.parameters.items}}"
      - name: after
        template: run
        dependencies: [fan]
  - name: inner
    dag:
      tasks:
      - name: step
        template: run
  - name: run
    retryStrategy: {limit: 1}
    container:
      image: busybox
status:
  phase: Failed
  nodes:
    wf:
      id: wf
      name: wf
      type: DAG
      phase: Failed
      children: [wf-gen]
    wf-gen:
      id: wf-gen
      name: wf.gen
      type: Pod
      boundaryID: wf
      phase: Succeeded
      outputs:
        result: "[1]"
      children: [wf-fan]
    wf-fan:
      id: wf-fan
      name: wf.fan
      type: TaskGroup
      boundaryID: wf
      phase: Failed
      children: [wf-fan-a, wf-fan-b, wf-fan-c]
    wf-fan-a:
      id: wf-fan-a
      name: wf.fan(0:a)
      type: DAG
      boundaryID: wf
      phase: Succeeded
      children: [wf-fan-a-step]
      outboundNodes: [wf-fan-a-step]
    wf-fan-a-step:
      id: wf-fan-a-step
      name: wf.fan(0:a).step
      type: Pod
      boundaryID: wf-fan-a
      phase: Succeeded
      children: [wf-after]
    wf-fan-b:
      id: wf-fan-b
      name: wf.fan(1:b)
      type: Retry
      boundaryID: wf
      phase: Failed
      message: No more retries left
      children: [wf-fan-b-0, wf-fan-b-1]
    wf-fan-b-0:
      id: wf-fan-b-0
      name: wf.fan(1:b)(0)
      type: Pod
      boundaryID: wf
      phase: Failed
      nodeFlag: {retried: true}
    wf-fan-b-1:
      id: wf-fan-b-1
      name: wf.fan(1:b)(1)
      type: Pod
      boundaryID: wf
      phase: Failed
      nodeFlag: {retried: true}
      children: [wf-after]
    wf-fan-c:
      id: wf-fan-c
      name: wf.fan(2:c)
      type: DAG
      boundaryID: wf
      phase: Succeeded
      children: [wf-fan-c-step]
      outboundNodes: [wf-fan-c-step]
    wf-fan-c-step:
      id: wf-fan-c-step
      name: wf.fan(2:c).step
      type: Pod
      boundaryID: wf-fan-c
      phase: Succeeded
      children: [wf-after]
    wf-after:
      id: wf-after
      name: wf.after
      type: Skipped
      boundaryID: wf
      phase: Omitted
      message: "omitted: depends condition not met"
`

func TestFormulateResubmitWorkflowMemoized(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(memoizedResubmitFixture)
	newWf, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
	require.NoError(t, err)

	get := func(suffix string) *wfv1.NodeStatus {
		node, err := newWf.Status.Nodes.Get(newWf.NodeID(newWf.Name + suffix))
		require.NoError(t, err, "expected node %s%s to exist", newWf.Name, suffix)
		return node
	}
	has := func(suffix string) bool {
		return newWf.Status.Nodes.Has(newWf.NodeID(newWf.Name + suffix))
	}

	t.Run("succeeded pods are memoized placeholders that keep their outputs", func(t *testing.T) {
		gen := get(".gen")
		assert.Equal(t, wfv1.NodeTypeSkipped, gen.Type)
		assert.Equal(t, wfv1.NodeSkipped, gen.Phase)
		assert.Equal(t, "original pod: wf-gen", gen.Message)
		assert.Equal(t, "[1]", *gen.Outputs.Result)
		assert.Equal(t, wfv1.NodeTypeSkipped, get(".fan(0:a).step").Type)
		assert.Equal(t, wfv1.NodeTypeSkipped, get(".fan(2:c).step").Type)
	})

	t.Run("succeeded templates are kept as succeeded so they are not re-run", func(t *testing.T) {
		assert.Equal(t, wfv1.NodeSucceeded, get(".fan(0:a)").Phase)
		assert.Equal(t, wfv1.NodeSucceeded, get(".fan(2:c)").Phase)
	})

	t.Run("the failed path is reset the way a retry resets it", func(t *testing.T) {
		assert.Equal(t, wfv1.NodeRunning, get("").Phase)
		assert.Equal(t, wfv1.NodeRunning, get(".fan").Phase)
		retry := get(".fan(1:b)")
		assert.Equal(t, wfv1.NodeRunning, retry.Phase)
		assert.Empty(t, retry.Message)
		assert.Empty(t, retry.Children, "old attempts must go so the retry budget starts afresh")
		assert.False(t, has(".fan(1:b)(0)"))
		assert.False(t, has(".fan(1:b)(1)"))
	})

	t.Run("omitted dependants are deleted so they are re-evaluated", func(t *testing.T) {
		assert.False(t, has(".after"))
	})

	t.Run("nothing references a deleted node", func(t *testing.T) {
		for _, node := range newWf.Status.Nodes {
			for _, child := range node.Children {
				assert.True(t, newWf.Status.Nodes.Has(child), "node %s still references deleted child %s", node.Name, child)
			}
			for _, outbound := range node.OutboundNodes {
				assert.True(t, newWf.Status.Nodes.Has(outbound), "node %s still references deleted outbound node %s", node.Name, outbound)
			}
		}
		assert.Empty(t, get(".fan(0:a).step").Children)
		assert.Equal(t, []string{get(".fan(0:a).step").ID}, get(".fan(0:a)").OutboundNodes, "references to kept nodes are preserved")
	})

	t.Run("everything is renamed under the new workflow", func(t *testing.T) {
		for id, node := range newWf.Status.Nodes {
			assert.True(t, strings.HasPrefix(node.Name, newWf.Name), "node %s not renamed", node.Name)
			assert.Equal(t, newWf.NodeID(node.Name), id)
			assert.Equal(t, id, node.ID)
			if node.BoundaryID != "" {
				assert.True(t, newWf.Status.Nodes.Has(node.BoundaryID), "node %s has unknown boundary %s", node.Name, node.BoundaryID)
			}
		}
	})
}

func TestFormulateResubmitWorkflowMemoizedParameterOverride(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(memoizedResubmitFixture)
	newWf, err := FormulateResubmitWorkflow(ctx, wf, true, []string{"items=[x]"})
	require.NoError(t, err)

	// Overriding parameters can change the fan-out, so a reset TaskGroup loses its expanded
	// children for the controller to re-expand them, as retry does.
	fan, err := newWf.Status.Nodes.Get(newWf.NodeID(newWf.Name + ".fan"))
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeRunning, fan.Phase)
	assert.Empty(t, fan.Children)
	for _, suffix := range []string{".fan(0:a)", ".fan(0:a).step", ".fan(1:b)", ".fan(2:c)", ".fan(2:c).step"} {
		assert.False(t, newWf.Status.Nodes.Has(newWf.NodeID(newWf.Name+suffix)), "%s should have been deleted", suffix)
	}
	assert.Equal(t, "[x]", newWf.Spec.Arguments.Parameters[0].Value.String())
}

func TestFormulateResubmitWorkflowMemoizedUnfinishedPod(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: wf
spec:
  entrypoint: main
  templates:
  - name: main
    steps:
    - - name: a
        template: set
      - name: b
        template: run
  - name: set
    containerSet:
      containers:
      - name: one
        image: busybox
      - name: two
        image: busybox
        dependencies: [one]
  - name: run
    container:
      image: busybox
status:
  phase: Failed
  nodes:
    wf:
      id: wf
      name: wf
      type: Steps
      phase: Failed
      children: [wf-sg]
    wf-sg:
      id: wf-sg
      name: wf[0]
      type: StepGroup
      boundaryID: wf
      phase: Failed
      children: [wf-a, wf-b]
    wf-a:
      id: wf-a
      name: wf[0].a
      type: Pod
      boundaryID: wf
      phase: Running
      children: [wf-a-one]
    wf-a-one:
      id: wf-a-one
      name: wf[0].a.one
      type: Container
      boundaryID: wf-a
      phase: Succeeded
      children: [wf-a-two]
    wf-a-two:
      id: wf-a-two
      name: wf[0].a.two
      type: Container
      boundaryID: wf-a
      phase: Running
    wf-b:
      id: wf-b
      name: wf[0].b
      type: Pod
      boundaryID: wf
      phase: Failed
`)
	newWf, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
	require.NoError(t, err)
	// A pod that never finished cannot be memoized, its pod belongs to the old workflow, and
	// neither can anything under it, even a container that had already succeeded.
	for _, suffix := range []string{"[0].a", "[0].a.one", "[0].a.two", "[0].b"} {
		assert.False(t, newWf.Status.Nodes.Has(newWf.NodeID(newWf.Name+suffix)), "%s should have been dropped", suffix)
	}
	sg, err := newWf.Status.Nodes.Get(newWf.NodeID(newWf.Name + "[0]"))
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeRunning, sg.Phase)
	assert.Empty(t, sg.Children)
}

// A failure that no execution node owns: the fan-out's withParam could not be expanded, which the
// controller records as a Skipped node in Error. Memoized resubmit must still reset the path to it.
const nonPodFailureFixture = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: wf
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: gen
        template: run
      - name: fan
        template: run
        dependencies: [gen]
        withParam: "{{tasks.gen.outputs.result}}"
  - name: run
    container:
      image: busybox
status:
  phase: Error
  nodes:
    wf:
      id: wf
      name: wf
      type: DAG
      phase: Error
      children: [wf-gen]
    wf-gen:
      id: wf-gen
      name: wf.gen
      type: Pod
      boundaryID: wf
      phase: Succeeded
      outputs:
        result: not json
      children: [wf-fan]
    wf-fan:
      id: wf-fan
      name: wf.fan
      type: Skipped
      boundaryID: wf
      phase: Error
      message: "withParam value could not be parsed as a JSON list"
`

func TestFormulateResubmitWorkflowMemoizedNonPodFailure(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(nonPodFailureFixture)
	newWf, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
	require.NoError(t, err)
	root, err := newWf.Status.Nodes.Get(newWf.Name)
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeRunning, root.Phase, "the root must be revisited, not carried over as Error")
	assert.False(t, newWf.Status.Nodes.Has(newWf.NodeID(newWf.Name+".fan")), "the failed node must be re-created")
	gen, err := newWf.Status.Nodes.Get(newWf.NodeID(newWf.Name + ".gen"))
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeTypeSkipped, gen.Type, "the succeeded pod is still memoized")
}

func TestFormulateRetryWorkflowNonPodFailure(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(nonPodFailureFixture)
	newWf, _, err := FormulateRetryWorkflow(ctx, wf, false, "", nil)
	require.NoError(t, err)
	root, err := newWf.Status.Nodes.Get("wf")
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeRunning, root.Phase)
	assert.False(t, newWf.Status.Nodes.Has("wf-fan"))
	assert.True(t, newWf.Status.Nodes.Has("wf-gen"))
}

// A bug present before the DAG/Steps engine refactor too: a
// DAG task that could not be set up (here, a `when` that cannot be
// evaluated) is recorded as a Skipped Error leaf, and its dependant, never
// dispatched, hangs underneath it as Omitted. planReset's old leaf rule
// ("execution node, or no children at all") missed it: the node has a
// child, so it was never treated as the node that actually failed, and
// `argo retry` reset nothing.
const dagLeafWithOmittedChildFixture = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: wf
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: gen
        template: run
        when: "{{workflow.parameters.x}} == ok"
      - name: after
        template: run
        dependencies: [gen]
  - name: run
    container:
      image: busybox
status:
  phase: Failed
  nodes:
    wf:
      id: wf
      name: wf
      type: DAG
      phase: Failed
      children: [wf-gen]
    wf-gen:
      id: wf-gen
      name: wf.gen
      type: Skipped
      boundaryID: wf
      phase: Error
      message: "when expression could not be evaluated"
      children: [wf-after]
    wf-after:
      id: wf-after
      name: wf.after
      type: Skipped
      boundaryID: wf
      phase: Omitted
      message: "omitted: depends condition not met"
`

func TestFormulateRetryWorkflowDAGLeafWithOmittedChild(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(dagLeafWithOmittedChildFixture)
	newWf, _, err := FormulateRetryWorkflow(ctx, wf, false, "", nil)
	require.NoError(t, err)
	root, err := newWf.Status.Nodes.Get("wf")
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeRunning, root.Phase, "the failed node's only child is Omitted (it never ran), so it must be reset")
	assert.False(t, newWf.Status.Nodes.Has("wf-gen"), "the failed node must be re-created")
	assert.False(t, newWf.Status.Nodes.Has("wf-after"), "the omitted dependant must be re-created")
}

// A's exit hook errored while fan ran, so fan created no more items and
// completed from the one that ran, with the message that says so; pre had
// completed. Retry must reset fan, keeping its item, so the retried DAG
// creates its remaining items, and must leave pre alone. The message alone
// decides it, not the times: fan's finishedAt (from the controller's clock)
// is earlier than the hook's (from the kubelet's), and pre's later.
const hookErrorStoppedFanOutFixture = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: wf
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - {name: pre, template: run, withItems: ["0"]}
      - {name: A, template: run, hooks: {exit: {template: run}}}
      - {name: fan, template: run, withItems: ["0", "1"]}
  - name: run
    container: {image: alpine, command: [echo]}
status:
  phase: Error
  nodes:
    wf:
      id: wf
      name: wf
      type: DAG
      phase: Error
      children: [wf-pre, wf-A, wf-fan]
    wf-pre:
      id: wf-pre
      name: wf.pre
      type: TaskGroup
      boundaryID: wf
      phase: Succeeded
      finishedAt: "2026-01-01T10:02:00Z"
      children: [wf-pre0]
    wf-pre0:
      id: wf-pre0
      name: wf.pre(0:0)
      type: Pod
      boundaryID: wf
      phase: Succeeded
    wf-A:
      id: wf-A
      name: wf.A
      type: Pod
      boundaryID: wf
      phase: Succeeded
      children: [wf-A-exit]
    wf-A-exit:
      id: wf-A-exit
      name: wf.A.onExit
      type: Pod
      boundaryID: wf
      phase: Error
      nodeFlag: {hooked: true}
      finishedAt: "2026-01-01T10:01:00Z"
    wf-fan:
      id: wf-fan
      name: wf.fan
      type: TaskGroup
      boundaryID: wf
      phase: Succeeded
      message: "items not started because a hook errored: 1"
      finishedAt: "2026-01-01T10:00:00Z"
      children: [wf-fan0]
    wf-fan0:
      id: wf-fan0
      name: wf.fan(0:0)
      type: Pod
      boundaryID: wf
      phase: Succeeded
`

func TestFormulateRetryWorkflowHookErrorStoppedFanOut(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(hookErrorStoppedFanOutFixture)
	newWf, _, err := FormulateRetryWorkflow(ctx, wf, false, "", nil)
	require.NoError(t, err)
	phase := func(id string) wfv1.NodePhase {
		if n, err := newWf.Status.Nodes.Get(id); err == nil {
			return n.Phase
		}
		return ""
	}
	assert.Equal(t, wfv1.NodeRunning, phase("wf"))
	assert.Equal(t, wfv1.NodeRunning, phase("wf-fan"), "the TaskGroup the hook error stopped")
	assert.Empty(t, newWf.Status.Nodes["wf-fan"].Message, "the reset TaskGroup")
	assert.Equal(t, wfv1.NodeSucceeded, phase("wf-fan0"), "the item that ran")
	assert.Equal(t, wfv1.NodeSucceeded, phase("wf-pre"), "the TaskGroup that completed")
	assert.Equal(t, wfv1.NodeSucceeded, phase("wf-A"))
	assert.Equal(t, wfv1.NodePhase(""), phase("wf-A-exit"), "the errored hook is re-created")
}

// A ContainerSet pod whose containers all finished successfully is
// deleted before its wait container reports (e.g. the pod is evicted). The
// node-phase state machine refuses Succeeded->Error, so the pod node itself
// goes Error "pod deleted" while its Container children keep their true
// Succeeded phase. isDescendantNodeSucceeded must not count a Container
// child's own Succeeded phase as a succeeded descendant (it is a sibling
// execution inside the same pod, not a downstream node), or planReset never
// resets the pod and `argo retry` silently does nothing.
const podErrorWithSucceededContainersFixture = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: wf
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: A
        template: run
  - name: run
    containerSet:
      containers:
      - name: first
        image: alpine
        command: [echo]
      - name: main
        image: alpine
        command: [echo]
        dependencies: [first]
status:
  phase: Error
  nodes:
    wf:
      id: wf
      name: wf
      type: DAG
      phase: Error
      children: [wf-A]
    wf-A:
      id: wf-A
      name: wf.A
      type: Pod
      boundaryID: wf
      phase: Error
      message: "pod deleted"
      children: [wf-A-first, wf-A-main]
    wf-A-first:
      id: wf-A-first
      name: wf.A.first
      displayName: first
      type: Container
      boundaryID: wf
      phase: Succeeded
    wf-A-main:
      id: wf-A-main
      name: wf.A.main
      displayName: main
      type: Container
      boundaryID: wf
      phase: Succeeded
`

func TestFormulateRetryWorkflowPodErrorWithSucceededContainers(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(podErrorWithSucceededContainersFixture)
	newWf, _, err := FormulateRetryWorkflow(ctx, wf, false, "", nil)
	require.NoError(t, err)
	root, err := newWf.Status.Nodes.Get("wf")
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeRunning, root.Phase, "the pod's own Container children succeeding must not stop it being reset")
	assert.False(t, newWf.Status.Nodes.Has("wf-A"), "the errored pod must be re-created")
}

// A pod that failed but was carried past with continueOn is memoized as a failed placeholder; it
// must not be re-run, and it must not claim a pod under the new workflow.
func TestFormulateResubmitWorkflowMemoizedContinueOn(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: wf
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: flaky
        template: run
        continueOn: {failed: true}
      - name: after
        template: run
        dependencies: [flaky]
      - name: broken
        template: run
  - name: run
    container:
      image: busybox
status:
  phase: Failed
  nodes:
    wf:
      id: wf
      name: wf
      type: DAG
      phase: Failed
      children: [wf-flaky, wf-broken]
    wf-flaky:
      id: wf-flaky
      name: wf.flaky
      type: Pod
      boundaryID: wf
      phase: Failed
      message: "exit code 1"
      children: [wf-after]
    wf-after:
      id: wf-after
      name: wf.after
      type: Pod
      boundaryID: wf
      phase: Succeeded
    wf-broken:
      id: wf-broken
      name: wf.broken
      type: Pod
      boundaryID: wf
      phase: Failed
      message: "exit code 2"
`)
	newWf, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
	require.NoError(t, err)
	flaky, err := newWf.Status.Nodes.Get(newWf.NodeID(newWf.Name + ".flaky"))
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeFailed, flaky.Phase)
	assert.Equal(t, wfv1.NodeTypeSkipped, flaky.Type, "no pod exists for it under the new workflow")
	assert.Equal(t, "original pod: wf-flaky: exit code 1", flaky.Message)
	assert.False(t, newWf.Status.Nodes.Has(newWf.NodeID(newWf.Name+".broken")), "the real failure is re-run")
}

// A workflow left behind by the memoized resubmit of an older version can reference nodes that no
// longer exist. It must still be resubmittable.
func TestFormulateResubmitWorkflowMemoizedDanglingInput(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(memoizedResubmitFixture)
	gen := wf.Status.Nodes["wf-gen"]
	gen.Children = append(gen.Children, "wf-gone")
	wf.Status.Nodes.Set(ctx, "wf-gen", gen)
	newWf, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
	require.NoError(t, err)
	for _, node := range newWf.Status.Nodes {
		for _, child := range node.Children {
			assert.True(t, newWf.Status.Nodes.Has(child), "node %s still references %s", node.Name, child)
		}
	}
}

func TestFormulateResubmitWorkflowMemoizedNoRootNode(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(memoizedResubmitFixture)
	wf.Status.Nodes.Delete(ctx, "wf")
	_, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
	require.ErrorContains(t, err, "no root node")
}

func TestFormulateResubmitWorkflowMemoizedNoNodes(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: wf
spec:
  entrypoint: main
  templates:
  - name: main
    container:
      image: busybox
status:
  phase: Failed
  message: invalid spec
`)
	newWf, err := FormulateResubmitWorkflow(ctx, wf, true, nil)
	require.NoError(t, err)
	assert.Empty(t, newWf.Status.Nodes)
	assert.Equal(t, wfv1.WorkflowUnknown, newWf.Status.Phase)
}

// TestReadFromSingleorMultiplePath ensures we can read the content of a single file or multiple files correctly using the ReadFromFilePathsOrUrls function
func TestReadFromSingleorMultiplePath(t *testing.T) {
	tests := map[string]struct {
		fileNames []string
		contents  []string
	}{
		"singleFile": {
			fileNames: []string{"singleFile"},
			contents:  []string{"test file's content"},
		},
		"multipleFiles": {
			fileNames: []string{"file1", "file2"},
			contents:  []string{"file1 content", "file2 content"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			dir := t.TempDir()
			var filePaths []string
			for i := range tc.fileNames {
				content := []byte(tc.contents[i])
				tmpfn := filepath.Join(dir, tc.fileNames[i])
				filePaths = append(filePaths, tmpfn)
				err := os.WriteFile(tmpfn, content, 0o600)
				if err != nil {
					t.Error("Could not write to temporary file")
				}
			}
			body, err := ReadFromFilePathsOrUrls(ctx, filePaths...)
			assert.Len(t, filePaths, len(body))
			require.NoError(t, err)
			for i := range body {
				assert.Equal(t, body[i], []byte(tc.contents[i]))
			}
		})
	}
}

// TestReadFromSingleorMultiplePathErrorHandling ensures that an error is returned if there is any error while reading files or urls
func TestReadFromSingleorMultiplePathErrorHandling(t *testing.T) {
	tests := map[string]struct {
		fileNames []string
		contents  []string
		exists    []bool
	}{
		"nonExistingFile": {
			fileNames: []string{"nonExistingFile"},
			contents:  []string{"this content should not exist"},
			exists:    []bool{false},
		},
		"multipleNonExistingFiles": {
			fileNames: []string{"file1", "file2"},
			contents:  []string{"this content should not exist", "this content should not exist"},
			exists:    []bool{false, false},
		},
		"mixedExistingAndNonExistingFiles": {
			fileNames: []string{"file1", "file2", "file3", "file4"},
			contents:  []string{"actual file content", "", "", "actual file content 2"},
			exists:    []bool{true, false, false, true},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			dir := t.TempDir()
			var filePaths []string
			for i := range tc.fileNames {
				content := []byte(tc.contents[i])
				tmpfn := filepath.Join(dir, tc.fileNames[i])
				filePaths = append(filePaths, tmpfn)
				if tc.exists[i] {
					err := os.WriteFile(tmpfn, content, 0o600)
					if err != nil {
						t.Error("Could not write to temporary file")
					}
				}
			}
			body, err := ReadFromFilePathsOrUrls(ctx, filePaths...)
			require.Error(t, err)
			assert.Empty(t, body)
		})
	}
}

var suspendedWf = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  creationTimestamp: "2020-04-10T15:21:23Z"
  name: suspend
  generation: 2
  labels:
    workflows.argoproj.io/phase: Running
  resourceVersion: "238969"
  selfLink: /apis/argoproj.io/v1alpha1/namespaces/argo/workflows/suspend
  uid: 4f08d325-dc5a-43a3-9986-259e259e6ea3
spec:

  entrypoint: suspend
  templates:
  -
    inputs: {}
    metadata: {}
    name: suspend
    outputs: {}
    steps:
    - -
        name: approve
        template: approve
  -
    inputs: {}
    metadata: {}
    name: approve
    outputs: {}
    suspend: {}
status:
  finishedAt: null
  nodes:
    suspend-template-xjsg2:
      children:
      - suspend-template-xjsg2-4125372399
      displayName: suspend-template-xjsg2
      finishedAt: null
      id: suspend-template-xjsg2
      name: suspend-template-xjsg2
      phase: Running
      startedAt: "2020-04-10T15:21:23Z"
      templateName: suspend
      templateScope: local/suspend-template-xjsg2
      type: Steps
    suspend-template-xjsg2-1771269240:
      boundaryID: suspend-template-xjsg2
      displayName: approve
      finishedAt: null
      id: suspend-template-xjsg2-1771269240
      name: suspend-template-xjsg2[0].approve
      phase: Running
      startedAt: "2020-04-10T15:21:23Z"
      templateName: approve
      templateScope: local/suspend-template-xjsg2
      type: Suspend
    suspend-template-xjsg2-4125372399:
      boundaryID: suspend-template-xjsg2
      children:
      - suspend-template-xjsg2-1771269240
      displayName: '[0]'
      finishedAt: null
      id: suspend-template-xjsg2-4125372399
      name: suspend-template-xjsg2[0]
      phase: Running
      startedAt: "2020-04-10T15:21:23Z"
      templateName: suspend
      templateScope: local/suspend-template-xjsg2
      type: StepGroup
  phase: Running
  startedAt: "2020-04-10T15:21:23Z"
`

func TestResumeWorkflowByNodeName(t *testing.T) {
	t.Run("Withought user info", func(t *testing.T) {
		wfIf := argofake.NewClientset().ArgoprojV1alpha1().Workflows("")
		origWf := wfv1.MustUnmarshalWorkflow(suspendedWf)

		ctx := logging.TestContext(t.Context())
		_, err := wfIf.Create(ctx, origWf, metav1.CreateOptions{})
		require.NoError(t, err)

		// will return error as displayName does not match any nodes
		err = ResumeWorkflow(ctx, wfIf, hydratorfake.Noop, "suspend", "displayName=nonexistant")
		require.Error(t, err)

		// displayName didn't match suspend node so should still be running
		wf, err := wfIf.Get(ctx, "suspend", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes.FindByDisplayName("approve").Phase)

		err = ResumeWorkflow(ctx, wfIf, hydratorfake.Noop, "suspend", "displayName=approve")
		require.NoError(t, err)

		// displayName matched node so has succeeded
		wf, err = wfIf.Get(ctx, "suspend", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByDisplayName("approve").Phase)
		assert.Empty(t, wf.Status.Nodes.FindByDisplayName("approve").Message)
	})

	t.Run("With user info", func(t *testing.T) {
		wfIf := argofake.NewClientset().ArgoprojV1alpha1().Workflows("")
		origWf := wfv1.MustUnmarshalWorkflow(suspendedWf)

		ctx := logging.TestContext(t.Context())
		ctx = context.WithValue(ctx, auth.ClaimsKey,
			&types.Claims{Claims: jwt.Claims{Subject: strings.Repeat("x", 63) + "y"}, Email: "my@email", PreferredUsername: "username"})
		uim := creator.UserInfoMap(ctx)

		_, err := wfIf.Create(ctx, origWf, metav1.CreateOptions{})
		require.NoError(t, err)

		// will return error as displayName does not match any nodes
		err = ResumeWorkflow(ctx, wfIf, hydratorfake.Noop, "suspend", "displayName=nonexistant")
		require.Error(t, err)

		// displayName didn't match suspend node so should still be running
		wf, err := wfIf.Get(ctx, "suspend", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes.FindByDisplayName("approve").Phase)

		err = ResumeWorkflow(ctx, wfIf, hydratorfake.Noop, "suspend", "displayName=approve")
		require.NoError(t, err)

		// displayName matched node so has succeeded
		wf, err = wfIf.Get(ctx, "suspend", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByDisplayName("approve").Phase)
		assert.Equal(t, fmt.Sprintf("Resumed by: %v", uim), wf.Status.Nodes.FindByDisplayName("approve").Message)
	})
}

func TestStopWorkflowByNodeName(t *testing.T) {
	wfIf := argofake.NewClientset().ArgoprojV1alpha1().Workflows("")
	origWf := wfv1.MustUnmarshalWorkflow(suspendedWf)

	ctx := logging.TestContext(t.Context())
	_, err := wfIf.Create(ctx, origWf, metav1.CreateOptions{})
	require.NoError(t, err)

	// will return error as displayName does not match any nodes
	err = StopWorkflow(ctx, wfIf, hydratorfake.Noop, "suspend", "displayName=nonexistant", "error occurred")
	require.Error(t, err)

	// displayName didn't match suspend node so should still be running
	wf, err := wfIf.Get(ctx, "suspend", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes.FindByDisplayName("approve").Phase)

	err = StopWorkflow(ctx, wfIf, hydratorfake.Noop, "suspend", "displayName=approve", "error occurred")
	require.NoError(t, err)

	// displayName matched node so has succeeded
	wf, err = wfIf.Get(ctx, "suspend", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, wfv1.NodeFailed, wf.Status.Nodes.FindByDisplayName("approve").Phase)

	origWf.Status = wfv1.WorkflowStatus{Phase: wfv1.WorkflowSucceeded}
	origWf.Name = "succeeded-wf"
	_, err = wfIf.Create(ctx, origWf, metav1.CreateOptions{})
	require.NoError(t, err)
	err = StopWorkflow(ctx, wfIf, hydratorfake.Noop, "succeeded-wf", "", "")
	require.EqualError(t, err, "cannot shutdown a completed workflow: workflow: \"succeeded-wf\", namespace: \"\"")
}

// Regression test for #6478
func TestAddParamToGlobalScopeValueNil(t *testing.T) {
	paramValue := wfv1.AnyString("test")
	wf := wfv1.Workflow{
		Status: wfv1.WorkflowStatus{
			Outputs: &wfv1.Outputs{
				Parameters: []wfv1.Parameter{
					{
						Name:       "test",
						Value:      &paramValue,
						GlobalName: "global_output_param",
					},
				},
			},
		},
	}
	ctx := logging.TestContext(t.Context())
	p := AddParamToGlobalScope(ctx, &wf, wfv1.Parameter{
		Name:       "test",
		Value:      nil,
		GlobalName: "test",
	})
	assert.False(t, p)
}

var susWorkflow = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: suspend-template
spec:

  entrypoint: suspend
  templates:
  -
    inputs: {}
    metadata: {}
    name: suspend
    outputs: {}
    steps:
    - -
        name: approve
        template: approve
    - - arguments:
          parameters:
          - name: message
            value: '{{steps.approve.outputs.parameters.message}}'
        name: release
        template: whalesay
  -
    inputs: {}
    metadata: {}
    name: approve
    outputs:
      parameters:
      - name: message
        valueFrom:
          supplied: {}
    suspend: {}
  -
    container:
      args:
      - '{{inputs.parameters.message}}'
      command:
      - cowsay
      image: docker/whalesay
      name: ""
      resources: {}
    inputs:
      parameters:
      - name: message
    metadata: {}
    name: whalesay
    outputs: {}
status:
  finishedAt: null
  nodes:
    suspend-template-kgfn7:
      children:
      - suspend-template-kgfn7-1405476480
      displayName: suspend-template-kgfn7
      finishedAt: null
      id: suspend-template-kgfn7
      name: suspend-template-kgfn7
      phase: Running
      startedAt: "2020-06-25T18:01:56Z"
      templateName: suspend
      templateScope: local/suspend-template-kgfn7
      type: Steps
    suspend-template-kgfn7-1405476480:
      boundaryID: suspend-template-kgfn7
      children:
      - suspend-template-kgfn7-2667278707
      displayName: '[0]'
      finishedAt: null
      id: suspend-template-kgfn7-1405476480
      name: suspend-template-kgfn7[0]
      phase: Running
      startedAt: "2020-06-25T18:01:56Z"
      templateName: suspend
      templateScope: local/suspend-template-kgfn7
      type: StepGroup
    suspend-template-kgfn7-2667278707:
      boundaryID: suspend-template-kgfn7
      displayName: approve
      finishedAt: null
      id: suspend-template-kgfn7-2667278707
      name: suspend-template-kgfn7[0].approve
      outputs:
        parameters:
        - name: message
          valueFrom:
            supplied: {}
        - name: message2
          globalName: message-global-param
          valueFrom:
            supplied: {}
      phase: Running
      startedAt: "2020-06-25T18:01:56Z"
      templateName: approve
      templateScope: local/suspend-template-kgfn7
      type: Suspend
  phase: Running
  startedAt: "2020-06-25T18:01:56Z"
`

func TestUpdateSuspendedNode(t *testing.T) {
	wfIf := argofake.NewClientset().ArgoprojV1alpha1().Workflows("")
	origWf := wfv1.MustUnmarshalWorkflow(susWorkflow)

	ctx := logging.TestContext(t.Context())
	_, err := wfIf.Create(ctx, origWf, metav1.CreateOptions{})
	require.NoError(t, err)
	err = updateSuspendedNode(ctx, wfIf, hydratorfake.Noop, "does-not-exist", "displayName=approve", SetOperationValues{OutputParameters: map[string]string{"message": "Hello World"}}, creator.ActionNone)
	require.EqualError(t, err, "workflows.argoproj.io \"does-not-exist\" not found")
	err = updateSuspendedNode(ctx, wfIf, hydratorfake.Noop, "suspend-template", "displayName=does-not-exists", SetOperationValues{OutputParameters: map[string]string{"message": "Hello World"}}, creator.ActionNone)
	require.EqualError(t, err, "currently, set only targets suspend nodes: no suspend nodes matching nodeFieldSelector: displayName=does-not-exists")
	err = updateSuspendedNode(ctx, wfIf, hydratorfake.Noop, "suspend-template", "displayName=approve", SetOperationValues{OutputParameters: map[string]string{"does-not-exist": "Hello World"}}, creator.ActionNone)
	require.EqualError(t, err, "node is not expecting output parameter 'does-not-exist'")
	err = updateSuspendedNode(ctx, wfIf, hydratorfake.Noop, "suspend-template", "displayName=approve", SetOperationValues{OutputParameters: map[string]string{"message": "Hello World"}}, creator.ActionNone)
	require.NoError(t, err)
	err = updateSuspendedNode(ctx, wfIf, hydratorfake.Noop, "suspend-template", "name=suspend-template-kgfn7[0].approve", SetOperationValues{OutputParameters: map[string]string{"message2": "Hello World 2"}}, creator.ActionNone)
	require.NoError(t, err)

	// make sure global variable was updated
	wf, err := wfIf.Get(ctx, "suspend-template", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "Hello World 2", wf.Status.Outputs.Parameters[0].Value.String())

	noSpaceWf := wfv1.MustUnmarshalWorkflow(susWorkflow)
	noSpaceWf.Name = "suspend-template-no-outputs"
	node := noSpaceWf.Status.Nodes["suspend-template-kgfn7-2667278707"]
	node.Outputs = nil
	noSpaceWf.Status.Nodes["suspend-template-kgfn7-2667278707"] = node
	_, err = wfIf.Create(ctx, noSpaceWf, metav1.CreateOptions{})
	require.NoError(t, err)
	err = updateSuspendedNode(ctx, wfIf, hydratorfake.Noop, "suspend-template-no-outputs", "displayName=approve", SetOperationValues{OutputParameters: map[string]string{"message": "Hello World"}}, creator.ActionNone)
	require.EqualError(t, err, "cannot set output parameters because node is not expecting any raw parameters")
}

func TestSelectorMatchesNode(t *testing.T) {
	tests := map[string]struct {
		selector string
		outcome  bool
	}{
		"idFound": {
			selector: "id=123",
			outcome:  true,
		},
		"idNotFound": {
			selector: "id=321",
			outcome:  false,
		},
		"nameFound": {
			selector: "name=failed-node",
			outcome:  true,
		},
		"phaseFound": {
			selector: "phase=Failed",
			outcome:  true,
		},
		"randomNotFound": {
			selector: "foo=Failed",
			outcome:  false,
		},
		"templateFound": {
			selector: "templateRef.name=templateName",
			outcome:  true,
		},
		"inputFound": {
			selector: "inputs.parameters.myparam.value=abc",
			outcome:  true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			node := wfv1.NodeStatus{ID: "123", Name: "failed-node", Phase: wfv1.NodeFailed, TemplateRef: &wfv1.TemplateRef{
				Name:     "templateName",
				Template: "template",
			},
				Inputs: &wfv1.Inputs{
					Parameters: []wfv1.Parameter{
						{
							Name:  "myparam",
							Value: wfv1.AnyStringPtr("abc"),
						},
					},
				},
			}
			selector, err := fields.ParseSelector(tc.selector)
			require.NoError(t, err)
			if tc.outcome {
				assert.True(t, SelectorMatchesNode(selector, node))
			} else {
				assert.False(t, SelectorMatchesNode(selector, node))
			}
		})
	}
}

func TestGetNodeType(t *testing.T) {
	t.Run("getNodeType", func(t *testing.T) {
		assert.Equal(t, wfv1.NodeTypePod, GetNodeType(&wfv1.Template{Script: &wfv1.ScriptTemplate{}}))
		assert.Equal(t, wfv1.NodeTypePod, GetNodeType(&wfv1.Template{Container: &v1.Container{}}))
		assert.Equal(t, wfv1.NodeTypePod, GetNodeType(&wfv1.Template{Resource: &wfv1.ResourceTemplate{}}))
		assert.NotEqual(t, wfv1.NodeTypePod, GetNodeType(&wfv1.Template{Steps: []wfv1.ParallelSteps{}}))
		assert.NotEqual(t, wfv1.NodeTypePod, GetNodeType(&wfv1.Template{DAG: &wfv1.DAGTemplate{}}))
		assert.NotEqual(t, wfv1.NodeTypePod, GetNodeType(&wfv1.Template{Suspend: &wfv1.SuspendTemplate{}}))
	})
}

func TestApplySubmitOpts(t *testing.T) {
	t.Run("Nil", func(t *testing.T) {
		require.NoError(t, ApplySubmitOpts(&wfv1.Workflow{}, nil))
	})
	t.Run("InvalidLabels", func(t *testing.T) {
		require.Error(t, ApplySubmitOpts(&wfv1.Workflow{}, &wfv1.SubmitOpts{Labels: "a"}))
	})
	t.Run("Labels", func(t *testing.T) {
		wf := &wfv1.Workflow{}
		err := ApplySubmitOpts(wf, &wfv1.SubmitOpts{Labels: "a=1,b=1"})
		require.NoError(t, err)
		assert.Len(t, wf.GetLabels(), 2)
	})
	t.Run("MergeLabels", func(t *testing.T) {
		wf := &wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"a": "0", "b": "0"}}}
		err := ApplySubmitOpts(wf, &wfv1.SubmitOpts{Labels: "a=1"})
		require.NoError(t, err)
		require.Len(t, wf.GetLabels(), 2)
		assert.Equal(t, "1", wf.GetLabels()["a"])
		assert.Equal(t, "0", wf.GetLabels()["b"])
	})
	t.Run("InvalidParameters", func(t *testing.T) {
		require.Error(t, ApplySubmitOpts(&wfv1.Workflow{}, &wfv1.SubmitOpts{Parameters: []string{"a"}}))
	})
	t.Run("Parameters", func(t *testing.T) {
		wf := &wfv1.Workflow{
			Spec: wfv1.WorkflowSpec{
				Arguments: wfv1.Arguments{
					Parameters: []wfv1.Parameter{{Name: "a", Value: wfv1.AnyStringPtr("0")}},
				},
			},
		}
		err := ApplySubmitOpts(wf, &wfv1.SubmitOpts{Parameters: []string{"a=81861780812"}})
		require.NoError(t, err)
		parameters := wf.Spec.Arguments.Parameters
		require.Len(t, parameters, 1)
		assert.Equal(t, "a", parameters[0].Name)
		assert.Equal(t, "81861780812", parameters[0].Value.String())
	})
	t.Run("PodPriorityClassName", func(t *testing.T) {
		wf := &wfv1.Workflow{}
		err := ApplySubmitOpts(wf, &wfv1.SubmitOpts{PodPriorityClassName: "abc"})
		require.NoError(t, err)
		assert.Equal(t, "abc", wf.Spec.PodPriorityClassName)
	})
}

func TestReadParametersFile(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	file, err := os.CreateTemp(t.TempDir(), "")
	require.NoError(t, err)
	file.Close()
	err = os.WriteFile(file.Name(), []byte(`a: 81861780812`), 0o600)
	require.NoError(t, err)
	opts := &wfv1.SubmitOpts{}
	err = ReadParametersFile(ctx, file.Name(), opts)
	require.NoError(t, err)
	parameters := opts.Parameters
	require.Len(t, parameters, 1)
	assert.Equal(t, "a=81861780812", parameters[0])
}

func TestFormulateResubmitWorkflow(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	t.Run("Labels", func(t *testing.T) {
		wf := &wfv1.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					common.LabelKeyControllerInstanceID:    "1",
					common.LabelKeyClusterWorkflowTemplate: "1",
					common.LabelKeyCronWorkflow:            "1",
					common.LabelKeyWorkflowTemplate:        "1",
					common.LabelKeyCreator:                 "1",
					common.LabelKeyPhase:                   "1",
					common.LabelKeyCompleted:               "1",
					common.LabelKeyWorkflowArchivingStatus: "1",
				},
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: "test",
						Name:       "testObj",
					},
				},
			},
		}
		wf, err := FormulateResubmitWorkflow(ctx, wf, false, nil)
		require.NoError(t, err)
		assert.Contains(t, wf.GetLabels(), common.LabelKeyControllerInstanceID)
		assert.Contains(t, wf.GetLabels(), common.LabelKeyClusterWorkflowTemplate)
		assert.Contains(t, wf.GetLabels(), common.LabelKeyCronWorkflow)
		assert.Contains(t, wf.GetLabels(), common.LabelKeyWorkflowTemplate)
		assert.NotContains(t, wf.GetLabels(), common.LabelKeyCreator)
		assert.NotContains(t, wf.GetLabels(), common.LabelKeyPhase)
		assert.NotContains(t, wf.GetLabels(), common.LabelKeyCompleted)
		assert.NotContains(t, wf.GetLabels(), common.LabelKeyWorkflowArchivingStatus)
		assert.Contains(t, wf.GetLabels(), common.LabelKeyPreviousWorkflowName)
		assert.Len(t, wf.OwnerReferences, 1)
		assert.Equal(t, "test", wf.OwnerReferences[0].APIVersion)
		assert.Equal(t, "testObj", wf.OwnerReferences[0].Name)
	})
	t.Run("OverrideCreatorLabels", func(t *testing.T) {
		wf := &wfv1.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					common.LabelKeyCreator:                  "xxxx-xxxx-xxxx",
					common.LabelKeyCreatorEmail:             "foo.at.example.com",
					common.LabelKeyCreatorPreferredUsername: "foo",
				},
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: "test",
						Name:       "testObj",
					},
				},
			},
		}
		ctx := context.WithValue(logging.TestContext(t.Context()), auth.ClaimsKey, &types.Claims{
			Claims:            jwt.Claims{Subject: "yyyy-yyyy-yyyy-yyyy"},
			Email:             "bar.at.example.com",
			PreferredUsername: "bar",
		})
		wf, err := FormulateResubmitWorkflow(ctx, wf, false, nil)
		require.NoError(t, err)
		assert.Equal(t, "yyyy-yyyy-yyyy-yyyy", wf.Labels[common.LabelKeyCreator])
		assert.Equal(t, "bar.at.example.com", wf.Labels[common.LabelKeyCreatorEmail])
		assert.Equal(t, "bar", wf.Labels[common.LabelKeyCreatorPreferredUsername])
	})
	t.Run("UnlabelCreatorLabels", func(t *testing.T) {
		wf := &wfv1.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					common.LabelKeyCreator:                  "xxxx-xxxx-xxxx",
					common.LabelKeyCreatorEmail:             "foo.at.example.com",
					common.LabelKeyCreatorPreferredUsername: "foo",
				},
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: "test",
						Name:       "testObj",
					},
				},
			},
		}
		wf, err := FormulateResubmitWorkflow(logging.TestContext(t.Context()), wf, false, nil)
		require.NoError(t, err)
		assert.Emptyf(t, wf.Labels[common.LabelKeyCreator], "should not %s label when a workflow is resubmitted by an unauthenticated request", common.LabelKeyCreator)
		assert.Emptyf(t, wf.Labels[common.LabelKeyCreatorEmail], "should not %s label when a workflow is resubmitted by an unauthenticated request", common.LabelKeyCreatorEmail)
		assert.Emptyf(t, wf.Labels[common.LabelKeyCreatorPreferredUsername], "should not %s label when a workflow is resubmitted by an unauthenticated request", common.LabelKeyCreatorPreferredUsername)
	})
	t.Run("OverrideParams", func(t *testing.T) {
		wf := &wfv1.Workflow{
			Spec: wfv1.WorkflowSpec{Arguments: wfv1.Arguments{
				Parameters: []wfv1.Parameter{
					{Name: "message", Value: wfv1.AnyStringPtr("default")},
				},
			}},
		}
		wf, err := FormulateResubmitWorkflow(logging.TestContext(t.Context()), wf, false, []string{"message=modified"})
		require.NoError(t, err)
		assert.Equal(t, "modified", wf.Spec.Arguments.Parameters[0].Value.String())
	})
}

var deepDeleteOfNodes = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  creationTimestamp: "2020-09-16T16:07:54Z"
  generateName: steps-
  generation: 13
  labels:
    workflows.argoproj.io/completed: "true"
    workflows.argoproj.io/phase: Failed
  name: steps-9fkqc
  resourceVersion: "383660"
  selfLink: /apis/argoproj.io/v1alpha1/namespaces/argo/workflows/steps-9fkqc
  uid: 241a39ef-4ff1-487f-8461-98df5d2b50fb
spec:

  entrypoint: foo
  templates:
  -
    inputs: {}
    metadata: {}
    name: foo
    outputs: {}
    steps:
    - -
        name: pass
        template: pass
    - -
        name: fail
        template: fail
  -
    container:
      args:
      - exit 0
      command:
      - sh
      - -c
      image: alpine
      name: ""
      resources: {}
    inputs: {}
    metadata: {}
    name: pass
    outputs: {}
  -
    container:
      args:
      - exit 1
      command:
      - sh
      - -c
      image: alpine
      name: ""
      resources: {}
    inputs: {}
    metadata: {}
    name: fail
    outputs: {}
status:
  conditions:
  - status: "True"
    type: Completed
  finishedAt: "2020-09-16T16:09:32Z"
  message: child 'steps-9fkqc-3224593506' failed
  nodes:
    steps-9fkqc:
      children:
      - steps-9fkqc-2929074125
      displayName: steps-9fkqc
      finishedAt: "2020-09-16T16:09:32Z"
      id: steps-9fkqc
      message: child 'steps-9fkqc-3224593506' failed
      name: steps-9fkqc
      outboundNodes:
      - steps-9fkqc-3224593506
      phase: Failed
      startedAt: "2020-09-16T16:07:54Z"
      templateName: foo
      templateScope: local/steps-9fkqc
      type: Steps
    steps-9fkqc-1411266092:
      boundaryID: steps-9fkqc
      children:
      - steps-9fkqc-2862110744
      displayName: pass
      finishedAt: "2020-09-16T16:07:57Z"
      hostNodeName: minikube
      id: steps-9fkqc-1411266092
      name: steps-9fkqc[0].pass
      outputs:
        exitCode: "0"
      phase: Succeeded
      resourcesDuration:
        cpu: 2
        memory: 1
      startedAt: "2020-09-16T16:07:54Z"
      templateName: pass
      templateScope: local/steps-9fkqc
      type: Pod
    steps-9fkqc-2862110744:
      boundaryID: steps-9fkqc
      children:
      - steps-9fkqc-3224593506
      displayName: '[1]'
      finishedAt: "2020-09-16T16:09:32Z"
      id: steps-9fkqc-2862110744
      message: child 'steps-9fkqc-3224593506' failed
      name: steps-9fkqc[1]
      phase: Failed
      startedAt: "2020-09-16T16:07:59Z"
      templateName: foo
      templateScope: local/steps-9fkqc
      type: StepGroup
    steps-9fkqc-2929074125:
      boundaryID: steps-9fkqc
      children:
      - steps-9fkqc-1411266092
      displayName: '[0]'
      finishedAt: "2020-09-16T16:07:59Z"
      id: steps-9fkqc-2929074125
      name: steps-9fkqc[0]
      phase: Succeeded
      startedAt: "2020-09-16T16:07:54Z"
      templateName: foo
      templateScope: local/steps-9fkqc
      type: StepGroup
    steps-9fkqc-3224593506:
      boundaryID: steps-9fkqc
      displayName: fail
      finishedAt: "2020-09-16T16:09:30Z"
      hostNodeName: minikube
      id: steps-9fkqc-3224593506
      message: failed with exit code 1
      name: steps-9fkqc[1].fail
      outputs:
        exitCode: "1"
      phase: Failed
      resourcesDuration:
        cpu: 2
        memory: 1
      startedAt: "2020-09-16T16:09:27Z"
      templateName: fail
      templateScope: local/steps-9fkqc
      type: Pod
  phase: Failed
  resourcesDuration:
    cpu: 4
    memory: 2
  startedAt: "2020-09-16T16:07:54Z"
`

func TestDeepDeleteNodes(t *testing.T) {
	wfIf := argofake.NewClientset().ArgoprojV1alpha1().Workflows("")
	origWf := wfv1.MustUnmarshalWorkflow(deepDeleteOfNodes)

	ctx := logging.TestContext(t.Context())
	wf, err := wfIf.Create(ctx, origWf, metav1.CreateOptions{})
	require.NoError(t, err)
	newWf, _, err := FormulateRetryWorkflow(ctx, wf, false, "", nil)
	require.NoError(t, err)
	newWfBytes, err := yaml.Marshal(newWf)
	require.NoError(t, err)
	assert.NotContains(t, string(newWfBytes), "steps-9fkqc-3224593506")
}

var exitHandler = `
metadata:
  name: retry-script-6xt68
  generateName: retry-script-
  uid: d0cb3766-6bbc-48f0-84c3-820ababfc8ff
  resourceVersion: '9897789'
  generation: 4
  creationTimestamp: '2022-11-09T09:08:23Z'
  labels:
    workflows.argoproj.io/completed: 'true'
    workflows.argoproj.io/phase: Failed
spec:
  templates:
    - name: retry-script
      inputs: {}
      outputs: {}
      metadata: {}
      script:
        name: ''
        image: python:alpine3.23
        command:
          - python
        resources: {}
        source: |
          import sys;
          exit_code = 1;
          sys.exit(exit_code)
    - name: handler
      inputs:
        parameters:
          - name: message
      outputs: {}
      metadata: {}
      container:
        name: ''
        image: alpine:3.23
        command:
          - sh
          - '-c'
        args:
          - echo {{inputs.parameters.message}}
        resources: {}
  entrypoint: retry-script
  arguments: {}
  hooks:
    exit:
      template: handler
      arguments:
        parameters:
          - name: message
            value: '{{ workflow.status }}'
status:
  phase: Failed
  startedAt: '2022-11-09T09:08:23Z'
  finishedAt: '2022-11-09T09:08:43Z'
  progress: 1/2
  message: Error (exit code 1)
  nodes:
    retry-script-6xt68:
      id: retry-script-6xt68
      name: retry-script-6xt68
      displayName: retry-script-6xt68
      type: Pod
      templateName: retry-script
      templateScope: local/retry-script-6xt68
      phase: Failed
      message: Error (exit code 1)
      startedAt: '2022-11-09T09:08:23Z'
      finishedAt: '2022-11-09T09:08:28Z'
      progress: 0/1
      resourcesDuration:
        cpu: 4
        memory: 4
      outputs:
        artifacts:
          - name: main-logs
            s3:
              key: retry-script-6xt68/retry-script-6xt68/main.log
        exitCode: '1'
      hostNodeName: minikube
    retry-script-6xt68-3924170365:
      id: retry-script-6xt68-3924170365
      name: retry-script-6xt68.onExit
      displayName: retry-script-6xt68.onExit
      type: Pod
      templateName: handler
      templateScope: local/retry-script-6xt68
      phase: Succeeded
      startedAt: '2022-11-09T09:08:33Z'
      finishedAt: '2022-11-09T09:08:38Z'
      progress: 1/1
      resourcesDuration:
        cpu: 3
        memory: 3
      inputs:
        parameters:
          - name: message
            value: Failed
      outputs:
        artifacts:
          - name: main-logs
            s3:
              key: >-
                retry-script-6xt68/retry-script-6xt68-handler-3924170365/main.log
        exitCode: '0'
      hostNodeName: minikube
  conditions:
    - type: PodRunning
      status: 'False'
    - type: Completed
      status: 'True'
  resourcesDuration:
    cpu: 7
    memory: 7
`

func TestRetryExitHandler(t *testing.T) {
	wfIf := argofake.NewClientset().ArgoprojV1alpha1().Workflows("")
	origWf := wfv1.MustUnmarshalWorkflow(exitHandler)

	ctx := logging.TestContext(t.Context())
	wf, err := wfIf.Create(ctx, origWf, metav1.CreateOptions{})
	require.NoError(t, err)
	newWf, _, err := FormulateRetryWorkflow(ctx, wf, false, "", nil)
	require.NoError(t, err)
	newWfBytes, err := yaml.Marshal(newWf)
	require.NoError(t, err)
	t.Log(string(newWfBytes))
	assert.NotContains(t, string(newWfBytes), "retry-script-6xt68-3924170365")
}

func TestFormulateRetryWorkflow(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wfClient := argofake.NewClientset().ArgoprojV1alpha1().Workflows("my-ns")
	t.Run("DAG", func(t *testing.T) {
		wf := &wfv1.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "my-dag",
				Labels: map[string]string{},
			},
			Status: wfv1.WorkflowStatus{
				Phase: wfv1.WorkflowFailed,
				Nodes: map[string]wfv1.NodeStatus{
					"my-dag": {Phase: wfv1.NodeFailed, Type: wfv1.NodeTypeDAG, Name: "my-dag", ID: "my-dag"}},
			},
		}
		_, err := wfClient.Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		wf, _, err = FormulateRetryWorkflow(ctx, wf, false, "", nil)
		require.NoError(t, err)
		// The root failed on its own, with nothing beneath it to blame, so it is
		// the failure and is re-created rather than carried over as Failed.
		assert.Empty(t, wf.Status.Nodes)
	})
	t.Run("Skipped and Suspended Nodes", func(t *testing.T) {
		wf := &wfv1.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "wf-with-skipped-and-suspended-nodes",
				Labels: map[string]string{},
			},
			Status: wfv1.WorkflowStatus{
				Phase: wfv1.WorkflowFailed,
				Nodes: map[string]wfv1.NodeStatus{
					"wf-with-skipped-and-suspended-nodes": {ID: "wf-with-skipped-and-suspended-nodes", Name: "wf-with-skipped-and-suspended-nodes", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypeDAG, Children: []string{"suspended", "skipped"}},
					"suspended": {
						ID:         "suspended",
						Phase:      wfv1.NodeSucceeded,
						Type:       wfv1.NodeTypeSuspend,
						BoundaryID: "wf-with-skipped-and-suspended-nodes",
						Children:   []string{"child"},
						Outputs: &wfv1.Outputs{Parameters: []wfv1.Parameter{{
							Name:      "param-1",
							Value:     wfv1.AnyStringPtr("3"),
							ValueFrom: &wfv1.ValueFrom{Supplied: &wfv1.SuppliedValueFrom{}},
						}}}},
					"child":   {ID: "child", Phase: wfv1.NodeSkipped, Type: wfv1.NodeTypeSkipped, BoundaryID: "suspended"},
					"skipped": {ID: "skipped", Phase: wfv1.NodeSkipped, Type: wfv1.NodeTypeSkipped, BoundaryID: "entrypoint"},
				}},
		}
		_, err := wfClient.Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		wf, _, err = FormulateRetryWorkflow(ctx, wf, true, "id=suspended", nil)
		require.NoError(t, err)
		require.Len(t, wf.Status.Nodes, 2)
		assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes["wf-with-skipped-and-suspended-nodes"].Phase)
		assert.Equal(t, wfv1.NodeSkipped, wf.Status.Nodes["skipped"].Phase)
	})
	t.Run("Nested DAG with Non-group Node Selected", func(t *testing.T) {
		wf := &wfv1.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "my-nested-dag-1",
				Labels: map[string]string{},
			},
			Status: wfv1.WorkflowStatus{
				Phase: wfv1.WorkflowFailed,
				Nodes: map[string]wfv1.NodeStatus{
					"my-nested-dag-1": {ID: "my-nested-dag-1", Name: "my-nested-dag-1", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypeDAG, Children: []string{"1"}},
					"1":               {ID: "1", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypeTaskGroup, BoundaryID: "my-nested-dag-1", Children: []string{"2", "4"}},
					"2":               {ID: "2", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypeTaskGroup, BoundaryID: "1", Children: []string{"3"}},
					"3":               {ID: "3", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypePod, BoundaryID: "2"},
					"4":               {ID: "4", Phase: wfv1.NodeFailed, Type: wfv1.NodeTypePod, BoundaryID: "1"}},
			},
		}
		_, err := wfClient.Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		wf, _, err = FormulateRetryWorkflow(ctx, wf, true, "id=3", nil)
		require.NoError(t, err)
		// Node #3, #4 are deleted and will be recreated so only 3 nodes left in wf.Status.Nodes
		require.Len(t, wf.Status.Nodes, 3)
		assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes["my-nested-dag-1"].Phase)
		// The parent group nodes should be running.
		assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes["1"].Phase)
		assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes["2"].Phase)
	})
	t.Run("Nested DAG without Node Selected", func(t *testing.T) {
		wf := &wfv1.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "my-nested-dag-2",
				Labels: map[string]string{},
			},
			Status: wfv1.WorkflowStatus{
				Phase: wfv1.WorkflowFailed,
				Nodes: map[string]wfv1.NodeStatus{
					"my-nested-dag-2": {ID: "my-nested-dag-2", Name: "my-nested-dag-2", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypeDAG, Children: []string{"1"}},
					"1":               {ID: "1", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypeTaskGroup, BoundaryID: "my-nested-dag-2", Children: []string{"2", "4"}},
					"2":               {ID: "2", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypePod, BoundaryID: "1", Children: []string{"3"}},
					"3":               {ID: "3", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypePod, BoundaryID: "2"},
					"4":               {ID: "4", Phase: wfv1.NodeFailed, Type: wfv1.NodeTypePod, BoundaryID: "1"}},
			},
		}
		_, err := wfClient.Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		wf, _, err = FormulateRetryWorkflow(ctx, wf, true, "", nil)
		require.NoError(t, err)
		// Node #2, #3, and #4 are deleted and will be recreated so only 2 nodes left in wf.Status.Nodes
		require.Len(t, wf.Status.Nodes, 4)
		assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes["my-nested-dag-2"].Phase)
		assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes["1"].Phase)
		assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes["2"].Phase)
		assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes["3"].Phase)
	})
	t.Run("Orphaned Retried Node Flag", func(t *testing.T) {
		// A node can be flagged NodeFlag.Retried=true without a corresponding NodeTypeRetry
		// node listing it as a direct child (e.g. the flag was inherited from an ancestor's
		// retryStrategy several levels up). FormulateRetryWorkflow must not panic in that case.
		wf := &wfv1.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "wf-with-orphaned-retried-flag",
				Labels: map[string]string{},
			},
			Status: wfv1.WorkflowStatus{
				Phase: wfv1.WorkflowFailed,
				Nodes: map[string]wfv1.NodeStatus{
					"wf-with-orphaned-retried-flag": {ID: "wf-with-orphaned-retried-flag", Name: "wf-with-orphaned-retried-flag", Phase: wfv1.NodeFailed, Type: wfv1.NodeTypeDAG, Children: []string{"orphan"}},
					"orphan":                        {ID: "orphan", Phase: wfv1.NodeFailed, Type: wfv1.NodeTypePod, BoundaryID: "wf-with-orphaned-retried-flag", NodeFlag: &wfv1.NodeFlag{Retried: true}},
				},
			},
		}
		_, err := wfClient.Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		require.NotPanics(t, func() {
			_, _, err = FormulateRetryWorkflow(ctx, wf, false, "", nil)
		})
		require.NoError(t, err)
	})
	t.Run("OverrideParams", func(t *testing.T) {
		wf := &wfv1.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "override-param-wf",
				Labels: map[string]string{},
			},
			Spec: wfv1.WorkflowSpec{Arguments: wfv1.Arguments{
				Parameters: []wfv1.Parameter{
					{Name: "message", Value: wfv1.AnyStringPtr("default")},
				},
			}},
			Status: wfv1.WorkflowStatus{
				Phase: wfv1.WorkflowFailed,
				Nodes: map[string]wfv1.NodeStatus{
					"override-param-wf": {ID: "override-param-wf", Name: "override-param-wf", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypeDAG},
				}},
		}
		wf, _, err := FormulateRetryWorkflow(logging.TestContext(t.Context()), wf, false, "", []string{"message=modified"})
		require.NoError(t, err)
		assert.Equal(t, "modified", wf.Spec.Arguments.Parameters[0].Value.String())
	})

	t.Run("OverrideParamsSubmitFromWfTmpl", func(t *testing.T) {
		wf := &wfv1.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "override-param-wf",
				Labels: map[string]string{},
			},
			Spec: wfv1.WorkflowSpec{Arguments: wfv1.Arguments{
				Parameters: []wfv1.Parameter{
					{Name: "message", Value: wfv1.AnyStringPtr("default")},
				},
			}},
			Status: wfv1.WorkflowStatus{
				Phase: wfv1.WorkflowFailed,
				Nodes: map[string]wfv1.NodeStatus{
					"override-param-wf": {ID: "override-param-wf", Name: "override-param-wf", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypeTaskGroup},
				},
				StoredWorkflowSpec: &wfv1.WorkflowSpec{Arguments: wfv1.Arguments{
					Parameters: []wfv1.Parameter{
						{Name: "message", Value: wfv1.AnyStringPtr("default")},
					}},
				}},
		}
		wf, _, err := FormulateRetryWorkflow(logging.TestContext(t.Context()), wf, false, "", []string{"message=modified"})
		require.NoError(t, err)
		assert.Equal(t, "modified", wf.Spec.Arguments.Parameters[0].Value.String())
		assert.Equal(t, "modified", wf.Status.StoredWorkflowSpec.Arguments.Parameters[0].Value.String())
	})

	t.Run("Fail on running workflow", func(t *testing.T) {
		wf := &wfv1.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "running-workflow-1",
				Labels: map[string]string{},
			},
			Status: wfv1.WorkflowStatus{
				Phase: wfv1.WorkflowRunning,
				Nodes: map[string]wfv1.NodeStatus{},
			},
		}
		_, err := wfClient.Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		_, _, err = FormulateRetryWorkflow(ctx, wf, false, "", nil)
		require.Error(t, err)
	})

	t.Run("Fail on pending workflow", func(t *testing.T) {
		wf := &wfv1.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "pending-workflow-1",
				Labels: map[string]string{},
			},
			Status: wfv1.WorkflowStatus{
				Phase: wfv1.WorkflowPending,
				Nodes: map[string]wfv1.NodeStatus{},
			},
		}
		_, err := wfClient.Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		_, _, err = FormulateRetryWorkflow(ctx, wf, false, "", nil)
		require.Error(t, err)
	})

	t.Run("Fail on successful workflow without restartSuccessful and nodeFieldSelector", func(t *testing.T) {
		wf := &wfv1.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "successful-workflow-1",
				Labels: map[string]string{},
			},
			Status: wfv1.WorkflowStatus{
				Phase: wfv1.WorkflowSucceeded,
				Nodes: map[string]wfv1.NodeStatus{
					"successful-workflow-1": {ID: "successful-workflow-1", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypeTaskGroup, Children: []string{"1"}},
					"1":                     {ID: "1", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypeTaskGroup, BoundaryID: "successful-workflow-1", Children: []string{"2"}},
					"2":                     {ID: "2", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypePod, BoundaryID: "1"}},
			},
		}
		_, err := wfClient.Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		_, _, err = FormulateRetryWorkflow(ctx, wf, false, "", nil)
		require.Error(t, err)
	})

	t.Run("Retry successful workflow with restartSuccessful and nodeFieldSelector", func(t *testing.T) {
		wf := &wfv1.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "successful-workflow-2",
				Labels: map[string]string{},
			},
			Status: wfv1.WorkflowStatus{
				Phase: wfv1.WorkflowSucceeded,
				Nodes: map[string]wfv1.NodeStatus{
					"successful-workflow-2": {ID: "successful-workflow-2", Name: "successful-workflow-2", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypeDAG, Children: []string{"1"}},
					"1":                     {ID: "1", Name: "1", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypeTaskGroup, BoundaryID: "successful-workflow-2", Children: []string{"2", "4"}},
					"2":                     {ID: "2", Name: "2", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypeTaskGroup, BoundaryID: "1", Children: []string{"3"}},
					"3":                     {ID: "3", Name: "3", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypePod, BoundaryID: "2"},
					"4":                     {ID: "4", Name: "4", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypePod, BoundaryID: "1"}},
			},
		}
		_, err := wfClient.Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		wf, _, err = FormulateRetryWorkflow(ctx, wf, true, "id=4", nil)
		require.NoError(t, err)
		// Node #4 is deleted and will be recreated so only 4 nodes left in wf.Status.Nodes
		require.Len(t, wf.Status.Nodes, 4)
		assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes["successful-workflow-2"].Phase)
		// The parent group nodes should be running.
		assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes["1"].Phase)
		assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes["2"].Phase)
		assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes["3"].Phase)
	})

	t.Run("Retry continue on failed workflow", func(t *testing.T) {
		wf := &wfv1.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "continue-on-failed-workflow",
				Labels: map[string]string{},
			},
			Status: wfv1.WorkflowStatus{
				Phase: wfv1.WorkflowFailed,
				Nodes: map[string]wfv1.NodeStatus{
					"continue-on-failed-workflow": {ID: "continue-on-failed-workflow", Name: "continue-on-failed-workflow", Phase: wfv1.NodeFailed, Type: wfv1.NodeTypeDAG, Children: []string{"1"}, OutboundNodes: []string{"3", "5"}},
					"1":                           {ID: "1", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypePod, BoundaryID: "continue-on-failed-workflow", Children: []string{"2", "4"}, Name: "node1"},
					"2":                           {ID: "2", Phase: wfv1.NodeFailed, Type: wfv1.NodeTypePod, BoundaryID: "continue-on-failed-workflow", Children: []string{"3"}, Name: "node2"},
					"3":                           {ID: "3", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypePod, BoundaryID: "continue-on-failed-workflow", Name: "node3"},
					"4":                           {ID: "4", Phase: wfv1.NodeFailed, Type: wfv1.NodeTypePod, BoundaryID: "continue-on-failed-workflow", Children: []string{"5"}, Name: "node4"},
					"5":                           {ID: "5", Phase: wfv1.NodeOmitted, Type: wfv1.NodeTypeSkipped, BoundaryID: "continue-on-failed-workflow", Name: "node5"}},
			},
		}
		_, err := wfClient.Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		wf, podsToDelete, err := FormulateRetryWorkflow(ctx, wf, false, "", nil)
		require.NoError(t, err)
		require.Len(t, wf.Status.Nodes, 4)
		assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes["1"].Phase)
		assert.Len(t, podsToDelete, 1)
	})

	t.Run("Retry continue on failed workflow with restartSuccessful and nodeFieldSelector", func(t *testing.T) {
		wf := &wfv1.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "continue-on-failed-workflow-2",
				Labels: map[string]string{},
			},
			Status: wfv1.WorkflowStatus{
				Phase: wfv1.WorkflowFailed,
				Nodes: map[string]wfv1.NodeStatus{
					"continue-on-failed-workflow-2": {ID: "continue-on-failed-workflow-2", Name: "continue-on-failed-workflow-2", Phase: wfv1.NodeFailed, Type: wfv1.NodeTypeDAG, Children: []string{"1"}, OutboundNodes: []string{"3", "5"}},
					"1":                             {ID: "1", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypePod, BoundaryID: "continue-on-failed-workflow-2", Children: []string{"2", "4"}, Name: "node1"},
					"2":                             {ID: "2", Phase: wfv1.NodeFailed, Type: wfv1.NodeTypePod, BoundaryID: "continue-on-failed-workflow-2", Children: []string{"3"}, Name: "node2"},
					"3":                             {ID: "3", Phase: wfv1.NodeSucceeded, Type: wfv1.NodeTypePod, BoundaryID: "continue-on-failed-workflow-2", Name: "node3"},
					"4":                             {ID: "4", Phase: wfv1.NodeFailed, Type: wfv1.NodeTypePod, BoundaryID: "continue-on-failed-workflow-2", Children: []string{"5"}, Name: "node4"},
					"5":                             {ID: "5", Phase: wfv1.NodeOmitted, Type: wfv1.NodeTypeSkipped, BoundaryID: "continue-on-failed-workflow-2", Name: "node5"}},
			},
		}
		_, err := wfClient.Create(ctx, wf, metav1.CreateOptions{})
		require.NoError(t, err)
		wf, podsToDelete, err := FormulateRetryWorkflow(ctx, wf, true, "id=3", nil)
		require.NoError(t, err)
		require.Len(t, wf.Status.Nodes, 2)
		assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes["1"].Phase)
		assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes["continue-on-failed-workflow-2"].Phase)
		assert.Len(t, podsToDelete, 3)
	})
}

func TestFromUnstructuredObj(t *testing.T) {
	un := &unstructured.Unstructured{}
	wfv1.MustUnmarshal([]byte(`apiVersion: argoproj.io/v1alpha1
kind: CronWorkflow
metadata:
  name: example-integers
spec:
  schedules:
    - "* * * * *"
  workflowSpec:
    entrypoint: whalesay
    templates:
      - name: whalesay
        inputs:
          parameters:
            - name: age
              value: 20
        container:
          image: my-image`), un)
	x := &wfv1.CronWorkflow{}
	err := FromUnstructuredObj(un, x)
	require.NoError(t, err)
}

func TestToUnstructured(t *testing.T) {
	un, err := ToUnstructured(&wfv1.Workflow{})
	require.NoError(t, err)
	gv := un.GetObjectKind().GroupVersionKind()
	assert.Equal(t, workflow.WorkflowKind, gv.Kind)
	assert.Equal(t, workflow.Group, gv.Group)
	assert.Equal(t, workflow.Version, gv.Version)
}

func TestGetTemplateFromNode(t *testing.T) {
	cases := []struct {
		inputNode            wfv1.NodeStatus
		expectedTemplateName string
	}{
		{
			inputNode: wfv1.NodeStatus{
				TemplateRef: &wfv1.TemplateRef{
					Name:         "foo-workflowtemplate",
					Template:     "foo-template",
					ClusterScope: false,
				},
				TemplateName: "",
			},
			expectedTemplateName: "foo-template",
		},
		{
			inputNode: wfv1.NodeStatus{
				TemplateRef:  nil,
				TemplateName: "bar-template",
			},
			expectedTemplateName: "bar-template",
		},
	}

	for _, tc := range cases {
		actual := GetTemplateFromNode(tc.inputNode)
		assert.Equal(t, tc.expectedTemplateName, actual)
	}
}

var retryWorkflowWithNestedDAGsWithSuspendNodes = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  annotations:
    workflows.argoproj.io/pod-name-format: v2
  creationTimestamp: "2022-09-02T14:52:10Z"
  generation: 37
  labels:
    workflows.argoproj.io/completed: "true"
    workflows.argoproj.io/phase: Failed
  name: fail-two-nested-dag-suspend
  namespace: argo
  resourceVersion: "218451"
  uid: ba03145e-b4db-46c9-96e6-8cc15bf81a79
spec:
  arguments: {}
  entrypoint: outer-dag
  templates:
  - dag:
      tasks:
      - arguments: {}
        name: dag1-step1
        template: gen-random-int-javascript
      - arguments: {}
        dependencies:
        - dag1-step1
        name: dag1-step2
        template: approve
      - arguments: {}
        dependencies:
        - dag1-step2
        name: dag1-step3-middle1
        template: middle-dag1
      - arguments: {}
        dependencies:
        - dag1-step2
        name: dag1-step3-middle2
        template: middle-dag2
      - arguments: {}
        dependencies:
        - dag1-step3-middle1
        - dag1-step3-middle2
        name: dag1-step4
        template: approve
      - arguments: {}
        dependencies:
        - dag1-step4
        name: dag1-step5-tofail
        template: node-to-fail
    inputs: {}
    metadata: {}
    name: outer-dag
    outputs: {}
  - dag:
      tasks:
      - arguments: {}
        name: dag2-branch1-step1
        template: approve
      - arguments: {}
        dependencies:
        - dag2-branch1-step1
        name: dag2-branch1-step2
        template: inner-dag-1
    inputs: {}
    metadata: {}
    name: middle-dag1
    outputs: {}
  - dag:
      tasks:
      - arguments: {}
        name: dag2-branch2-step1
        template: inner-dag-1
      - arguments: {}
        dependencies:
        - dag2-branch2-step1
        name: dag2-branch2-step2
        template: approve
    inputs: {}
    metadata: {}
    name: middle-dag2
    outputs: {}
  - dag:
      tasks:
      - arguments: {}
        name: dag3-step1
        template: approve
      - arguments: {}
        dependencies:
        - dag3-step1
        name: dag3-step2
        template: gen-random-int-javascript
      - arguments: {}
        dependencies:
        - dag3-step2
        name: dag3-step3
        template: gen-random-int-javascript
    inputs: {}
    metadata: {}
    name: inner-dag-1
    outputs: {}
  - inputs: {}
    metadata: {}
    name: gen-random-int-javascript
    outputs: {}
    script:
      command:
      - node
      image: node:9.1-alpine
      name: ""
      resources: {}
      source: |
        var rand = Math.floor(Math.random() * 100);
        console.log(rand);
  - container:
      args:
      - exit 1
      command:
      - sh
      - -c
      image: alpine:3.23
      name: ""
      resources: {}
    inputs: {}
    metadata: {}
    name: node-to-fail
    outputs: {}
  - inputs: {}
    metadata: {}
    name: approve
    outputs: {}
    suspend:
      duration: "1"
status:
  artifactGCStatus:
    notSpecified: true
  artifactRepositoryRef:
    artifactRepository: {}
    default: true
  conditions:
  - status: "False"
    type: PodRunning
  - status: "True"
    type: Completed
  finishedAt: "2022-09-02T14:56:56Z"
  nodes:
    fail-two-nested-dag-suspend:
      children:
      - fail-two-nested-dag-suspend-1199792179
      displayName: fail-two-nested-dag-suspend
      finishedAt: "2022-09-02T14:56:56Z"
      id: fail-two-nested-dag-suspend
      name: fail-two-nested-dag-suspend
      outboundNodes:
      - fail-two-nested-dag-suspend-2528852583
      phase: Failed
      progress: 11/12
      resourcesDuration:
        cpu: 18
        memory: 18
      startedAt: "2022-09-02T14:56:23Z"
      templateName: outer-dag
      templateScope: local/fail-two-nested-dag-suspend
      type: DAG
    fail-two-nested-dag-suspend-437639056:
      boundaryID: fail-two-nested-dag-suspend-1841799687
      children:
      - fail-two-nested-dag-suspend-1250125036
      displayName: dag3-step3
      finishedAt: "2022-09-02T14:53:32Z"
      hostNodeName: k3d-k3s-default-server-0
      id: fail-two-nested-dag-suspend-437639056
      name: fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step3
      outputs:
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 3
        memory: 3
      startedAt: "2022-09-02T14:53:29Z"
      templateName: gen-random-int-javascript
      templateScope: local/fail-two-nested-dag-suspend
      type: Pod
    fail-two-nested-dag-suspend-454416675:
      boundaryID: fail-two-nested-dag-suspend-1841799687
      children:
      - fail-two-nested-dag-suspend-437639056
      displayName: dag3-step2
      finishedAt: "2022-09-02T14:53:22Z"
      hostNodeName: k3d-k3s-default-server-0
      id: fail-two-nested-dag-suspend-454416675
      name: fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step2
      outputs:
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 3
        memory: 3
      startedAt: "2022-09-02T14:53:19Z"
      templateName: gen-random-int-javascript
      templateScope: local/fail-two-nested-dag-suspend
      type: Pod
    fail-two-nested-dag-suspend-471194294:
      boundaryID: fail-two-nested-dag-suspend-1841799687
      children:
      - fail-two-nested-dag-suspend-454416675
      displayName: dag3-step1
      finishedAt: "2022-09-02T14:53:19Z"
      id: fail-two-nested-dag-suspend-471194294
      name: fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step1
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 9
        memory: 9
      startedAt: "2022-09-02T14:53:18Z"
      templateName: approve
      templateScope: local/fail-two-nested-dag-suspend
      type: Suspend
    fail-two-nested-dag-suspend-476458868:
      boundaryID: fail-two-nested-dag-suspend-2864264609
      children:
      - fail-two-nested-dag-suspend-2781431063
      displayName: dag2-branch2-step1
      finishedAt: "2022-09-02T14:56:44Z"
      id: fail-two-nested-dag-suspend-476458868
      name: fail-two-nested-dag-suspend.dag1-step3-middle2.dag2-branch2-step1
      outboundNodes:
      - fail-two-nested-dag-suspend-2814986301
      phase: Succeeded
      progress: 5/6
      resourcesDuration:
        cpu: 9
        memory: 9
      startedAt: "2022-09-02T14:56:23Z"
      templateName: inner-dag-1
      templateScope: local/fail-two-nested-dag-suspend
      type: DAG
    fail-two-nested-dag-suspend-526791725:
      boundaryID: fail-two-nested-dag-suspend-2864264609
      children:
      - fail-two-nested-dag-suspend-1250125036
      displayName: dag2-branch2-step2
      finishedAt: "2022-09-02T14:56:45Z"
      id: fail-two-nested-dag-suspend-526791725
      name: fail-two-nested-dag-suspend.dag1-step3-middle2.dag2-branch2-step2
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 3
        memory: 3
      startedAt: "2022-09-02T14:56:44Z"
      templateName: approve
      templateScope: local/fail-two-nested-dag-suspend
      type: Suspend
    fail-two-nested-dag-suspend-1199792179:
      boundaryID: fail-two-nested-dag-suspend
      children:
      - fail-two-nested-dag-suspend-1216569798
      displayName: dag1-step1
      finishedAt: "2022-09-02T14:52:14Z"
      hostNodeName: k3d-k3s-default-server-0
      id: fail-two-nested-dag-suspend-1199792179
      name: fail-two-nested-dag-suspend.dag1-step1
      outputs:
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 3
        memory: 3
      startedAt: "2022-09-02T14:52:10Z"
      templateName: gen-random-int-javascript
      templateScope: local/fail-two-nested-dag-suspend
      type: Pod
    fail-two-nested-dag-suspend-1216569798:
      boundaryID: fail-two-nested-dag-suspend
      children:
      - fail-two-nested-dag-suspend-2813931752
      - fail-two-nested-dag-suspend-2864264609
      displayName: dag1-step2
      finishedAt: "2022-09-02T14:52:21Z"
      id: fail-two-nested-dag-suspend-1216569798
      name: fail-two-nested-dag-suspend.dag1-step2
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 15
        memory: 15
      startedAt: "2022-09-02T14:52:20Z"
      templateName: approve
      templateScope: local/fail-two-nested-dag-suspend
      type: Suspend
    fail-two-nested-dag-suspend-1250125036:
      boundaryID: fail-two-nested-dag-suspend
      children:
      - fail-two-nested-dag-suspend-2528852583
      displayName: dag1-step4
      finishedAt: "2022-09-02T14:56:46Z"
      id: fail-two-nested-dag-suspend-1250125036
      name: fail-two-nested-dag-suspend.dag1-step4
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 3
        memory: 3
      startedAt: "2022-09-02T14:56:45Z"
      templateName: approve
      templateScope: local/fail-two-nested-dag-suspend
      type: Suspend
    fail-two-nested-dag-suspend-1841799687:
      boundaryID: fail-two-nested-dag-suspend-2813931752
      children:
      - fail-two-nested-dag-suspend-471194294
      displayName: dag2-branch1-step2
      finishedAt: "2022-09-02T14:53:39Z"
      id: fail-two-nested-dag-suspend-1841799687
      name: fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2
      outboundNodes:
      - fail-two-nested-dag-suspend-437639056
      phase: Succeeded
      progress: 4/5
      resourcesDuration:
        cpu: 9
        memory: 9
      startedAt: "2022-09-02T14:53:18Z"
      templateName: inner-dag-1
      templateScope: local/fail-two-nested-dag-suspend
      type: DAG
    fail-two-nested-dag-suspend-1858577306:
      boundaryID: fail-two-nested-dag-suspend-2813931752
      children:
      - fail-two-nested-dag-suspend-1841799687
      displayName: dag2-branch1-step1
      finishedAt: "2022-09-02T14:52:22Z"
      id: fail-two-nested-dag-suspend-1858577306
      name: fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step1
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 9
        memory: 9
      startedAt: "2022-09-02T14:52:21Z"
      templateName: approve
      templateScope: local/fail-two-nested-dag-suspend
      type: Suspend
    fail-two-nested-dag-suspend-2528852583:
      boundaryID: fail-two-nested-dag-suspend
      displayName: dag1-step5-tofail
      finishedAt: "2022-09-02T14:56:48Z"
      hostNodeName: k3d-k3s-default-server-0
      id: fail-two-nested-dag-suspend-2528852583
      message: Error (exit code 1)
      name: fail-two-nested-dag-suspend.dag1-step5-tofail
      outputs:
        exitCode: "1"
      phase: Failed
      progress: 0/1
      resourcesDuration:
        cpu: 3
        memory: 3
      startedAt: "2022-09-02T14:56:46Z"
      templateName: node-to-fail
      templateScope: local/fail-two-nested-dag-suspend
      type: Pod
    fail-two-nested-dag-suspend-2781431063:
      boundaryID: fail-two-nested-dag-suspend-476458868
      children:
      - fail-two-nested-dag-suspend-2798208682
      displayName: dag3-step1
      finishedAt: "2022-09-02T14:56:24Z"
      id: fail-two-nested-dag-suspend-2781431063
      name: fail-two-nested-dag-suspend.dag1-step3-middle2.dag2-branch2-step1.dag3-step1
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 9
        memory: 9
      startedAt: "2022-09-02T14:56:23Z"
      templateName: approve
      templateScope: local/fail-two-nested-dag-suspend
      type: Suspend
    fail-two-nested-dag-suspend-2798208682:
      boundaryID: fail-two-nested-dag-suspend-476458868
      children:
      - fail-two-nested-dag-suspend-2814986301
      displayName: dag3-step2
      finishedAt: "2022-09-02T14:56:27Z"
      hostNodeName: k3d-k3s-default-server-0
      id: fail-two-nested-dag-suspend-2798208682
      name: fail-two-nested-dag-suspend.dag1-step3-middle2.dag2-branch2-step1.dag3-step2
      outputs:
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 3
        memory: 3
      startedAt: "2022-09-02T14:56:24Z"
      templateName: gen-random-int-javascript
      templateScope: local/fail-two-nested-dag-suspend
      type: Pod
    fail-two-nested-dag-suspend-2813931752:
      boundaryID: fail-two-nested-dag-suspend
      children:
      - fail-two-nested-dag-suspend-1858577306
      displayName: dag1-step3-middle1
      finishedAt: "2022-09-02T14:53:39Z"
      id: fail-two-nested-dag-suspend-2813931752
      name: fail-two-nested-dag-suspend.dag1-step3-middle1
      outboundNodes:
      - fail-two-nested-dag-suspend-437639056
      phase: Succeeded
      progress: 5/6
      resourcesDuration:
        cpu: 9
        memory: 9
      startedAt: "2022-09-02T14:53:18Z"
      templateName: middle-dag1
      templateScope: local/fail-two-nested-dag-suspend
      type: DAG
    fail-two-nested-dag-suspend-2814986301:
      boundaryID: fail-two-nested-dag-suspend-476458868
      children:
      - fail-two-nested-dag-suspend-526791725
      displayName: dag3-step3
      finishedAt: "2022-09-02T14:56:36Z"
      hostNodeName: k3d-k3s-default-server-0
      id: fail-two-nested-dag-suspend-2814986301
      name: fail-two-nested-dag-suspend.dag1-step3-middle2.dag2-branch2-step1.dag3-step3
      outputs:
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 3
        memory: 3
      startedAt: "2022-09-02T14:56:34Z"
      templateName: gen-random-int-javascript
      templateScope: local/fail-two-nested-dag-suspend
      type: Pod
    fail-two-nested-dag-suspend-2864264609:
      boundaryID: fail-two-nested-dag-suspend
      children:
      - fail-two-nested-dag-suspend-476458868
      displayName: dag1-step3-middle2
      finishedAt: "2022-09-02T14:56:45Z"
      id: fail-two-nested-dag-suspend-2864264609
      name: fail-two-nested-dag-suspend.dag1-step3-middle2
      outboundNodes:
      - fail-two-nested-dag-suspend-526791725
      phase: Succeeded
      progress: 5/6
      resourcesDuration:
        cpu: 9
        memory: 9
      startedAt: "2022-09-02T14:56:23Z"
      templateName: middle-dag2
      templateScope: local/fail-two-nested-dag-suspend
      type: DAG
  phase: Failed
  progress: 11/12
  resourcesDuration:
    cpu: 18
    memory: 18
  startedAt: "2022-09-02T14:56:23Z"
`

func TestRetryWorkflowWithNestedDAGsWithSuspendNodes(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(retryWorkflowWithNestedDAGsWithSuspendNodes)

	// Retry top individual pod node
	wf, podsToDelete, err := FormulateRetryWorkflow(ctx, wf, true, "name=fail-two-nested-dag-suspend.dag1-step1", nil)
	require.NoError(t, err)
	assert.Len(t, wf.Status.Nodes, 1)
	assert.Len(t, podsToDelete, 6)

	// Retry top individual suspend node
	wf = wfv1.MustUnmarshalWorkflow(retryWorkflowWithNestedDAGsWithSuspendNodes)
	wf, podsToDelete, err = FormulateRetryWorkflow(ctx, wf, true, "name=fail-two-nested-dag-suspend.dag1-step2", nil)
	require.NoError(t, err)
	require.Len(t, wf.Status.Nodes, 2)
	assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes["fail-two-nested-dag-suspend"].Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step1").Phase)
	assert.Len(t, podsToDelete, 5)

	// Retry the starting on first DAG in one of the branches
	wf = wfv1.MustUnmarshalWorkflow(retryWorkflowWithNestedDAGsWithSuspendNodes)
	wf, podsToDelete, err = FormulateRetryWorkflow(ctx, wf, true, "name=fail-two-nested-dag-suspend.dag1-step3-middle2", nil)
	require.NoError(t, err)

	assert.Len(t, wf.Status.Nodes, 9)
	assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes["fail-two-nested-dag-suspend"].Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step2").Phase)
	// All nodes in the other branch remains succeeded
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step2").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step3").Phase)
	assert.Len(t, podsToDelete, 3)

	// Retry the starting on second DAG in one of the branches
	wf = wfv1.MustUnmarshalWorkflow(retryWorkflowWithNestedDAGsWithSuspendNodes)
	wf, podsToDelete, err = FormulateRetryWorkflow(ctx, wf, true, "name=fail-two-nested-dag-suspend.dag1-step3-middle2.dag2-branch2-step1", nil)
	require.NoError(t, err)
	assert.Len(t, wf.Status.Nodes, 10)
	assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes["fail-two-nested-dag-suspend"].Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step2").Phase)
	// All nodes in the other branch remains succeeded
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step2").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step3").Phase)
	// The nodes in the retrying branch are reset
	assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle2").Phase)
	assert.Len(t, podsToDelete, 3)

	// Retry the first individual node (suspended node) connecting to the second DAG in one of the branches
	wf = wfv1.MustUnmarshalWorkflow(retryWorkflowWithNestedDAGsWithSuspendNodes)
	wf, podsToDelete, err = FormulateRetryWorkflow(ctx, wf, true, "name=fail-two-nested-dag-suspend.dag1-step3-middle2.dag2-branch2-step1.dag3-step1", nil)
	require.NoError(t, err)
	assert.Len(t, wf.Status.Nodes, 11)
	assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes["fail-two-nested-dag-suspend"].Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step2").Phase)
	// All nodes in the other branch remains succeeded
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step2").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step3").Phase)
	// The nodes in the retrying branch are reset (parent DAGs are marked as running)
	assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle2").Phase)
	assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle2.dag2-branch2-step1").Phase)
	assert.Len(t, podsToDelete, 3)

	// Retry the second individual node (pod node) connecting to the second DAG in one of the branches
	wf = wfv1.MustUnmarshalWorkflow(retryWorkflowWithNestedDAGsWithSuspendNodes)
	wf, podsToDelete, err = FormulateRetryWorkflow(ctx, wf, true, "name=fail-two-nested-dag-suspend.dag1-step3-middle2.dag2-branch2-step1.dag3-step2", nil)
	require.NoError(t, err)
	assert.Len(t, wf.Status.Nodes, 12)
	assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes["fail-two-nested-dag-suspend"].Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step2").Phase)
	// All nodes in the other branch remains succeeded
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step2").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step3").Phase)
	// The nodes in the retrying branch are reset (parent DAGs are marked as running)
	assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle2").Phase)
	assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle2.dag2-branch2-step1").Phase)
	// The suspended node remains succeeded
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle2.dag2-branch2-step1.dag3-step1").Phase)
	assert.Len(t, podsToDelete, 3)

	// Retry the third individual node (pod node) connecting to the second DAG in one of the branches
	wf = wfv1.MustUnmarshalWorkflow(retryWorkflowWithNestedDAGsWithSuspendNodes)
	wf, podsToDelete, err = FormulateRetryWorkflow(ctx, wf, true, "name=fail-two-nested-dag-suspend.dag1-step3-middle2.dag2-branch2-step1.dag3-step3", nil)
	require.NoError(t, err)
	assert.Len(t, wf.Status.Nodes, 13)
	assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes["fail-two-nested-dag-suspend"].Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step2").Phase)
	// All nodes in the other branch remains succeeded
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step2").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step3").Phase)
	// The nodes in the retrying branch are reset (parent DAGs are marked as running)
	assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle2").Phase)
	assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle2.dag2-branch2-step1").Phase)
	// The suspended node remains succeeded
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle2.dag2-branch2-step1.dag3-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle2.dag2-branch2-step1.dag3-step2").Phase)
	assert.Len(t, podsToDelete, 2)

	// Retry the last individual node (suspend node) connecting to the second DAG in one of the branches
	wf = wfv1.MustUnmarshalWorkflow(retryWorkflowWithNestedDAGsWithSuspendNodes)
	wf, podsToDelete, err = FormulateRetryWorkflow(ctx, wf, true, "name=fail-two-nested-dag-suspend.dag1-step3-middle2.dag2-branch2-step2", nil)
	require.NoError(t, err)
	assert.Len(t, wf.Status.Nodes, 14)
	assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes["fail-two-nested-dag-suspend"].Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step2").Phase)
	// All nodes in the other branch remains succeeded
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step2").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle1.dag2-branch1-step2.dag3-step3").Phase)
	// The nodes in the retrying branch are reset (parent DAGs are marked as running)
	assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle2").Phase)
	assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle2.dag2-branch2-step1").Phase)
	// The suspended node remains succeeded
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle2.dag2-branch2-step1.dag3-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step3-middle2.dag2-branch2-step1.dag3-step2").Phase)
	assert.Len(t, podsToDelete, 1)

	// Retry the node that connects the two branches
	wf = wfv1.MustUnmarshalWorkflow(retryWorkflowWithNestedDAGsWithSuspendNodes)
	wf, podsToDelete, err = FormulateRetryWorkflow(ctx, wf, true, "name=fail-two-nested-dag-suspend.dag1-step4", nil)
	require.NoError(t, err)
	assert.Len(t, wf.Status.Nodes, 15)
	assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes["fail-two-nested-dag-suspend"].Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step2").Phase)
	assert.Len(t, podsToDelete, 1)

	// Retry the last node (failing node)
	wf = wfv1.MustUnmarshalWorkflow(retryWorkflowWithNestedDAGsWithSuspendNodes)
	wf, podsToDelete, err = FormulateRetryWorkflow(ctx, wf, true, "name=fail-two-nested-dag-suspend.dag1-step5-tofail", nil)
	require.NoError(t, err)
	assert.Len(t, wf.Status.Nodes, 16)
	assert.Equal(t, wfv1.NodeRunning, wf.Status.Nodes["fail-two-nested-dag-suspend"].Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step1").Phase)
	assert.Equal(t, wfv1.NodeSucceeded, wf.Status.Nodes.FindByName("fail-two-nested-dag-suspend.dag1-step2").Phase)
	assert.Len(t, podsToDelete, 1)
}

const stepsRetryFormulate = `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  annotations:
    workflows.argoproj.io/pod-name-format: v2
  creationTimestamp: "2024-09-19T02:41:51Z"
  generateName: steps-
  generation: 29
  labels:
    workflows.argoproj.io/completed: "true"
    workflows.argoproj.io/phase: Succeeded
  name: steps-4k5vn
  namespace: argo
  resourceVersion: "50080"
  uid: 0e7608c7-4555-46a4-8697-3be04eec428b
spec:
  activeDeadlineSeconds: 300
  arguments: {}
  entrypoint: hello-hello-hello
  podSpecPatch: |
    terminationGracePeriodSeconds: 3
  templates:
  - inputs: {}
    metadata: {}
    name: hello-hello-hello
    outputs: {}
    steps:
    - - arguments:
          parameters:
          - name: message
            value: hello1
        name: hello1
        template: whalesay
    - - arguments:
          parameters:
          - name: message
            value: hello2a
        name: hello2a
        template: whalesay
      - arguments:
          parameters:
          - name: message
            value: hello2b
        name: hello2b
        template: whalesay
  - container:
      args:
      - '{{inputs.parameters.message}}'
      command:
      - cowsay
      image: docker/whalesay
      name: ""
      resources: {}
    inputs:
      parameters:
      - name: message
    metadata: {}
    name: whalesay
    outputs: {}
status:
  artifactGCStatus:
    notSpecified: true
  artifactRepositoryRef:
    artifactRepository:
      archiveLogs: true
      s3:
        accessKeySecret:
          key: accesskey
          name: my-minio-cred
        bucket: my-bucket
        endpoint: minio:9000
        insecure: true
        secretKeySecret:
          key: secretkey
          name: my-minio-cred
    configMap: artifact-repositories
    key: default-v1
    namespace: argo
  conditions:
  - status: "False"
    type: PodRunning
  - status: "True"
    type: Completed
  finishedAt: "2024-09-19T02:43:44Z"
  nodes:
    steps-4k5vn:
      children:
      - steps-4k5vn-899690889
      displayName: steps-4k5vn
      finishedAt: "2024-09-19T02:43:44Z"
      id: steps-4k5vn
      name: steps-4k5vn
      outboundNodes:
      - steps-4k5vn-2627784879
      - steps-4k5vn-2644562498
      phase: Succeeded
      progress: 3/3
      resourcesDuration:
        cpu: 1
        memory: 22
      startedAt: "2024-09-19T02:43:30Z"
      templateName: hello-hello-hello
      templateScope: local/steps-4k5vn
      type: Steps
    steps-4k5vn-899690889:
      boundaryID: steps-4k5vn
      children:
      - steps-4k5vn-1044844302
      displayName: '[0]'
      finishedAt: "2024-09-19T02:42:12Z"
      id: steps-4k5vn-899690889
      name: steps-4k5vn[0]
      nodeFlag: {}
      phase: Succeeded
      progress: 3/3
      resourcesDuration:
        cpu: 1
        memory: 22
      startedAt: "2024-09-19T02:41:51Z"
      templateScope: local/steps-4k5vn
      type: StepGroup
    steps-4k5vn-1044844302:
      boundaryID: steps-4k5vn
      children:
      - steps-4k5vn-4053927188
      displayName: hello1
      finishedAt: "2024-09-19T02:42:09Z"
      hostNodeName: k3d-k3s-default-server-0
      id: steps-4k5vn-1044844302
      inputs:
        parameters:
        - name: message
          value: hello1
      name: steps-4k5vn[0].hello1
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: steps-4k5vn/steps-4k5vn-whalesay-1044844302/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 1
        memory: 11
      startedAt: "2024-09-19T02:41:51Z"
      templateName: whalesay
      templateScope: local/steps-4k5vn
      type: Pod
    steps-4k5vn-2627784879:
      boundaryID: steps-4k5vn
      displayName: hello2a
      finishedAt: "2024-09-19T02:43:39Z"
      hostNodeName: k3d-k3s-default-server-0
      id: steps-4k5vn-2627784879
      inputs:
        parameters:
        - name: message
          value: hello2a
      name: steps-4k5vn[1].hello2a
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: steps-4k5vn/steps-4k5vn-whalesay-2627784879/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 5
      startedAt: "2024-09-19T02:43:30Z"
      templateName: whalesay
      templateScope: local/steps-4k5vn
      type: Pod
    steps-4k5vn-2644562498:
      boundaryID: steps-4k5vn
      displayName: hello2b
      finishedAt: "2024-09-19T02:43:41Z"
      hostNodeName: k3d-k3s-default-server-0
      id: steps-4k5vn-2644562498
      inputs:
        parameters:
        - name: message
          value: hello2b
      name: steps-4k5vn[1].hello2b
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: steps-4k5vn/steps-4k5vn-whalesay-2644562498/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 6
      startedAt: "2024-09-19T02:43:30Z"
      templateName: whalesay
      templateScope: local/steps-4k5vn
      type: Pod
    steps-4k5vn-4053927188:
      boundaryID: steps-4k5vn
      children:
      - steps-4k5vn-2627784879
      - steps-4k5vn-2644562498
      displayName: '[1]'
      finishedAt: "2024-09-19T02:43:44Z"
      id: steps-4k5vn-4053927188
      name: steps-4k5vn[1]
      nodeFlag: {}
      phase: Succeeded
      progress: 2/2
      resourcesDuration:
        cpu: 0
        memory: 11
      startedAt: "2024-09-19T02:43:30Z"
      templateScope: local/steps-4k5vn
      type: StepGroup
  phase: Succeeded
  progress: 3/3
  resourcesDuration:
    cpu: 1
    memory: 22
  startedAt: "2024-09-19T02:43:30Z"
  taskResultsCompletionStatus:
    steps-4k5vn-1044844302: true
    steps-4k5vn-2627784879: true
    steps-4k5vn-2644562498: true

`

func TestStepsRetryWorkflow(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	wf := wfv1.MustUnmarshalWorkflow(stepsRetryFormulate)
	selectorStr := "id=steps-4k5vn-2627784879"

	running := map[string]bool{
		"steps-4k5vn-4053927188": true,
		"steps-4k5vn":            true,
	}

	deleted := map[string]bool{
		"steps-4k5vn-2627784879": true,
	}

	succeeded := make(map[string]bool)

	for _, node := range wf.Status.Nodes {
		_, inRunning := running[node.ID]
		_, inDeleted := deleted[node.ID]
		if !inRunning && !inDeleted {
			succeeded[node.ID] = true
		}
	}
	newWf, podsToDelete, err := FormulateRetryWorkflow(logging.TestContext(t.Context()), wf, true, selectorStr, []string{})
	require.NoError(err)
	assert.Len(podsToDelete, 1)
	assert.Len(newWf.Status.Nodes, 5)

	for _, node := range newWf.Status.Nodes {
		if _, ok := running[node.ID]; ok {
			assert.Equal(wfv1.NodeRunning, node.Phase)
		}
		if _, ok := succeeded[node.ID]; ok {
			assert.Equal(wfv1.NodeSucceeded, node.Phase)
		}
	}
}

func TestDagConversion(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	wf := wfv1.MustUnmarshalWorkflow(stepsRetryFormulate)

	nodes, err := newWorkflowsDag(wf)
	require.NoError(err)
	assert.Len(nodes, len(wf.Status.Nodes))

	numNilParent := 0
	for _, n := range nodes {
		if n.parent == nil {
			numNilParent++
		}
	}
	assert.Equal(1, numNilParent)
}

const dagDiamondRetry = `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  annotations:
    workflows.argoproj.io/pod-name-format: v2
  creationTimestamp: "2024-10-01T04:27:23Z"
  generateName: dag-diamond-
  generation: 16
  labels:
    workflows.argoproj.io/completed: "true"
    workflows.argoproj.io/phase: Succeeded
  name: dag-diamond-82q7s
  namespace: argo
  resourceVersion: "4633"
  uid: dd3d2674-43d8-446a-afdf-17ec95afade2
spec:
  activeDeadlineSeconds: 300
  arguments: {}
  entrypoint: diamond
  podSpecPatch: |
    terminationGracePeriodSeconds: 3
  templates:
  - dag:
      tasks:
      - arguments:
          parameters:
          - name: message
            value: A
        name: A
        template: echo
      - arguments:
          parameters:
          - name: message
            value: B
        depends: A
        name: B
        template: echo
      - arguments:
          parameters:
          - name: message
            value: C
        depends: A
        name: C
        template: echo
      - arguments:
          parameters:
          - name: message
            value: D
        depends: B && C
        name: D
        template: echo
    inputs: {}
    metadata: {}
    name: diamond
    outputs: {}
  - container:
      command:
      - echo
      - '{{inputs.parameters.message}}'
      image: alpine:3.23
      name: ""
      resources: {}
    inputs:
      parameters:
      - name: message
    metadata: {}
    name: echo
    outputs: {}
status:
  artifactGCStatus:
    notSpecified: true
  artifactRepositoryRef:
    artifactRepository:
      archiveLogs: true
      s3:
        accessKeySecret:
          key: accesskey
          name: my-minio-cred
        bucket: my-bucket
        endpoint: minio:9000
        insecure: true
        secretKeySecret:
          key: secretkey
          name: my-minio-cred
    configMap: artifact-repositories
    key: default-v1
    namespace: argo
  conditions:
  - status: "False"
    type: PodRunning
  - status: "True"
    type: Completed
  finishedAt: "2024-10-01T04:27:42Z"
  nodes:
    dag-diamond-82q7s:
      children:
      - dag-diamond-82q7s-1310542453
      displayName: dag-diamond-82q7s
      finishedAt: "2024-10-01T04:27:42Z"
      id: dag-diamond-82q7s
      name: dag-diamond-82q7s
      outboundNodes:
      - dag-diamond-82q7s-1226654358
      phase: Succeeded
      progress: 4/4
      resourcesDuration:
        cpu: 0
        memory: 8
      startedAt: "2024-10-01T04:27:23Z"
      templateName: diamond
      templateScope: local/dag-diamond-82q7s
      type: DAG
    dag-diamond-82q7s-1226654358:
      boundaryID: dag-diamond-82q7s
      displayName: D
      finishedAt: "2024-10-01T04:27:39Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-diamond-82q7s-1226654358
      inputs:
        parameters:
        - name: message
          value: D
      name: dag-diamond-82q7s.D
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-diamond-82q7s/dag-diamond-82q7s-echo-1226654358/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-01T04:27:36Z"
      templateName: echo
      templateScope: local/dag-diamond-82q7s
      type: Pod
    dag-diamond-82q7s-1260209596:
      boundaryID: dag-diamond-82q7s
      children:
      - dag-diamond-82q7s-1226654358
      displayName: B
      finishedAt: "2024-10-01T04:27:33Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-diamond-82q7s-1260209596
      inputs:
        parameters:
        - name: message
          value: B
      name: dag-diamond-82q7s.B
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-diamond-82q7s/dag-diamond-82q7s-echo-1260209596/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-01T04:27:30Z"
      templateName: echo
      templateScope: local/dag-diamond-82q7s
      type: Pod
    dag-diamond-82q7s-1276987215:
      boundaryID: dag-diamond-82q7s
      children:
      - dag-diamond-82q7s-1226654358
      displayName: C
      finishedAt: "2024-10-01T04:27:33Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-diamond-82q7s-1276987215
      inputs:
        parameters:
        - name: message
          value: C
      name: dag-diamond-82q7s.C
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-diamond-82q7s/dag-diamond-82q7s-echo-1276987215/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-01T04:27:30Z"
      templateName: echo
      templateScope: local/dag-diamond-82q7s
      type: Pod
    dag-diamond-82q7s-1310542453:
      boundaryID: dag-diamond-82q7s
      children:
      - dag-diamond-82q7s-1260209596
      - dag-diamond-82q7s-1276987215
      displayName: A
      finishedAt: "2024-10-01T04:27:27Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-diamond-82q7s-1310542453
      inputs:
        parameters:
        - name: message
          value: A
      name: dag-diamond-82q7s.A
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-diamond-82q7s/dag-diamond-82q7s-echo-1310542453/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-01T04:27:23Z"
      templateName: echo
      templateScope: local/dag-diamond-82q7s
      type: Pod
  phase: Succeeded
  progress: 4/4
  resourcesDuration:
    cpu: 0
    memory: 8
  startedAt: "2024-10-01T04:27:23Z"
  taskResultsCompletionStatus:
    dag-diamond-82q7s-1226654358: true
    dag-diamond-82q7s-1260209596: true
    dag-diamond-82q7s-1276987215: true
    dag-diamond-82q7s-1310542453: true

`

func TestDAGDiamondRetryWorkflow(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	wf := wfv1.MustUnmarshalWorkflow(dagDiamondRetry)
	selectorStr := "id=dag-diamond-82q7s-1260209596"

	running := map[string]bool{
		"dag-diamond-82q7s": true,
	}

	deleted := map[string]bool{
		"dag-diamond-82q7s-1226654358": true,
	}

	succeeded := make(map[string]bool)

	for _, node := range wf.Status.Nodes {
		_, inRunning := running[node.ID]
		_, inDeleted := deleted[node.ID]
		if !inRunning && !inDeleted {
			succeeded[node.ID] = true
		}
	}
	newWf, podsToDelete, err := FormulateRetryWorkflow(logging.TestContext(t.Context()), wf, true, selectorStr, []string{})

	require.NoError(err)
	assert.Len(podsToDelete, 2)
	assert.Len(newWf.Status.Nodes, 3)

	for _, node := range newWf.Status.Nodes {
		if _, ok := running[node.ID]; ok {
			assert.Equal(wfv1.NodeRunning, node.Phase)
		}
		if _, ok := succeeded[node.ID]; ok {
			assert.Equal(wfv1.NodeSucceeded, node.Phase)
		}
	}
}

const onExitWorkflowRetry = `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  annotations:
    workflows.argoproj.io/pod-name-format: v2
  creationTimestamp: "2024-10-02T05:54:00Z"
  generateName: work-avoidance-
  generation: 25
  labels:
    workflows.argoproj.io/completed: "true"
    workflows.argoproj.io/phase: Succeeded
    workflows.argoproj.io/resubmitted-from-workflow: work-avoidance-xghlj
  name: work-avoidance-trkkq
  namespace: argo
  resourceVersion: "2661"
  uid: 0271624e-0096-428a-81da-643dbbd69440
spec:
  activeDeadlineSeconds: 300
  arguments: {}
  entrypoint: main
  onExit: save-markers
  podSpecPatch: |
    terminationGracePeriodSeconds: 3
  templates:
  - inputs: {}
    metadata: {}
    name: main
    outputs: {}
    steps:
    - - arguments: {}
        name: load-markers
        template: load-markers
    - - arguments:
          parameters:
          - name: num
            value: '{{item}}'
        name: echo
        template: echo
        withSequence:
          count: "3"
  - container:
      command:
      - mkdir
      - -p
      - /work/markers
      image: docker/whalesay:latest
      name: ""
      resources: {}
      volumeMounts:
      - mountPath: /work
        name: work
    inputs:
      artifacts:
      - name: markers
        optional: true
        path: /work/markers
        s3:
          accessKeySecret:
            key: accesskey
            name: my-minio-cred
          bucket: my-bucket
          endpoint: minio:9000
          insecure: true
          key: work-avoidance-markers
          secretKeySecret:
            key: secretkey
            name: my-minio-cred
    metadata: {}
    name: load-markers
    outputs: {}
  - inputs:
      parameters:
      - name: num
    metadata: {}
    name: echo
    outputs: {}
    script:
      command:
      - bash
      - -eux
      image: docker/whalesay:latest
      name: ""
      resources: {}
      source: |
        marker=/work/markers/$(date +%Y-%m-%d)-echo-{{inputs.parameters.num}}
        if [ -e  ${marker} ]; then
          echo "work already done"
          exit 0
        fi
        echo "working very hard"
        # toss a virtual coin and exit 1 if 1
        if [ $(($(($RANDOM%10))%2)) -eq 1 ]; then
          echo "oh no!"
          exit 1
        fi
        touch ${marker}
      volumeMounts:
      - mountPath: /work
        name: work
  - container:
      command:
      - "true"
      image: docker/whalesay:latest
      name: ""
      resources: {}
      volumeMounts:
      - mountPath: /work
        name: work
    inputs: {}
    metadata: {}
    name: save-markers
    outputs:
      artifacts:
      - name: markers
        path: /work/markers
        s3:
          accessKeySecret:
            key: accesskey
            name: my-minio-cred
          bucket: my-bucket
          endpoint: minio:9000
          insecure: true
          key: work-avoidance-markers
          secretKeySecret:
            key: secretkey
            name: my-minio-cred
  volumeClaimTemplates:
  - metadata:
      creationTimestamp: null
      name: work
    spec:
      accessModes:
      - ReadWriteOnce
      resources:
        requests:
          storage: 10Mi
    status: {}
status:
  artifactGCStatus:
    notSpecified: true
  artifactRepositoryRef:
    artifactRepository:
      archiveLogs: true
      s3:
        accessKeySecret:
          key: accesskey
          name: my-minio-cred
        bucket: my-bucket
        endpoint: minio:9000
        insecure: true
        secretKeySecret:
          key: secretkey
          name: my-minio-cred
    configMap: artifact-repositories
    key: default-v1
    namespace: argo
  conditions:
  - status: "False"
    type: PodRunning
  - status: "True"
    type: Completed
  finishedAt: "2024-10-02T05:54:41Z"
  nodes:
    work-avoidance-trkkq:
      children:
      - work-avoidance-trkkq-88427725
      displayName: work-avoidance-trkkq
      finishedAt: "2024-10-02T05:54:30Z"
      id: work-avoidance-trkkq
      name: work-avoidance-trkkq
      outboundNodes:
      - work-avoidance-trkkq-4180283560
      - work-avoidance-trkkq-605537244
      - work-avoidance-trkkq-4183398008
      phase: Succeeded
      progress: 4/4
      resourcesDuration:
        cpu: 1
        memory: 22
      startedAt: "2024-10-02T05:54:00Z"
      templateName: main
      templateScope: local/work-avoidance-trkkq
      type: Steps
    work-avoidance-trkkq-21464344:
      boundaryID: work-avoidance-trkkq
      children:
      - work-avoidance-trkkq-4180283560
      - work-avoidance-trkkq-605537244
      - work-avoidance-trkkq-4183398008
      displayName: '[1]'
      finishedAt: "2024-10-02T05:54:30Z"
      id: work-avoidance-trkkq-21464344
      name: work-avoidance-trkkq[1]
      nodeFlag: {}
      phase: Succeeded
      progress: 3/3
      resourcesDuration:
        cpu: 1
        memory: 18
      startedAt: "2024-10-02T05:54:14Z"
      templateScope: local/work-avoidance-trkkq
      type: StepGroup
    work-avoidance-trkkq-88427725:
      boundaryID: work-avoidance-trkkq
      children:
      - work-avoidance-trkkq-3329426915
      displayName: '[0]'
      finishedAt: "2024-10-02T05:54:14Z"
      id: work-avoidance-trkkq-88427725
      name: work-avoidance-trkkq[0]
      nodeFlag: {}
      phase: Succeeded
      progress: 4/4
      resourcesDuration:
        cpu: 1
        memory: 22
      startedAt: "2024-10-02T05:54:00Z"
      templateScope: local/work-avoidance-trkkq
      type: StepGroup
    work-avoidance-trkkq-605537244:
      boundaryID: work-avoidance-trkkq
      displayName: echo(1:1)
      finishedAt: "2024-10-02T05:54:24Z"
      hostNodeName: k3d-k3s-default-server-0
      id: work-avoidance-trkkq-605537244
      inputs:
        parameters:
        - name: num
          value: "1"
      name: work-avoidance-trkkq[1].echo(1:1)
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: work-avoidance-trkkq/work-avoidance-trkkq-echo-605537244/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 6
      startedAt: "2024-10-02T05:54:14Z"
      templateName: echo
      templateScope: local/work-avoidance-trkkq
      type: Pod
    work-avoidance-trkkq-1461956272:
      displayName: work-avoidance-trkkq.onExit
      finishedAt: "2024-10-02T05:54:38Z"
      hostNodeName: k3d-k3s-default-server-0
      id: work-avoidance-trkkq-1461956272
      name: work-avoidance-trkkq.onExit
      nodeFlag:
        hooked: true
      outputs:
        artifacts:
        - name: markers
          path: /work/markers
          s3:
            accessKeySecret:
              key: accesskey
              name: my-minio-cred
            bucket: my-bucket
            endpoint: minio:9000
            insecure: true
            key: work-avoidance-markers
            secretKeySecret:
              key: secretkey
              name: my-minio-cred
        - name: main-logs
          s3:
            key: work-avoidance-trkkq/work-avoidance-trkkq-save-markers-1461956272/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 5
      startedAt: "2024-10-02T05:54:30Z"
      templateName: save-markers
      templateScope: local/work-avoidance-trkkq
      type: Pod
    work-avoidance-trkkq-3329426915:
      boundaryID: work-avoidance-trkkq
      children:
      - work-avoidance-trkkq-21464344
      displayName: load-markers
      finishedAt: "2024-10-02T05:54:12Z"
      hostNodeName: k3d-k3s-default-server-0
      id: work-avoidance-trkkq-3329426915
      inputs:
        artifacts:
        - name: markers
          optional: true
          path: /work/markers
          s3:
            accessKeySecret:
              key: accesskey
              name: my-minio-cred
            bucket: my-bucket
            endpoint: minio:9000
            insecure: true
            key: work-avoidance-markers
            secretKeySecret:
              key: secretkey
              name: my-minio-cred
      name: work-avoidance-trkkq[0].load-markers
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: work-avoidance-trkkq/work-avoidance-trkkq-load-markers-3329426915/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 4
      startedAt: "2024-10-02T05:54:00Z"
      templateName: load-markers
      templateScope: local/work-avoidance-trkkq
      type: Pod
    work-avoidance-trkkq-4180283560:
      boundaryID: work-avoidance-trkkq
      displayName: echo(0:0)
      finishedAt: "2024-10-02T05:54:27Z"
      hostNodeName: k3d-k3s-default-server-0
      id: work-avoidance-trkkq-4180283560
      inputs:
        parameters:
        - name: num
          value: "0"
      name: work-avoidance-trkkq[1].echo(0:0)
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: work-avoidance-trkkq/work-avoidance-trkkq-echo-4180283560/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 1
        memory: 8
      startedAt: "2024-10-02T05:54:14Z"
      templateName: echo
      templateScope: local/work-avoidance-trkkq
      type: Pod
    work-avoidance-trkkq-4183398008:
      boundaryID: work-avoidance-trkkq
      displayName: echo(2:2)
      finishedAt: "2024-10-02T05:54:21Z"
      hostNodeName: k3d-k3s-default-server-0
      id: work-avoidance-trkkq-4183398008
      inputs:
        parameters:
        - name: num
          value: "2"
      name: work-avoidance-trkkq[1].echo(2:2)
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: work-avoidance-trkkq/work-avoidance-trkkq-echo-4183398008/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 4
      startedAt: "2024-10-02T05:54:14Z"
      templateName: echo
      templateScope: local/work-avoidance-trkkq
      type: Pod
  phase: Succeeded
  progress: 5/5
  resourcesDuration:
    cpu: 1
    memory: 27
  startedAt: "2024-10-02T05:54:00Z"
  taskResultsCompletionStatus:
    work-avoidance-trkkq-605537244: true
    work-avoidance-trkkq-1461956272: true
    work-avoidance-trkkq-3329426915: true
    work-avoidance-trkkq-4180283560: true
    work-avoidance-trkkq-4183398008: true
`

func TestOnExitWorkflowRetry(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	wf := wfv1.MustUnmarshalWorkflow(onExitWorkflowRetry)
	running := map[string]bool{
		"work-avoidance-trkkq-21464344": true,
		"work-avoidance-trkkq":          true,
	}
	deleted := map[string]bool{
		"work-avoidance-trkkq-1461956272": true,
		"work-avoidance-trkkq-4183398008": true,
	}

	succeeded := make(map[string]bool)

	for _, node := range wf.Status.Nodes {
		_, inRunning := running[node.ID]
		_, inDeleted := deleted[node.ID]
		if !inRunning && !inDeleted {
			succeeded[node.ID] = true
		}
	}

	selectorStr := "id=work-avoidance-trkkq-4183398008"
	newWf, podsToDelete, err := FormulateRetryWorkflow(logging.TestContext(t.Context()), wf, true, selectorStr, []string{})
	require.NoError(err)
	assert.Len(newWf.Status.Nodes, 6)
	assert.Len(podsToDelete, 2)

	for _, node := range newWf.Status.Nodes {
		if _, ok := running[node.ID]; ok {
			assert.Equal(wfv1.NodeRunning, node.Phase)
		}
		if _, ok := succeeded[node.ID]; ok {
			assert.Equal(wfv1.NodeSucceeded, node.Phase)
		}
	}
}

const onExitWorkflow = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  annotations:
    workflows.argoproj.io/pod-name-format: v2
  creationTimestamp: "2024-10-14T09:21:14Z"
  generation: 10
  labels:
    workflows.argoproj.io/completed: "true"
    workflows.argoproj.io/phase: Failed
  name: retry-workflow-with-failed-exit-handler
  namespace: argo
  resourceVersion: "13510"
  uid: f72bf6f7-3d8c-4b31-893b-ef03d4718959
spec:
  activeDeadlineSeconds: 300
  arguments: {}
  entrypoint: hello
  onExit: exit-handler
  podSpecPatch: |
    terminationGracePeriodSeconds: 3
  templates:
  - container:
      args:
      - echo hello
      command:
      - sh
      - -c
      image: alpine:3.23
      name: ""
      resources: {}
    inputs: {}
    metadata: {}
    name: hello
    outputs: {}
  - container:
      args:
      - exit 1
      command:
      - sh
      - -c
      image: alpine:3.23
      name: ""
      resources: {}
    inputs: {}
    metadata: {}
    name: exit-handler
    outputs: {}
status:
  artifactGCStatus:
    notSpecified: true
  artifactRepositoryRef:
    artifactRepository:
      archiveLogs: true
      s3:
        accessKeySecret:
          key: accesskey
          name: my-minio-cred
        bucket: my-bucket
        endpoint: minio:9000
        insecure: true
        secretKeySecret:
          key: secretkey
          name: my-minio-cred
    configMap: artifact-repositories
    key: default-v1
    namespace: argo
  conditions:
  - status: "False"
    type: PodRunning
  - status: "True"
    type: Completed
  finishedAt: "2024-10-14T09:21:27Z"
  message: Error (exit code 1)
  nodes:
    retry-workflow-with-failed-exit-handler:
      displayName: retry-workflow-with-failed-exit-handler
      finishedAt: "2024-10-14T09:21:18Z"
      hostNodeName: k3d-k3s-default-server-0
      id: retry-workflow-with-failed-exit-handler
      name: retry-workflow-with-failed-exit-handler
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: retry-workflow-with-failed-exit-handler/retry-workflow-with-failed-exit-handler/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-14T09:21:14Z"
      templateName: hello
      templateScope: local/retry-workflow-with-failed-exit-handler
      type: Pod
    retry-workflow-with-failed-exit-handler-512308683:
      displayName: retry-workflow-with-failed-exit-handler.onExit
      finishedAt: "2024-10-14T09:21:24Z"
      hostNodeName: k3d-k3s-default-server-0
      id: retry-workflow-with-failed-exit-handler-512308683
      message: Error (exit code 1)
      name: retry-workflow-with-failed-exit-handler.onExit
      nodeFlag:
        hooked: true
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: retry-workflow-with-failed-exit-handler/retry-workflow-with-failed-exit-handler-exit-handler-512308683/main.log
        exitCode: "1"
      phase: Failed
      progress: 0/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-14T09:21:21Z"
      templateName: exit-handler
      templateScope: local/retry-workflow-with-failed-exit-handler
      type: Pod
  phase: Failed
  progress: 1/2
  resourcesDuration:
    cpu: 0
    memory: 4
  startedAt: "2024-10-14T09:21:14Z"
  taskResultsCompletionStatus:
    retry-workflow-with-failed-exit-handler: true
    retry-workflow-with-failed-exit-handler-512308683: true
`

func TestOnExitWorkflow(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	wf := wfv1.MustUnmarshalWorkflow(onExitWorkflow)

	newWf, podsToDelete, err := FormulateRetryWorkflow(logging.TestContext(t.Context()), wf, false, "", []string{})
	require.NoError(err)
	assert.Len(podsToDelete, 1)
	assert.Len(newWf.Status.Nodes, 1)
	assert.Equal(wfv1.NodeSucceeded, newWf.Status.Nodes["retry-workflow-with-failed-exit-handler"].Phase)
}

const nestedDAG = `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  annotations:
    workflows.argoproj.io/pod-name-format: v2
  creationTimestamp: "2024-10-16T04:12:51Z"
  generateName: dag-nested-
  generation: 39
  labels:
    workflows.argoproj.io/completed: "true"
    workflows.argoproj.io/phase: Succeeded
    workflows.argoproj.io/resubmitted-from-workflow: dag-nested-52l5t
  name: dag-nested-zxlc2
  namespace: argo
  resourceVersion: "11348"
  uid: 402ed1f0-0dbf-42fd-92b8-b7858ba2979c
spec:
  activeDeadlineSeconds: 300
  arguments: {}
  entrypoint: diamond
  podSpecPatch: |
    terminationGracePeriodSeconds: 3
  templates:
  - container:
      command:
      - echo
      - '{{inputs.parameters.message}}'
      image: alpine:3.23
      name: ""
      resources: {}
    inputs:
      parameters:
      - name: message
    metadata: {}
    name: echo
    outputs: {}
  - dag:
      tasks:
      - arguments:
          parameters:
          - name: message
            value: A
        name: A
        template: nested-diamond
      - arguments:
          parameters:
          - name: message
            value: B
        depends: A
        name: B
        template: nested-diamond
      - arguments:
          parameters:
          - name: message
            value: C
        depends: A
        name: C
        template: nested-diamond
      - arguments:
          parameters:
          - name: message
            value: D
        depends: B && C
        name: D
        template: nested-diamond
    inputs: {}
    metadata: {}
    name: diamond
    outputs: {}
  - dag:
      tasks:
      - arguments:
          parameters:
          - name: message
            value: '{{inputs.parameters.message}}A'
        name: A
        template: echo
      - arguments:
          parameters:
          - name: message
            value: '{{inputs.parameters.message}}B'
        depends: A
        name: B
        template: echo
      - arguments:
          parameters:
          - name: message
            value: '{{inputs.parameters.message}}C'
        depends: A
        name: C
        template: echo
      - arguments:
          parameters:
          - name: message
            value: '{{inputs.parameters.message}}D'
        depends: B && C
        name: D
        template: echo
    inputs:
      parameters:
      - name: message
    metadata: {}
    name: nested-diamond
    outputs: {}
status:
  artifactGCStatus:
    notSpecified: true
  artifactRepositoryRef:
    artifactRepository:
      archiveLogs: true
      s3:
        accessKeySecret:
          key: accesskey
          name: my-minio-cred
        bucket: my-bucket
        endpoint: minio:9000
        insecure: true
        secretKeySecret:
          key: secretkey
          name: my-minio-cred
    configMap: artifact-repositories
    key: default-v1
    namespace: argo
  conditions:
  - status: "False"
    type: PodRunning
  - status: "True"
    type: Completed
  finishedAt: "2024-10-16T04:13:49Z"
  nodes:
    dag-nested-zxlc2:
      children:
      - dag-nested-zxlc2-1970677234
      displayName: dag-nested-zxlc2
      finishedAt: "2024-10-16T04:13:49Z"
      id: dag-nested-zxlc2
      name: dag-nested-zxlc2
      outboundNodes:
      - dag-nested-zxlc2-644277987
      phase: Succeeded
      progress: 16/16
      resourcesDuration:
        cpu: 0
        memory: 30
      startedAt: "2024-10-16T04:12:51Z"
      templateName: diamond
      templateScope: local/dag-nested-zxlc2
      type: DAG
    dag-nested-zxlc2-644277987:
      boundaryID: dag-nested-zxlc2-1920344377
      displayName: D
      finishedAt: "2024-10-16T04:13:46Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-nested-zxlc2-644277987
      inputs:
        parameters:
        - name: message
          value: DD
      name: dag-nested-zxlc2.D.D
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-nested-zxlc2/dag-nested-zxlc2-echo-644277987/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-16T04:13:43Z"
      templateName: echo
      templateScope: local/dag-nested-zxlc2
      type: Pod
    dag-nested-zxlc2-694610844:
      boundaryID: dag-nested-zxlc2-1920344377
      children:
      - dag-nested-zxlc2-744943701
      - dag-nested-zxlc2-728166082
      displayName: A
      finishedAt: "2024-10-16T04:13:33Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-nested-zxlc2-694610844
      inputs:
        parameters:
        - name: message
          value: DA
      name: dag-nested-zxlc2.D.A
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-nested-zxlc2/dag-nested-zxlc2-echo-694610844/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 1
      startedAt: "2024-10-16T04:13:30Z"
      templateName: echo
      templateScope: local/dag-nested-zxlc2
      type: Pod
    dag-nested-zxlc2-725087280:
      boundaryID: dag-nested-zxlc2-1970677234
      children:
      - dag-nested-zxlc2-1953899615
      - dag-nested-zxlc2-1937121996
      displayName: D
      finishedAt: "2024-10-16T04:13:07Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-nested-zxlc2-725087280
      inputs:
        parameters:
        - name: message
          value: AD
      name: dag-nested-zxlc2.A.D
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-nested-zxlc2/dag-nested-zxlc2-echo-725087280/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-16T04:13:03Z"
      templateName: echo
      templateScope: local/dag-nested-zxlc2
      type: Pod
    dag-nested-zxlc2-728166082:
      boundaryID: dag-nested-zxlc2-1920344377
      children:
      - dag-nested-zxlc2-644277987
      displayName: C
      finishedAt: "2024-10-16T04:13:40Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-nested-zxlc2-728166082
      inputs:
        parameters:
        - name: message
          value: DC
      name: dag-nested-zxlc2.D.C
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-nested-zxlc2/dag-nested-zxlc2-echo-728166082/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-16T04:13:36Z"
      templateName: echo
      templateScope: local/dag-nested-zxlc2
      type: Pod
    dag-nested-zxlc2-744943701:
      boundaryID: dag-nested-zxlc2-1920344377
      children:
      - dag-nested-zxlc2-644277987
      displayName: B
      finishedAt: "2024-10-16T04:13:40Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-nested-zxlc2-744943701
      inputs:
        parameters:
        - name: message
          value: DB
      name: dag-nested-zxlc2.D.B
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-nested-zxlc2/dag-nested-zxlc2-echo-744943701/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-16T04:13:36Z"
      templateName: echo
      templateScope: local/dag-nested-zxlc2
      type: Pod
    dag-nested-zxlc2-808975375:
      boundaryID: dag-nested-zxlc2-1970677234
      children:
      - dag-nested-zxlc2-825752994
      - dag-nested-zxlc2-842530613
      displayName: A
      finishedAt: "2024-10-16T04:12:54Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-nested-zxlc2-808975375
      inputs:
        parameters:
        - name: message
          value: AA
      name: dag-nested-zxlc2.A.A
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-nested-zxlc2/dag-nested-zxlc2-echo-808975375/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 1
      startedAt: "2024-10-16T04:12:51Z"
      templateName: echo
      templateScope: local/dag-nested-zxlc2
      type: Pod
    dag-nested-zxlc2-825752994:
      boundaryID: dag-nested-zxlc2-1970677234
      children:
      - dag-nested-zxlc2-725087280
      displayName: B
      finishedAt: "2024-10-16T04:13:00Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-nested-zxlc2-825752994
      inputs:
        parameters:
        - name: message
          value: AB
      name: dag-nested-zxlc2.A.B
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-nested-zxlc2/dag-nested-zxlc2-echo-825752994/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-16T04:12:57Z"
      templateName: echo
      templateScope: local/dag-nested-zxlc2
      type: Pod
    dag-nested-zxlc2-842530613:
      boundaryID: dag-nested-zxlc2-1970677234
      children:
      - dag-nested-zxlc2-725087280
      displayName: C
      finishedAt: "2024-10-16T04:13:00Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-nested-zxlc2-842530613
      inputs:
        parameters:
        - name: message
          value: AC
      name: dag-nested-zxlc2.A.C
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-nested-zxlc2/dag-nested-zxlc2-echo-842530613/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-16T04:12:57Z"
      templateName: echo
      templateScope: local/dag-nested-zxlc2
      type: Pod
    dag-nested-zxlc2-903321510:
      boundaryID: dag-nested-zxlc2-1937121996
      children:
      - dag-nested-zxlc2-1920344377
      displayName: D
      finishedAt: "2024-10-16T04:13:27Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-nested-zxlc2-903321510
      inputs:
        parameters:
        - name: message
          value: CD
      name: dag-nested-zxlc2.C.D
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-nested-zxlc2/dag-nested-zxlc2-echo-903321510/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-16T04:13:23Z"
      templateName: echo
      templateScope: local/dag-nested-zxlc2
      type: Pod
    dag-nested-zxlc2-936876748:
      boundaryID: dag-nested-zxlc2-1937121996
      children:
      - dag-nested-zxlc2-903321510
      displayName: B
      finishedAt: "2024-10-16T04:13:20Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-nested-zxlc2-936876748
      inputs:
        parameters:
        - name: message
          value: CB
      name: dag-nested-zxlc2.C.B
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-nested-zxlc2/dag-nested-zxlc2-echo-936876748/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-16T04:13:16Z"
      templateName: echo
      templateScope: local/dag-nested-zxlc2
      type: Pod
    dag-nested-zxlc2-953654367:
      boundaryID: dag-nested-zxlc2-1937121996
      children:
      - dag-nested-zxlc2-903321510
      displayName: C
      finishedAt: "2024-10-16T04:13:20Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-nested-zxlc2-953654367
      inputs:
        parameters:
        - name: message
          value: CC
      name: dag-nested-zxlc2.C.C
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-nested-zxlc2/dag-nested-zxlc2-echo-953654367/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-16T04:13:16Z"
      templateName: echo
      templateScope: local/dag-nested-zxlc2
      type: Pod
    dag-nested-zxlc2-987209605:
      boundaryID: dag-nested-zxlc2-1937121996
      children:
      - dag-nested-zxlc2-936876748
      - dag-nested-zxlc2-953654367
      displayName: A
      finishedAt: "2024-10-16T04:13:13Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-nested-zxlc2-987209605
      inputs:
        parameters:
        - name: message
          value: CA
      name: dag-nested-zxlc2.C.A
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-nested-zxlc2/dag-nested-zxlc2-echo-987209605/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-16T04:13:10Z"
      templateName: echo
      templateScope: local/dag-nested-zxlc2
      type: Pod
    dag-nested-zxlc2-1920344377:
      boundaryID: dag-nested-zxlc2
      children:
      - dag-nested-zxlc2-694610844
      displayName: D
      finishedAt: "2024-10-16T04:13:49Z"
      id: dag-nested-zxlc2-1920344377
      inputs:
        parameters:
        - name: message
          value: D
      name: dag-nested-zxlc2.D
      outboundNodes:
      - dag-nested-zxlc2-644277987
      phase: Succeeded
      progress: 4/4
      resourcesDuration:
        cpu: 0
        memory: 7
      startedAt: "2024-10-16T04:13:30Z"
      templateName: nested-diamond
      templateScope: local/dag-nested-zxlc2
      type: DAG
    dag-nested-zxlc2-1937121996:
      boundaryID: dag-nested-zxlc2
      children:
      - dag-nested-zxlc2-987209605
      displayName: C
      finishedAt: "2024-10-16T04:13:30Z"
      id: dag-nested-zxlc2-1937121996
      inputs:
        parameters:
        - name: message
          value: C
      name: dag-nested-zxlc2.C
      outboundNodes:
      - dag-nested-zxlc2-903321510
      phase: Succeeded
      progress: 8/8
      resourcesDuration:
        cpu: 0
        memory: 15
      startedAt: "2024-10-16T04:13:10Z"
      templateName: nested-diamond
      templateScope: local/dag-nested-zxlc2
      type: DAG
    dag-nested-zxlc2-1953899615:
      boundaryID: dag-nested-zxlc2
      children:
      - dag-nested-zxlc2-3753141766
      displayName: B
      finishedAt: "2024-10-16T04:13:30Z"
      id: dag-nested-zxlc2-1953899615
      inputs:
        parameters:
        - name: message
          value: B
      name: dag-nested-zxlc2.B
      outboundNodes:
      - dag-nested-zxlc2-3837029861
      phase: Succeeded
      progress: 8/8
      resourcesDuration:
        cpu: 0
        memory: 15
      startedAt: "2024-10-16T04:13:10Z"
      templateName: nested-diamond
      templateScope: local/dag-nested-zxlc2
      type: DAG
    dag-nested-zxlc2-1970677234:
      boundaryID: dag-nested-zxlc2
      children:
      - dag-nested-zxlc2-808975375
      displayName: A
      finishedAt: "2024-10-16T04:13:10Z"
      id: dag-nested-zxlc2-1970677234
      inputs:
        parameters:
        - name: message
          value: A
      name: dag-nested-zxlc2.A
      outboundNodes:
      - dag-nested-zxlc2-725087280
      phase: Succeeded
      progress: 16/16
      resourcesDuration:
        cpu: 0
        memory: 30
      startedAt: "2024-10-16T04:12:51Z"
      templateName: nested-diamond
      templateScope: local/dag-nested-zxlc2
      type: DAG
    dag-nested-zxlc2-3719586528:
      boundaryID: dag-nested-zxlc2-1953899615
      children:
      - dag-nested-zxlc2-3837029861
      displayName: C
      finishedAt: "2024-10-16T04:13:20Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-nested-zxlc2-3719586528
      inputs:
        parameters:
        - name: message
          value: BC
      name: dag-nested-zxlc2.B.C
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-nested-zxlc2/dag-nested-zxlc2-echo-3719586528/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-16T04:13:16Z"
      templateName: echo
      templateScope: local/dag-nested-zxlc2
      type: Pod
    dag-nested-zxlc2-3736364147:
      boundaryID: dag-nested-zxlc2-1953899615
      children:
      - dag-nested-zxlc2-3837029861
      displayName: B
      finishedAt: "2024-10-16T04:13:20Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-nested-zxlc2-3736364147
      inputs:
        parameters:
        - name: message
          value: BB
      name: dag-nested-zxlc2.B.B
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-nested-zxlc2/dag-nested-zxlc2-echo-3736364147/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-16T04:13:16Z"
      templateName: echo
      templateScope: local/dag-nested-zxlc2
      type: Pod
    dag-nested-zxlc2-3753141766:
      boundaryID: dag-nested-zxlc2-1953899615
      children:
      - dag-nested-zxlc2-3736364147
      - dag-nested-zxlc2-3719586528
      displayName: A
      finishedAt: "2024-10-16T04:13:13Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-nested-zxlc2-3753141766
      inputs:
        parameters:
        - name: message
          value: BA
      name: dag-nested-zxlc2.B.A
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-nested-zxlc2/dag-nested-zxlc2-echo-3753141766/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-16T04:13:10Z"
      templateName: echo
      templateScope: local/dag-nested-zxlc2
      type: Pod
    dag-nested-zxlc2-3837029861:
      boundaryID: dag-nested-zxlc2-1953899615
      children:
      - dag-nested-zxlc2-1920344377
      displayName: D
      finishedAt: "2024-10-16T04:13:27Z"
      hostNodeName: k3d-k3s-default-server-0
      id: dag-nested-zxlc2-3837029861
      inputs:
        parameters:
        - name: message
          value: BD
      name: dag-nested-zxlc2.B.D
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: dag-nested-zxlc2/dag-nested-zxlc2-echo-3837029861/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 2
      startedAt: "2024-10-16T04:13:23Z"
      templateName: echo
      templateScope: local/dag-nested-zxlc2
      type: Pod
  phase: Succeeded
  progress: 16/16
  resourcesDuration:
    cpu: 0
    memory: 30
  startedAt: "2024-10-16T04:12:51Z"
  taskResultsCompletionStatus:
    dag-nested-zxlc2-644277987: true
    dag-nested-zxlc2-694610844: true
    dag-nested-zxlc2-725087280: true
    dag-nested-zxlc2-728166082: true
    dag-nested-zxlc2-744943701: true
    dag-nested-zxlc2-808975375: true
    dag-nested-zxlc2-825752994: true
    dag-nested-zxlc2-842530613: true
    dag-nested-zxlc2-903321510: true
    dag-nested-zxlc2-936876748: true
    dag-nested-zxlc2-953654367: true
    dag-nested-zxlc2-987209605: true
    dag-nested-zxlc2-3719586528: true
    dag-nested-zxlc2-3736364147: true
    dag-nested-zxlc2-3753141766: true
    dag-nested-zxlc2-3837029861: true

`

func TestNestedDAG(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	wf := wfv1.MustUnmarshalWorkflow(nestedDAG)

	running := map[string]bool{
		"dag-nested-zxlc2-1920344377": true,
		"dag-nested-zxlc2":            true,
	}
	deleted := map[string]bool{
		"dag-nested-zxlc2-744943701": true,
		"dag-nested-zxlc2-644277987": true,
	}

	succeeded := map[string]bool{}

	for _, node := range wf.Status.Nodes {
		_, inRunning := running[node.ID]
		_, inDeleted := deleted[node.ID]
		if !inRunning && !inDeleted {
			succeeded[node.ID] = true
		}
	}

	newWf, podsToDelete, err := FormulateRetryWorkflow(logging.TestContext(t.Context()), wf, true, "id=dag-nested-zxlc2-744943701", []string{})
	require.NoError(err)
	assert.Len(podsToDelete, 2)

	for _, node := range newWf.Status.Nodes {
		if _, ok := running[node.ID]; ok {
			assert.Equal(wfv1.NodeRunning, node.Phase)
		}
		if _, ok := succeeded[node.ID]; ok {
			assert.Equal(wfv1.NodeSucceeded, node.Phase)
		}
	}
}

const onExitPanic = `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  annotations:
    workflows.argoproj.io/pod-name-format: v2
  creationTimestamp: "2025-02-11T05:25:47Z"
  generateName: exit-handlers-
  generation: 21
  labels:
    default-label: thisLabelIsFromWorkflowDefaults
    workflows.argoproj.io/completed: "true"
    workflows.argoproj.io/phase: Failed
  name: exit-handlers-n7s4n
  namespace: argo
  resourceVersion: "2255"
  uid: 7b2f1451-9a9a-4f66-a0d9-0364f814d948
spec:
  activeDeadlineSeconds: 300
  arguments: {}
  entrypoint: intentional-fail
  onExit: exit-handler
  podSpecPatch: |
    terminationGracePeriodSeconds: 3
  templates:
  - container:
      args:
      - echo intentional failure; exit 1
      command:
      - sh
      - -c
      image: alpine:3.23
      name: ""
      resources: {}
    inputs: {}
    metadata: {}
    name: intentional-fail
    outputs: {}
  - inputs: {}
    metadata: {}
    name: exit-handler
    outputs: {}
    steps:
    - - arguments: {}
        name: notify
        template: send-email
      - arguments: {}
        name: celebrate
        template: celebrate
        when: '{{workflow.status}} == Succeeded'
      - arguments: {}
        name: cry
        template: cry
        when: '{{workflow.status}} != Succeeded'
  - container:
      args:
      - 'echo send e-mail: {{workflow.name}} {{workflow.status}} {{workflow.duration}}.
        Failed steps {{workflow.failures}}'
      command:
      - sh
      - -c
      image: alpine:3.23
      name: ""
      resources: {}
    inputs: {}
    metadata: {}
    name: send-email
    outputs: {}
  - container:
      args:
      - echo hooray!
      command:
      - sh
      - -c
      image: alpine:3.23
      name: ""
      resources: {}
    inputs: {}
    metadata: {}
    name: celebrate
    outputs: {}
  - container:
      args:
      - echo boohoo!
      command:
      - sh
      - -c
      image: alpine:3.23
      name: ""
      resources: {}
    inputs: {}
    metadata: {}
    name: cry
    outputs: {}
  workflowMetadata:
    labels:
      default-label: thisLabelIsFromWorkflowDefaults
status:
  artifactGCStatus:
    notSpecified: true
  artifactRepositoryRef:
    artifactRepository:
      archiveLogs: true
      s3:
        accessKeySecret:
          key: accesskey
          name: my-minio-cred
        bucket: my-bucket
        endpoint: minio:9000
        insecure: true
        secretKeySecret:
          key: secretkey
          name: my-minio-cred
    configMap: artifact-repositories
    key: default-v1
    namespace: argo
  conditions:
  - status: "False"
    type: PodRunning
  - status: "True"
    type: Completed
  finishedAt: "2025-02-11T05:31:30Z"
  message: 'main: Error (exit code 1)'
  nodes:
    exit-handlers-n7s4n:
      displayName: exit-handlers-n7s4n
      finishedAt: "2025-02-11T05:31:18Z"
      hostNodeName: k3d-k3s-default-server-0
      id: exit-handlers-n7s4n
      message: 'main: Error (exit code 1)'
      name: exit-handlers-n7s4n
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: exit-handlers-n7s4n/exit-handlers-n7s4n/main.log
        exitCode: "1"
      phase: Failed
      progress: 0/1
      resourcesDuration:
        cpu: 0
        memory: 4
      startedAt: "2025-02-11T05:31:12Z"
      templateName: intentional-fail
      templateScope: local/exit-handlers-n7s4n
      type: Pod
    exit-handlers-n7s4n-134905866:
      boundaryID: exit-handlers-n7s4n-1410405845
      displayName: celebrate
      finishedAt: "2025-02-11T05:31:21Z"
      id: exit-handlers-n7s4n-134905866
      message: when 'Failed == Succeeded' evaluated false
      name: exit-handlers-n7s4n.onExit[0].celebrate
      nodeFlag: {}
      phase: Skipped
      startedAt: "2025-02-11T05:31:21Z"
      templateName: celebrate
      templateScope: local/exit-handlers-n7s4n
      type: Skipped
    exit-handlers-n7s4n-975057257:
      boundaryID: exit-handlers-n7s4n-1410405845
      children:
      - exit-handlers-n7s4n-3201878844
      - exit-handlers-n7s4n-134905866
      - exit-handlers-n7s4n-2699669595
      displayName: '[0]'
      finishedAt: "2025-02-11T05:31:30Z"
      id: exit-handlers-n7s4n-975057257
      name: exit-handlers-n7s4n.onExit[0]
      nodeFlag: {}
      phase: Succeeded
      progress: 2/2
      resourcesDuration:
        cpu: 0
        memory: 6
      startedAt: "2025-02-11T05:31:21Z"
      templateScope: local/exit-handlers-n7s4n
      type: StepGroup
    exit-handlers-n7s4n-1410405845:
      children:
      - exit-handlers-n7s4n-975057257
      displayName: exit-handlers-n7s4n.onExit
      finishedAt: "2025-02-11T05:31:30Z"
      id: exit-handlers-n7s4n-1410405845
      name: exit-handlers-n7s4n.onExit
      nodeFlag:
        hooked: true
      outboundNodes:
      - exit-handlers-n7s4n-3201878844
      - exit-handlers-n7s4n-134905866
      - exit-handlers-n7s4n-2699669595
      phase: Succeeded
      progress: 2/2
      resourcesDuration:
        cpu: 0
        memory: 6
      startedAt: "2025-02-11T05:31:21Z"
      templateName: exit-handler
      templateScope: local/exit-handlers-n7s4n
      type: Steps
    exit-handlers-n7s4n-2699669595:
      boundaryID: exit-handlers-n7s4n-1410405845
      displayName: cry
      finishedAt: "2025-02-11T05:31:27Z"
      hostNodeName: k3d-k3s-default-server-0
      id: exit-handlers-n7s4n-2699669595
      name: exit-handlers-n7s4n.onExit[0].cry
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: exit-handlers-n7s4n/exit-handlers-n7s4n-cry-2699669595/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 3
      startedAt: "2025-02-11T05:31:21Z"
      templateName: cry
      templateScope: local/exit-handlers-n7s4n
      type: Pod
    exit-handlers-n7s4n-3201878844:
      boundaryID: exit-handlers-n7s4n-1410405845
      displayName: notify
      finishedAt: "2025-02-11T05:31:27Z"
      hostNodeName: k3d-k3s-default-server-0
      id: exit-handlers-n7s4n-3201878844
      name: exit-handlers-n7s4n.onExit[0].notify
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: exit-handlers-n7s4n/exit-handlers-n7s4n-send-email-3201878844/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 3
      startedAt: "2025-02-11T05:31:21Z"
      templateName: send-email
      templateScope: local/exit-handlers-n7s4n
      type: Pod
  phase: Failed
  progress: 2/3
  resourcesDuration:
    cpu: 0
    memory: 10
  startedAt: "2025-02-11T05:31:12Z"
  taskResultsCompletionStatus:
    exit-handlers-n7s4n: true
    exit-handlers-n7s4n-2699669595: true
    exit-handlers-n7s4n-3201878844: true
`

func TestRegressions(t *testing.T) {
	t.Run("exit handler", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow(onExitPanic)
		newWf, _, err := FormulateRetryWorkflow(logging.TestContext(t.Context()), wf, true, "id=exit-handlers-n7s4n-975057257", []string{})
		require.NoError(t, err)
		// we can't really handle exit handlers granually yet
		assert.Empty(t, newWf.Status.Nodes)
	})
}

func TestFormulateRetryWorkflowWithParams(t *testing.T) {
	// Test from issue #14769
	ctx := logging.TestContext(t.Context())
	wfClientSet := argofake.NewClientset()

	// Use the workflow from out.yaml as test input
	workflowYaml := `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  annotations:
    workflows.argoproj.io/pod-name-format: v2
  creationTimestamp: "2025-09-11T01:49:53Z"
  generateName: subdag-iterate-
  generation: 11
  labels:
    default-label: thisLabelIsFromWorkflowDefaults
    workflows.argoproj.io/completed: "true"
    workflows.argoproj.io/phase: Succeeded
  name: subdag-iterate-jrfch
  namespace: argo
  resourceVersion: "23615"
  uid: cb4f47aa-0433-47a9-be7f-0df86e723441
spec:
  activeDeadlineSeconds: 300
  arguments:
    parameters:
    - name: msgs
      value: '["foo","bar","baz"]'
  entrypoint: main
  podSpecPatch: |
    terminationGracePeriodSeconds: 3
  templates:
  - dag:
      tasks:
      - arguments:
          parameters:
          - name: msg
            value: '{{item}}'
        name: echo-group
        template: echo-subdag
        withParam: '{{workflow.parameters.msgs}}'
    inputs: {}
    metadata: {}
    name: main
    outputs: {}
  - dag:
      tasks:
      - arguments:
          parameters:
          - name: message
            value: '{{inputs.parameters.msg}}'
        name: echo-param
        template: echo
      - arguments:
          parameters:
          - name: message
            value: bye
        dependencies:
        - echo-param
        name: echo-bye
        template: echo
    inputs:
      parameters:
      - name: msg
    metadata: {}
    name: echo-subdag
    outputs: {}
  - container:
      args:
      - echo {{inputs.parameters.message}}
      command:
      - sh
      - -c
      image: busybox
      name: ""
      resources: {}
    inputs:
      parameters:
      - name: message
    metadata: {}
    name: echo
    outputs: {}
  ttlStrategy:
    secondsAfterCompletion: 7200
  workflowMetadata:
    labels:
      default-label: thisLabelIsFromWorkflowDefaults
status:
  artifactGCStatus:
    notSpecified: true
  artifactRepositoryRef:
    artifactRepository:
      archiveLogs: true
      s3:
        accessKeySecret:
          key: accesskey
          name: my-minio-cred
        bucket: my-bucket
        endpoint: minio:9000
        insecure: true
        secretKeySecret:
          key: secretkey
          name: my-minio-cred
    configMap: artifact-repositories
    key: default-v1
    namespace: argo
  conditions:
  - status: "False"
    type: PodRunning
  - status: "True"
    type: Completed
  finishedAt: "2025-09-11T01:51:08Z"
  nodes:
    subdag-iterate-jrfch:
      children:
      - subdag-iterate-jrfch-1869003913
      displayName: subdag-iterate-jrfch
      finishedAt: "2025-09-11T01:51:08Z"
      id: subdag-iterate-jrfch
      name: subdag-iterate-jrfch
      outboundNodes:
      - subdag-iterate-jrfch-1786915540
      - subdag-iterate-jrfch-2240770818
      - subdag-iterate-jrfch-656740947
      phase: Succeeded
      progress: 6/6
      resourcesDuration:
        cpu: 0
        memory: 18
      startedAt: "2025-09-11T01:49:53Z"
      templateName: main
      templateScope: local/subdag-iterate-jrfch
      type: DAG
    subdag-iterate-jrfch-656740947:
      boundaryID: subdag-iterate-jrfch-851163487
      displayName: echo-bye
      finishedAt: "2025-09-11T01:51:05Z"
      hostNodeName: k3d-k3s-default-server-0
      id: subdag-iterate-jrfch-656740947
      inputs:
        parameters:
        - name: message
          value: bye
      name: subdag-iterate-jrfch.echo-group(2:baz).echo-bye
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: subdag-iterate-jrfch/subdag-iterate-jrfch-echo-656740947/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 3
      startedAt: "2025-09-11T01:50:59Z"
      taskResultSynced: true
      templateName: echo
      templateScope: local/subdag-iterate-jrfch
      type: Pod
    subdag-iterate-jrfch-682257755:
      boundaryID: subdag-iterate-jrfch-4005883592
      children:
      - subdag-iterate-jrfch-2240770818
      displayName: echo-param
      finishedAt: "2025-09-11T01:50:56Z"
      hostNodeName: k3d-k3s-default-server-0
      id: subdag-iterate-jrfch-682257755
      inputs:
        parameters:
        - name: message
          value: bar
      name: subdag-iterate-jrfch.echo-group(1:bar).echo-param
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: subdag-iterate-jrfch/subdag-iterate-jrfch-echo-682257755/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 3
      startedAt: "2025-09-11T01:49:53Z"
      taskResultSynced: true
      templateName: echo
      templateScope: local/subdag-iterate-jrfch
      type: Pod
    subdag-iterate-jrfch-851163487:
      boundaryID: subdag-iterate-jrfch
      children:
      - subdag-iterate-jrfch-4188005058
      displayName: echo-group(2:baz)
      finishedAt: "2025-09-11T01:51:08Z"
      id: subdag-iterate-jrfch-851163487
      inputs:
        parameters:
        - name: msg
          value: baz
      name: subdag-iterate-jrfch.echo-group(2:baz)
      outboundNodes:
      - subdag-iterate-jrfch-656740947
      phase: Succeeded
      progress: 2/2
      resourcesDuration:
        cpu: 0
        memory: 6
      startedAt: "2025-09-11T01:49:53Z"
      templateName: echo-subdag
      templateScope: local/subdag-iterate-jrfch
      type: DAG
    subdag-iterate-jrfch-1295605062:
      boundaryID: subdag-iterate-jrfch
      children:
      - subdag-iterate-jrfch-3231869949
      displayName: echo-group(0:foo)
      finishedAt: "2025-09-11T01:51:08Z"
      id: subdag-iterate-jrfch-1295605062
      inputs:
        parameters:
        - name: msg
          value: foo
      name: subdag-iterate-jrfch.echo-group(0:foo)
      outboundNodes:
      - subdag-iterate-jrfch-1786915540
      phase: Succeeded
      progress: 2/2
      resourcesDuration:
        cpu: 0
        memory: 6
      startedAt: "2025-09-11T01:49:53Z"
      templateName: echo-subdag
      templateScope: local/subdag-iterate-jrfch
      type: DAG
    subdag-iterate-jrfch-1786915540:
      boundaryID: subdag-iterate-jrfch-1295605062
      displayName: echo-bye
      finishedAt: "2025-09-11T01:51:05Z"
      hostNodeName: k3d-k3s-default-server-0
      id: subdag-iterate-jrfch-1786915540
      inputs:
        parameters:
        - name: message
          value: bye
      name: subdag-iterate-jrfch.echo-group(0:foo).echo-bye
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: subdag-iterate-jrfch/subdag-iterate-jrfch-echo-1786915540/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 3
      startedAt: "2025-09-11T01:50:59Z"
      taskResultSynced: true
      templateName: echo
      templateScope: local/subdag-iterate-jrfch
      type: Pod
    subdag-iterate-jrfch-1869003913:
      boundaryID: subdag-iterate-jrfch
      children:
      - subdag-iterate-jrfch-1295605062
      - subdag-iterate-jrfch-4005883592
      - subdag-iterate-jrfch-851163487
      displayName: echo-group
      finishedAt: "2025-09-11T01:51:08Z"
      id: subdag-iterate-jrfch-1869003913
      name: subdag-iterate-jrfch.echo-group
      nodeFlag: {}
      phase: Succeeded
      progress: 6/6
      resourcesDuration:
        cpu: 0
        memory: 18
      startedAt: "2025-09-11T01:49:53Z"
      templateName: echo-subdag
      templateScope: local/subdag-iterate-jrfch
      type: TaskGroup
    subdag-iterate-jrfch-2240770818:
      boundaryID: subdag-iterate-jrfch-4005883592
      displayName: echo-bye
      finishedAt: "2025-09-11T01:51:05Z"
      hostNodeName: k3d-k3s-default-server-0
      id: subdag-iterate-jrfch-2240770818
      inputs:
        parameters:
        - name: message
          value: bye
      name: subdag-iterate-jrfch.echo-group(1:bar).echo-bye
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: subdag-iterate-jrfch/subdag-iterate-jrfch-echo-2240770818/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 3
      startedAt: "2025-09-11T01:50:59Z"
      taskResultSynced: true
      templateName: echo
      templateScope: local/subdag-iterate-jrfch
      type: Pod
    subdag-iterate-jrfch-3231869949:
      boundaryID: subdag-iterate-jrfch-1295605062
      children:
      - subdag-iterate-jrfch-1786915540
      displayName: echo-param
      finishedAt: "2025-09-11T01:50:56Z"
      hostNodeName: k3d-k3s-default-server-0
      id: subdag-iterate-jrfch-3231869949
      inputs:
        parameters:
        - name: message
          value: foo
      name: subdag-iterate-jrfch.echo-group(0:foo).echo-param
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: subdag-iterate-jrfch/subdag-iterate-jrfch-echo-3231869949/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 3
      startedAt: "2025-09-11T01:49:53Z"
      taskResultSynced: true
      templateName: echo
      templateScope: local/subdag-iterate-jrfch
      type: Pod
    subdag-iterate-jrfch-4005883592:
      boundaryID: subdag-iterate-jrfch
      children:
      - subdag-iterate-jrfch-682257755
      displayName: echo-group(1:bar)
      finishedAt: "2025-09-11T01:51:08Z"
      id: subdag-iterate-jrfch-4005883592
      inputs:
        parameters:
        - name: msg
          value: bar
      name: subdag-iterate-jrfch.echo-group(1:bar)
      outboundNodes:
      - subdag-iterate-jrfch-2240770818
      phase: Succeeded
      progress: 2/2
      resourcesDuration:
        cpu: 0
        memory: 6
      startedAt: "2025-09-11T01:49:53Z"
      templateName: echo-subdag
      templateScope: local/subdag-iterate-jrfch
      type: DAG
    subdag-iterate-jrfch-4188005058:
      boundaryID: subdag-iterate-jrfch-851163487
      children:
      - subdag-iterate-jrfch-656740947
      displayName: echo-param
      finishedAt: "2025-09-11T01:50:56Z"
      hostNodeName: k3d-k3s-default-server-0
      id: subdag-iterate-jrfch-4188005058
      inputs:
        parameters:
        - name: message
          value: baz
      name: subdag-iterate-jrfch.echo-group(2:baz).echo-param
      outputs:
        artifacts:
        - name: main-logs
          s3:
            key: subdag-iterate-jrfch/subdag-iterate-jrfch-echo-4188005058/main.log
        exitCode: "0"
      phase: Succeeded
      progress: 1/1
      resourcesDuration:
        cpu: 0
        memory: 3
      startedAt: "2025-09-11T01:49:53Z"
      taskResultSynced: true
      templateName: echo
      templateScope: local/subdag-iterate-jrfch
      type: Pod
  phase: Succeeded
  progress: 6/6
  resourcesDuration:
    cpu: 0
    memory: 18
  startedAt: "2025-09-11T01:49:53Z"`

	wf := wfv1.MustUnmarshalWorkflow(workflowYaml)

	// Create the workflow in the fake clientset
	_, err := wfClientSet.ArgoprojV1alpha1().Workflows("argo").Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)

	// Test parameters
	nodeFieldSelector := "id=subdag-iterate-jrfch-1786915540"
	restartSuccessful := true
	parameters := []string{}

	// Call FormulateRetryWorkflow
	retryWf, podsToDelete, err := FormulateRetryWorkflow(ctx, wf, restartSuccessful, nodeFieldSelector, parameters)

	// Key assertion: FormulateRetryWorkflow should succeed
	require.NoError(t, err)
	require.NotNil(t, retryWf)
	require.NotNil(t, podsToDelete)

	// Assertion 1: The targeted node "subdag-iterate-jrfch-1786915540" no longer exists in the workflow
	_, targetNodeExists := retryWf.Status.Nodes["subdag-iterate-jrfch-1786915540"]
	assert.False(t, targetNodeExists,
		"Target node should be deleted from retry workflow")

	// Assertion 2: The parent task group node should be in Running state
	// The target node's parent task group is "subdag-iterate-jrfch-1295605062" (echo-group(0:foo))
	parentTaskGroupNode, ok := retryWf.Status.Nodes["subdag-iterate-jrfch-1295605062"]
	require.True(t, ok, "Parent task group node should exist")
	assert.Equal(t, wfv1.NodeRunning, parentTaskGroupNode.Phase,
		"Parent task group node should be in Running state")

	// Assertion 3: Other nodes in different iterations should remain unchanged
	// Check nodes from other iterations (bar and baz) remain succeeded
	barIterationNode, ok := retryWf.Status.Nodes["subdag-iterate-jrfch-4005883592"] // echo-group(1:bar)
	require.True(t, ok, "Bar iteration node should exist")
	assert.Equal(t, wfv1.NodeSucceeded, barIterationNode.Phase,
		"Bar iteration node should remain succeeded")

	bazIterationNode, ok := retryWf.Status.Nodes["subdag-iterate-jrfch-851163487"] // echo-group(2:baz)
	require.True(t, ok, "Baz iteration node should exist")
	assert.Equal(t, wfv1.NodeSucceeded, bazIterationNode.Phase,
		"Baz iteration node should remain succeeded")

	// Check that nodes from other iterations' pods remain succeeded
	barPodNode, ok := retryWf.Status.Nodes["subdag-iterate-jrfch-2240770818"] // bar echo-bye pod
	require.True(t, ok, "Bar pod node should exist")
	assert.Equal(t, wfv1.NodeSucceeded, barPodNode.Phase,
		"Bar pod node should remain succeeded")

	bazPodNode, ok := retryWf.Status.Nodes["subdag-iterate-jrfch-656740947"] // baz echo-bye pod
	require.True(t, ok, "Baz pod node should exist")
	assert.Equal(t, wfv1.NodeSucceeded, bazPodNode.Phase,
		"Baz pod node should remain succeeded")

	// Assertion 4: The returned pod deletion list should include the target node
	assert.Contains(t, podsToDelete, "subdag-iterate-jrfch-echo-1786915540",
		"Pod deletion list should contain the target node's pod")

	// Assertion 5: Verify workflow integrity is maintained
	// Check that the root workflow node is in Running state
	rootNode, ok := retryWf.Status.Nodes["subdag-iterate-jrfch"]
	require.True(t, ok, "Root workflow node should exist")
	assert.Equal(t, wfv1.NodeRunning, rootNode.Phase,
		"Root workflow node should be in Running state")

	// Check that the main task group is in Running state
	mainTaskGroupNode, ok := retryWf.Status.Nodes["subdag-iterate-jrfch-1869003913"]
	require.True(t, ok, "Main task group node should exist")
	assert.Equal(t, wfv1.NodeRunning, mainTaskGroupNode.Phase,
		"Main task group node should be in Running state")

	// Verify that the workflow phase is set to Running
	assert.Equal(t, wfv1.WorkflowUnknown, retryWf.Status.Phase,
		"Retry workflow should be in Running phase")

	// Verify that completion labels are removed
	assert.NotContains(t, retryWf.Labels, "workflows.argoproj.io/completed",
		"Completed label should be removed from retry workflow")

	// Additional verification: Check that the target node's sibling (echo-param) is NOT deleted
	// since retrying echo-bye should only affect that specific node, not its siblings
	siblingNode, ok := retryWf.Status.Nodes["subdag-iterate-jrfch-3231869949"] // foo echo-param pod
	require.True(t, ok, "Sibling node should remain in the workflow")
	assert.Equal(t, wfv1.NodeSucceeded, siblingNode.Phase,
		"Sibling node should remain succeeded")

	// Verify that the pod deletion list has the correct number of entries
	assert.Len(t, podsToDelete, 1,
		"Pod deletion list should contain 1 pod (only the target)")
}

// TestFormulateRetryWorkflowWithParamOverride tests issue #15802:
// When retrying a workflow with withParam + retryStrategy and overriding
// the workflow parameter to a different value, the stale expanded nodes
// from the old parameter value should be cleaned up.
//
// Scenario:
// - Workflow has wfparams=["pass","fail"], expanding to launch(0:pass) and launch(1:fail)
// - launch(0:pass) succeeds, launch(1:fail) fails -> workflow Failed
// - User retries with parameter override wfparams=["fail"]
// - Expected: launch(0:pass) and its children are removed (stale nodes)
// - Bug: launch(0:pass) survives and causes inconsistent node tree
func TestFormulateRetryWorkflowWithParamOverride(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	workflowYaml := `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: workflow-retry
  namespace: argo
  labels:
    workflows.argoproj.io/completed: "true"
    workflows.argoproj.io/phase: Failed
spec:
  entrypoint: main
  arguments:
    parameters:
      - name: wfparams
        value: '["pass","fail"]'
  templates:
    - name: main
      dag:
        tasks:
          - name: launch
            template: passfail
            arguments:
              parameters:
                - name: pfparam
                  value: "{{item}}"
            withParam: "{{workflow.parameters.wfparams}}"
    - name: passfail
      retryStrategy:
        limit: "0"
      inputs:
        parameters:
          - name: pfparam
      container:
        image: alpine:3.15.4
        command: [sh, -c]
        args:
          - |
            if [ "{{inputs.parameters.pfparam}}" = "fail" ]; then exit 1; else exit 0; fi
status:
  phase: Failed
  conditions:
  - status: "True"
    type: Completed
  nodes:
    workflow-retry:
      id: workflow-retry
      name: workflow-retry
      displayName: workflow-retry
      type: DAG
      phase: Failed
      templateName: main
      templateScope: local/workflow-retry
      startedAt: "2026-03-24T00:40:00Z"
      finishedAt: "2026-03-24T00:42:32Z"
      children:
        - workflow-retry-2014360908
      outboundNodes:
        - workflow-retry-3976347509
        - workflow-retry-1861571805
    workflow-retry-2014360908:
      id: workflow-retry-2014360908
      name: workflow-retry.launch
      displayName: launch
      type: TaskGroup
      phase: Failed
      boundaryID: workflow-retry
      templateName: passfail
      templateScope: local/workflow-retry
      startedAt: "2026-03-24T00:40:00Z"
      finishedAt: "2026-03-24T00:42:22Z"
      nodeFlag: {}
      children:
        - workflow-retry-816771446
        - workflow-retry-1743784750
    workflow-retry-816771446:
      id: workflow-retry-816771446
      name: workflow-retry.launch(0:pass)
      displayName: launch(0:pass)
      type: Retry
      phase: Succeeded
      boundaryID: workflow-retry
      templateName: passfail
      templateScope: local/workflow-retry
      startedAt: "2026-03-24T00:40:00Z"
      finishedAt: "2026-03-24T00:41:25Z"
      nodeFlag:
        retried: true
      children:
        - workflow-retry-3976347509
    workflow-retry-3976347509:
      id: workflow-retry-3976347509
      name: workflow-retry.launch(0:pass)(0)
      displayName: launch(0:pass)(0)
      type: Pod
      phase: Succeeded
      boundaryID: workflow-retry
      hostNodeName: node1
      templateName: passfail
      templateScope: local/workflow-retry
      startedAt: "2026-03-24T00:40:00Z"
      finishedAt: "2026-03-24T00:41:25Z"
      taskResultSynced: true
      inputs:
        parameters:
          - name: pfparam
            value: pass
      outputs:
        exitCode: "0"
    workflow-retry-1743784750:
      id: workflow-retry-1743784750
      name: workflow-retry.launch(1:fail)
      displayName: launch(1:fail)
      type: Retry
      phase: Failed
      boundaryID: workflow-retry
      templateName: passfail
      templateScope: local/workflow-retry
      startedAt: "2026-03-24T00:40:00Z"
      finishedAt: "2026-03-24T00:42:22Z"
      message: No more retries left
      nodeFlag:
        retried: true
      children:
        - workflow-retry-1861571805
    workflow-retry-1861571805:
      id: workflow-retry-1861571805
      name: workflow-retry.launch(1:fail)(0)
      displayName: launch(1:fail)(0)
      type: Pod
      phase: Failed
      boundaryID: workflow-retry
      hostNodeName: node1
      templateName: passfail
      templateScope: local/workflow-retry
      startedAt: "2026-03-24T00:40:00Z"
      finishedAt: "2026-03-24T00:42:22Z"
      taskResultSynced: true
      inputs:
        parameters:
          - name: pfparam
            value: fail
      outputs:
        exitCode: "1"
  startedAt: "2026-03-24T00:40:00Z"
  finishedAt: "2026-03-24T00:42:32Z"`

	wf := wfv1.MustUnmarshalWorkflow(workflowYaml)

	// Retry with parameter override: change wfparams to ["fail"]
	parameters := []string{`wfparams=["fail"]`}
	retryWf, podsToDelete, err := FormulateRetryWorkflow(ctx, wf, false, "", parameters)
	require.NoError(t, err)
	require.NotNil(t, retryWf)

	// Verify the workflow parameter was overridden
	for _, p := range retryWf.Spec.Arguments.Parameters {
		if p.Name == "wfparams" {
			assert.Equal(t, `["fail"]`, p.GetValue(),
				"wfparams should be overridden to [\"fail\"]")
		}
	}

	// BUG ASSERTION (issue #15802):
	// The stale node launch(0:pass) from the old parameter expansion should NOT exist
	// in the retry workflow, because the new parameter ["fail"] will expand differently.
	// If it still exists, the controller will create launch(0:fail) alongside the stale
	// launch(0:pass), resulting in two children in the TaskGroup and a stuck workflow.
	_, staleNodeExists := retryWf.Status.Nodes["workflow-retry-816771446"] // launch(0:pass)
	assert.False(t, staleNodeExists,
		"Stale node launch(0:pass) should be deleted when parameter override changes withParam expansion")

	_, stalePodExists := retryWf.Status.Nodes["workflow-retry-3976347509"] // launch(0:pass)(0)
	assert.False(t, stalePodExists,
		"Stale pod launch(0:pass)(0) should be deleted when parameter override changes withParam expansion")

	// The failed nodes should be deleted (standard retry behavior)
	_, failedRetryExists := retryWf.Status.Nodes["workflow-retry-1743784750"] // launch(1:fail)
	assert.False(t, failedRetryExists,
		"Failed retry node launch(1:fail) should be deleted")

	_, failedPodExists := retryWf.Status.Nodes["workflow-retry-1861571805"] // launch(1:fail)(0)
	assert.False(t, failedPodExists,
		"Failed pod launch(1:fail)(0) should be deleted")

	// The TaskGroup should be reset to Running
	taskGroupNode, ok := retryWf.Status.Nodes["workflow-retry-2014360908"] // launch TaskGroup
	require.True(t, ok, "TaskGroup node should exist")
	assert.Equal(t, wfv1.NodeRunning, taskGroupNode.Phase,
		"TaskGroup should be reset to Running")

	// The TaskGroup should have NO children (all old expansion nodes should be cleaned up)
	assert.Empty(t, taskGroupNode.Children,
		"TaskGroup children should be empty after parameter override changes the expansion")

	// The failed pod should be in the deletion list
	assert.Contains(t, podsToDelete, "workflow-retry-passfail-1861571805",
		"Failed pod should be in deletion list")

	// The succeeded pod from the stale expansion should also be in the deletion list
	assert.Contains(t, podsToDelete, "workflow-retry-passfail-3976347509",
		"Stale succeeded pod should also be in deletion list")
}

// retryMultiParentTaskGroup is a diamond where the failed leaf X has two ancestry
// branches: one through a plain pod (P) and one through a fan-out TaskGroup (G,
// expanded into G0/G1). X therefore has more than one parent, and whether a retry
// resets G depends on which branch resetPath walks up from X.
const retryMultiParentTaskGroup = `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  annotations:
    workflows.argoproj.io/pod-name-format: v2
  name: retry-multiparent
  namespace: argo
  labels:
    workflows.argoproj.io/completed: "true"
    workflows.argoproj.io/phase: Failed
spec:
  entrypoint: main
  templates:
  - name: main
    dag:
      tasks:
      - name: P
        template: echo
      - name: G
        template: echo
        withItems: [a, b]
      - name: X
        template: echo
        depends: P && G
  - name: echo
    container:
      image: alpine:3.7
      command: [echo]
status:
  phase: Failed
  nodes:
    retry-multiparent:
      id: retry-multiparent
      name: retry-multiparent
      displayName: retry-multiparent
      type: DAG
      phase: Failed
      templateName: main
      children:
      - retry-multiparent-P
      - retry-multiparent-G
    retry-multiparent-P:
      id: retry-multiparent-P
      name: retry-multiparent.P
      displayName: P
      type: Pod
      phase: Succeeded
      boundaryID: retry-multiparent
      templateName: echo
      children:
      - retry-multiparent-X
    retry-multiparent-G:
      id: retry-multiparent-G
      name: retry-multiparent.G
      displayName: G
      type: TaskGroup
      phase: Succeeded
      boundaryID: retry-multiparent
      templateName: echo
      nodeFlag: {}
      children:
      - retry-multiparent-G0
      - retry-multiparent-G1
    retry-multiparent-G0:
      id: retry-multiparent-G0
      name: retry-multiparent.G(0:a)
      displayName: G(0:a)
      type: Pod
      phase: Succeeded
      boundaryID: retry-multiparent
      templateName: echo
      children:
      - retry-multiparent-X
    retry-multiparent-G1:
      id: retry-multiparent-G1
      name: retry-multiparent.G(1:b)
      displayName: G(1:b)
      type: Pod
      phase: Succeeded
      boundaryID: retry-multiparent
      templateName: echo
      children:
      - retry-multiparent-X
    retry-multiparent-X:
      id: retry-multiparent-X
      name: retry-multiparent.X
      displayName: X
      type: Pod
      phase: Failed
      boundaryID: retry-multiparent
      templateName: echo
`

// TestFormulateRetryWorkflowDeterministicReset guards against map-order dependence
// in FormulateRetryWorkflow. A node with more than one parent is assigned a single
// parent by newWorkflowsDag, and resetPath walks that one chain. If the parent is
// chosen by Go map iteration order, retrying the same workflow can reset different
// nodes from one call to the next. The set of nodes a retry resets must be stable.
func TestFormulateRetryWorkflowDeterministicReset(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	resetNodeIDs := func() map[string]bool {
		wf := wfv1.MustUnmarshalWorkflow(retryMultiParentTaskGroup)
		newWf, _, err := FormulateRetryWorkflow(ctx, wf, false, "", nil)
		require.NoError(t, err)
		reset := make(map[string]bool)
		for _, node := range newWf.Status.Nodes {
			if node.Phase == wfv1.NodeRunning {
				reset[node.ID] = true
			}
		}
		return reset
	}

	want := resetNodeIDs()
	for i := range 50 {
		require.Equal(t, want, resetNodeIDs(), "reset set differed between retry invocations on iteration %d", i)
	}
}

func TestOverrideArtifacts(t *testing.T) {
	t.Run("Override artifact key in workflow arguments", func(t *testing.T) {
		wf := &wfv1.Workflow{
			Spec: wfv1.WorkflowSpec{
				Arguments: wfv1.Arguments{
					Artifacts: []wfv1.Artifact{
						{
							Name: "my-artifact",
							ArtifactLocation: wfv1.ArtifactLocation{
								S3: &wfv1.S3Artifact{
									Key: "original-key",
								},
							},
						},
					},
				},
			},
		}

		artifacts := []string{"my-artifact=new-key"}
		err := overrideArtifacts(wf, artifacts)
		require.NoError(t, err)

		key, err := wf.Spec.Arguments.Artifacts[0].GetKey()
		require.NoError(t, err)
		assert.Equal(t, "new-key", key)
	})

	t.Run("Override multiple artifacts", func(t *testing.T) {
		wf := &wfv1.Workflow{
			Spec: wfv1.WorkflowSpec{
				Arguments: wfv1.Arguments{
					Artifacts: []wfv1.Artifact{
						{
							Name: "artifact1",
							ArtifactLocation: wfv1.ArtifactLocation{
								S3: &wfv1.S3Artifact{
									Key: "key1",
								},
							},
						},
						{
							Name: "artifact2",
							ArtifactLocation: wfv1.ArtifactLocation{
								S3: &wfv1.S3Artifact{
									Key: "key2",
								},
							},
						},
					},
				},
			},
		}

		artifacts := []string{"artifact1=new-key1", "artifact2=new-key2"}
		err := overrideArtifacts(wf, artifacts)
		require.NoError(t, err)

		key1, err := wf.Spec.Arguments.Artifacts[0].GetKey()
		require.NoError(t, err)
		assert.Equal(t, "new-key1", key1)

		key2, err := wf.Spec.Arguments.Artifacts[1].GetKey()
		require.NoError(t, err)
		assert.Equal(t, "new-key2", key2)
	})

	t.Run("Override with StoredWorkflowSpec", func(t *testing.T) {
		wf := &wfv1.Workflow{
			Spec: wfv1.WorkflowSpec{
				Arguments: wfv1.Arguments{
					Artifacts: []wfv1.Artifact{
						{
							Name: "my-artifact",
							ArtifactLocation: wfv1.ArtifactLocation{
								S3: &wfv1.S3Artifact{
									Key: "original-key",
								},
							},
						},
					},
				},
			},
			Status: wfv1.WorkflowStatus{
				StoredWorkflowSpec: &wfv1.WorkflowSpec{
					Arguments: wfv1.Arguments{
						Artifacts: []wfv1.Artifact{
							{
								Name: "my-artifact",
								ArtifactLocation: wfv1.ArtifactLocation{
									S3: &wfv1.S3Artifact{
										Key: "stored-key",
									},
								},
							},
						},
					},
				},
			},
		}

		artifacts := []string{"my-artifact=new-key"}
		err := overrideArtifacts(wf, artifacts)
		require.NoError(t, err)

		// Check main spec
		key, err := wf.Spec.Arguments.Artifacts[0].GetKey()
		require.NoError(t, err)
		assert.Equal(t, "new-key", key)

		// Check stored spec
		storedKey, err := wf.Status.StoredWorkflowSpec.Arguments.Artifacts[0].GetKey()
		require.NoError(t, err)
		assert.Equal(t, "new-key", storedKey)
	})

	t.Run("Invalid format should return error", func(t *testing.T) {
		wf := &wfv1.Workflow{
			Spec: wfv1.WorkflowSpec{
				Arguments: wfv1.Arguments{
					Artifacts: []wfv1.Artifact{},
				},
			},
		}

		artifacts := []string{"invalid-format"}
		err := overrideArtifacts(wf, artifacts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "expected artifact of the form: NAME=KEY")
	})

	t.Run("Empty artifacts should not error", func(t *testing.T) {
		wf := &wfv1.Workflow{
			Spec: wfv1.WorkflowSpec{
				Arguments: wfv1.Arguments{
					Artifacts: []wfv1.Artifact{},
				},
			},
		}

		artifacts := []string{}
		err := overrideArtifacts(wf, artifacts)
		assert.NoError(t, err)
	})
}

func TestParseArtifactOverrides(t *testing.T) {
	t.Run("valid single override", func(t *testing.T) {
		got, err := ParseArtifactOverrides([]string{"my-artifact=new-key"})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"my-artifact": "new-key"}, got)
	})

	t.Run("valid multiple overrides", func(t *testing.T) {
		got, err := ParseArtifactOverrides([]string{"a=1", "b=2"})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"a": "1", "b": "2"}, got)
	})

	t.Run("empty input returns empty map", func(t *testing.T) {
		got, err := ParseArtifactOverrides(nil)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("duplicate name: last one wins", func(t *testing.T) {
		got, err := ParseArtifactOverrides([]string{"a=1", "a=2"})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"a": "2"}, got)
	})

	t.Run("missing '=' is rejected", func(t *testing.T) {
		_, err := ParseArtifactOverrides([]string{"no-equals-sign"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "expected artifact of the form: NAME=KEY")
	})

	t.Run("empty name is rejected", func(t *testing.T) {
		_, err := ParseArtifactOverrides([]string{"=key"})
		require.Error(t, err)
	})

	t.Run("empty key is rejected", func(t *testing.T) {
		_, err := ParseArtifactOverrides([]string{"name="})
		require.Error(t, err)
	})
}

func TestApplyOverridesToTemplateArtifacts(t *testing.T) {
	templateArtifacts := []wfv1.Artifact{
		{
			Name: "artifact-a",
			ArtifactLocation: wfv1.ArtifactLocation{
				S3: &wfv1.S3Artifact{Key: "original-a"},
			},
		},
		{
			Name: "artifact-b",
			ArtifactLocation: wfv1.ArtifactLocation{
				S3: &wfv1.S3Artifact{Key: "original-b"},
			},
		},
	}

	t.Run("applies override key to matching artifact", func(t *testing.T) {
		applied, err := ApplyOverridesToTemplateArtifacts(templateArtifacts, map[string]string{"artifact-a": "new-a"})
		require.NoError(t, err)
		require.Len(t, applied, 1)
		key, err := applied[0].GetKey()
		require.NoError(t, err)
		assert.Equal(t, "new-a", key)
	})

	t.Run("unmatched override name is an error", func(t *testing.T) {
		// A typo'd or stale override that matches no template artifact must surface as an
		// error, not be silently dropped after the caller was told the upload succeeded.
		_, err := ApplyOverridesToTemplateArtifacts(templateArtifacts, map[string]string{"no-such-artifact": "new-key"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no-such-artifact")
	})

	t.Run("empty overrides yields empty result", func(t *testing.T) {
		applied, err := ApplyOverridesToTemplateArtifacts(templateArtifacts, map[string]string{})
		require.NoError(t, err)
		assert.Empty(t, applied)
	})

	t.Run("partial override applies only to matching artifacts, leaving original template untouched", func(t *testing.T) {
		applied, err := ApplyOverridesToTemplateArtifacts(templateArtifacts, map[string]string{"artifact-b": "new-b"})
		require.NoError(t, err)
		require.Len(t, applied, 1)
		assert.Equal(t, "artifact-b", applied[0].Name)
		key, err := applied[0].GetKey()
		require.NoError(t, err)
		assert.Equal(t, "new-b", key)

		// The pure function must not mutate its input.
		originalKey, err := templateArtifacts[1].GetKey()
		require.NoError(t, err)
		assert.Equal(t, "original-b", originalKey)
	})
}

func TestApplySubmitOptsWithArtifacts(t *testing.T) {
	t.Run("Apply submit opts with artifact overrides", func(t *testing.T) {
		wf := &wfv1.Workflow{
			Spec: wfv1.WorkflowSpec{
				Arguments: wfv1.Arguments{
					Artifacts: []wfv1.Artifact{
						{
							Name: "input-artifact",
							ArtifactLocation: wfv1.ArtifactLocation{
								S3: &wfv1.S3Artifact{
									Key: "default-key",
								},
							},
						},
					},
				},
			},
		}

		opts := &wfv1.SubmitOpts{
			Artifacts: []string{"input-artifact=uploads/new-key"},
		}

		err := ApplySubmitOpts(wf, opts)
		require.NoError(t, err)

		key, err := wf.Spec.Arguments.Artifacts[0].GetKey()
		require.NoError(t, err)
		assert.Equal(t, "uploads/new-key", key)
	})

	t.Run("Apply submit opts with parameters and artifacts", func(t *testing.T) {
		wf := &wfv1.Workflow{
			Spec: wfv1.WorkflowSpec{
				Arguments: wfv1.Arguments{
					Parameters: []wfv1.Parameter{
						{Name: "message", Value: wfv1.AnyStringPtr("hello")},
					},
					Artifacts: []wfv1.Artifact{
						{
							Name: "input-artifact",
							ArtifactLocation: wfv1.ArtifactLocation{
								S3: &wfv1.S3Artifact{
									Key: "default-key",
								},
							},
						},
					},
				},
			},
		}

		opts := &wfv1.SubmitOpts{
			Parameters: []string{"message=world"},
			Artifacts:  []string{"input-artifact=uploads/new-key"},
		}

		err := ApplySubmitOpts(wf, opts)
		require.NoError(t, err)

		// Check parameter override
		assert.Equal(t, "world", wf.Spec.Arguments.Parameters[0].Value.String())

		// Check artifact override
		key, err := wf.Spec.Arguments.Artifacts[0].GetKey()
		require.NoError(t, err)
		assert.Equal(t, "uploads/new-key", key)
	})

	t.Run("unmatched override on a self-contained workflow is an error", func(t *testing.T) {
		wf := &wfv1.Workflow{
			Spec: wfv1.WorkflowSpec{
				Arguments: wfv1.Arguments{
					Artifacts: []wfv1.Artifact{
						{Name: "input-artifact", ArtifactLocation: wfv1.ArtifactLocation{S3: &wfv1.S3Artifact{Key: "default-key"}}},
					},
				},
			},
		}

		err := ApplySubmitOpts(wf, &wfv1.SubmitOpts{Artifacts: []string{"typo=uploads/new-key"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "typo")
	})

	t.Run("unmatched override on a workflowTemplateRef workflow is deferred, not an error", func(t *testing.T) {
		// A templateRef workflow has no artifacts of its own here; the overrides target the
		// referenced template and are validated on the templateRef path instead, so this
		// no-op must not error.
		wf := &wfv1.Workflow{
			Spec: wfv1.WorkflowSpec{
				WorkflowTemplateRef: &wfv1.WorkflowTemplateRef{Name: "some-template"},
			},
		}

		err := ApplySubmitOpts(wf, &wfv1.SubmitOpts{Artifacts: []string{"input-artifact=uploads/new-key"}})
		require.NoError(t, err)
	})
}

func TestOverrideParametersKeepsPattern(t *testing.T) {
	wf := &wfv1.Workflow{Spec: wfv1.WorkflowSpec{Arguments: wfv1.Arguments{Parameters: []wfv1.Parameter{
		{Name: "version", Value: wfv1.AnyStringPtr("v1"), Pattern: "^v"},
		{Name: "other", Value: wfv1.AnyStringPtr("x")},
	}}}}
	require.NoError(t, overrideParameters(wf, []string{"version=latest", "new=y"}))
	assert.Equal(t, []wfv1.Parameter{
		{Name: "version", Value: wfv1.AnyStringPtr("latest"), Pattern: "^v"},
		{Name: "new", Value: wfv1.AnyStringPtr("y")},
		{Name: "other", Value: wfv1.AnyStringPtr("x")},
	}, wf.Spec.Arguments.Parameters)
}
