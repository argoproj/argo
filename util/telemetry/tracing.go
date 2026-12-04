package telemetry

import (
	"context"
	"os"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	tracesdk "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

type Span struct {
	name       string
	children   []*Span
	attributes []BuiltinAttribute
}

type Spans []*Span

// RuntimeName returns the span name as it appears at runtime (lowerCamelCase).
// This matches what's passed to tracer.Start() in the generated code.
func (s *Span) RuntimeName() string {
	return s.name
}

// Children returns the direct children of this span.
func (s *Span) Children() []*Span {
	return s.children
}

// HasChild returns true if this span has a child with the given runtime name.
func (s *Span) HasChild(runtimeName string) bool {
	for _, child := range s.children {
		if child.RuntimeName() == runtimeName {
			return true
		}
	}
	return false
}

// FindDescendant searches recursively for a descendant span with the given runtime name.
// Returns nil if not found.
func (s *Span) FindDescendant(runtimeName string) *Span {
	for _, child := range s.children {
		if child.RuntimeName() == runtimeName {
			return child
		}
		if found := child.FindDescendant(runtimeName); found != nil {
			return found
		}
	}
	return nil
}

// AllDescendantNames returns all descendant span runtime names (depth-first).
func (s *Span) AllDescendantNames() []string {
	var names []string
	s.collectDescendantNames(&names)
	return names
}

func (s *Span) collectDescendantNames(names *[]string) {
	for _, child := range s.children {
		*names = append(*names, child.RuntimeName())
		child.collectDescendantNames(names)
	}
}

// ExpectedChildren returns the runtime names of expected children.
func (s *Span) ExpectedChildren() []string {
	names := make([]string, len(s.children))
	for i, child := range s.children {
		names[i] = child.RuntimeName()
	}
	return names
}

type Tracing struct {
	provider *tracesdk.TracerProvider
	tracer   trace.Tracer
}

// NewTracing creates a tracing provider configured with the enabled OTLP exporter.
func NewTracing(ctx context.Context, serviceName string, extraOpts ...tracesdk.TracerProviderOption) (*Tracing, error) {
	options := make([]tracesdk.TracerProviderOption, 0)
	options = append(options, tracesdk.WithResource(workflowsResource(ctx, serviceName)))
	options = append(options, extraOpts...)

	if endpoint := resolveOTLPEndpoint(otlpTracesEndpointEnv); endpoint != "" {
		logger := logging.RequireLoggerFromContext(ctx)
		transport, err := resolveOTLPTransport(otlpTracesProtocolEnv)
		if err != nil {
			logger.WithError(err).Error(ctx, "OTEL tracing protocol invalid")
			os.Exit(1)
		}
		logger.WithFields(logging.Fields{"protocol": string(transport), "endpoint": endpoint}).Info(ctx, "Starting OTLP tracing exporter")
		switch transport {
		case otlpTransportGRPC:
			grpcExporter, err := otlptracegrpc.New(ctx)
			if err != nil {
				return nil, err
			}
			options = append(options, tracesdk.WithBatcher(grpcExporter))
		case otlpTransportHTTP:
			httpExporter, err := otlptracehttp.New(ctx)
			if err != nil {
				return nil, err
			}
			options = append(options, tracesdk.WithBatcher(httpExporter))
		}
	}

	options = append(options, tracesdk.WithIDGenerator(&DeterministicIDGenerator{}))
	provider := tracesdk.NewTracerProvider(options...)
	otel.SetTracerProvider(provider)

	tracer := provider.Tracer(serviceName)
	tracing := &Tracing{
		provider: provider,
		tracer:   tracer,
	}
	return tracing, nil
}

// Shutdown flushes any remaining spans and shuts down the trace provider.
func (t *Tracing) Shutdown(ctx context.Context) error {
	if t.provider != nil {
		return t.provider.Shutdown(ctx)
	}
	return nil
}

// BreakTrace completely removes the trace from the context
// The next span created will be a top level trace,
// it does not traverse up the span tree to the parent
func (*Tracing) BreakTrace(ctx context.Context) context.Context {
	return trace.ContextWithSpan(ctx, noop.Span{})
}
