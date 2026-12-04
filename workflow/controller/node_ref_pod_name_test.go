package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// podForNode returns the pod whose node-name annotation is nodeName, or nil.
func podForNode(ctx context.Context, t *testing.T, woc *wfOperationCtx, nodeName string) *apiv1.Pod {
	t.Helper()
	pods, err := listPods(ctx, woc)
	require.NoError(t, err)
	for i := range pods.Items {
		if pods.Items[i].Annotations[common.AnnotationKeyNodeName] == nodeName {
			return &pods.Items[i]
		}
	}
	return nil
}

// runUntilPod reconciles wf until the pod of node consumer exists. Every
// other pod is moved to the phase decide picks; the consumer's pod is left
// pending so its arguments can be read.
func runUntilPod(ctx context.Context, t *testing.T, controller *WorkflowController, wf *wfv1.Workflow, consumer string, decide func(*wfv1.NodeStatus) apiv1.PodPhase) (*wfOperationCtx, *apiv1.Pod) {
	t.Helper()
	wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows("").Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
	for range 8 {
		woc := r4Operate(t, ctx, controller, wf)
		if pod := podForNode(ctx, t, woc, consumer); pod != nil {
			return woc, pod
		}
		setPodPhases(ctx, woc, decide)
	}
	require.FailNow(t, "consumer pod was never created", consumer)
	return nil, nil
}

// TestNodeRefPodName checks that {{steps.<name>.podName}} and
// {{tasks.<name>.podName}} resolve to the name of the pod that ran the step
// or task, in both simple tags and expressions (#14980).
func TestNodeRefPodName(t *testing.T) {
	for _, tc := range []struct {
		name, main, producer, consumer string
	}{
		{"Steps", `
  - name: main
    steps:
    - - name: a
        template: work
    - - name: b
        template: print
        arguments:
          parameters:
          - name: simple
            value: '{{steps.a.podName}}'
          - name: expr
            value: '{{= steps.a.podName}}'`, "pod-name[0].a", "pod-name[1].b"},
		{"DAG", `
  - name: main
    dag:
      tasks:
      - name: a
        template: work
      - name: b
        depends: a
        template: print
        arguments:
          parameters:
          - name: simple
            value: '{{tasks.a.podName}}'
          - name: expr
            value: '{{= tasks.a.podName}}'`, "pod-name.a", "pod-name.b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			cancel, controller := newController(ctx)
			defer cancel()
			wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: pod-name
spec:
  entrypoint: main
  templates:` + tc.main + `
  - name: work
    container:
      image: alpine
      command: [echo, hi]
  - name: print
    inputs:
      parameters:
      - name: simple
      - name: expr
    container:
      image: alpine
      command: [echo]
      args: ['{{inputs.parameters.simple}}', '{{inputs.parameters.expr}}']
`)
			woc, consumer := runUntilPod(ctx, t, controller, wf, tc.consumer, func(*wfv1.NodeStatus) apiv1.PodPhase { return apiv1.PodSucceeded })
			producer := podForNode(ctx, t, woc, tc.producer)
			require.NotNil(t, producer, "producer pod")
			assert.Equal(t, []string{producer.Name, producer.Name}, consumer.Spec.Containers[1].Args)
		})
	}
}

// TestNodeRefPodNameRetried checks that a retried step's podName is the pod
// of its last attempt, not of the attempt that failed.
func TestNodeRefPodNameRetried(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: pod-name-retry
spec:
  entrypoint: main
  templates:
  - name: main
    steps:
    - - name: a
        template: work
    - - name: b
        template: print
        arguments:
          parameters:
          - name: p
            value: '{{steps.a.podName}}'
  - name: work
    retryStrategy:
      limit: 2
    container:
      image: alpine
      command: [echo, hi]
  - name: print
    inputs:
      parameters:
      - name: p
    container:
      image: alpine
      command: [echo]
      args: ['{{inputs.parameters.p}}']
`)
	failFirstAttempt := func(node *wfv1.NodeStatus) apiv1.PodPhase {
		if strings.HasSuffix(node.Name, ".a(0)") {
			return apiv1.PodFailed
		}
		return apiv1.PodSucceeded
	}
	woc, consumer := runUntilPod(ctx, t, controller, wf, "pod-name-retry[1].b", failFirstAttempt)
	first := podForNode(ctx, t, woc, "pod-name-retry[0].a(0)")
	last := podForNode(ctx, t, woc, "pod-name-retry[0].a(1)")
	require.NotNil(t, first, "first attempt pod")
	require.NotNil(t, last, "second attempt pod")
	require.NotEqual(t, first.Name, last.Name)
	assert.Equal(t, []string{last.Name}, consumer.Spec.Containers[1].Args)
}

// TestNodeRefPodNameExpanded checks that a step expanded with withItems has
// no podName: it runs one pod per item, so there is no single name to give.
// The reference is rejected when the workflow is validated, before any pod
// runs, rather than failing the consumer after the items have already run.
func TestNodeRefPodNameExpanded(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()
	wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: pod-name-items
spec:
  entrypoint: main
  templates:
  - name: main
    steps:
    - - name: a
        template: work
        withItems: [one, two]
    - - name: b
        template: print
        arguments:
          parameters:
          - name: p
            value: '{{steps.a.podName}}'
  - name: work
    container:
      image: alpine
      command: [echo, hi]
  - name: print
    inputs:
      parameters:
      - name: p
    container:
      image: alpine
      command: [echo]
      args: ['{{inputs.parameters.p}}']
`)
	wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows("").Create(ctx, wf, metav1.CreateOptions{})
	require.NoError(t, err)
	woc := r4Operate(t, ctx, controller, wf)
	assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
	assert.Contains(t, woc.wf.Status.Message, "failed to resolve {{steps.a.podName}}")
	pods, err := listPods(ctx, woc)
	require.NoError(t, err)
	assert.Empty(t, pods.Items, "no pod may run for a workflow that fails validation")
}

// TestNodeRefPodNameMemoHit checks that a step or task served from the
// memoization cache has an empty podName, as no pod ran for it. Without a
// retryStrategy its node is a Pod node with no pod behind it; with one it is
// a Retry node with no children. Either way the consumer must get "", not the
// name of a pod that never existed, and must not wait on a name that is never
// set.
func TestNodeRefPodNameMemoHit(t *testing.T) {
	for _, kind := range []struct{ name, entry string }{
		{"Steps", `
    steps:
    - - name: a
        template: memo
    - - name: c
        template: consume
        arguments:
          parameters:
          - name: x
            value: '{{steps.a.podName}}'`},
		{"DAG", `
    dag:
      tasks:
      - name: a
        template: memo
      - name: c
        depends: a
        template: consume
        arguments:
          parameters:
          - name: x
            value: '{{tasks.a.podName}}'`},
	} {
		for _, retry := range []struct{ name, strategy string }{
			{"NoRetry", ""},
			{"Retry", `
    retryStrategy:
      limit: "2"`},
		} {
			t.Run(kind.name+"/"+retry.name, func(t *testing.T) {
				name := strings.ToLower("pod-name-memo-" + kind.name + "-" + retry.name)
				woc := r4MetricsRun(t, `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: `+name+`
  namespace: default
spec:
  entrypoint: entry
  templates:
  - name: entry`+kind.entry+`
  - name: memo`+retry.strategy+`
    memoize:
      key: hit
      cache:
        configMap:
          name: `+name+`
    container:
      image: alpine
      command: [echo, hi]
    outputs:
      parameters:
      - name: p
        globalName: g
        valueFrom:
          path: /tmp/p
`+r4GlobalTemplates, 0, r4MemoCache(t, name, "M"), nil)
				assert.Equal(t, wfv1.WorkflowSucceeded, woc.wf.Status.Phase)
				a := woc.wf.Status.Nodes.FindByDisplayName("a")
				require.NotNil(t, a)
				require.NotNil(t, a.MemoizationStatus)
				require.True(t, a.MemoizationStatus.Hit, "a must be a cache hit")
				assert.Empty(t, r4InputParam(woc.wf, "c"), "a cache hit ran no pod, so podName is empty")
				c := woc.wf.Status.Nodes.FindByDisplayName("c")
				require.NotNil(t, c)
				pods, err := listPods(t.Context(), woc)
				require.NoError(t, err)
				require.Len(t, pods.Items, 1, "only c runs a pod")
				assert.Equal(t, c.Name, pods.Items[0].Annotations[common.AnnotationKeyNodeName])
			})
		}
	}
}
