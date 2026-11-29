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
// no podName: it ran one pod per item, so there is no single name to give.
// The reference must never resolve to the name of a pod that does not exist,
// which is what computing a pod name for the step's group node would give.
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
	var woc *wfOperationCtx
	for range 6 {
		woc = r4Operate(t, ctx, controller, wf)
		makePodsPhase(ctx, woc, apiv1.PodSucceeded)
	}
	pods, err := listPods(ctx, woc)
	require.NoError(t, err)
	itemPods := map[string]bool{}
	for _, pod := range pods.Items {
		if pod.Annotations[common.AnnotationKeyNodeName] != "pod-name-items[1].b" {
			itemPods[pod.Name] = true
		}
	}
	require.Len(t, itemPods, 2, "one pod per item of step a")
	if b := podForNode(ctx, t, woc, "pod-name-items[1].b"); b != nil {
		arg := b.Spec.Containers[1].Args[0]
		assert.True(t, arg == "" || itemPods[arg], "step b got %q, the name of a pod that does not exist", arg)
	}
}
