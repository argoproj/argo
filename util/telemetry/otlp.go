package telemetry

import (
	"fmt"
	"os"
	"strings"
)

const (
	otlpEndpointEnv        = "OTEL_EXPORTER_OTLP_ENDPOINT"
	otlpMetricsEndpointEnv = "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"
	otlpTracesEndpointEnv  = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"

	otlpProtocolEnv        = "OTEL_EXPORTER_OTLP_PROTOCOL"
	otlpMetricsProtocolEnv = "OTEL_EXPORTER_OTLP_METRICS_PROTOCOL"
	otlpTracesProtocolEnv  = "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"
)

// otlpTransport is the transport an OTLP exporter uses.
type otlpTransport string

const (
	otlpTransportGRPC otlpTransport = "grpc"
	otlpTransportHTTP otlpTransport = "http"
)

// resolveOTLPEndpoint returns the signal-specific endpoint, falling back to the common OTLP endpoint.
func resolveOTLPEndpoint(signalEndpointEnv string) string {
	if endpoint := strings.TrimSpace(os.Getenv(signalEndpointEnv)); endpoint != "" {
		return endpoint
	}
	return strings.TrimSpace(os.Getenv(otlpEndpointEnv))
}

// resolveOTLPTransport returns the transport selected by the signal-specific protocol, falling back
// to the common OTLP protocol.
// These env vars match the official SDK: https://opentelemetry.io/docs/languages/sdk-configuration/otlp-exporter/#otel_exporter_otlp_protocol.
//
// An unset protocol means http/protobuf, as the OpenTelemetry specification says. argoexec runs in
// the workload's containers and so reads the environment the workload's own SDK reads: any other
// default sends argoexec's spans to the workload's endpoint over the wrong protocol.
func resolveOTLPTransport(signalProtocolEnv string) (otlpTransport, error) {
	protocol := os.Getenv(signalProtocolEnv)
	if protocol == "" {
		protocol = os.Getenv(otlpProtocolEnv)
	}
	switch {
	case protocol == "" || strings.HasPrefix(protocol, "http/"):
		return otlpTransportHTTP, nil
	case protocol == "grpc":
		return otlpTransportGRPC, nil
	default:
		return "", fmt.Errorf("invalid OTLP protocol %q", protocol)
	}
}
