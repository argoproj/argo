package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/tracing"
)

var tracingTestWorkflow = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: tracing-test
  namespace: default
spec:
  entrypoint: main
  templates:
  - name: main
    container:
      image: busybox
      command: [echo, hello]
`

// TestTracingReconcileSpans verifies that reconciliation creates the expected spans
// with correct attributes, hierarchy, and trace context.
func TestTracingReconcileSpans(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	te, exporter, err := tracing.CreateDefaultTestTracing(ctx)
	require.NoError(t, err)

	cancel, controller := newController(ctx)
	defer cancel()

	controller.tracing = te

	wf := wfv1.MustUnmarshalWorkflow(tracingTestWorkflow)
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	// Verify workflow was processed
	assert.NotEmpty(t, woc.wf.Status.Nodes, "workflow should have nodes after reconciliation")

	// Verify reconcileWorkflow span
	reconcileSpan, err := exporter.GetSpanByName("reconcileWorkflow")
	require.NoError(t, err, "reconcileWorkflow span should exist")
	assert.Equal(t, "reconcileWorkflow", reconcileSpan.Name())
	assert.Equal(t, trace.SpanKindInternal, reconcileSpan.SpanKind())

	// Verify reconcileTaskResults span
	taskResultsSpan, err := exporter.GetSpanByName("reconcileTaskResults")
	require.NoError(t, err, "reconcileTaskResults span should exist")
	assert.Equal(t, "reconcileTaskResults", taskResultsSpan.Name())
	assert.Equal(t, trace.SpanKindInternal, taskResultsSpan.SpanKind())

	// Verify hierarchy: reconcileTaskResults -> reconcileWorkflow
	assert.Equal(t, reconcileSpan.SpanContext().SpanID(), taskResultsSpan.Parent().SpanID(),
		"reconcileTaskResults parent should be reconcileWorkflow")

	// Verify both spans share the same trace ID
	assert.Equal(t, reconcileSpan.SpanContext().TraceID(), taskResultsSpan.SpanContext().TraceID(),
		"reconcileTaskResults should share trace ID with reconcileWorkflow")
}

var tracingTestWorkflowWithTraceContext = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: tracing-test-trace-context
  namespace: default
  annotations:
    otel.workflows.argoproj.io/traceparent: 00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01
spec:
  entrypoint: main
  templates:
  - name: main
    container:
      image: busybox
      command: [echo, hello]
`

// TestTracingTraceContextAnnotations verifies what each tracing.traceContext mode does with a
// workflow's trace context annotations, all the way to the pod's TRACEPARENT.
func TestTracingTraceContextAnnotations(t *testing.T) {
	const (
		callerTraceID = "0af7651916cd43dd8448eb211c80319c"
		callerSpanID  = "b7ad6b7169203331"
	)
	tests := []struct {
		mode config.TraceContextMode
		// the workflow continues the caller's trace, rather than linking to it
		wantCallerTrace bool
	}{
		{mode: "", wantCallerTrace: false}, // unset, so the default: link
		{mode: config.TraceContextModeParent, wantCallerTrace: true},
	}
	for _, tt := range tests {
		t.Run(string(tt.mode), func(t *testing.T) {
			ctx := logging.TestContext(t.Context())

			te, exporter, err := tracing.CreateDefaultTestTracing(ctx)
			require.NoError(t, err)

			cancel, controller := newController(ctx)
			defer cancel()

			controller.tracing = te
			controller.Config.Tracing.TraceContext = tt.mode

			wf := wfv1.MustUnmarshalWorkflow(tracingTestWorkflowWithTraceContext)
			woc := newWorkflowOperationCtx(ctx, wf, controller)
			woc.operate(ctx)
			// The workflow span is only exported once it ends
			te.EndWorkflow(ctx, wf.Name, wf.Namespace, wfv1.WorkflowSucceeded)

			workflowSpan, err := exporter.GetSpanByName("workflow")
			require.NoError(t, err)
			traceID := workflowSpan.SpanContext().TraceID().String()
			assert.Equal(t, tt.wantCallerTrace, traceID == callerTraceID)
			if tt.wantCallerTrace {
				assert.Equal(t, callerSpanID, workflowSpan.Parent().SpanID().String())
				assert.Empty(t, workflowSpan.Links())
			} else {
				assert.False(t, workflowSpan.Parent().IsValid())
				require.Len(t, workflowSpan.Links(), 1)
				assert.Equal(t, callerSpanID, workflowSpan.Links()[0].SpanContext.SpanID().String())
			}

			reconcileSpan, err := exporter.GetSpanByName("reconcileWorkflow")
			require.NoError(t, err)
			assert.Equal(t, traceID, reconcileSpan.SpanContext().TraceID().String())
			assert.Equal(t, traceID, woc.wf.Annotations[common.AnnotationKeyTraceID])

			pods, err := listPods(ctx, woc)
			require.NoError(t, err)
			require.Len(t, pods.Items, 1)
			traceparent, _ := envValue(&pods.Items[0].Spec.Containers[0], "TRACEPARENT")
			assert.Contains(t, traceparent, "-"+traceID+"-", "pod TRACEPARENT should be in the workflow's trace")
			assert.NotContains(t, traceparent, callerSpanID, "pod TRACEPARENT should have its own span ID")
		})
	}
}
