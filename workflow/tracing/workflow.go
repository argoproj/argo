package tracing

import (
	"context"
	"errors"
	"strings"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/telemetry"
	"github.com/argoproj/argo-workflows/v4/util/wfcontext"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

func workflowID(name, namespace string) string {
	return namespace + "/" + name
}

func (trc *Tracing) createWorkflow(id string) (*workflowSpans, error) {
	trc.mutex.Lock()
	defer trc.mutex.Unlock()
	if _, ok := trc.workflows[id]; ok {
		return trc.workflows[id], errors.New("found an existing trace for a starting workflow")
	}
	trc.workflows[id] = &workflowSpans{
		nodes: make(map[string]nodeSpans),
	}
	return trc.workflows[id], nil
}

func (trc *Tracing) expectWorkflow(id string) (*workflowSpans, error) {
	trc.mutex.RLock()
	wf, ok := trc.workflows[id]
	trc.mutex.RUnlock()
	if !ok {
		createWf, _ := trc.createWorkflow(id)
		return createWf, errors.New("no existing trace for a running workflow")
	}
	return wf, nil
}

func (trc *Tracing) expectWorkflowNode(wfid, nodeid string) (*workflowSpans, *nodeSpans, error) {
	wfs, err := trc.expectWorkflow(wfid)
	if err != nil {
		return nil, nil, err
	}
	wfs.mutex.RLock()
	node, ok := wfs.nodes[nodeid]
	wfs.mutex.RUnlock()
	if !ok {
		createNode, _ := wfs.createNode(nodeid)
		return wfs, &createNode, errors.New("no existing trace for a running node")
	}
	return wfs, &node, nil
}

func (wfs *workflowSpans) createNode(id string) (nodeSpans, error) {
	wfs.mutex.Lock()
	defer wfs.mutex.Unlock()
	if _, ok := wfs.nodes[id]; ok {
		return wfs.nodes[id], errors.New("found an existing trace for a starting node")
	}
	wfs.nodes[id] = nodeSpans{}
	return wfs.nodes[id], nil
}

func (trc *Tracing) updateWorkflow(id string, spans *workflowSpans) {
	trc.mutex.Lock()
	defer trc.mutex.Unlock()
	trc.workflows[id] = spans
}

func (wfs *workflowSpans) updateNode(id string, spans *nodeSpans) {
	wfs.mutex.Lock()
	defer wfs.mutex.Unlock()
	wfs.nodes[id] = *spans
}

func (wfs *workflowSpans) deleteNode(id string) {
	wfs.mutex.Lock()
	defer wfs.mutex.Unlock()
	delete(wfs.nodes, id)
}

// callerSpanContext returns the span context in the workflow's trace context annotations.
// It is invalid if the traceparent annotation is missing or malformed.
// It extracts into a fresh context, so the span active in the controller never leaks in.
func callerSpanContext(annotations map[string]string) trace.SpanContext {
	carrier := propagation.MapCarrier{
		"traceparent": annotations[common.AnnotationKeyTraceParent],
		"tracestate":  annotations[common.AnnotationKeyTraceState],
	}
	return trace.SpanContextFromContext(propagation.TraceContext{}.Extract(context.Background(), carrier))
}

// childSpanID derives the span ID of a span below the workflow span from the workflow's
// identity and parts. Two workflows can share a trace in parent mode, so their spans
// must not get the same IDs just because they have the same name or node IDs.
func childSpanID(ctx context.Context, parts ...string) trace.SpanID {
	return telemetry.DeterministicSpanID(append(wfcontext.UIDList(ctx), parts...)...)
}

// RecordStartWorkflow starts the workflow span. What it does with a valid caller span
// context in the annotations depends on mode:
//   - link: the span is a new root with a link to the caller's span
//   - parent: the span is a child of the caller's span, in the caller's trace
//   - off: the annotations are ignored
//
// Without one, or in off mode, the span is a new root.
func (trc *Tracing) RecordStartWorkflow(ctx context.Context, name, namespace string, annotations map[string]string, mode config.TraceContextMode) context.Context {
	logger := logging.RequireLoggerFromContext(ctx)
	id := workflowID(name, namespace)
	spans, err := trc.createWorkflow(id)
	if err != nil {
		logger.WithError(err).Error(ctx, "tracing create workflow for start workflow failed")
		return ctx
	}
	var parent trace.SpanContext
	var links []trace.Link
	if mode != config.TraceContextModeOff {
		if caller := callerSpanContext(annotations); caller.IsValid() {
			if mode == config.TraceContextModeParent {
				parent = caller
			} else {
				links = []trace.Link{{SpanContext: caller}}
			}
		}
	}

	ts, err := parent.TraceState().Insert("workflow", id)
	if err != nil {
		logger.WithError(err).Error(ctx, "tracing StartWorkflow failed")
		return ctx
	}
	// A child of the caller keeps the caller's trace ID; only a new root gets a deterministic one
	var traceID trace.TraceID
	if !parent.IsValid() {
		traceID = telemetry.DeterministicTraceID(wfcontext.UIDList(ctx)...)
	}
	spanID := telemetry.DeterministicSpanID(wfcontext.UIDList(ctx)...)
	ctx = trace.ContextWithRemoteSpanContext(ctx, parent.WithTraceState(ts))
	ctx, span := trc.StartWorkflow(ctx, traceID, spanID, links, name, namespace)

	spans.workflow = &span
	trc.updateWorkflow(id, spans)
	return ctx
}

func (trc *Tracing) ChangeWorkflowPhase(ctx context.Context, name, namespace string, phase wfv1.WorkflowPhase) {
	logger := logging.RequireLoggerFromContext(ctx)
	id := workflowID(name, namespace)
	wf, err := trc.expectWorkflow(id)
	if err != nil {
		logger.WithError(err).Error(ctx, "tracing expect workflow failed")
		return
	}
	if wf.phase != nil {
		(*wf.phase).End()
	}
	spanID := childSpanID(ctx, string(phase))
	_, newSpan := trc.StartWorkflowPhase(ctx, spanID, string(phase))
	wf.phase = &newSpan
	trc.updateWorkflow(id, wf)
}

func (wfs *workflowSpans) endNodes() {
	wfs.mutex.Lock()
	defer wfs.mutex.Unlock()
	for _, node := range wfs.nodes {
		node.endNode(wfv1.NodeSkipped)
	}
}

func (trc *Tracing) EndWorkflow(ctx context.Context, name, namespace string, phase wfv1.WorkflowPhase) {
	logger := logging.RequireLoggerFromContext(ctx)
	id := workflowID(name, namespace)
	wf, err := trc.expectWorkflow(id)
	if err != nil {
		logger.WithError(err).Error(ctx, "tracing expect workflow failed")
		return
	}
	wf.endNodes()
	if wf.phase != nil {
		(*wf.phase).End()
	} else {
		logger.Error(ctx, "Unexpectedly didn't find a phase span for ending workflow")
	}
	if wf.workflow != nil {
		switch phase {
		case wfv1.WorkflowPending, wfv1.WorkflowRunning, wfv1.WorkflowUnknown:
			// Unexpected end
			(*wf.workflow).SetStatus(codes.Error, `Unexpected phase`)
		case wfv1.WorkflowSucceeded:
			(*wf.workflow).SetStatus(codes.Ok, ``)
		case wfv1.WorkflowFailed:
			(*wf.workflow).SetStatus(codes.Error, `Failed`)
		case wfv1.WorkflowError:
			(*wf.workflow).SetStatus(codes.Error, `Error`)
		}
		(*wf.workflow).End()
		trc.mutex.Lock()
		defer trc.mutex.Unlock()
		delete(trc.workflows, id)
	} else {
		logger.Error(ctx, "Unexpectedly didn't find a workflow span for ending workflow")
	}
}

func (trc *Tracing) RecoverWorkflowContext(ctx context.Context, id string) context.Context {
	trc.mutex.RLock()
	defer trc.mutex.RUnlock()
	if span, ok := trc.workflows[id]; ok {
		if span.workflow != nil {
			return trace.ContextWithSpan(ctx, *span.workflow)
		}
	}
	return ctx
}

// ContextWithNode returns ctx with the node's span installed as the active span.
// Child spans started afterwards (e.g. createWorkflowPod) then parent under the
// node span even when the node was first initialized in an earlier operate cycle
// (or earlier converge pass) and its span context is no longer carried in ctx —
// the case that otherwise produces "incorrect trace parentage". If the node span
// is unknown (tracing disabled, or node not yet started), ctx is returned unchanged.
func (trc *Tracing) ContextWithNode(ctx context.Context, name, namespace, nodeID string) context.Context {
	wfID := workflowID(name, namespace)
	trc.mutex.RLock()
	wfs, ok := trc.workflows[wfID]
	trc.mutex.RUnlock()
	if !ok {
		return ctx
	}
	wfs.mutex.RLock()
	node, ok := wfs.nodes[nodeID]
	wfs.mutex.RUnlock()
	if !ok || node.node == nil {
		return ctx
	}
	return trace.ContextWithSpan(ctx, *node.node)
}

func (trc *Tracing) RecordStartNode(ctx context.Context, name, namespace string, nodeID string, nodeType string, phase wfv1.NodePhase, message string) context.Context {
	logger := logging.RequireLoggerFromContext(ctx)
	wfID := namespace + "/" + name
	wf, err := trc.expectWorkflow(wfID)
	if err != nil {
		logger.WithError(err).Error(ctx, "tracing expect workflow for record start node failed")
		return ctx
	}
	node, err := wf.createNode(nodeID)
	if err != nil {
		logger.WithError(err).Error(ctx, "tracing create node failed")
		return ctx
	}
	spanID := childSpanID(ctx, nodeID)
	nodeCtx, span := trc.StartNode(ctx, spanID, nodeID, name, namespace, nodeType)
	node.node = &span
	wf.updateNode(nodeID, &node)
	trc.ChangeNodePhase(nodeCtx, wfID, nodeID, phase, message)
	return nodeCtx
}

func phaseMessage(phase wfv1.NodePhase, message string) string {
	switch phase {
	case wfv1.NodePending:
		splitReason := strings.Split(message, `:`)
		if splitReason[0] == "PodInitializing" {
			return ""
		}
		return splitReason[0]
	default:
		return ""
	}
}

func (trc *Tracing) ChangeNodePhase(ctx context.Context, wfID string, nodeID string, phase wfv1.NodePhase, message string) {
	logger := logging.RequireLoggerFromContext(ctx)
	wfs, node, err := trc.expectWorkflowNode(wfID, nodeID)
	if err != nil {
		logger.WithError(err).Error(ctx, "tracing expect node for node phase failed")
		return
	}
	shortMsg := phaseMessage(phase, message)
	spanOpts := []telemetry.NodePhaseSpanOption{}
	if shortMsg != "" {
		spanOpts = append(spanOpts, telemetry.WithMessage(shortMsg))
	}
	if node.phasePhase == phase && node.phaseMsg == shortMsg {
		return
	}
	node.endPhase()
	if node.node != nil {
		ctx = trace.ContextWithSpan(ctx, *node.node)
	}
	node.phasePhase = phase
	node.phaseMsg = shortMsg
	if phase.Fulfilled(nil) {
		trc.EndNode(ctx, wfID, nodeID, phase)
	} else {
		spanID := childSpanID(ctx, nodeID, string(phase))
		_, span := trc.StartNodePhase(ctx, spanID, nodeID, string(phase), spanOpts...)
		node.phase = &span
		wfs.updateNode(nodeID, node)
	}
}

func (node *nodeSpans) endPhase() {
	if node.phase != nil {
		(*node.phase).End()
		node.phase = nil
	}
}

func (node *nodeSpans) endNode(phase wfv1.NodePhase) bool {
	node.endPhase()
	if node.node != nil {
		switch phase {
		case wfv1.NodePending, wfv1.NodeRunning, wfv1.NodeSkipped, wfv1.NodeOmitted:
			(*node.node).SetStatus(codes.Error, `Unexpected phase`)
		case wfv1.NodeSucceeded:
			(*node.node).SetStatus(codes.Ok, ``)
		case wfv1.NodeFailed:
			(*node.node).SetStatus(codes.Error, `Failed`)
		case wfv1.NodeError:
			(*node.node).SetStatus(codes.Error, `Error`)
		}
		(*node.node).End()
		node.node = nil
		return true
	}
	return false
}

func (trc *Tracing) EndNode(ctx context.Context, wfID string, nodeID string, phase wfv1.NodePhase) {
	logger := logging.RequireLoggerFromContext(ctx)
	wfs, node, err := trc.expectWorkflowNode(wfID, nodeID)
	if err != nil {
		logger.WithError(err).Error(ctx, "tracing expect node for end node failed")
		return
	}
	if node.endNode(phase) {
		wfs.updateNode(nodeID, node)
	}
	wfs.deleteNode(nodeID)
}
