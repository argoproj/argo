package tracing

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/telemetry"
	"github.com/argoproj/argo-workflows/v4/util/wfcontext"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// ContextWithNode installs a started node's span as the active span, so a
// child span started later (in another operate cycle) parents under it. An
// unknown workflow or node leaves the context untouched.
func TestContextWithNode(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	trc, _, err := CreateDefaultTestTracing(ctx)
	require.NoError(t, err)

	assert.Equal(t, ctx, trc.ContextWithNode(ctx, "wf", "ns", "node-1"), "unknown workflow")

	wfCtx := trc.RecordStartWorkflow(ctx, "wf", "ns", nil, config.TraceContextModeLink)
	assert.Equal(t, wfCtx, trc.ContextWithNode(wfCtx, "wf", "ns", "node-1"), "unknown node")

	nodeCtx := trc.RecordStartNode(wfCtx, "wf", "ns", "node-1", "Pod", wfv1.NodePending, "")
	want := trace.SpanFromContext(nodeCtx).SpanContext()
	require.True(t, want.IsValid())

	got := trace.SpanFromContext(trc.ContextWithNode(ctx, "wf", "ns", "node-1")).SpanContext()
	assert.Equal(t, want.TraceID(), got.TraceID())
	assert.Equal(t, want.SpanID(), got.SpanID())
	assert.NotEqual(t, want.SpanID(), trace.SpanFromContext(wfCtx).SpanContext().SpanID(), "the node span, not the workflow span")
}

const (
	callerTraceID     = "0af7651916cd43dd8448eb211c80319c"
	callerSpanID      = "b7ad6b7169203331"
	callerTraceParent = "00-" + callerTraceID + "-" + callerSpanID + "-01"
	callerTraceState  = "caller=abc"
)

// workflowContext is the context the controller operates a workflow in
func workflowContext(t *testing.T, name, namespace string) context.Context {
	return wfcontext.InjectObjectMeta(logging.TestContext(t.Context()), &metav1.ObjectMeta{
		Name:              name,
		Namespace:         namespace,
		CreationTimestamp: metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	})
}

func TestRecordStartWorkflowTraceContext(t *testing.T) {
	validAnnotations := map[string]string{
		common.AnnotationKeyTraceParent: callerTraceParent,
		common.AnnotationKeyTraceState:  callerTraceState,
	}
	tests := []struct {
		name        string
		mode        config.TraceContextMode
		annotations map[string]string
		// what the workflow span should be relative to the caller's span
		wantParent bool
		wantLink   bool
	}{
		{name: "link, no annotations", mode: config.TraceContextModeLink},
		{name: "link, other prefix", mode: config.TraceContextModeLink, annotations: map[string]string{"opentelemetry.io/traceparent": callerTraceParent}},
		{name: "link, malformed", mode: config.TraceContextModeLink, annotations: map[string]string{common.AnnotationKeyTraceParent: "not-a-traceparent"}},
		{name: "link, valid", mode: config.TraceContextModeLink, annotations: validAnnotations, wantLink: true},
		{name: "parent, no annotations", mode: config.TraceContextModeParent},
		{name: "parent, malformed", mode: config.TraceContextModeParent, annotations: map[string]string{common.AnnotationKeyTraceParent: "not-a-traceparent"}},
		{name: "parent, valid", mode: config.TraceContextModeParent, annotations: validAnnotations, wantParent: true},
		{name: "off, valid", mode: config.TraceContextModeOff, annotations: validAnnotations},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := workflowContext(t, "my-wf", "my-ns")
			trc, exporter, err := CreateDefaultTestTracing(ctx)
			require.NoError(t, err)

			trc.RecordStartWorkflow(ctx, "my-wf", "my-ns", tt.annotations, tt.mode)
			trc.ChangeWorkflowPhase(trc.RecoverWorkflowContext(ctx, "my-ns/my-wf"), "my-wf", "my-ns", wfv1.WorkflowRunning)
			trc.EndWorkflow(ctx, "my-wf", "my-ns", wfv1.WorkflowSucceeded)

			span, err := exporter.GetSpanByName("workflow")
			require.NoError(t, err)
			sc := span.SpanContext()
			assert.Equal(t, telemetry.DeterministicSpanID(wfcontext.UIDList(ctx)...), sc.SpanID(), "the workflow span ID is always deterministic")
			assert.Equal(t, "my-ns/my-wf", sc.TraceState().Get("workflow"))

			phaseSpan, err := exporter.GetSpanByName("workflowPhase")
			require.NoError(t, err)
			assert.Equal(t, sc.TraceID(), phaseSpan.SpanContext().TraceID())
			assert.Equal(t, sc.SpanID(), phaseSpan.Parent().SpanID())
			assert.Equal(t, childSpanID(ctx, string(wfv1.WorkflowRunning)), phaseSpan.SpanContext().SpanID())

			if tt.wantParent {
				assert.Equal(t, callerTraceID, sc.TraceID().String(), "a child keeps the caller's trace ID")
				assert.Equal(t, callerSpanID, span.Parent().SpanID().String())
				assert.True(t, span.Parent().IsRemote())
				assert.Equal(t, "abc", sc.TraceState().Get("caller"), "a child inherits the caller's tracestate")
			} else {
				assert.False(t, span.Parent().IsValid(), "the workflow span should be a root")
				assert.Equal(t, telemetry.DeterministicTraceID(wfcontext.UIDList(ctx)...), sc.TraceID(), "a root gets the deterministic trace ID")
				assert.Empty(t, sc.TraceState().Get("caller"), "a root doesn't inherit the caller's tracestate")
			}

			if tt.wantLink {
				require.Len(t, span.Links(), 1)
				link := span.Links()[0].SpanContext
				assert.Equal(t, callerTraceID, link.TraceID().String())
				assert.Equal(t, callerSpanID, link.SpanID().String())
				assert.Equal(t, "abc", link.TraceState().Get("caller"))
			} else {
				assert.Empty(t, span.Links())
			}
		})
	}
}

// The sampling decision follows the caller only when the workflow span is its child
func TestRecordStartWorkflowUnsampledCaller(t *testing.T) {
	annotations := map[string]string{common.AnnotationKeyTraceParent: "00-" + callerTraceID + "-" + callerSpanID + "-00"}
	tests := []struct {
		mode        config.TraceContextMode
		wantSampled bool
	}{
		{mode: config.TraceContextModeParent, wantSampled: false},
		{mode: config.TraceContextModeLink, wantSampled: true},
	}
	for _, tt := range tests {
		t.Run(string(tt.mode), func(t *testing.T) {
			ctx := workflowContext(t, "my-wf", "my-ns")
			trc, exporter, err := CreateDefaultTestTracing(ctx)
			require.NoError(t, err)

			wfCtx := trc.RecordStartWorkflow(ctx, "my-wf", "my-ns", annotations, tt.mode)
			trc.EndWorkflow(ctx, "my-wf", "my-ns", wfv1.WorkflowSucceeded)

			assert.Equal(t, tt.wantSampled, trace.SpanContextFromContext(wfCtx).IsSampled())
			assert.Equal(t, tt.wantSampled, len(exporter.GetSpansByName("workflow")) == 1)
		})
	}
}

// Two workflows with the same name in different namespaces, started from the same caller span in
// parent mode, share a trace, so their node spans must not get the same span IDs.
func TestRecordStartWorkflowSharedTraceSpanIDs(t *testing.T) {
	annotations := map[string]string{common.AnnotationKeyTraceParent: callerTraceParent}
	ctx := logging.TestContext(t.Context())
	trc, exporter, err := CreateDefaultTestTracing(ctx)
	require.NoError(t, err)

	for _, namespace := range []string{"ns-a", "ns-b"} {
		wfCtx := workflowContext(t, "my-wf", namespace)
		wfCtx = trc.RecordStartWorkflow(wfCtx, "my-wf", namespace, annotations, config.TraceContextModeParent)
		trc.ChangeWorkflowPhase(wfCtx, "my-wf", namespace, wfv1.WorkflowRunning)
		trc.RecordStartNode(wfCtx, "my-wf", namespace, "my-wf", "Pod", wfv1.NodeRunning, "")
		trc.EndWorkflow(wfCtx, "my-wf", namespace, wfv1.WorkflowSucceeded)
	}

	seen := map[trace.SpanID]string{}
	for _, span := range exporter.GetSpans() {
		assert.Equal(t, callerTraceID, span.SpanContext().TraceID().String())
		if other, ok := seen[span.SpanContext().SpanID()]; ok {
			t.Errorf("span %s has the same span ID as span %s", span.Name(), other)
		}
		seen[span.SpanContext().SpanID()] = span.Name()
	}
	assert.Len(t, exporter.GetSpansByName("node"), 2)
}
