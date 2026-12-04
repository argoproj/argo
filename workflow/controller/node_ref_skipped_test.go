package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// TestNodeRefHostNodeNameSkipped checks that a step or task which reads
// hostNodeName of a skipped or omitted sibling still runs, and reads "".
// The validator accepts the reference for any step, but such a node never
// ran a pod, so the value was never set and the reader was never created.
func TestNodeRefHostNodeNameSkipped(t *testing.T) {
	for _, tc := range []struct {
		name, main, consumer string
	}{
		{"Steps", `
  - name: main
    steps:
    - - name: a
        template: work
        when: 'false'
    - - name: b
        template: print
        arguments:
          parameters:
          - name: simple
            value: 'x{{steps.a.hostNodeName}}x'
          - name: expr
            value: '{{= "x" + steps.a.hostNodeName + "x"}}'`, "skipped-host[1].b"},
		{"DAG", `
  - name: main
    dag:
      tasks:
      - name: a
        template: work
        when: 'false'
      - name: b
        depends: a
        template: print
        arguments:
          parameters:
          - name: simple
            value: 'x{{tasks.a.hostNodeName}}x'
          - name: expr
            value: '{{= "x" + tasks.a.hostNodeName + "x"}}'`, "skipped-host.b"},
		// b only runs if a fails, so it is omitted when a succeeds.
		{"DAGOmitted", `
  - name: main
    dag:
      tasks:
      - name: a
        template: work
      - name: b
        depends: a.Failed
        template: work
      - name: c
        depends: b.Omitted
        template: print
        arguments:
          parameters:
          - name: simple
            value: 'x{{tasks.b.hostNodeName}}x'
          - name: expr
            value: '{{= "x" + tasks.b.hostNodeName + "x"}}'`, "skipped-host.c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			cancel, controller := newController(ctx)
			defer cancel()
			wf := wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: skipped-host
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
			wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows("").Create(ctx, wf, metav1.CreateOptions{})
			require.NoError(t, err)
			var consumer *apiv1.Pod
			for range 6 {
				woc := r4Operate(t, ctx, controller, wf)
				pods, err := listPods(ctx, woc)
				require.NoError(t, err)
				for i := range pods.Items {
					if pods.Items[i].Annotations[common.AnnotationKeyNodeName] == tc.consumer {
						consumer = &pods.Items[i]
					}
				}
				if consumer != nil {
					break
				}
				makePodsPhase(ctx, woc, apiv1.PodSucceeded)
			}
			require.NotNil(t, consumer, "the step reading a skipped step's hostNodeName was never created")
			assert.Equal(t, []string{"xx", "xx"}, consumer.Spec.Containers[1].Args)
		})
	}
}
