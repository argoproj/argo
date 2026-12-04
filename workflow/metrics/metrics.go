package metrics

import (
	"context"
	"sync"

	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/telemetry"

	metricsdk "go.opentelemetry.io/otel/sdk/metric"
)

type Metrics struct {
	*telemetry.Metrics

	callbacks          Callbacks
	realtimeMutex      sync.Mutex
	customMetricsMutex sync.Mutex
	realtimeWorkflows  map[string][]realtimeTracker
	fallbackLogger     logging.Logger // use a logger from context if available
}

// New initializes telemetry and the controller's built-in instruments, returning
// any setup error before starting context-bound custom-metric garbage collection.
func New(ctx context.Context, serviceName, prometheusName string, config *telemetry.MetricsConfig, callbacks Callbacks, extraOpts ...metricsdk.Option) (*Metrics, error) {
	m, err := telemetry.NewMetrics(ctx, serviceName, prometheusName, config, extraOpts...)
	if err != nil {
		return nil, err
	}

	err = m.Populate(ctx,
		telemetry.AddVersion,
		telemetry.AddDeprecationCounter,
	)
	if err != nil {
		return nil, err
	}

	metrics := &Metrics{
		Metrics:           m,
		callbacks:         callbacks,
		realtimeWorkflows: make(map[string][]realtimeTracker),
		fallbackLogger:    logging.RequireLoggerFromContext(ctx),
	}

	err = metrics.populate(ctx,
		addIsLeader,
		addPodPhaseGauge,
		addPodPhaseCounter,
		addPodMissingCounter,
		addPodPendingCounter,
		addPodRestartCounter,
		addWorkflowPhaseGauge,
		addCronWfTriggerCounter,
		addCronWfPolicyCounter,
		addLocksTakenCounter,
		addLocksGauges,
		addPoolGauges,
		addWorkflowPhaseCounter,
		addWorkflowTemplateCounter,
		addWorkflowTemplateHistogram,
		addOperationDurationHistogram,
		addRetryStrategyTerminationsCounter,
		addCompletionRequeueHistograms,
		addErrorCounter,
		addLogCounter,
		addK8sRequests,
		addClientRateLimiterLatency,
		addWorkflowConditionGauge,
		addWorkQueueMetrics,
		addResourceRateLimiterLatency,
	)
	if err != nil {
		return nil, err
	}

	go metrics.customMetricsGC(ctx, config.TTL)

	return metrics, nil
}

type addMetric func(context.Context, *Metrics) error

func (m *Metrics) populate(ctx context.Context, adders ...addMetric) error {
	for _, adder := range adders {
		if err := adder(ctx, m); err != nil {
			return err
		}
	}
	return nil
}
