package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	gosync "sync"
	"sync/atomic"
	"time"

	syncpkg "github.com/argoproj/pkg/sync"
	"golang.org/x/time/rate"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	runtimeutil "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	v1 "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	"github.com/argoproj/argo-workflows/v4/util/logging"

	"github.com/argoproj/argo-workflows/v4"
	"github.com/argoproj/argo-workflows/v4/config"
	argoErr "github.com/argoproj/argo-workflows/v4/errors"
	"github.com/argoproj/argo-workflows/v4/persist/sqldb"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	wfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned"
	"github.com/argoproj/argo-workflows/v4/pkg/client/informers/externalversions"
	wfextvv1alpha1 "github.com/argoproj/argo-workflows/v4/pkg/client/informers/externalversions/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/pkg/plugins/spec"
	authutil "github.com/argoproj/argo-workflows/v4/util/auth"
	"github.com/argoproj/argo-workflows/v4/util/deprecation"
	"github.com/argoproj/argo-workflows/v4/util/env"
	"github.com/argoproj/argo-workflows/v4/util/errors"
	informerutil "github.com/argoproj/argo-workflows/v4/util/informer"
	rbacutil "github.com/argoproj/argo-workflows/v4/util/rbac"
	"github.com/argoproj/argo-workflows/v4/util/retry"
	utilsqldb "github.com/argoproj/argo-workflows/v4/util/sqldb"
	"github.com/argoproj/argo-workflows/v4/util/telemetry"
	waitutil "github.com/argoproj/argo-workflows/v4/util/wait"
	"github.com/argoproj/argo-workflows/v4/util/wfcontext"
	"github.com/argoproj/argo-workflows/v4/workflow/artifactrepositories"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	controllercache "github.com/argoproj/argo-workflows/v4/workflow/controller/cache"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/entrypoint"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/estimation"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/indexes"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/informer"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/pod"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/poolcontroller"
	"github.com/argoproj/argo-workflows/v4/workflow/cron"
	"github.com/argoproj/argo-workflows/v4/workflow/dispatch"
	"github.com/argoproj/argo-workflows/v4/workflow/events"
	"github.com/argoproj/argo-workflows/v4/workflow/gccontroller"
	"github.com/argoproj/argo-workflows/v4/workflow/hydrator"
	"github.com/argoproj/argo-workflows/v4/workflow/metrics"
	"github.com/argoproj/argo-workflows/v4/workflow/namespacedefaults"
	"github.com/argoproj/argo-workflows/v4/workflow/sync"
	"github.com/argoproj/argo-workflows/v4/workflow/tracing"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
	"github.com/argoproj/argo-workflows/v4/workflow/util/plugin"
)

const maxAllowedStackDepth = 100

// lastWrittenVersion records the most recent resourceVersion of a workflow
// that this controller has written, or has seen complete or be deleted.
type lastWrittenVersion struct {
	resourceVersion string
	// completedAt is set when the workflow completed or was deleted. The
	// record is retained for completedVersionRetention afterwards so that
	// stale copies of the workflow re-entering the informer can still be
	// rejected, and is then expired.
	completedAt time.Time
}

type lastWrittenVersions struct {
	versions    map[types.UID]lastWrittenVersion
	nextCleanup time.Time
	mutex       gosync.RWMutex
}

// WorkflowController is the controller for workflow resources
type WorkflowController struct {
	// namespace of the workflow controller
	namespace        string
	managedNamespace string

	configController config.Controller
	// Config is the workflow controller's configuration
	Config config.Config
	// get the artifact repository
	artifactRepositories artifactrepositories.Interface
	// get namespace-level workflow defaults
	namespaceDefaults namespacedefaults.Interface
	// get images
	entrypoint entrypoint.Interface

	// cliExecutorImage is the executor image as specified from the command line
	cliExecutorImage string

	// cliExecutorImagePullPolicy is the executor imagePullPolicy as specified from the command line
	cliExecutorImagePullPolicy string

	// cliExecutorLogFormat is the format in which argoexec will log
	// possible options are json/text
	cliExecutorLogFormat string

	// restConfig is used by controller to send a SIGUSR1 to the wait sidecar using remotecommand.NewSPDYExecutor().
	restConfig        *rest.Config
	kubeclientset     kubernetes.Interface
	rateLimiter       *rate.Limiter
	dynamicInterface  dynamic.Interface
	metadataInterface metadata.Interface
	wfclientset       wfclientset.Interface
	// dispatcher hands pooled tasks to hot worker pools
	dispatcher dispatch.Dispatcher
	// pooledTaskSetsGone remembers the pooled TaskSets found gone, so they aren't deleted again
	pooledTaskSetsGone goneTaskSets

	// maxStackDepth is a configurable limit to the depth of the "stack", which is increased with every nested call to
	// woc.executeProcessedTemplate and decreased when such calls return. This is used to prevent infinite recursion
	maxStackDepth int

	// indexWorkflowSemaphoreKeys enables the bySemaphoreConfigMap informer index (INDEX_WORKFLOW_SEMAPHORE_KEYS)
	indexWorkflowSemaphoreKeys bool

	// cacheGCPeriod controls how often memoization caches are GC'd; 0 disables GC (CACHE_GC_PERIOD)
	cacheGCPeriod time.Duration
	// semaphoreNotifyDelay is a slight delay when notifying/enqueueing workflows to the workqueue
	// that are waiting on a semaphore. This value is passed to AddAfter(). We delay adding the next
	// workflow because if we add immediately with AddRateLimited(), the next workflow will likely
	// be reconciled at a point in time before we have finished the current workflow reconciliation
	// as well as incrementing the semaphore counter availability, and so the next workflow will
	// believe it cannot run. By delaying for 1s, we would have finished the semaphore counter
	// updates, and the next workflow will see the updated availability. (SEMAPHORE_NOTIFY_DELAY)
	semaphoreNotifyDelay time.Duration
	// gcAfterNotHitDuration is how long a memoization cache entry may go unhit before GC removes it (CACHE_GC_AFTER_NOT_HIT_DURATION)
	gcAfterNotHitDuration time.Duration
	// artifactGCRetryWindow is how long after a workflow completes (or is deleted) a failed attempt to start
	// artifact GC keeps being retried before it is abandoned (ARGO_ARTIFACT_GC_RETRY_WINDOW)
	artifactGCRetryWindow time.Duration
	// healthzAge is the max age a workflow may go unreconciled before /healthz reports failure (HEALTHZ_AGE)
	healthzAge time.Duration
	// maxOperationTime is the maximum time a workflow operation is allowed to run for before requeuing the workflow onto the workqueue (MAX_OPERATION_TIME)
	maxOperationTime time.Duration
	// requeueTime is the default requeue interval for the workflow workqueue (DEFAULT_REQUEUE_TIME)
	requeueTime time.Duration
	// minCompletionRequeueDelay is the shortest wait before reconciling a workflow
	// after one of its nodes completes (COMPLETED_REQUEUE_TIME_MS), capped at
	// requeueTime. Nil disables it: completions use the normal rate-limited path.
	minCompletionRequeueDelay  *time.Duration
	completionDutyCyclePercent int

	// datastructures to support the processing of workflows and workflow pods
	wfInformer      cache.SharedIndexInformer
	nsInformer      cache.SharedIndexInformer
	wftmplInformer  wfextvv1alpha1.WorkflowTemplateInformer
	cwftmplInformer wfextvv1alpha1.ClusterWorkflowTemplateInformer
	PodController   *pod.Controller // Currently public for woc to access, but would rather an accessor
	// typedConfigMapInformer watches configmaps labelled with workflows.argoproj.io/configmap-type,
	// used to resolve parameters sourced from configmaps and to GC memoization caches
	typedConfigMapInformer cache.SharedIndexInformer
	// controllerConfigMapInformer watches the controller's own configmap to reload configuration on change
	controllerConfigMapInformer cache.SharedIndexInformer
	// semaphoreConfigMapInformer watches configmaps in the managed namespace to requeue workflows waiting on a semaphore whose configuration changed
	semaphoreConfigMapInformer cache.SharedIndexInformer
	wfQueue                    workqueue.TypedRateLimitingInterface[string]
	wfArchiveQueue             workqueue.TypedRateLimitingInterface[string]
	throttler                  sync.Throttler
	workflowKeyLock            syncpkg.KeyLock // used to lock workflows for exclusive modification or access
	sessionProxy               *utilsqldb.SessionProxy
	offloadNodeStatusRepo      sqldb.OffloadNodeStatusRepo
	hydrator                   hydrator.Interface
	wfArchive                  sqldb.WorkflowArchive
	estimatorFactory           estimation.EstimatorFactory
	syncManager                *sync.Manager
	metrics                    *metrics.Metrics
	tracing                    *tracing.Tracing
	eventRecorderManager       events.EventRecorderManager
	archiveLabelSelector       labels.Selector
	cacheFactory               controllercache.Factory
	wfTaskSetInformer          wfextvv1alpha1.WorkflowTaskSetInformer
	artGCTaskInformer          wfextvv1alpha1.WorkflowArtifactGCTaskInformer
	taskResultInformer         cache.SharedIndexInformer
	// pooledTaskSetInformer caches the metadata of pooled WorkflowTaskSets, which wfTaskSetInformer excludes
	pooledTaskSetInformer cache.SharedIndexInformer
	// poolPodInformer caches hot worker pool pods, which the pod controller doesn't see
	poolPodInformer cache.SharedIndexInformer
	// poolDeploymentInformer caches hot worker pools' Deployments; nil unless the pool controller runs
	poolDeploymentInformer cache.SharedIndexInformer
	// poolController creates and deletes hot worker pools; nil unless hot workers were enabled at start and the controller may manage Deployments
	poolController *poolcontroller.Controller
	// poolHealth reports hot worker pools' health for the nodes waiting on them; nil while hot workers are disabled
	poolHealth dispatch.PoolHealth
	// hotWorkersAtStart is whether hot workers were enabled when the controller started (recordHotWorkers)
	hotWorkersAtStart atomic.Int32

	// progressPatchTickDuration defines how often the executor will patch pod annotations if an updated progress is found.
	// Default is 1m and can be configured using the env var ARGO_PROGRESS_PATCH_TICK_DURATION.
	progressPatchTickDuration time.Duration
	// progressFileTickDuration defines how often the progress file is read.
	// Default is 3s and can be configured using the env var ARGO_PROGRESS_FILE_TICK_DURATION
	progressFileTickDuration           time.Duration
	executorPlugins                    map[string]map[string]*spec.Plugin // namespace -> name -> plugin
	enableWorkflowLevelExecutorPlugins bool

	// lastUnreconciledWorkflows is a map of workflows that have been recently unreconciled
	lastUnreconciledWorkflows map[string]*wfv1.Workflow

	lastWrittenVersions lastWrittenVersions
	// Protected by lastWrittenVersions.mutex so completion/deletion cannot race
	// with a finishing operation and resurrect its timing record.
	reconcileTimings map[types.UID]workflowReconcileTiming
}

const (
	workflowResyncPeriod                = 20 * time.Minute
	workflowTemplateResyncPeriod        = 20 * time.Minute
	clusterWorkflowTemplateResyncPeriod = 20 * time.Minute
	workflowExistenceCheckPeriod        = 1 * time.Minute
	workflowTaskSetResyncPeriod         = 20 * time.Minute
	configMapResyncPeriod               = 20 * time.Minute
)

// NewWorkflowController initializes a controller from its clients and startup configuration.
// COMPLETED_REQUEUE_TIME_MS optionally sets the minimum delay before reconciling a
// workflow after one of its nodes completes; unset or empty keeps normal rate limiting.
// A non-positive, malformed or overflowing override returns an error before initialization.
func NewWorkflowController(ctx context.Context, restConfig *rest.Config, kubeclientset kubernetes.Interface, wfclientset wfclientset.Interface, namespace, managedNamespace, executorImage, executorImagePullPolicy, executorLogFormat, configMap string, executorPlugins bool, workflowLevelExecutorPlugins bool) (*WorkflowController, error) {
	minCompletionRequeueDelay, err := env.LookupEnvPositiveMilliseconds("COMPLETED_REQUEUE_TIME_MS")
	if err != nil {
		return nil, err
	}

	completionDutyCyclePercent, err := env.LookupEnvIntInRange("COMPLETED_REQUEUE_DUTY_CYCLE_PERCENT", 20, 1, 100)
	if err != nil {
		return nil, err
	}

	dynamicInterface, err := dynamic.NewForConfig(restConfig)
	if err != nil {
		return nil, err
	}

	metadataInterface, err := metadata.NewForConfig(restConfig)
	if err != nil {
		return nil, err
	}

	if err = util.ConfigureUserOverrideAllowlistFromEnv(); err != nil {
		return nil, err
	}

	wfc := WorkflowController{
		restConfig:                 restConfig,
		kubeclientset:              kubeclientset,
		dynamicInterface:           dynamicInterface,
		metadataInterface:          metadataInterface,
		wfclientset:                wfclientset,
		dispatcher:                 dispatch.NewDispatcher(wfclientset),
		namespace:                  namespace,
		managedNamespace:           managedNamespace,
		cliExecutorImage:           executorImage,
		cliExecutorImagePullPolicy: executorImagePullPolicy,
		cliExecutorLogFormat:       executorLogFormat,
		configController:           config.NewController(namespace, configMap, kubeclientset),
		workflowKeyLock:            syncpkg.NewKeyLock(),
		cacheFactory:               controllercache.NewCacheFactory(kubeclientset, namespace),
		eventRecorderManager:       events.NewEventRecorderManager(kubeclientset),
		progressPatchTickDuration:  env.LookupEnvDurationOr(ctx, common.EnvVarProgressPatchTickDuration, 1*time.Minute),
		progressFileTickDuration:   env.LookupEnvDurationOr(ctx, common.EnvVarProgressFileTickDuration, 3*time.Second),
		indexWorkflowSemaphoreKeys: os.Getenv("INDEX_WORKFLOW_SEMAPHORE_KEYS") != "false",
		cacheGCPeriod:              env.LookupEnvDurationOr(ctx, "CACHE_GC_PERIOD", 0),
		semaphoreNotifyDelay:       env.LookupEnvDurationOr(ctx, "SEMAPHORE_NOTIFY_DELAY", time.Second),
		gcAfterNotHitDuration:      env.LookupEnvDurationOr(ctx, "CACHE_GC_AFTER_NOT_HIT_DURATION", 30*time.Second),
		artifactGCRetryWindow:      env.LookupEnvDurationOr(ctx, "ARGO_ARTIFACT_GC_RETRY_WINDOW", 60*time.Minute),
		healthzAge:                 env.LookupEnvDurationOr(ctx, "HEALTHZ_AGE", 5*time.Minute),
		maxOperationTime:           env.LookupEnvDurationOr(ctx, "MAX_OPERATION_TIME", 30*time.Second),
		requeueTime:                env.LookupEnvDurationOr(ctx, common.EnvVarDefaultRequeueTime, 10*time.Second),
		minCompletionRequeueDelay:  minCompletionRequeueDelay,
		completionDutyCyclePercent: completionDutyCyclePercent,
		lastWrittenVersions: lastWrittenVersions{
			versions: make(map[types.UID]lastWrittenVersion),
			mutex:    gosync.RWMutex{},
		},
	}
	logger := logging.RequireLoggerFromContext(ctx)
	if minCompletionRequeueDelay != nil && *minCompletionRequeueDelay > wfc.requeueTime {
		logger.WithFields(logging.Fields{"minCompletionRequeueDelay": *minCompletionRequeueDelay, "requeueTime": wfc.requeueTime}).
			Warn(ctx, "COMPLETED_REQUEUE_TIME_MS exceeds DEFAULT_REQUEUE_TIME; the completion delay is capped at DEFAULT_REQUEUE_TIME")
	}
	logger.WithField("indexWorkflowSemaphoreKeys", wfc.indexWorkflowSemaphoreKeys).Info(ctx, "index config")
	if wfc.cacheGCPeriod != 0 {
		logger.WithField("cacheGCPeriod", wfc.cacheGCPeriod).Info(ctx, "GC for memoization caches will be performed every")
	}
	logger.WithField("gcAfterNotHitDuration", wfc.gcAfterNotHitDuration).Info(ctx, "Memoization caches will be garbage-collected if they have not been hit after")

	if executorPlugins {
		wfc.executorPlugins = map[string]map[string]*spec.Plugin{}
	}

	wfc.enableWorkflowLevelExecutorPlugins = workflowLevelExecutorPlugins

	wfc.UpdateConfig(ctx)
	wfc.maxStackDepth = wfc.getMaxStackDepth()
	wfc.metrics, err = metrics.New(ctx,
		`workflows-controller`,
		`argo_workflows`,
		wfc.getMetricsServerConfig(),
		metrics.Callbacks{
			PodPhase:          wfc.getPodPhaseMetrics,
			WorkflowPhase:     wfc.getWorkflowPhaseMetrics,
			WorkflowCondition: wfc.getWorkflowConditionMetrics,
			IsLeader:          wfc.IsLeader,
		})
	if err != nil {
		return nil, err
	}
	wfc.tracing, err = tracing.New(ctx, `workflows-controller`)
	if err != nil {
		return nil, err
	}

	deprecation.Initialize(wfc.metrics.DeprecatedFeature)
	wfc.entrypoint = entrypoint.New(kubeclientset, wfc.Config.Images)

	workqueue.SetProvider(wfc.metrics) // must execute SetProvider before we create the queues
	wfc.wfQueue = wfc.metrics.RateLimiterWithBusyWorkers(ctx, &fixedItemIntervalRateLimiter{requeueTime: wfc.requeueTime}, "workflow_queue")
	wfc.throttler = wfc.newThrottler()
	wfc.wfArchiveQueue = wfc.metrics.RateLimiterWithBusyWorkers(ctx, workqueue.DefaultTypedControllerRateLimiter[string](), "workflow_archive_queue")

	return &wfc, nil
}

func (wfc *WorkflowController) newThrottler() sync.Throttler {
	f := func(key string) { wfc.wfQueue.Add(key) }
	return sync.NewMultiThrottler(wfc.Config.Parallelism, wfc.Config.NamespaceParallelism, f)
}

// runGCcontroller runs the workflow garbage collector controller
func (wfc *WorkflowController) runGCcontroller(ctx context.Context, workflowTTLWorkers int) {
	defer runtimeutil.HandleCrashWithContext(ctx, runtimeutil.PanicHandlers...)
	gcCtrl := gccontroller.NewController(ctx, wfc.wfclientset, wfc.wfInformer, wfc.metrics, wfc.Config.RetentionPolicy)
	err := gcCtrl.Run(ctx, workflowTTLWorkers)
	if err != nil {
		panic(err)
	}
}

func (wfc *WorkflowController) runPodController(ctx context.Context, podGCWorkers int) {
	defer runtimeutil.HandleCrashWithContext(ctx, runtimeutil.PanicHandlers...)

	wfc.PodController.Run(ctx, podGCWorkers)
}

func (wfc *WorkflowController) runCronController(ctx context.Context, cronWorkflowWorkers int) {
	defer runtimeutil.HandleCrashWithContext(ctx, runtimeutil.PanicHandlers...)

	cronController := cron.NewCronController(ctx, wfc.wfclientset, wfc.dynamicInterface, wfc.namespace, wfc.GetManagedNamespace(), wfc.Config.InstanceID, wfc.metrics, wfc.eventRecorderManager, cronWorkflowWorkers, wfc.wftmplInformer, wfc.cwftmplInformer, wfc.mergedWorkflowDefaults)
	cronController.Run(ctx)
}

func newIndexers(semaphoreKeysEnabled bool) cache.Indexers {
	return cache.Indexers{
		indexes.ClusterWorkflowTemplateIndex: indexes.MetaNamespaceLabelIndexFunc(common.LabelKeyClusterWorkflowTemplate),
		indexes.CronWorkflowIndex:            indexes.MetaNamespaceLabelIndexFunc(common.LabelKeyCronWorkflow),
		indexes.WorkflowTemplateIndex:        indexes.MetaNamespaceLabelIndexFunc(common.LabelKeyWorkflowTemplate),
		indexes.SemaphoreConfigIndexName:     indexes.WorkflowSemaphoreKeysIndexFunc(semaphoreKeysEnabled),
		indexes.WorkflowPhaseIndex:           indexes.MetaWorkflowPhaseIndexFunc(),
		indexes.ConditionsIndex:              indexes.ConditionsIndexFunc,
		indexes.UIDIndex:                     indexes.MetaUIDFunc,
		cache.NamespaceIndex:                 cache.MetaNamespaceIndexFunc,
	}
}

// ShutdownTracing flushes any remaining spans and shuts down the trace provider.
func (wfc *WorkflowController) ShutdownTracing(ctx context.Context) error {
	return wfc.tracing.Shutdown(ctx)
}

// ShutdownMetrics flushes any remaining metrics and shuts down the meter provider.
func (wfc *WorkflowController) ShutdownMetrics(ctx context.Context) error {
	return wfc.metrics.Shutdown(ctx)
}

// Run starts a Workflow resource controller
func (wfc *WorkflowController) Run(ctx context.Context, wfWorkers, workflowTTLWorkers, podCleanupWorkers, cronWorkflowWorkers, wfArchiveWorkers, poolWorkers int) {
	defer runtimeutil.HandleCrashWithContext(ctx, runtimeutil.PanicHandlers...)

	ctx, span := wfc.tracing.StartStartupController(ctx)
	logger := logging.RequireLoggerFromContext(ctx)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Reload the configuration before anything acts on it: this only runs on gaining
	// leadership, so the configuration loaded at process start may be stale (e.g. edited
	// while this instance was a standby). The informer's initial sync re-runs UpdateConfig,
	// and waiting for handler delivery here means nothing below reads config mid-update.
	if os.Getenv("WATCH_CONTROLLER_SEMAPHORE_CONFIGMAPS") != "false" {
		var handlerSynced cache.InformerSynced
		wfc.controllerConfigMapInformer, handlerSynced = wfc.newControllerConfigMapInformer(ctx)
		if wfc.controllerConfigMapInformer != nil {
			go wfc.controllerConfigMapInformer.Run(ctx.Done())
			if !cache.WaitForCacheSync(ctx.Done(), handlerSynced) {
				logger.Error(ctx, "Timed out waiting for controller config map to sync")
				os.Exit(1) //nolint:gocritic // preserves the previous WithFatal behavior, which also skipped defers
			}
		}
	}

	// init DB after leader election (if enabled)
	if err := wfc.initDB(ctx); err != nil {
		logger.WithError(err).Error(ctx, "Failed to init db")
		os.Exit(1)
	}

	defer wfc.wfQueue.ShutDown()
	// The archive workers block in Get() until the queue shuts down, so
	// cancelling their context alone does not release them.
	defer wfc.wfArchiveQueue.ShutDown()

	logger.WithFields(argo.GetVersion().Fields()).WithFields(logging.Fields{
		"instanceID":         wfc.Config.InstanceID,
		"defaultRequeueTime": wfc.requeueTime,
	}).Info(ctx, "Starting Workflow Controller")
	logger.WithFields(logging.Fields{
		"workflowWorkers":     wfWorkers,
		"workflowTtlWorkers":  workflowTTLWorkers,
		"podCleanup":          podCleanupWorkers,
		"cronWorkflowWorkers": cronWorkflowWorkers,
		"workflowArchive":     wfArchiveWorkers,
	}).Info(ctx, "Current Worker Numbers")

	wfc.wfInformer = util.NewWorkflowInformer(ctx, wfc.dynamicInterface, wfc.GetManagedNamespace(), workflowResyncPeriod, wfc.tweakListRequestListOptions, wfc.tweakWatchRequestListOptions, newIndexers(wfc.indexWorkflowSemaphoreKeys))
	nsInformer, err := wfc.newNamespaceInformer(ctx, wfc.kubeclientset)
	if err != nil {
		logger.WithError(err).Error(ctx, "Failed to create namespace informer")
		os.Exit(1)
	}
	wfc.nsInformer = nsInformer
	wfc.wftmplInformer = informer.NewTolerantWorkflowTemplateInformer(wfc.dynamicInterface, workflowTemplateResyncPeriod, wfc.managedNamespace)
	// Controller's copy only; see StripLastAppliedConfiguration in util/informer.
	//nolint:errcheck // only errors once the informer has started, and it hasn't
	wfc.wftmplInformer.Informer().SetTransform(informerutil.StripTemplateCacheFields)

	wfc.wfTaskSetInformer = wfc.newWorkflowTaskSetInformer(ctx)
	wfc.artGCTaskInformer = wfc.newArtGCTaskInformer()
	wfc.taskResultInformer = wfc.newWorkflowTaskResultInformer(ctx)
	wfc.pooledTaskSetInformer = wfc.newPooledTaskSetInformer(ctx)
	wfc.poolPodInformer = wfc.newPoolPodInformer(ctx)
	wfc.recordHotWorkers()
	wfc.setUpPoolController(ctx)
	err = wfc.registerPoolGauges()
	if err != nil {
		logger.WithError(err).Error(ctx, "Failed to register pool gauges")
		os.Exit(1)
	}
	err = wfc.addWorkflowInformerHandlers(ctx)
	if err != nil {
		logger.WithError(err).Error(ctx, "Failed to add workflow informer handlers")
		os.Exit(1)
	}
	wfc.PodController = pod.NewController(ctx, &wfc.Config, wfc.restConfig, wfc.GetManagedNamespace(), wfc.kubeclientset, wfc.wfInformer, wfc.metrics,
		wfc.enqueueWfFromPodLabel)

	wfc.updateEstimatorFactory(ctx)

	wfc.typedConfigMapInformer = wfc.newTypedConfigMapInformer(ctx)

	// Create Synchronization Manager
	wfc.createSynchronizationManager(ctx)
	// init managers: throttler and SynchronizationManager
	if err := wfc.initManagers(ctx); err != nil {
		logger.WithError(err).Error(ctx, "Failed to init managers")
		os.Exit(1)
	}

	if os.Getenv("WATCH_CONTROLLER_SEMAPHORE_CONFIGMAPS") != "false" {
		wfc.semaphoreConfigMapInformer = wfc.newSemaphoreConfigMapInformer(ctx)
	}

	// namespace informer only works if has RBAC access
	nsInformerHasSynced := startOptionalInformer(ctx, wfc.nsInformer)
	semaphoreConfigMapInformerHasSynced := startOptionalInformer(ctx, wfc.semaphoreConfigMapInformer)

	go wfc.wfInformer.Run(ctx.Done())
	go wfc.wftmplInformer.Informer().Run(ctx.Done())
	go wfc.typedConfigMapInformer.Run(ctx.Done())
	go wfc.wfTaskSetInformer.Informer().Run(ctx.Done())
	go wfc.artGCTaskInformer.Informer().Run(ctx.Done())
	go wfc.taskResultInformer.Run(ctx.Done())
	go wfc.pooledTaskSetInformer.Run(ctx.Done())
	go wfc.poolPodInformer.Run(ctx.Done())
	wfc.createClusterWorkflowTemplateInformer(ctx)
	go wfc.runPodController(ctx, podCleanupWorkers)

	// Wait for all involved caches to be synced, before processing items from the queue is started
	_, syncSpan := wfc.tracing.StartStartupCacheSync(ctx)
	if !cache.WaitForCacheSync(ctx.Done(), wfc.cachesToSync(nsInformerHasSynced, semaphoreConfigMapInformerHasSynced)...) {
		logger.Error(ctx, "Timed out waiting for caches to sync")
		os.Exit(1)
	}
	syncSpan.End()
	span.End()
	ctx = wfc.tracing.BreakTrace(ctx)

	wfc.runPoolController(ctx, poolWorkers)
	go wfc.workflowGarbageCollector(ctx)
	go wfc.archivedWorkflowGarbageCollector(ctx)

	go wfc.runGCcontroller(ctx, workflowTTLWorkers)
	go wfc.runCronController(ctx, cronWorkflowWorkers)

	go wait.UntilWithContext(ctx, wfc.syncManager.CheckWorkflowExistence, workflowExistenceCheckPeriod)

	workerCtx, _ := logger.WithField("component", "workflow_worker").InContext(ctx)
	for range wfWorkers {
		go wait.UntilWithContext(workerCtx, wfc.runWorker, time.Second)
	}

	archiveCtx, _ := logger.WithField("component", "archive_worker").InContext(ctx)
	for range wfArchiveWorkers {
		go wait.UntilWithContext(archiveCtx, wfc.runArchiveWorker, time.Second)
	}
	if wfc.cacheGCPeriod != 0 {
		go wait.JitterUntilWithContext(ctx, wfc.syncAllCacheForGC, wfc.cacheGCPeriod, 0.0, true)
	}
	<-ctx.Done()
}

// cachesToSync are the caches Run waits for before it processes any workflow,
// with the optional ones Run created.
func (wfc *WorkflowController) cachesToSync(optional ...cache.InformerSynced) []cache.InformerSynced {
	return append([]cache.InformerSynced{
		wfc.wfInformer.HasSynced,
		wfc.wftmplInformer.Informer().HasSynced,
		wfc.PodController.HasSynced(),
		wfc.typedConfigMapInformer.HasSynced,
		wfc.wfTaskSetInformer.Informer().HasSynced,
		wfc.artGCTaskInformer.Informer().HasSynced,
		wfc.taskResultInformer.HasSynced,
		wfc.pooledTaskSetInformer.HasSynced,
		wfc.poolPodInformer.HasSynced,
	}, optional...)
}

func (wfc *WorkflowController) RunPrometheusServer(ctx context.Context, isDummy bool) {
	wfc.metrics.RunPrometheusServer(ctx, isDummy)
}

// Create and the Synchronization Manager
func (wfc *WorkflowController) createSynchronizationManager(ctx context.Context) {
	getSyncLimit := func(ctx context.Context, lockKey string) (int, error) {
		lockName, err := sync.DecodeLockName(ctx, lockKey)
		if err != nil {
			return 0, err
		}
		configmapsIf := wfc.kubeclientset.CoreV1().ConfigMaps(lockName.GetNamespace())
		var configMap *apiv1.ConfigMap
		err = waitutil.Backoff(retry.DefaultRetry(ctx), func() (bool, error) {
			var getErr error
			configMap, getErr = configmapsIf.Get(ctx, lockName.GetResourceName(), metav1.GetOptions{})
			return !errors.IsTransientErr(ctx, getErr), getErr
		})
		if err != nil {
			return 0, err
		}

		value, found := configMap.Data[lockName.GetKey()]
		if !found {
			return 0, argoErr.New(argoErr.CodeBadRequest, fmt.Sprintf("Sync configuration key '%s' not found in ConfigMap", lockName.GetKey()))
		}
		return strconv.Atoi(value)
	}

	nextWorkflow := func(key string) {
		wfc.wfQueue.AddAfter(key, wfc.semaphoreNotifyDelay)
	}

	workflowActive := func(key string) bool { return wfc.workflowActive(ctx, key) }

	syncManager, err := sync.NewLockManager(ctx, wfc.kubeclientset, wfc.namespace, wfc.Config.Synchronization, getSyncLimit, nextWorkflow, workflowActive, true)
	if err != nil {
		logging.RequireLoggerFromContext(ctx).WithError(err).Error(ctx, "Failed to create sync lock manager")
		return
	}
	wfc.syncManager = syncManager.WithMetrics(ctx, wfc.metrics)
}

// list all running workflows to initialize throttler and syncManager
func (wfc *WorkflowController) initManagers(ctx context.Context) error {
	labelSelector := labels.NewSelector().Add(util.InstanceIDRequirement(wfc.Config.InstanceID))
	req, _ := labels.NewRequirement(common.LabelKeyPhase, selection.Equals, []string{string(wfv1.WorkflowRunning)})
	if req != nil {
		labelSelector = labelSelector.Add(*req)
	}
	listOpts := metav1.ListOptions{LabelSelector: labelSelector.String()}
	wfList, err := wfc.wfclientset.ArgoprojV1alpha1().Workflows(wfc.GetManagedNamespace()).List(ctx, listOpts)
	if err != nil {
		return err
	}

	// A non-nil error means a recorded lock holder could not be re-established
	// (undecodable lock name, or an unavailable database session). This is fatal
	// by design: we fail closed rather than risk a silent double-acquire.
	staleHolds, err := wfc.syncManager.Initialize(ctx, wfList.Items)
	if err != nil {
		return err
	}
	// Stale holds are workflows whose recorded hold on a database-backed lock
	// the database no longer has (e.g. expired while the controller was down,
	// possibly acquired by someone else since). The database is the source of
	// truth, so these workflows must not keep running on a hold it does not
	// back: fail them; persistUpdates releases any locks they still hold.
	for _, stale := range staleHolds {
		woc := newWorkflowOperationCtx(ctx, stale.WF, wfc)
		wocCtx := logging.WithLogger(ctx, woc.log)
		wocCtx = woc.markWorkflowFailed(wocCtx, fmt.Sprintf("Failed to re-establish synchronization lock at controller startup: %s", stale.Reason))
		woc.persistUpdates(wocCtx)
	}

	if err := wfc.throttler.Init(wfList.Items); err != nil {
		return err
	}

	return nil
}

// newControllerConfigMapInformer returns an informer for the controller's own configmap,
// which reloads the controller configuration whenever it changes, along with the handler's
// HasSynced, which reports true once the initial sync events have been delivered.
// It returns nil if the controller lacks RBAC access to list and watch configmaps in its
// own namespace, in which case the configuration loaded at startup stays in effect.
func (wfc *WorkflowController) newControllerConfigMapInformer(ctx context.Context) (cache.SharedIndexInformer, cache.InformerSynced) {
	ctx, logger := logging.RequireLoggerFromContext(ctx).WithField("component", "config_watcher").InContext(ctx)
	can, err := authutil.CanI(ctx, wfc.kubeclientset, []string{"list", "watch"}, "", wfc.configController.GetNamespace(), "configmaps")
	if err != nil || !can {
		logger.WithError(err).WithField("namespace", wfc.configController.GetNamespace()).Warn(ctx, "was unable to get permissions for list/watch verbs on configmaps in the controller's namespace, configuration changes will not be applied until the controller restarts")
		return nil, nil
	}
	// resyncPeriod 0: resyncs replay the store as same-resource-version updates, which
	// the RV-equality guard in UpdateFunc drops, so periodic resyncs would be pure churn
	informer := v1.NewFilteredConfigMapInformer(wfc.kubeclientset, wfc.configController.GetNamespace(), 0, cache.Indexers{}, func(opts *metav1.ListOptions) {
		opts.FieldSelector = fmt.Sprintf("metadata.name=%s", wfc.configController.GetName())
	})
	// the ignored error only happens if the informer was stopped, and it hasn't even started (https://github.com/kubernetes/client-go/blob/46588f2726fa3e25b1704d6418190f424f95a990/tools/cache/shared_informer.go#L580)
	registration, _ := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		// AddFunc fires on the informer's initial sync as well as on recreation after a
		// deletion. The initial-sync reload is deliberate: the informer only starts on
		// leadership, so edits made after the configuration was first loaded at process
		// start (e.g. while an HA standby waited to be promoted) are picked up here.
		AddFunc: func(obj any) {
			cm := obj.(*apiv1.ConfigMap)
			logger.WithFields(logging.Fields{"namespace": cm.Namespace, "name": cm.Name}).Info(ctx, "Received Workflow Controller config map creation")
			wfc.updateConfigFromConfigMap(ctx, cm)
		},
		UpdateFunc: func(oldObj, newObj any) {
			if informerutil.ResourceVersionUnchanged(oldObj, newObj) {
				return
			}
			newCM := newObj.(*apiv1.ConfigMap)
			logger.WithFields(logging.Fields{"namespace": newCM.Namespace, "name": newCM.Name}).Info(ctx, "Received Workflow Controller config map update")
			wfc.updateConfigFromConfigMap(ctx, newCM)
		},
		// DeleteFunc makes a deletion of the controller's configmap loud. Unlike the
		// handlers above it deliberately re-fetches live via UpdateConfig, which fails
		// fatally when the configmap is really gone, surfacing the deletion immediately
		// rather than leaving the controller running on configuration that will fail to
		// load on its next restart. If the configmap was already recreated by the time
		// this runs, the fetch succeeds and this is just a reload.
		DeleteFunc: func(obj any) {
			key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
			if err != nil {
				logger.WithError(err).Warn(ctx, "failed to get key of deleted config map")
				return
			}
			logger.WithField("key", key).Error(ctx, "Received Workflow Controller config map deletion")
			wfc.UpdateConfig(ctx)
		},
	})
	return informer, registration.HasSynced
}

// startOptionalInformer runs an informer that may not have been created (due to
// configuration or RBAC restrictions), returning its HasSynced, or a function that
// reports synced when there is no informer to wait for.
func startOptionalInformer(ctx context.Context, informer cache.SharedIndexInformer) func() bool {
	if informer == nil {
		return func() bool { return true }
	}
	go informer.Run(ctx.Done())
	return informer.HasSynced
}

// newSemaphoreConfigMapInformer returns an informer for configmaps in the managed namespace,
// which requeues workflows waiting on a semaphore whose configuration changed.
// It returns nil if the controller lacks RBAC access to list and watch configmaps in the
// managed namespace, in which case workflows are not requeued when semaphore configmaps
// change and re-evaluate on their normal requeue cycle instead.
func (wfc *WorkflowController) newSemaphoreConfigMapInformer(ctx context.Context) cache.SharedIndexInformer {
	ctx, logger := logging.RequireLoggerFromContext(ctx).WithField("component", "semaphore_config_watcher").InContext(ctx)
	can, err := authutil.CanI(ctx, wfc.kubeclientset, []string{"list", "watch"}, "", wfc.GetManagedNamespace(), "configmaps")
	if err != nil || !can {
		logger.WithError(err).WithField("namespace", wfc.GetManagedNamespace()).Warn(ctx, "was unable to get permissions for list/watch verbs on configmaps, workflows will not be requeued when semaphore configmaps change")
		return nil
	}
	// This informer watches all configmaps in the managed namespace (the whole cluster for
	// a cluster-scoped install), as semaphore configmaps cannot be identified by a label
	// selector. It is metadata-only so the API server never sends the configmap payloads,
	// keeping the initial list cheap on both sides no matter how many configmaps exist.
	// Only identifying metadata is needed to notify waiting workflows, so strip everything
	// else to keep the cache small.
	// resyncPeriod 0: resyncs replay the store as same-resource-version updates, which
	// the RV-equality guard in UpdateFunc drops, so periodic resyncs would only be a
	// pointless walk of every configmap in scope
	informer := metadatainformer.NewFilteredMetadataInformer(wfc.metadataInterface, apiv1.SchemeGroupVersion.WithResource("configmaps"), wfc.GetManagedNamespace(), 0, cache.Indexers{}, nil).Informer()
	//nolint:errcheck // the error only happens if the informer was already started, and it hasn't been
	informer.SetTransform(func(obj any) (any, error) {
		m, ok := obj.(*metav1.PartialObjectMetadata)
		if !ok {
			return obj, nil
		}
		return &metav1.PartialObjectMetadata{
			TypeMeta: m.TypeMeta,
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       m.Namespace,
				Name:            m.Name,
				ResourceVersion: m.ResourceVersion,
			},
		}, nil
	})
	//nolint:errcheck // the error only happens if the informer was stopped, and it hasn't even started (https://github.com/kubernetes/client-go/blob/46588f2726fa3e25b1704d6418190f424f95a990/tools/cache/shared_informer.go#L580)
	informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		// AddFunc fires for every configmap on the informer's initial sync, and afterwards for
		// newly created configmaps, covering semaphore configmaps created after workflows
		// started waiting on them
		AddFunc: func(obj any) {
			cm := obj.(*metav1.PartialObjectMetadata)
			wfc.notifySemaphoreConfigUpdate(ctx, cm.Namespace, cm.Name)
		},
		UpdateFunc: func(oldObj, newObj any) {
			if informerutil.ResourceVersionUnchanged(oldObj, newObj) {
				return
			}
			newCM := newObj.(*metav1.PartialObjectMetadata)
			logger.WithFields(logging.Fields{"namespace": newCM.Namespace, "name": newCM.Name}).Debug(ctx, "received config map update")
			wfc.notifySemaphoreConfigUpdate(ctx, newCM.Namespace, newCM.Name)
		},
		// DeleteFunc requeues waiting workflows so they re-evaluate promptly instead of
		// waiting indefinitely on a semaphore whose configmap no longer exists
		DeleteFunc: func(obj any) {
			key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
			if err != nil {
				logger.WithError(err).Warn(ctx, "failed to get key of deleted config map")
				return
			}
			namespace, name, err := cache.SplitMetaNamespaceKey(key)
			if err != nil {
				logger.WithError(err).WithField("key", key).Warn(ctx, "failed to split key of deleted config map")
				return
			}
			logger.WithFields(logging.Fields{"namespace": namespace, "name": name}).Debug(ctx, "received config map delete")
			wfc.notifySemaphoreConfigUpdate(ctx, namespace, name)
		},
	})
	return informer
}

// notifySemaphoreConfigUpdate will notify semaphore config update to pending workflows
func (wfc *WorkflowController) notifySemaphoreConfigUpdate(ctx context.Context, namespace, name string) {
	logger := logging.RequireLoggerFromContext(ctx)
	wfs, err := wfc.wfInformer.GetIndexer().ByIndex(indexes.SemaphoreConfigIndexName, fmt.Sprintf("%s/%s", namespace, name))
	if err != nil {
		logger.WithError(err).Error(ctx, "failed get the workflow from informer")
	}

	for _, obj := range wfs {
		un, ok := obj.(*unstructured.Unstructured)
		if !ok {
			logger.WithField("index", indexes.SemaphoreConfigIndexName).Warn(ctx, "received object from indexer is not an unstructured")
			continue
		}
		logger.WithFields(logging.Fields{"namespace": un.GetNamespace(), "name": un.GetName()}).Info(ctx, "Adding workflow")
		wfc.wfQueue.AddRateLimited(fmt.Sprintf("%s/%s", un.GetNamespace(), un.GetName()))
	}
}

// Check if the controller has RBAC access to ClusterWorkflowTemplates
func (wfc *WorkflowController) createClusterWorkflowTemplateInformer(ctx context.Context) {
	logger := logging.RequireLoggerFromContext(ctx)
	if rbacutil.HasAccessToClusterWorkflowTemplates(ctx, wfc.kubeclientset) {
		wfc.cwftmplInformer = informer.NewTolerantClusterWorkflowTemplateInformer(wfc.dynamicInterface, clusterWorkflowTemplateResyncPeriod)
		// Controller's copy only; see the comment on wftmplInformer above.
		//nolint:errcheck // only errors once the informer has started, and it hasn't
		wfc.cwftmplInformer.Informer().SetTransform(informerutil.StripTemplateCacheFields)
		go wfc.cwftmplInformer.Informer().Run(ctx.Done())

		// since the above call is asynchronous, make sure we populate our cache before we try to use it later
		if !cache.WaitForCacheSync(
			ctx.Done(),
			wfc.cwftmplInformer.Informer().HasSynced,
		) {
			logger.Error(ctx, "Timed out waiting for ClusterWorkflowTemplate cache to sync")
			os.Exit(1)
		}
	} else {
		logger.Warn(ctx, "Controller doesn't have RBAC access for ClusterWorkflowTemplates")
	}
}

func (wfc *WorkflowController) UpdateConfig(ctx context.Context) {
	logger := logging.RequireLoggerFromContext(ctx)
	c, err := wfc.configController.Get(ctx)
	if err != nil {
		logger.WithError(err).Error(ctx, "Failed to register watch for controller config map")
		os.Exit(1)
	}
	wfc.applyConfig(ctx, c)
}

// updateConfigFromConfigMap applies the configuration from an informer-delivered copy of
// the controller's configmap, avoiding the round-trip of re-fetching an object the event
// handler already holds (which could also fail, fatally, if the configmap changed again
// or the API server became unavailable in the meantime).
func (wfc *WorkflowController) updateConfigFromConfigMap(ctx context.Context, cm *apiv1.ConfigMap) {
	logger := logging.RequireLoggerFromContext(ctx)
	c, err := wfc.configController.Parse(cm)
	if err != nil {
		logger.WithError(err).Error(ctx, "Failed to parse controller config map")
		os.Exit(1)
	}
	wfc.applyConfig(ctx, c)
}

func (wfc *WorkflowController) applyConfig(ctx context.Context, c *config.Config) {
	wfc.Config = *c
	if err := wfc.updateConfig(ctx); err != nil {
		logging.RequireLoggerFromContext(ctx).WithError(err).Error(ctx, "Failed to update config")
		os.Exit(1)
	}
}

func (wfc *WorkflowController) workflowGarbageCollector(ctx context.Context) {
	defer runtimeutil.HandleCrashWithContext(ctx, runtimeutil.PanicHandlers...)

	periodicity := env.LookupEnvDurationOr(ctx, "WORKFLOW_GC_PERIOD", 5*time.Minute)
	logger := logging.RequireLoggerFromContext(ctx)
	ctx, logger = logger.WithField("component", "wf_garbage_collector").InContext(ctx)
	logger.WithField("periodicity", periodicity).Info(ctx, "Performing periodic GC")
	ticker := time.NewTicker(periodicity)
	for {
		select {
		case <-ctx.Done():
			ticker.Stop()
			return
		case <-ticker.C:
			if wfc.offloadNodeStatusRepo.IsEnabled() {
				logger.Info(ctx, "Performing periodic workflow GC")
				oldRecords, err := wfc.offloadNodeStatusRepo.ListOldOffloads(ctx, wfc.GetManagedNamespace())
				if err != nil {
					logger.WithField("err", err).Error(ctx, "Failed to list old offloaded nodes")
					continue
				}
				logger.WithField("len_wfs", len(oldRecords)).Info(ctx, "Deleting old offloads that are not live")
				for uid, versions := range oldRecords {
					if err := wfc.deleteOffloadedNodesForWorkflow(ctx, uid, versions); err != nil {
						logger.WithError(err).WithField("uid", uid).Error(ctx, "Failed to delete old offloaded nodes")
					}
				}
				logger.Info(ctx, "Workflow GC finished")
			}
		}
	}
}

func (wfc *WorkflowController) deleteOffloadedNodesForWorkflow(ctx context.Context, uid string, versions []string) error {
	workflows, err := wfc.wfInformer.GetIndexer().ByIndex(indexes.UIDIndex, uid)
	if err != nil {
		return err
	}
	var wf *wfv1.Workflow
	logger := logging.RequireLoggerFromContext(ctx)
	switch l := len(workflows); l {
	case 0:
		logger.WithField("uid", uid).Info(ctx, "Workflow missing, probably deleted")
	case 1:
		un, ok := workflows[0].(*unstructured.Unstructured)
		if !ok {
			return fmt.Errorf("object %+v is not an unstructured", workflows[0])
		}
		key := un.GetNamespace() + "/" + un.GetName()
		wfc.workflowKeyLock.Lock(key)
		defer wfc.workflowKeyLock.Unlock(key)

		obj, ok := wfc.getWorkflowByKey(ctx, key)
		if !ok {
			return fmt.Errorf("failed to get workflow by key after locking")
		}
		un, ok = obj.(*unstructured.Unstructured)
		if !ok {
			return fmt.Errorf("object %+v is not an unstructured", obj)
		}
		wf, err = util.FromUnstructured(un)
		if err != nil {
			return err
		}

		// workflow might still be hydrated
		if wfc.hydrator.IsHydrated(wf) {
			logger.WithField("uid", wf.UID).Info(ctx, "Hydrated workflow encountered")
			err = wfc.hydrator.Dehydrate(ctx, wf)
			if err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("expected no more than 1 workflow, got %d", l)
	}
	for _, version := range versions {
		// skip delete if offload is live
		if wf != nil && wf.Status.OffloadNodeStatusVersion == version {
			continue
		}
		if err := wfc.offloadNodeStatusRepo.DeleteIfOld(ctx, uid, version); err != nil {
			return err
		}
	}
	return nil
}

func (wfc *WorkflowController) archivedWorkflowGarbageCollector(ctx context.Context) {
	defer runtimeutil.HandleCrashWithContext(ctx, runtimeutil.PanicHandlers...)

	logger := logging.RequireLoggerFromContext(ctx)
	logger = logger.WithField("component", "archived_wf_garbage_collector")
	ctx = logging.WithLogger(ctx, logger)
	periodicity := env.LookupEnvDurationOr(ctx, "ARCHIVED_WORKFLOW_GC_PERIOD", 24*time.Hour)
	if wfc.Config.Persistence == nil {
		logger.Info(ctx, "Persistence disabled - so archived workflow GC disabled - you must restart the controller if you enable this")
		return
	}
	if !wfc.Config.Persistence.Archive {
		logger.Info(ctx, "Archive disabled - so archived workflow GC disabled - you must restart the controller if you enable this")
		return
	}
	ttl := wfc.Config.Persistence.ArchiveTTL
	if ttl == config.TTL(0) {
		logger.Info(ctx, "Archived workflows TTL zero - so archived workflow GC disabled - you must restart the controller if you enable this")
		return
	}
	logger.WithFields(logging.Fields{"ttl": ttl, "periodicity": periodicity}).Info(ctx, "Performing archived workflow GC")
	ticker := time.NewTicker(periodicity)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			logger.Info(ctx, "Performing archived workflow GC")
			err := wfc.wfArchive.DeleteExpiredWorkflows(ctx, time.Duration(ttl))
			if err != nil {
				logger.WithField("err", err).Error(ctx, "Failed to delete archived workflows")
			}
		}
	}
}

func (wfc *WorkflowController) runWorker(ctx context.Context) {
	defer runtimeutil.HandleCrashWithContext(ctx, runtimeutil.PanicHandlers...)

	for wfc.processNextItem(ctx) {
	}
}

func (wfc *WorkflowController) runArchiveWorker(ctx context.Context) {
	defer runtimeutil.HandleCrashWithContext(ctx, runtimeutil.PanicHandlers...)

	for wfc.processNextArchiveItem(ctx) {
	}
}

// processNextItem is the worker logic for handling workflow updates
func (wfc *WorkflowController) processNextItem(ctx context.Context) bool {
	key, quit := wfc.wfQueue.Get()
	if quit {
		return false
	}
	defer wfc.wfQueue.Done(key)

	wfc.workflowKeyLock.Lock(key)
	defer wfc.workflowKeyLock.Unlock(key)

	obj, ok := wfc.getWorkflowByKey(ctx, key)
	if !ok {
		return true
	}
	reconcileStart := time.Now()

	logger := logging.RequireLoggerFromContext(ctx)
	// The workflow informer receives unstructured objects to deal with the possibility of invalid
	// workflow manifests that are unable to unmarshal to workflow objects
	un, ok := obj.(*unstructured.Unstructured)
	if !ok {
		logger.WithField("key", key).Warn(ctx, "Index is not an unstructured")
		return true
	}

	if outdated, completed := wfc.isOutdated(ctx, un); outdated {
		if completed {
			logger.WithField("key", key).Warn(ctx, "Rejecting stale copy of a completed workflow")
			return true
		}
		logger.WithField("key", key).Debug(ctx, "Skipping outdated workflow event")
		wfc.wfQueue.AddRateLimited(key)
		return true
	}

	if !reconciliationNeeded(un) {
		logger.WithField("key", key).Debug(ctx, "Won't process Workflow since it's completed")
		return true
	}

	wf, err := util.FromUnstructured(un)
	if err != nil {
		logger.WithField("key", key).WithError(err).Warn(ctx, "Failed to unmarshal key to workflow object")
		woc := newWorkflowOperationCtx(ctx, wf, wfc)
		ctx = logging.WithLogger(ctx, woc.log)
		woc.markWorkflowFailed(ctx, fmt.Sprintf("cannot unmarshall spec: %s", err.Error()))
		woc.persistUpdates(ctx)
		return true
	}

	// this will ensure we process every incomplete workflow once every 20m
	wfc.wfQueue.AddAfter(key, workflowResyncPeriod)

	// Check the parallelism limit before building the operation context: newWorkflowOperationCtx
	// deep-copies the entire Workflow, and for a workflow that is postponed that copy is discarded
	// immediately. Only read from wf on this path, never mutate it.
	shutdownStrategy := wf.Spec.Shutdown

	// A Running workflow must never be postponed, even if the throttler no longer admits
	// it (e.g. it was removed when an archive attempt failed mid-flight): skipping
	// reconciliation would orphan its pods (#14123).
	if (!shutdownStrategy.Enabled() || shutdownStrategy != wfv1.ShutdownStrategyTerminate) && !wfc.throttler.Admit(key) && wf.Status.Phase != wfv1.WorkflowRunning {
		logger.WithFields(logging.Fields{"workflow": wf.Name, "namespace": wf.Namespace, "key": key}).
			Info(ctx, "Workflow processing has been postponed due to max parallelism limit")
		if wf.Status.Phase == wfv1.WorkflowUnknown {
			// Only this branch mutates and persists the workflow, so only it needs the deep copy.
			// It runs once per workflow, the first time that workflow is postponed.
			woc := newWorkflowOperationCtx(ctx, wf, wfc)
			ctx = logging.WithLogger(ctx, woc.log)
			ctx = woc.markWorkflowPhase(ctx, wfv1.WorkflowPending, "Workflow processing has been postponed because too many workflows are already running")
			woc.persistUpdates(ctx)
		}
		return true
	}

	woc := newWorkflowOperationCtx(ctx, wf, wfc)
	ctx = logging.WithLogger(ctx, woc.log)

	// make sure this is removed from the throttler is complete
	defer func() {
		// must be done with woc
		// woc.reapplyFailed (set in memory when Update failed) also blocks Remove so we do not free
		// parallelism while woc.wf may not match the API object (e.g. connection reset before persist).
		if !reconciliationNeeded(woc.wf) && !woc.reapplyFailed {
			wfc.throttler.Remove(key)
		}
	}()

	err = wfc.hydrator.Hydrate(ctx, woc.wf)
	if err != nil {
		woc.log.WithError(err).Error(ctx, "hydration failed")
		ctx = woc.markWorkflowError(ctx, err)
		woc.persistUpdates(ctx)
		return true
	}
	ctx = wfcontext.InjectObjectMeta(ctx, &woc.wf.ObjectMeta)
	startTime := time.Now()
	woc.operate(ctx)
	endTime := time.Now()
	wfc.metrics.OperationCompleted(ctx, endTime.Sub(startTime).Seconds())
	wfc.recordWorkflowReconcile(ctx, woc.wf, reconcileStart, endTime)

	// TODO: operate should return error if it was unable to operate properly
	// so we can requeue the work for a later time
	// See: https://github.com/kubernetes/client-go/blob/master/examples/workqueue/main.go
	// c.handleErr(err, key)
	return true
}

func (wfc *WorkflowController) processNextArchiveItem(ctx context.Context) bool {
	key, quit := wfc.wfArchiveQueue.Get()
	if quit {
		return false
	}
	logger := logging.RequireLoggerFromContext(ctx)
	defer wfc.wfArchiveQueue.Done(key)

	// Same order as processNextItem: hold the key lock, then read the current
	// object, then decide. The queue holds only namespace/name, and a
	// rate-limited retry can fire long after the key was added, so nothing about
	// the object may be assumed from the key alone.
	wfc.workflowKeyLock.Lock(key)
	defer wfc.workflowKeyLock.Unlock(key)

	obj, exists, err := wfc.wfInformer.GetIndexer().GetByKey(key)
	if err != nil {
		logger.WithField("key", key).WithError(err).Error(ctx, "Failed to get workflow from informer")
		// The indexer never returns an error today, but drop the backoff rather
		// than leave the only exit that keeps rate-limiter state behind.
		wfc.wfArchiveQueue.Forget(key)
		return true
	}
	if !exists {
		// The workflow is gone, so no further attempt will be made: drop any
		// backoff the rate limiter is still holding for this key.
		wfc.wfArchiveQueue.Forget(key)
		return true
	}
	un, ok := obj.(*unstructured.Unstructured)
	if !ok {
		logger.WithField("key", key).Error(ctx, "Workflow from the informer is not unstructured")
		wfc.wfArchiveQueue.Forget(key)
		return true
	}

	// A stale copy still carries the labels it had when it was written, so the
	// eligibility check below cannot tell it from a current one. Reject it the
	// way processNextItem does (#15090): ArchiveWorkflow deletes and re-inserts
	// by uid, so archiving an older snapshot does not merely repeat work, it
	// replaces a newer archived record with an older one. Requeue rather than
	// drop, so the archive still happens once the informer catches up.
	if outdated, _ := wfc.isOutdated(ctx, un); outdated {
		logger.WithField("key", key).Debug(ctx, "Waiting for a current copy of the workflow before archiving")
		wfc.wfArchiveQueue.AddRateLimited(key)
		return true
	}

	// Re-check what the informer filter matched on. `argo retry` removes both
	// labels and puts the workflow back to Unknown, and a same-named workflow
	// may have been recreated meanwhile; archiving either would write a running
	// workflow to the archive and then label it Archived. The GC controller
	// re-checks the current object for the same reason, see #12636.
	//
	// common.IsDone is deliberately not used: it treats a Pending
	// archiving-status as not-done, so it is false for precisely the workflows
	// this queue exists to archive.
	labels := un.GetLabels()
	if labels[common.LabelKeyCompleted] != "true" ||
		labels[common.LabelKeyWorkflowArchivingStatus] != "Pending" {
		logger.WithField("key", key).Info(ctx, "Workflow is no longer pending archiving, skipping")
		wfc.wfArchiveQueue.Forget(key)
		return true
	}

	// The caller holds the key lock, so archiveWorkflowAux is entered directly.
	if err := wfc.archiveWorkflowAux(ctx, obj); err != nil {
		logger.WithField("key", key).WithError(err).Warn(ctx, "failed to archive workflow, requeuing")
		wfc.wfArchiveQueue.AddRateLimited(key)
		return true
	}
	wfc.wfArchiveQueue.Forget(key)
	return true
}

func (wfc *WorkflowController) getWorkflowByKey(ctx context.Context, key string) (any, bool) {
	logger := logging.RequireLoggerFromContext(ctx)
	obj, exists, err := wfc.wfInformer.GetIndexer().GetByKey(key)
	if err != nil {
		logger.WithField("key", key).WithError(err).Error(ctx, "Failed to get workflow from informer")
		return nil, false
	}
	if !exists {
		// This happens after a workflow was labeled with completed=true
		// or was deleted, but the work queue still had an entry for it.
		return nil, false
	}
	return obj, true
}

func reconciliationNeeded(wf metav1.Object) bool {
	return wf.GetLabels()[common.LabelKeyCompleted] != "true" || slices.Contains(wf.GetFinalizers(), common.FinalizerArtifactGC)
}

// enqueueWfFromPodLabel will extract the workflow name from pod label and
// enqueue workflow for processing. A pod that finishes its node uses the
// completion delay; oldPod is nil for adds and deletes.
func (wfc *WorkflowController) enqueueWfFromPodLabel(ctx context.Context, oldPod, newPod *apiv1.Pod) error {
	if newPod.Labels == nil {
		return fmt.Errorf("pod did not have labels")
	}
	workflowName, ok := newPod.Labels[common.LabelKeyWorkflow]
	if !ok {
		// Ignore pods unrelated to workflow (this shouldn't happen unless the watch is setup incorrectly)
		return fmt.Errorf("watch returned pod unrelated to any workflow")
	}
	key := newPod.Namespace + "/" + workflowName
	if wfc.nodeCompletedByPodUpdate(oldPod, newPod) {
		wfc.enqueueNodeCompletion(ctx, key, newPod.OwnerReferences)
		return nil
	}
	wfc.wfQueue.AddRateLimited(key)
	return nil
}

func (wfc *WorkflowController) tweakListRequestListOptions(options *metav1.ListOptions) {
	labelSelector := labels.NewSelector().
		Add(util.InstanceIDRequirement(wfc.Config.InstanceID))
	options.LabelSelector = labelSelector.String()
	// `ResourceVersion=0` does not honor the `limit` in API calls, which results in making significant List calls
	// without `limit`. For details, see https://github.com/argoproj/argo-workflows/pull/11343
	// Check if ResourceVersion is "0" and reset it to empty string to ensure proper pagination behavior
	if options.ResourceVersion == "0" {
		options.ResourceVersion = ""
	}
}

func (wfc *WorkflowController) tweakWatchRequestListOptions(options *metav1.ListOptions) {
	labelSelector := labels.NewSelector().
		Add(util.InstanceIDRequirement(wfc.Config.InstanceID))
	options.LabelSelector = labelSelector.String()
}

func getWfPriority(obj any) (int32, time.Time) {
	un, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return 0, time.Now()
	}
	priority, hasPriority, err := unstructured.NestedInt64(un.Object, "spec", "priority")
	if err != nil {
		return 0, un.GetCreationTimestamp().Time
	}
	if !hasPriority {
		priority = 0
	}

	return int32(priority), un.GetCreationTimestamp().Time
}

// The ceiling of the per-item exponential backoff in
// workqueue.DefaultTypedControllerRateLimiter, which the archive queue uses.
// The workflow queue is rate limited differently.
//
// This is not the queue's worst case. That limiter takes the maximum of the
// exponential and a global 10 qps token bucket, whose delay grows with the
// number of keys waiting and has no ceiling, and a key waits again for a free
// worker after it becomes ready.
const maxQueueBackoff = 1000 * time.Second

// How long to retain the record of a completed or deleted workflow.
//
// Sized past maxQueueBackoff. A rate-limited archive key can fire up to 16m40s
// after it was enqueued, and if its record has been cleaned up by then
// isOutdated finds nothing and reports the workflow as current -- so the
// stale-copy guard would be missing from exactly the long-delayed retries that
// restoring the archive retry makes possible. This covers the delay a retry
// actually takes in normal operation; it is not a bound, since the terms above
// are unbounded and a retry has no total deadline. The cost is holding one
// small entry per completed workflow for longer, bounded by the completion
// rate.
const completedVersionRetention = maxQueueBackoff + 5*time.Minute

// how often, at most, to scan for expired completed workflow records
const versionCleanupPeriod = time.Minute

// expireCompletedVersions removes records of workflows that completed or were
// deleted more than completedVersionRetention ago, and idle reconcile timings.
// Scans are throttled to at most one per versionCleanupPeriod. The caller must
// hold the lastWrittenVersions write lock.
func (wfc *WorkflowController) expireCompletedVersions() {
	now := time.Now()
	if now.Before(wfc.lastWrittenVersions.nextCleanup) {
		return
	}
	wfc.lastWrittenVersions.nextCleanup = now.Add(versionCleanupPeriod)
	// Active workflows resync every 20 minutes; discard idle stragglers without
	// removing the resource-version guard that is still needed for correctness.
	for uid, timing := range wfc.reconcileTimings {
		if now.Sub(timing.lastEnd) > 2*workflowResyncPeriod {
			delete(wfc.reconcileTimings, uid)
		}
	}
	for uid, last := range wfc.lastWrittenVersions.versions {
		if !last.completedAt.IsZero() && now.Sub(last.completedAt) > completedVersionRetention {
			delete(wfc.lastWrittenVersions.versions, uid)
		}
	}
}

// recordWorkflowWrite records the resourceVersion of a workflow just written
// by this controller, so that older copies of it can be recognized as stale.
func (wfc *WorkflowController) recordWorkflowWrite(wf metav1.Object) {
	wfc.lastWrittenVersions.mutex.Lock()
	defer wfc.lastWrittenVersions.mutex.Unlock()
	wfc.expireCompletedVersions()
	wfc.lastWrittenVersions.versions[wf.GetUID()] = lastWrittenVersion{resourceVersion: wf.GetResourceVersion()}
}

// recordWorkflowCompleted marks a workflow as completed or deleted, retaining
// its latest known resourceVersion for completedVersionRetention so that
// stale copies of it re-entering the informer can be rejected.
func (wfc *WorkflowController) recordWorkflowCompleted(wf metav1.Object) {
	wfc.lastWrittenVersions.mutex.Lock()
	defer wfc.lastWrittenVersions.mutex.Unlock()
	wfc.expireCompletedVersions()
	delete(wfc.reconcileTimings, wf.GetUID())
	rv := wf.GetResourceVersion()
	if last, ok := wfc.lastWrittenVersions.versions[wf.GetUID()]; ok {
		// never regress the recorded version: this event may itself be stale
		if cmp, err := resourceversion.CompareResourceVersion(rv, last.resourceVersion); err != nil || cmp < 0 {
			rv = last.resourceVersion
		}
	}
	wfc.lastWrittenVersions.versions[wf.GetUID()] = lastWrittenVersion{
		resourceVersion: rv,
		completedAt:     time.Now(),
	}
}

func (wfc *WorkflowController) addWorkflowInformerHandlers(ctx context.Context) error {
	logger := logging.RequireLoggerFromContext(ctx)
	_, err := wfc.wfInformer.AddEventHandler(
		cache.FilteringResourceEventHandler{
			// FilterFunc is called for every operation affecting the
			// informer cache and can be used to reject things from
			// the cache. When they are rejected (this returns false)
			// they will be deleted.
			FilterFunc: func(obj any) bool {
				un, ok := obj.(*unstructured.Unstructured)
				if !ok {
					logger.WithField("obj", obj).Warn(ctx, "Workflow FilterFunc: is not an unstructured")
					return false
				}
				needed := reconciliationNeeded(un)
				if !needed {
					wfc.recordWorkflowCompleted(un)
				}
				return needed
			},
			Handler: cache.ResourceEventHandlerFuncs{
				// This function is called when a new to the informer object
				// is to be added to the informer
				AddFunc: func(obj any) {
					key, err := cache.MetaNamespaceKeyFunc(obj)
					if err == nil {
						// for a new workflow, we do not want to rate limit its execution using AddRateLimited
						wfc.wfQueue.AddAfter(key, wfc.Config.InitialDelay.Duration)
						priority, creation := getWfPriority(obj)
						wfc.throttler.Add(key, priority, creation)
					}
				},
				// This function is called when an updated (we already know about this object)
				// is to be updated in the informer
				UpdateFunc: func(old, newObj any) {
					oldWf, newWf := old.(*unstructured.Unstructured), newObj.(*unstructured.Unstructured)
					// this check is very important to prevent doing many reconciliations we do not need to do
					if oldWf.GetResourceVersion() == newWf.GetResourceVersion() {
						return
					}
					key, err := cache.MetaNamespaceKeyFunc(newObj)
					if err == nil {
						wfc.wfQueue.AddRateLimited(key)
						priority, creation := getWfPriority(newObj)
						wfc.throttler.Add(key, priority, creation)
					}
				},
				// This function is called when an object is to be removed
				// from the informer
				DeleteFunc: func(obj any) {
					// IndexerInformer uses a delta queue, therefore for deletes we have to use this
					// key function.

					// Remove finalizers from Pods if they exist before deletion
					pods := wfc.kubeclientset.CoreV1().Pods(wfc.GetManagedNamespace())
					podList, err := pods.List(ctx, metav1.ListOptions{
						LabelSelector: fmt.Sprintf("%s=%s", common.LabelKeyWorkflow, obj.(*unstructured.Unstructured).GetName()),
					})
					if err != nil {
						logger.WithError(err).Error(ctx, "Failed to list pods")
					}
					for _, p := range podList.Items {
						if slices.Contains(p.Finalizers, common.FinalizerPodStatus) {
							wfc.PodController.RemoveFinalizer(ctx, p.Namespace, p.Name)
						}
					}

					key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
					if err == nil {
						wfc.releaseAllWorkflowLocks(ctx, obj)
						// no need to add to the queue - this workflow is done
						wfc.throttler.Remove(key)
					}
					wfc.recordWorkflowCompleted(obj.(*unstructured.Unstructured))
					// Called too when the workflow completes, which the filter then rejects.
					wfc.pooledTaskSetsGone.forget(obj.(*unstructured.Unstructured).GetUID())
				},
			},
		},
	)
	if err != nil {
		return err
	}
	_, err = wfc.wfInformer.AddEventHandler(cache.FilteringResourceEventHandler{
		FilterFunc: func(obj any) bool {
			un, ok := obj.(*unstructured.Unstructured)
			if !ok {
				return false
			}
			// Require both labels rather than assuming completion from the
			// archiving status: nothing in this handler enforces that the two
			// were set together, so a hand-applied Pending label would otherwise
			// queue a running workflow for archiving. The completion path sets
			// both in one update, so this excludes nothing legitimate.
			labels := un.GetLabels()
			return labels[common.LabelKeyCompleted] == "true" &&
				labels[common.LabelKeyWorkflowArchivingStatus] == "Pending"
		},
		Handler: cache.ResourceEventHandlerFuncs{
			AddFunc: func(obj any) {
				key, keyErr := cache.MetaNamespaceKeyFunc(obj)
				if keyErr == nil {
					wfc.wfArchiveQueue.Add(key)
				}
			},
			UpdateFunc: func(_, obj any) {
				key, keyErr := cache.MetaNamespaceKeyFunc(obj)
				if keyErr == nil {
					wfc.wfArchiveQueue.Add(key)
				}
			},
		},
	})
	if err != nil {
		return err
	}
	_, err = wfc.wfInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		DeleteFunc: func(obj any) {
			var wf *unstructured.Unstructured
			switch x := obj.(type) {
			case *unstructured.Unstructured:
				wf = x
			case cache.DeletedFinalStateUnknown:
				wf, _ = x.Obj.(*unstructured.Unstructured)
			}
			if wf != nil {
				wfc.metrics.DeleteRealtimeMetricsForWfUID(string(wf.GetUID()))
			}
		},
	})
	if err != nil {
		return err
	}
	return nil
}

func (wfc *WorkflowController) archiveWorkflowAux(ctx context.Context, obj any) error {
	un, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil
	}
	wf, err := util.FromUnstructured(un)
	if err != nil {
		return fmt.Errorf("failed to convert to workflow from unstructured: %w", err)
	}
	err = wfc.hydrator.Hydrate(ctx, wf)
	if err != nil {
		return fmt.Errorf("failed to hydrate workflow: %w", err)
	}
	logger := logging.RequireLoggerFromContext(ctx)
	logger.WithFields(logging.Fields{"namespace": wf.Namespace, "workflow": wf.Name, "uid": wf.UID}).Info(ctx, "archiving workflow")
	err = wfc.wfArchive.ArchiveWorkflow(ctx, wf)
	if err != nil {
		return fmt.Errorf("failed to archive workflow: %w", err)
	}
	data, err := json.Marshal(map[string]any{
		"metadata": metav1.ObjectMeta{
			Labels: map[string]string{
				common.LabelKeyWorkflowArchivingStatus: "Archived",
			},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to marshal patch: %w", err)
	}
	_, err = wfc.wfclientset.ArgoprojV1alpha1().Workflows(un.GetNamespace()).Patch(
		ctx,
		un.GetName(),
		types.MergePatchType,
		data,
		metav1.PatchOptions{},
	)
	if err != nil {
		// from this point on we have successfully archived the workflow, and it is possible for the workflow to have actually
		// been deleted, so it's not a problem to get a `IsNotFound` error
		if apierr.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to mark the workflow archived: %w", err)
	}
	return nil
}

func (wfc *WorkflowController) instanceIDReq() labels.Requirement {
	return util.InstanceIDRequirement(wfc.Config.InstanceID)
}

func (wfc *WorkflowController) newTypedConfigMapInformer(ctx context.Context) cache.SharedIndexInformer {
	indexInformer := v1.NewFilteredConfigMapInformer(wfc.kubeclientset, wfc.GetManagedNamespace(), configMapResyncPeriod, cache.Indexers{
		indexes.ConfigMapLabelsIndex: indexes.ConfigMapIndexFunc,
	}, func(opts *metav1.ListOptions) {
		opts.LabelSelector = common.LabelKeyConfigMapType
	})
	//nolint:errcheck // the error only happens if the informer was already started, and it hasn't been
	indexInformer.SetTransform(informerutil.StripManagedFields)
	ctx, logger := logging.RequireLoggerFromContext(ctx).WithField("component", "config_map_informer").InContext(ctx)
	logger.WithField("executorPlugins", wfc.executorPlugins != nil).Info(ctx, "Plugins")
	if wfc.executorPlugins != nil {
		//nolint:errcheck // the error only happens if the informer was stopped, and it hasn't even started (https://github.com/kubernetes/client-go/blob/46588f2726fa3e25b1704d6418190f424f95a990/tools/cache/shared_informer.go#L580)
		indexInformer.AddEventHandler(cache.FilteringResourceEventHandler{
			FilterFunc: func(obj any) bool {
				cm, err := meta.Accessor(obj)
				if err != nil {
					return false
				}
				return cm.GetLabels()[common.LabelKeyConfigMapType] == common.LabelValueTypeConfigMapExecutorPlugin
			},
			Handler: cache.ResourceEventHandlerFuncs{
				AddFunc: func(obj any) {
					cm := obj.(*apiv1.ConfigMap)
					p, err := plugin.FromConfigMap(cm)
					if err != nil {
						logger.WithFields(logging.Fields{
							"namespace": cm.GetNamespace(),
							"name":      cm.GetName(),
						}).WithError(err).Error(ctx, "failed to convert configmap to plugin")
						return
					}
					if _, ok := wfc.executorPlugins[cm.GetNamespace()]; !ok {
						wfc.executorPlugins[cm.GetNamespace()] = map[string]*spec.Plugin{}
					}
					wfc.executorPlugins[cm.GetNamespace()][cm.GetName()] = p
					logger.WithFields(logging.Fields{
						"namespace": cm.GetNamespace(),
						"name":      cm.GetName(),
					}).Info(ctx, "Executor plugin added")
				},
				UpdateFunc: func(_, obj any) {
					cm := obj.(*apiv1.ConfigMap)
					p, err := plugin.FromConfigMap(cm)
					if err != nil {
						logger.WithFields(logging.Fields{
							"namespace": cm.GetNamespace(),
							"name":      cm.GetName(),
						}).WithError(err).Error(ctx, "failed to convert configmap to plugin")
						return
					}

					wfc.executorPlugins[cm.GetNamespace()][cm.GetName()] = p
					logger.WithFields(logging.Fields{
						"namespace": cm.GetNamespace(),
						"name":      cm.GetName(),
					}).Info(ctx, "Executor plugin updated")
				},
				DeleteFunc: func(obj any) {
					key, _ := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
					namespace, name, _ := cache.SplitMetaNamespaceKey(key)
					delete(wfc.executorPlugins[namespace], name)
					logger.WithFields(logging.Fields{
						"namespace": namespace,
						"name":      name,
					}).Info(ctx, "Executor plugin removed")
				},
			},
		})
	}
	return indexInformer
}

// call this func whenever the configuration changes, or when the workflow informer changes
func (wfc *WorkflowController) updateEstimatorFactory(ctx context.Context) {
	wfc.estimatorFactory = estimation.NewEstimatorFactory(ctx, wfc.wfInformer, wfc.hydrator, wfc.wfArchive)
}

// mergedWorkflowDefaults returns the defaults that apply to a workflow in namespace, with
// namespace defaults taking precedence over controller defaults. It returns nil when neither
// layer configures anything.
//
// The controller defaults come from the workflow-controller config map; the namespace defaults
// from a ConfigMap in the workflow's own namespace labelled
// workflows.argoproj.io/configmap-type: WorkflowDefaults.
//
// This is shared rather than layered at each call site because the defaults reach a workflow
// by more than one route: setWorkflowDefaults for ordinary workflows, setStoredWfSpec for
// workflowTemplateRef ones, and validate.Workflow for both.
func (wfc *WorkflowController) mergedWorkflowDefaults(ctx context.Context, namespace string) (*wfv1.Workflow, error) {
	return namespacedefaults.Merged(ctx, wfc.namespaceDefaults, wfc.Config.WorkflowDefaults, namespace)
}

// setWorkflowDefaults sets values in the workflow.Spec with defaults from the namespace the
// workflow runs in and from the workflowController. Values in the workflow are given the
// upper hand over both, and namespace defaults over controller defaults.
func (wfc *WorkflowController) setWorkflowDefaults(ctx context.Context, wf *wfv1.Workflow) error {
	defaults, err := wfc.mergedWorkflowDefaults(ctx, wf.Namespace)
	if err != nil {
		return err
	}
	if defaults == nil {
		return nil
	}
	// MergeTo lets the target win, so the workflow's own values survive.
	return common.MergeTo(defaults, wf)
}

func (wfc *WorkflowController) GetManagedNamespace() string {
	if wfc.managedNamespace != "" {
		return wfc.managedNamespace
	}
	return wfc.Config.Namespace
}

func (wfc *WorkflowController) getMaxStackDepth() int {
	return maxAllowedStackDepth
}

func (wfc *WorkflowController) getMetricsServerConfig() *telemetry.MetricsConfig {
	// Metrics config
	modifiers := make(map[string]telemetry.MetricsModifier)
	for name, modifier := range wfc.Config.MetricsConfig.Modifiers {
		modifiers[name] = telemetry.MetricsModifier{
			Disabled:           modifier.Disabled,
			DisabledAttributes: modifier.DisabledAttributes,
			HistogramBuckets:   modifier.HistogramBuckets,
		}
	}

	metricsConfig := telemetry.MetricsConfig{
		Enabled:      wfc.Config.MetricsConfig.Enabled == nil || *wfc.Config.MetricsConfig.Enabled,
		Path:         wfc.Config.MetricsConfig.Path,
		Port:         wfc.Config.MetricsConfig.Port,
		TTL:          time.Duration(wfc.Config.MetricsConfig.MetricsTTL),
		IgnoreErrors: wfc.Config.MetricsConfig.IgnoreErrors,
		Secure:       wfc.Config.MetricsConfig.GetSecure(true),
		Modifiers:    modifiers,
		Temporality:  wfc.Config.MetricsConfig.GetTemporality(),
	}
	return &metricsConfig
}

// workflowActive reports whether a Workflow could still legitimately be holding a
// synchronization lock.
//
// A completed Workflow cannot. The operator releases its locks the moment it is
// fulfilled, and more decisively, operate() refuses to touch a Workflow carrying this
// label at all ("we do not want to perform any more processing on a complete workflow
// because we could corrupt it"). Nothing can still be running under it, exit handlers
// included — the label is set in markWorkflowPhase only for Succeeded/Failed/Error,
// alongside FinishedAt. So a lock still held by a completed Workflow is a leak, not a
// hold.
//
// Treating mere existence as sufficient is what let #16772 persist. Every other
// release path — on completion in operate, on delete in releaseAllWorkflowLocks, and
// ReleaseAll itself — is gated on wf.Status.Synchronization being non-nil. A lock whose
// status was never written (the database session broke between acquiring it and
// recording it) is invisible to all three, and the reconciler then skipped it too
// because a Failed Workflow still exists. The row stayed held until someone ran DELETE
// by hand.
func (wfc *WorkflowController) workflowActive(ctx context.Context, key string) bool {
	obj, exists, err := wfc.wfInformer.GetIndexer().GetByKey(key)
	if err != nil {
		logging.RequireLoggerFromContext(ctx).WithField("key", key).WithError(err).Error(ctx, "Failed to get workflow from informer")
		return false
	}
	if !exists {
		return false
	}
	un, ok := obj.(*unstructured.Unstructured)
	if !ok {
		// Not something we can judge. Leave the lock alone rather than release it on a
		// guess: releasing a lock a live Workflow still holds would let a second one run
		// concurrently, which is worse than leaking it.
		return true
	}
	// The completed label is maintained alongside the phase and is far cheaper to read
	// than converting the object, which matters here: this runs for every holder of
	// every lock, once a minute.
	return un.GetLabels()[common.LabelKeyCompleted] != "true"
}

func (wfc *WorkflowController) releaseAllWorkflowLocks(ctx context.Context, obj any) {
	un, ok := obj.(*unstructured.Unstructured)
	logger := logging.RequireLoggerFromContext(ctx)
	if !ok {
		logger.WithField("key", obj).Warn(ctx, "Key in index is not an unstructured")
		return
	}
	wf, err := util.FromUnstructured(un)
	if err != nil {
		logger.WithField("key", obj).Warn(ctx, "Invalid workflow object")
		return
	}
	if wf.Status.Synchronization != nil {
		wfc.syncManager.ReleaseAll(ctx, wf)
	}
}

func (wfc *WorkflowController) isArchivable(wf *wfv1.Workflow) bool {
	return wfc.archiveLabelSelector.Matches(labels.Set(wf.Labels))
}

func (wfc *WorkflowController) getWorkflowPhaseMetrics(ctx context.Context) map[string]int64 {
	result := make(map[string]int64, 0)
	if wfc.wfInformer != nil {
		for _, phase := range []wfv1.NodePhase{wfv1.NodePending, wfv1.NodeRunning, wfv1.NodeSucceeded, wfv1.NodeFailed, wfv1.NodeError} {
			keys, err := wfc.wfInformer.GetIndexer().IndexKeys(indexes.WorkflowPhaseIndex, string(phase))
			errors.CheckError(ctx, err)
			result[string(phase)] = int64(len(keys))
		}
	}
	return result
}

func (wfc *WorkflowController) getWorkflowConditionMetrics(ctx context.Context) map[wfv1.Condition]int64 {
	result := make(map[wfv1.Condition]int64, 0)
	if wfc.wfInformer != nil {
		for _, x := range []wfv1.Condition{
			{Type: wfv1.ConditionTypePodRunning, Status: metav1.ConditionTrue},
			{Type: wfv1.ConditionTypePodRunning, Status: metav1.ConditionFalse},
		} {
			keys, err := wfc.wfInformer.GetIndexer().IndexKeys(indexes.ConditionsIndex, indexes.ConditionValue(x))
			errors.CheckError(ctx, err)
			result[x] = int64(len(keys))
		}
	}
	return result
}

func (wfc *WorkflowController) getPodPhaseMetrics(ctx context.Context) map[string]int64 {
	// During startup we need this callback to exist, but it won't function until the PodController is started
	if wfc.PodController != nil {
		return wfc.PodController.GetPodPhaseMetrics(ctx)
	}
	return make(map[string]int64)
}

// newWorkflowTaskSetInformer watches tasksets in the managed namespace and controller
// instance, routing updates through the normal or configured completion-delay queue path.
func (wfc *WorkflowController) newWorkflowTaskSetInformer(ctx context.Context) wfextvv1alpha1.WorkflowTaskSetInformer {
	informer := externalversions.NewSharedInformerFactoryWithOptions(
		wfc.wfclientset,
		workflowTaskSetResyncPeriod,
		externalversions.WithNamespace(wfc.GetManagedNamespace()),
		externalversions.WithTweakListOptions(func(x *metav1.ListOptions) {
			// Pooled TaskSets are in pooledTaskSetInformer. This one holds full
			// objects and enqueues each TaskSet's name as its workflow's, which
			// is right only for agent TaskSets.
			x.LabelSelector = labels.NewSelector().Add(wfc.instanceIDReq(), *noPoolHashReq).String()
		}),
		externalversions.WithTransform(informerutil.StripManagedFields)).Argoproj().V1alpha1().WorkflowTaskSets()
	//nolint:errcheck // the error only happens if the informer was stopped, and it hasn't even started (https://github.com/kubernetes/client-go/blob/46588f2726fa3e25b1704d6418190f424f95a990/tools/cache/shared_informer.go#L580)
	informer.Informer().AddEventHandler(
		cache.ResourceEventHandlerFuncs{
			UpdateFunc: func(old, newObj any) {
				wfc.onWorkflowTaskSetUpdate(ctx, old, newObj)
			},
		})
	return informer
}

func (wfc *WorkflowController) newArtGCTaskInformer() wfextvv1alpha1.WorkflowArtifactGCTaskInformer {
	informer := externalversions.NewSharedInformerFactoryWithOptions(
		wfc.wfclientset,
		workflowTaskSetResyncPeriod,
		externalversions.WithNamespace(wfc.GetManagedNamespace()),
		externalversions.WithTweakListOptions(func(x *metav1.ListOptions) {
			r := util.InstanceIDRequirement(wfc.Config.InstanceID)
			x.LabelSelector = r.String()
		}),
		externalversions.WithTransform(informerutil.StripManagedFields)).Argoproj().V1alpha1().WorkflowArtifactGCTasks()
	//nolint:errcheck // the error only happens if the informer was stopped, and it hasn't even started (https://github.com/kubernetes/client-go/blob/46588f2726fa3e25b1704d6418190f424f95a990/tools/cache/shared_informer.go#L580)
	informer.Informer().AddEventHandler(
		cache.ResourceEventHandlerFuncs{
			UpdateFunc: func(old, newObj any) {
				key, err := cache.MetaNamespaceKeyFunc(newObj)
				if err == nil {
					wfc.wfQueue.AddRateLimited(key)
				}
			},
		})
	return informer
}

func (wfc *WorkflowController) IsLeader() bool {
	// the wfc.wfInformer is nil if it is not the leader
	return wfc.wfInformer != nil
}

// isOutdated returns whether this copy of the workflow is older than the
// version last written by this controller, and whether that version was the
// completed or deleted state of the workflow.
func (wfc *WorkflowController) isOutdated(ctx context.Context, wf metav1.Object) (outdated bool, completedWorkflow bool) {
	wfc.lastWrittenVersions.mutex.RLock()
	defer wfc.lastWrittenVersions.mutex.RUnlock()
	last, ok := wfc.lastWrittenVersions.versions[wf.GetUID()]
	// always process if not seen before
	if !ok {
		return false, false
	}
	cmp, err := resourceversion.CompareResourceVersion(wf.GetResourceVersion(), last.resourceVersion)
	if err != nil {
		// resourceVersions on this cluster are not comparable, so process everything
		logging.RequireLoggerFromContext(ctx).WithError(err).WithField("name", wf.GetName()).Warn(ctx, "Cannot compare workflow resource versions")
		return false, false
	}
	return cmp < 0, !last.completedAt.IsZero()
}
