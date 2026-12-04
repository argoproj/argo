package telemetry

import (
	"context"
	"os"
	"sync"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/metric"
	metricsdk "go.opentelemetry.io/otel/sdk/metric"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

type Metrics struct {
	otelMeter *metric.Meter
	config    *MetricsConfig
	provider  *metricsdk.MeterProvider

	// Ensures mutual exclusion in instruments
	mutex       sync.RWMutex
	instruments map[string]*Instrument
}

func (m *Metrics) AddInstrument(name string, inst *Instrument) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	m.instruments[name] = inst
}

func (m *Metrics) GetInstrument(name string) *Instrument {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	inst, ok := m.instruments[name]
	if !ok {
		return nil
	}
	return inst
}

// IterateROInstruments iterates over every instrument for Read-Only purposes
func (m *Metrics) IterateROInstruments(fn func(i *Instrument)) {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	for _, i := range m.instruments {
		fn(i)
	}
}

// Shutdown flushes any remaining metrics and shuts down the meter provider.
func (m *Metrics) Shutdown(ctx context.Context) error {
	if m.provider != nil {
		return m.provider.Shutdown(ctx)
	}
	return nil
}

// NewMetrics creates a metrics provider configured with the enabled OTLP and Prometheus exporters.
func NewMetrics(ctx context.Context, serviceName, prometheusName string, config *MetricsConfig, extraOpts ...metricsdk.Option) (*Metrics, error) {
	options := make([]metricsdk.Option, 0)
	options = append(options, metricsdk.WithResource(workflowsResource(ctx, serviceName)))
	logger := logging.RequireLoggerFromContext(ctx)

	if endpoint := resolveOTLPEndpoint(otlpMetricsEndpointEnv); endpoint != "" {
		transport, err := resolveOTLPTransport(otlpMetricsProtocolEnv)
		if err != nil {
			logger.WithError(err).Error(ctx, "OTEL metric protocol invalid")
			os.Exit(1)
		}
		logger.WithFields(logging.Fields{"protocol": string(transport), "endpoint": endpoint}).Info(ctx, "Starting OTLP metrics exporter")
		switch transport {
		case otlpTransportGRPC:
			grpcExporter, err := otlpmetricgrpc.New(ctx, otlpmetricgrpc.WithTemporalitySelector(config.Temporality))
			if err != nil {
				return nil, err
			}
			options = append(options, metricsdk.WithReader(metricsdk.NewPeriodicReader(grpcExporter)))
		case otlpTransportHTTP:
			httpExporter, err := otlpmetrichttp.New(ctx, otlpmetrichttp.WithTemporalitySelector(config.Temporality))
			if err != nil {
				return nil, err
			}
			options = append(options, metricsdk.WithReader(metricsdk.NewPeriodicReader(httpExporter)))
		}
	}

	if config.Enabled {
		logger.Info(ctx, "Starting Prometheus metrics exporter")
		promExporter, err := config.prometheusMetricsExporter(prometheusName)
		if err != nil {
			return nil, err
		}
		options = append(options, metricsdk.WithReader(promExporter))
	}
	options = append(options, extraOpts...)
	options = append(options, view(config))

	provider := metricsdk.NewMeterProvider(options...)
	otel.SetMeterProvider(provider)

	// Add runtime metrics
	err := runtime.Start(runtime.WithMinimumReadMemStatsInterval(time.Second))
	if err != nil {
		return nil, err
	}

	meter := provider.Meter(serviceName)
	metrics := &Metrics{
		otelMeter:   &meter,
		config:      config,
		provider:    provider,
		instruments: make(map[string]*Instrument),
	}

	return metrics, nil
}

type AddMetric func(context.Context, *Metrics) error

func (m *Metrics) Populate(ctx context.Context, adders ...AddMetric) error {
	for _, adder := range adders {
		if err := adder(ctx, m); err != nil {
			return err
		}
	}
	return nil
}
