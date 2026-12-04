package executor

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	retryutil "k8s.io/client-go/util/retry"

	argoerrs "github.com/argoproj/argo-workflows/v4/errors"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	argoprojv1 "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/typed/workflow/v1alpha1"
	executorplugins "github.com/argoproj/argo-workflows/v4/pkg/plugins/executor"
	"github.com/argoproj/argo-workflows/v4/util"
	"github.com/argoproj/argo-workflows/v4/util/archive"
	errorsutil "github.com/argoproj/argo-workflows/v4/util/errors"
	"github.com/argoproj/argo-workflows/v4/util/file"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/retry"
	waitutil "github.com/argoproj/argo-workflows/v4/util/wait"
	"github.com/argoproj/argo-workflows/v4/workflow/artifacts"
	artifactcommon "github.com/argoproj/argo-workflows/v4/workflow/artifacts/common"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/tracing"
)

// defaultTaskResultBackoff spaces out task result retries: the delay grows
// until it reaches Cap and then stays there. Only the retry timeout ends
// the retries.
var defaultTaskResultBackoff = wait.Backoff{
	Duration: time.Second,
	Factor:   2,
	Jitter:   0.1,
	Steps:    math.MaxInt32, // the delay only grows while steps remain
	Cap:      30 * time.Second,
}

// defaultInterimResultRetryTimeout limits the retries of the task result
// writes before the final ones: InitializeOutput's placeholder and the
// progress reports. Neither waits long: a failed placeholder write errors
// the step, as it always has, and the progress monitor sends the latest
// progress again on its next tick. Waiting would hold up the
// deadline monitor and the resource action, which start after
// InitializeOutput. 30s is about what every write got before the retry
// timeout existed, when the backoff gave up on reaching its cap.
const defaultInterimResultRetryTimeout = 30 * time.Second

// Process holds the state shared by every task an argoexec process runs:
// API clients, tracing and pod-scoped settings. It is built once per
// process by NewProcess; the per-task state, including each task's
// container runtime, lives in the WorkflowExecutor that
// Process.NewExecutor derives from it.
type Process struct {
	PodName          string
	podUID           types.UID
	ClientSet        kubernetes.Interface
	taskResultClient argoprojv1.WorkflowTaskResultInterface
	RESTClient       rest.Interface
	Namespace        string
	Tracing          *tracing.Tracing

	// newRuntime builds the container runtime for a task from its paths.
	newRuntime func(paths TaskPaths) ContainerRuntimeExecutor

	// memoizedConfigMaps caches configmap lookups (used by some artifact
	// drivers, e.g. HDFS for Kerberos config). memoizedMu guards it because
	// init-less supervisor loads input artifacts concurrently across plugins
	// via errgroup; legacy mode kept each plugin in its own init-container
	// process, so no cross-goroutine race.
	memoizedMu         sync.Mutex
	memoizedConfigMaps map[string]string

	instanceID             string
	terminationGracePeriod time.Duration
	artifactPluginNames    string
	removeLocalArtPath     bool
	retryBackoff           wait.Backoff
	executorPlugins        []executorplugins.TemplateExecutor
	// pool is a pool pod's worker's process-wide state.
	pool                       poolProcess
	resourceStateCheckInterval time.Duration
	// taskResultRetryTimeout limits the retries of the final task result
	// writes and interimResultRetryTimeout those of the writes before
	// them; taskResultBackoff spaces out the retries of both. NewProcess
	// resolves their defaults.
	taskResultRetryTimeout    time.Duration
	interimResultRetryTimeout time.Duration
	taskResultBackoff         wait.Backoff
}

// WorkflowExecutor runs one task (one template on one node) within a
// Process. Everything specific to that task lives here — identity,
// template, captured outputs, errors, progress and the task result — so a
// Process can run tasks one after another without state leaking between
// them. In the classic pod layout it is the program that runs as the
// init/wait container.
type WorkflowExecutor struct {
	*Process

	workflow    string
	workflowUID types.UID
	nodeID      string
	paths       TaskPaths
	layout      Layout
	// RuntimeExecutor reads and signals this task's containers.
	RuntimeExecutor     ContainerRuntimeExecutor
	Template            wfv1.Template
	IncludeScriptOutput bool
	Deadline            time.Time
	// activeDeadline is TaskConfig.ActiveDeadline.
	activeDeadline time.Time
	progressFile   string
	// annotationPatchTickDuration is how often progress is reported and
	// readProgressFileTickDuration how often the progress file is read;
	// progress is monitored only when both are set.
	annotationPatchTickDuration  time.Duration
	readProgressFileTickDuration time.Duration
	// mainEnv is the per-task env main gets on top of its own.
	mainEnv []string
	// inputArtifactPluginNames lists the artifact plugins the Prepare phase
	// loads input artifacts from, one parallel stage each.
	inputArtifactPluginNames []wfv1.ArtifactPluginName
	// poolTask is the state of a pool pod's task, nil in any other layout.
	poolTask *poolTask

	// plan is the task's flow; nil until selectedPlan() derives it from the
	// template.
	plan *Plan

	// savedArtifacts carries the output and log artifacts produced by the
	// save-artifacts and save-logs stages across to report-outputs.
	savedArtifacts []wfv1.Artifact

	// outputs is the task's captured outputs: a copy of Template.Outputs
	// that the capture stages (script result, output parameters, resource
	// parameters, data) fill in, leaving Template itself untouched. Access
	// it through capturedOutputs(), which makes the copy on first use.
	outputs *wfv1.Outputs

	// list of errors that occurred during execution.
	// the first of these is used as the overall message of the node
	errors []error

	// current progress which is synced every `annotationPatchTickDuration` to the pods annotations.
	progress wfv1.Progress

	// sink is where the task's result goes.
	sink ResultSink
}

// ProcessConfig carries the process-wide values a Process is constructed
// from. Every field is parsed from the environment (or derived from it) at
// the composition root in cmd/argoexec; executor packages must not read the
// environment themselves (enforced by the forbidigo linter rule), so that
// they stay testable without env mutation and reusable outside the
// one-task-per-process layout.
type ProcessConfig struct {
	PodName   string
	PodUID    types.UID
	Namespace string
	// InstanceID labels task results with the controller instance (ARGO_INSTANCE_ID).
	InstanceID string
	// TerminationGracePeriod mirrors the pod spec's terminationGracePeriodSeconds
	// (ARGO_TERMINATION_GRACE_PERIOD_SECONDS).
	TerminationGracePeriod time.Duration
	// ArtifactPluginNames is the comma-separated list written by the controller
	// (ARGO_ARTIFACT_PLUGIN_NAMES); split with common.SplitPluginNames.
	ArtifactPluginNames string
	// RemoveLocalArtPath deletes local artifacts after upload to reduce peak
	// disk usage (REMOVE_LOCAL_ART_PATH).
	RemoveLocalArtPath bool
	// RetryBackoff is the backoff used when retrying transient failures
	// (EXECUTOR_RETRY_BACKOFF_*, see util/retry.ExecutorRetry).
	RetryBackoff wait.Backoff
	// ResourceStateCheckInterval is the poll interval for resource template
	// state checks (RESOURCE_STATE_CHECK_INTERVAL).
	ResourceStateCheckInterval time.Duration
	// TaskResultRetryTimeout bounds how long writes to the task result retry
	// transient errors (EXECUTOR_TASK_RESULT_RETRY_TIMEOUT_SECONDS); zero means
	// retry.DefaultExecutorTaskResultRetryTimeout.
	TaskResultRetryTimeout time.Duration
	// ExecutorPlugins are the agent's executor plugins, offered each plugin
	// template in turn. Nil outside the agent.
	ExecutorPlugins []executorplugins.TemplateExecutor
	// StopWorker makes a pool pod's worker stop taking work and exit with
	// cause, once the task in hand is over: a task calls it when only the
	// worker container's restart can end it, as when its claim can't be
	// completed. Nil outside a pool pod.
	StopWorker func(cause error)
	// ReleaseReserve is the time a pool pod's worker keeps back at the end
	// of the pod's grace period to release the task in hand once it is
	// terminated (ARGO_RELEASE_RESERVE_SECONDS): the task is stopped at
	// TerminationGracePeriod less this after Terminate, if main is still
	// running it.
	ReleaseReserve time.Duration
}

// TaskConfig carries the per-task values a WorkflowExecutor is constructed
// from. In the one-task-per-process pod layout the composition root reads
// them from the pod's environment exactly like ProcessConfig; a long-lived
// worker instead receives a fresh TaskConfig for each task it runs, built
// from the same values sent with the task.
type TaskConfig struct {
	WorkflowName        string
	WorkflowUID         types.UID
	NodeID              string
	Template            wfv1.Template
	IncludeScriptOutput bool
	// Deadline is when the task is stopped (ARGO_DEADLINE). A worker's also
	// covers what the kubelet enforces for a pod through
	// activeDeadlineSeconds.
	Deadline time.Time
	// ActiveDeadline is when the task's activeDeadlineSeconds end, if that
	// is what Deadline is: a worker stops the task then, as the kubelet
	// stops a pod, and fails it with the kubelet's message rather than
	// Deadline's own. Zero in a pod, whose kubelet enforces it.
	ActiveDeadline time.Time
	// ProgressFile is the file watched for progress reports (ARGO_PROGRESS_FILE).
	ProgressFile string
	// ProgressPatchTickDuration is how often progress is reported
	// (ARGO_PROGRESS_PATCH_TICK_DURATION) and ProgressFileTickDuration how
	// often the progress file is read (ARGO_PROGRESS_FILE_TICK_DURATION);
	// progress is monitored only when both are set.
	ProgressPatchTickDuration time.Duration
	ProgressFileTickDuration  time.Duration
	// TraceContext is the W3C trace context the task's spans continue, as
	// propagation.MapCarrier keys (TRACEPARENT and TRACESTATE in a pod).
	TraceContext map[string]string
	// InputArtifactPluginNames lists the artifact plugins that serve this
	// task's input artifacts (see common.EnvVarInputArtifactPluginNames).
	InputArtifactPluginNames []wfv1.ArtifactPluginName
	// Command is what main runs when the template's container has no
	// command: the image's entrypoint, followed by its cmd when the template
	// has no args. Always nil in a pod, whose main container spec carries
	// it; a pool pod's worker hands it to main.
	Command []string
	// EmptyDirs are where main mounts the pool pod's emptyDir volumes: a
	// pool pod's worker empties them before and after each task, so no task
	// sees another's files in them. Nil in a pod, whose volumes go with it.
	EmptyDirs []string
}

// Task is one task as a Process runs it: what to run, and where its files
// live.
type Task struct {
	Config TaskConfig
	Paths  TaskPaths
}

type Initializer interface {
	Init(tmpl wfv1.Template) error
}

// TemplateWriter is implemented by runtime executors that can write the
// template JSON to the shared volume without performing the full Init
// sequence (e.g. without copying the argoexec binary). Used by the
// init-less `supervisor` entrypoint, where the binary is delivered via
// a Kubernetes image volume.
type TemplateWriter interface {
	WriteTemplate(tmpl wfv1.Template) error
}

// ContainerRuntimeExecutor is the interface for interacting with a container runtime
type ContainerRuntimeExecutor interface {
	// GetFileContents returns the file contents of a file in a container as a string
	GetFileContents(containerName string, sourcePath string) (string, error)

	// CopyFile copies a source file in a container to a local path
	CopyFile(ctx context.Context, containerName, sourcePath, destPath string, compressionLevel int) error

	// GetOutputStream returns the entirety of the container output as a io.Reader
	// Used to capture script results as an output parameter, and to archive container logs
	GetOutputStream(ctx context.Context, containerName string, combinedOutput bool) (io.ReadCloser, error)

	// Wait waits for the container to complete.
	Wait(ctx context.Context, containerNames []string) error

	// Kill a list of containers first with a SIGTERM then with a SIGKILL after a grace period
	Kill(ctx context.Context, containerNames []string, terminationGracePeriodDuration time.Duration) error
}

// WorkflowName returns the name of the workflow being executed
func (we *WorkflowExecutor) WorkflowName() string {
	return we.workflow
}

// NewProcess instantiates the process-wide executor state. It logs the
// retry strategy and initialises tracing, both of which happen once per
// process.
func NewProcess(
	ctx context.Context,
	clientset kubernetes.Interface,
	taskResultClient argoprojv1.WorkflowTaskResultInterface,
	restClient rest.Interface,
	newRuntime func(paths TaskPaths) ContainerRuntimeExecutor,
	cfg ProcessConfig,
) (*Process, error) {
	logging.RequireLoggerFromContext(ctx).WithFields(logging.Fields{
		"Steps":    cfg.RetryBackoff.Steps,
		"Duration": cfg.RetryBackoff.Duration,
		"Factor":   cfg.RetryBackoff.Factor,
		"Jitter":   cfg.RetryBackoff.Jitter,
	}).Info(ctx, "Using executor retry strategy")
	tracing, err := tracing.New(ctx, `argoexec`)
	if err != nil {
		return nil, err
	}
	return &Process{
		PodName:                    cfg.PodName,
		podUID:                     cfg.PodUID,
		ClientSet:                  clientset,
		taskResultClient:           taskResultClient,
		RESTClient:                 restClient,
		Namespace:                  cfg.Namespace,
		newRuntime:                 newRuntime,
		Tracing:                    tracing,
		memoizedConfigMaps:         map[string]string{},
		instanceID:                 cfg.InstanceID,
		terminationGracePeriod:     cfg.TerminationGracePeriod,
		artifactPluginNames:        cfg.ArtifactPluginNames,
		removeLocalArtPath:         cfg.RemoveLocalArtPath,
		retryBackoff:               cfg.RetryBackoff,
		executorPlugins:            cfg.ExecutorPlugins,
		resourceStateCheckInterval: cfg.ResourceStateCheckInterval,
		taskResultRetryTimeout:     cmp.Or(cfg.TaskResultRetryTimeout, retry.DefaultExecutorTaskResultRetryTimeout),
		interimResultRetryTimeout:  defaultInterimResultRetryTimeout,
		taskResultBackoff:          defaultTaskResultBackoff,
		pool: poolProcess{
			stopWorker:     cfg.StopWorker,
			releaseReserve: cfg.ReleaseReserve,
			terminatedCh:   make(chan struct{}),
		},
	}, nil
}

// NewExecutor derives the executor for one task from the process-wide
// state. It has no process-level side effects, so a Process may call it
// once per task.
func (p *Process) NewExecutor(task Task, layout Layout, sink ResultSink) *WorkflowExecutor {
	cfg := task.Config
	we := &WorkflowExecutor{
		Process:                      p,
		paths:                        task.Paths,
		layout:                       layout,
		sink:                         sink,
		RuntimeExecutor:              p.newRuntime(task.Paths),
		workflow:                     cfg.WorkflowName,
		workflowUID:                  cfg.WorkflowUID,
		nodeID:                       cfg.NodeID,
		Template:                     cfg.Template,
		IncludeScriptOutput:          cfg.IncludeScriptOutput,
		Deadline:                     cfg.Deadline,
		activeDeadline:               cfg.ActiveDeadline,
		progressFile:                 cfg.ProgressFile,
		annotationPatchTickDuration:  cfg.ProgressPatchTickDuration,
		readProgressFileTickDuration: cfg.ProgressFileTickDuration,
		mainEnv:                      cfg.MainEnv(),
		inputArtifactPluginNames:     cfg.InputArtifactPluginNames,
		errors:                       []error{},
	}
	if layout == LayoutPool {
		we.poolTask = newPoolTask(cfg)
	}
	return we
}

// outputArtifactsDir is where output artifacts are tarred before upload.
func (we *WorkflowExecutor) outputArtifactsDir() string {
	return path.Join(we.paths.Scratch, "outputs", "artifacts")
}

// capturedOutputs returns the task's output set, copying it from the
// template on first use so that Template is never mutated by capture.
func (we *WorkflowExecutor) capturedOutputs() *wfv1.Outputs {
	if we.outputs == nil {
		we.outputs = we.Template.Outputs.DeepCopy()
	}
	return we.outputs
}

// HandleError is a helper to annotate the pod with the error message upon a unexpected executor panic or error.
// Usage: defer we.HandleError(ctx)()
//
//nolint:revive // recover is inside returned closure that gets deferred by caller
func (we *WorkflowExecutor) HandleError(ctx context.Context) func() {
	return func() {
		if r := recover(); r != nil {
			util.WriteTerminateMessage(fmt.Sprintf("%v", r))
			logging.RequireLoggerFromContext(ctx).WithFields(logging.Fields{
				"error": r,
				"stack": debug.Stack(),
			}).Error(ctx, "executor panic")
			os.Exit(1)
		} else if len(we.errors) > 0 {
			util.WriteTerminateMessage(we.errors[0].Error())
		}
	}
}

func (we *WorkflowExecutor) LoadArtifactsWithoutPlugins(ctx context.Context) error {
	return we.loadArtifacts(ctx, "")
}

func (we *WorkflowExecutor) LoadArtifactsFromPlugin(ctx context.Context, pluginName wfv1.ArtifactPluginName) error {
	return we.loadArtifacts(ctx, pluginName)
}

// loadArtifacts loads artifacts from location to a container path
// pluginName is the name of the plugin to load artifacts from, only one plugin can be used at a time
func (we *WorkflowExecutor) loadArtifacts(ctx context.Context, pluginName wfv1.ArtifactPluginName) error {
	logger := logging.RequireLoggerFromContext(ctx)
	logger.WithFields(logging.Fields{"pluginName": pluginName}).Info(ctx, "Start loading input artifacts...")
	ctx, span := we.Tracing.StartLoadArtifacts(ctx)
	defer span.End()
	for _, art := range we.Template.Inputs.Artifacts {
		err := we.loadArtifact(ctx, pluginName, art)
		if err != nil {
			return err
		}
	}
	return nil
}

func (we *WorkflowExecutor) loadArtifact(ctx context.Context, pluginName wfv1.ArtifactPluginName, art wfv1.Artifact) error {
	logger := logging.RequireLoggerFromContext(ctx)
	logger.WithField("name", art.Name).Info(ctx, "Downloading artifact")

	if !art.HasLocationOrKey() {
		if art.Optional {
			logger.WithField("name", art.Name).Info(ctx, "Ignoring optional artifact which was not supplied")
			return nil
		}
		return argoerrs.Errorf(argoerrs.CodeNotFound, "required artifact '%s' not supplied", art.Name)
	}
	err := art.CleanPath()
	if err != nil {
		return err
	}
	driverArt, err := we.newDriverArt(&art)
	if err != nil {
		return fmt.Errorf("failed to load artifact '%s': %w", art.Name, err)
	}
	switch pluginName {
	// If no plugin is specified only load non-plugin artifacts
	case "":
		if driverArt.Plugin != nil {
			logger.Info(ctx, "Skipping artifact that is from a plugin")
			return nil
		}
		// If a plugin is specified only load artifacts from that plugin
	default:
		if driverArt.Plugin == nil || driverArt.Plugin.Name != pluginName {
			logger.WithFields(logging.Fields{"name": driverArt.Name, "plugin": driverArt.Plugin}).Info(ctx, "Skipping artifact that is not from the specified plugin")
			return nil
		}
	}

	artDriver, err := we.InitDriver(ctx, driverArt)
	if err != nil {
		return err
	}
	// Determine the file path of where to load the artifact
	var artPath string
	mnt := common.FindOverlappingVolume(&we.Template, art.Path)
	if mnt == nil {
		artPath = path.Join(we.paths.InputArtifacts, art.Name)
	} else {
		// If we get here, it means the input artifact path overlaps with a user-specified
		// volumeMount in the container. Because we also implement input artifacts as volume
		// mounts, we need to load the artifact into the user specified volume mount,
		// as opposed to the `input-artifacts` volume that is an implementation detail
		// unbeknownst to the user.
		logger.WithFields(logging.Fields{"path": art.Path, "mountPath": mnt.MountPath}).Info(ctx, "Specified artifact path overlaps with volume mount, extracting to volume mount")
		artPath = path.Join(we.paths.MainFS, art.Path)
	}

	// The artifact is downloaded to a temporary location, after which we determine if
	// the file is a tarball or not. If it is, it is first extracted then renamed to
	// the desired location. If not, it is simply renamed to the location.
	tempArtPath := artPath + ".tmp"
	// Ensure parent directory exist, create if missing
	tempArtDir := filepath.Dir(tempArtPath)
	if mkdirErr := os.MkdirAll(tempArtDir, 0o700); mkdirErr != nil {
		return fmt.Errorf("failed to create artifact temporary parent directory %s: %w", tempArtDir, mkdirErr)
	}
	ctx, span := we.Tracing.StartLoadArtifact(ctx, artPath)
	defer span.End()
	err = artDriver.Load(ctx, driverArt, tempArtPath)
	if err != nil {
		if art.Optional && argoerrs.IsCode(argoerrs.CodeNotFound, err) {
			logger.WithField("name", art.Name).Info(ctx, "Skipping optional input artifact that was not found")
			return nil
		}
		return fmt.Errorf("artifact %s failed to load: %w", art.Name, err)
	}

	err = we.unarchiveArtifact(ctx, art, tempArtPath, artPath)
	if err != nil {
		return err
	}

	logger.WithField("path", artPath).Info(ctx, "Successfully download file")
	switch {
	case art.Mode != nil:
		err = chmod(artPath, *art.Mode, art.RecurseMode)
		if err != nil {
			return err
		}
	case driverArt.Plugin != nil:
		// For plugin artifacts without explicit mode, ensure the file is writable
		// by setting mode to 0666 so the main container can read/write it
		err = chmod(artPath, 0666, art.RecurseMode)
		if err != nil {
			logger.WithError(err).Error(ctx, "Failed to chmod plugin artifact")
			return err
		}
	default:
		err = chmodDefault(artPath)
		if err != nil {
			return err
		}
	}
	return nil
}

func (we *WorkflowExecutor) unarchiveArtifact(ctx context.Context, art wfv1.Artifact, tempArtPath, artPath string) error {
	isTar := false
	isZip := false
	var err error

	switch {
	case art.GetArchive().None != nil:
		// explicitly not a tar
		isTar = false
		isZip = false
	case art.GetArchive().Tar != nil:
		// explicitly a tar
		isTar = true
	case art.GetArchive().Zip != nil:
		// explicitly a zip
		isZip = true
	default:
		// auto-detect if tarball
		// (don't try to autodetect zip files for backwards compatibility)
		isTar, err = isTarball(ctx, tempArtPath)
		if err != nil {
			return err
		}
	}

	unarchiveCtx, span := we.Tracing.StartUnarchiveArtifact(ctx, artifactArchiveWord(isZip, isTar))
	defer span.End()

	switch {
	case isTar:
		err = untar(unarchiveCtx, tempArtPath, artPath)
		_ = os.Remove(tempArtPath)
	case isZip:
		err = unzip(unarchiveCtx, tempArtPath, artPath)
		_ = os.Remove(tempArtPath)
	default:
		err = os.Rename(tempArtPath, artPath)
	}
	return err
}

func artifactArchiveWord(zip, tar bool) string {
	switch {
	case zip:
		return "zip"
	case tar:
		return "tar"
	}
	return "none"
}

// StageFiles will create any files required by script/resource templates
func (we *WorkflowExecutor) StageFiles(ctx context.Context) error {
	ctx, span := we.Tracing.StartStageFiles(ctx)
	defer span.End()

	var filePath string
	var body []byte
	logger := logging.RequireLoggerFromContext(ctx)
	mode := os.FileMode(0o644)
	switch we.Template.GetType() {
	case wfv1.TemplateTypeScript:
		filePath = we.paths.ScriptSource()
		logger.WithField("path", filePath).Info(ctx, "Loading script source")
		body = []byte(we.Template.Script.Source)
		mode = os.FileMode(0o755)
	case wfv1.TemplateTypeResource:
		if we.Template.Resource.ManifestFrom != nil && we.Template.Resource.ManifestFrom.Artifact != nil {
			logger.WithField("name", we.Template.Resource.ManifestFrom.Artifact.Name).Info(ctx, "manifest already staged")
			return nil
		}
		logger.WithField("path", common.ExecutorResourceManifestPath).Info(ctx, "Loading manifest")
		filePath = common.ExecutorResourceManifestPath
		body = []byte(we.Template.Resource.Manifest)
	default:
		return nil
	}
	err := os.WriteFile(filePath, body, mode)
	if err != nil {
		return argoerrs.InternalWrapError(err)
	}
	return nil
}

// SaveArtifacts uploads artifacts to the archive location
func (we *WorkflowExecutor) SaveArtifacts(ctx context.Context) (wfv1.Artifacts, error) {
	logger := logging.RequireLoggerFromContext(ctx)
	artifacts := wfv1.Artifacts{}
	ctx, span := we.Tracing.StartSaveArtifacts(ctx)
	defer span.End()
	if len(we.Template.Outputs.Artifacts) == 0 {
		logger.Info(ctx, "No output artifacts")
		return artifacts, nil
	}

	logger.Info(ctx, "Saving output artifacts")
	err := os.MkdirAll(we.outputArtifactsDir(), os.ModePerm)
	if err != nil {
		return artifacts, argoerrs.InternalWrapError(err)
	}

	var aggregateError strings.Builder
	for _, art := range we.Template.Outputs.Artifacts {
		span.AddEvent("upload artifact",
			trace.WithAttributes(attribute.KeyValue{Key: "file", Value: attribute.StringValue(art.Name)}))
		saved, err := we.saveArtifact(ctx, common.MainContainerName, &art)
		if err != nil {
			aggregateError.WriteString(err.Error())
			aggregateError.WriteString("; ")
		}
		if saved {
			artifacts = append(artifacts, art)
		}
	}
	if aggregateError.Len() == 0 {
		return artifacts, nil
	}
	return artifacts, errors.New(aggregateError.String())
}

// save artifact
// return whether artifact was in fact saved, and if there was an error
func (we *WorkflowExecutor) saveArtifact(ctx context.Context, containerName string, art *wfv1.Artifact) (bool, error) {
	logger := logging.RequireLoggerFromContext(ctx)
	// Determine the file path of where to find the artifact
	err := art.CleanPath()
	if err != nil {
		return false, err
	}
	ctx, span := we.Tracing.StartSaveArtifact(ctx)
	defer span.End()
	fileName, localArtPath, err := we.stageArchiveFile(ctx, containerName, art)
	if err != nil {
		if art.Optional && argoerrs.IsCode(argoerrs.CodeNotFound, err) {
			logger.WithField("name", art.Name).WithField("path", art.Path).WithError(err).Warn(ctx, "Ignoring optional artifact which does not exist in path")
			return false, nil
		}
		return false, err
	}
	fi, err := os.Stat(localArtPath)
	if err != nil {
		return false, err
	}
	size := fi.Size()
	if size == 0 {
		logger.WithField("path", localArtPath).Warn(ctx, "The file is empty. It may not be uploaded successfully depending on the artifact driver")
	}
	err = we.saveArtifactFromFile(ctx, art, fileName, localArtPath)
	return err == nil, err
}

// fileBase is probably path.Base(filePath), but can be something else
func (we *WorkflowExecutor) saveArtifactFromFile(ctx context.Context, art *wfv1.Artifact, fileName, localArtPath string) error {
	if !art.HasKey() {
		key, err := we.Template.ArchiveLocation.GetKey()
		if err != nil {
			return err
		}
		artLocation, err := we.Template.ArchiveLocation.Get()
		if err != nil {
			return err
		}
		if err = art.SetType(artLocation); err != nil {
			return err
		}
		if err := art.SetKey(path.Join(key, fileName)); err != nil {
			return err
		}
	}
	driverArt, err := we.newDriverArt(art)
	if err != nil {
		return err
	}
	artDriver, err := we.InitDriver(ctx, driverArt)
	if err != nil {
		return err
	}
	err = artDriver.Save(ctx, localArtPath, driverArt)
	if err != nil {
		return err
	}
	we.maybeDeleteLocalArtPath(ctx, localArtPath)
	logging.RequireLoggerFromContext(ctx).WithField("path", localArtPath).Info(ctx, "Successfully saved file")
	return nil
}

func (we *WorkflowExecutor) maybeDeleteLocalArtPath(ctx context.Context, localArtPath string) {
	if we.removeLocalArtPath {
		logger := logging.RequireLoggerFromContext(ctx)
		logger.WithField("localArtPath", localArtPath).Info(ctx, "deleting local artifact")
		// remove is best effort (the container will go away anyways).
		// we just want reduce peak space usage
		err := os.Remove(localArtPath)
		if err != nil {
			logger.WithField("path", localArtPath).WithError(err).Warn(ctx, "Failed to remove")
		}
	} else {
		logging.RequireLoggerFromContext(ctx).WithField("localArtPath", localArtPath).Info(ctx, "not deleting local artifact")
	}
}

// stageArchiveFile stages a path in a container for archiving from the wait sidecar.
// Returns a filename and a local path for the upload.
// The filename is incorporated into the final path when uploading it to the artifact repo.
// The local path is the final staging location of the file (or directory) which we will pass
// to the SaveArtifacts call and may be a directory or file.
func (we *WorkflowExecutor) stageArchiveFile(ctx context.Context, containerName string, art *wfv1.Artifact) (string, string, error) {
	logger := logging.RequireLoggerFromContext(ctx)
	ctx, span := we.Tracing.StartArchiveArtifact(ctx)
	defer span.End()
	logger.WithField("name", art.Name).Info(ctx, "Staging artifact")
	strategy := art.Archive
	if strategy == nil {
		// If no strategy is specified, default to the tar strategy
		strategy = &wfv1.ArchiveStrategy{
			Tar: &wfv1.TarStrategy{},
		}
	}
	compressionLevel := gzip.NoCompression
	if strategy.Tar != nil {
		if l := strategy.Tar.CompressionLevel; l != nil {
			compressionLevel = int(*l)
		} else {
			compressionLevel = gzip.DefaultCompression
		}
	}

	if !we.isBaseImagePath(art.Path) {
		// If we get here, we are uploading an artifact from a mirrored volume mount which the wait
		// sidecar has direct access to. We can upload directly from the shared volume mount,
		// instead of copying it from the container.
		mountedArtPath := filepath.Join(we.paths.MainFS, art.Path)
		logger.WithFields(logging.Fields{"path": art.Path, "mountedArtPath": mountedArtPath}).Info(ctx, "Staging from mirrored volume mount")
		if strategy.None != nil {
			fileName := filepath.Base(art.Path)
			logger.WithField("fileName", fileName).Info(ctx, "No compression strategy needed, staging skipped")
			if !file.Exists(mountedArtPath) {
				return "", "", argoerrs.Errorf(argoerrs.CodeNotFound, "%s no such file or directory", art.Path)
			}
			return fileName, mountedArtPath, nil
		}
		if strategy.Zip != nil {
			fileName := fmt.Sprintf("%s.zip", art.Name)
			localArtPath := filepath.Join(we.outputArtifactsDir(), fileName)
			f, err := os.Create(localArtPath)
			if err != nil {
				return "", "", argoerrs.InternalWrapError(err)
			}
			zw := zip.NewWriter(f)
			defer zw.Close()
			err = archive.ZipToWriter(ctx, mountedArtPath, zw)
			if err != nil {
				return "", "", err
			}
			logger.WithFields(logging.Fields{"path": art.Path, "mountedArtPath": mountedArtPath}).Info(ctx, "Successfully staged from mirrored volume mount")
			return fileName, localArtPath, nil
		}
		fileName := fmt.Sprintf("%s.tgz", art.Name)
		localArtPath := filepath.Join(we.outputArtifactsDir(), fileName)
		f, err := os.Create(localArtPath)
		if err != nil {
			return "", "", argoerrs.InternalWrapError(err)
		}
		w := bufio.NewWriter(f)
		err = archive.TarGzToWriter(ctx, mountedArtPath, compressionLevel, w)
		if err != nil {
			return "", "", err
		}
		logger.WithFields(logging.Fields{"path": art.Path, "mountedArtPath": mountedArtPath}).Info(ctx, "Successfully staged from mirrored volume mount")
		return fileName, localArtPath, nil
	}

	fileName := fmt.Sprintf("%s.tgz", art.Name)
	localArtPath := filepath.Join(we.outputArtifactsDir(), fileName)
	logger.WithFields(logging.Fields{"path": art.Path, "localArtPath": localArtPath}).Info(ctx, "Copying from container base image layer")

	err := we.RuntimeExecutor.CopyFile(ctx, containerName, art.Path, localArtPath, compressionLevel)
	if err != nil {
		return "", "", err
	}
	if strategy.Tar != nil {
		// NOTE we already tar gzip the file in the executor. So this is a noop.
		return fileName, localArtPath, nil
	}
	// localArtPath now points to a .tgz file, and the archive strategy is *not* tar. We need to untar it
	logger.WithField("path", localArtPath).Info(ctx, "Untarring archive before upload")
	unarchivedArtPath := path.Join(filepath.Dir(localArtPath), art.Name)
	err = untar(ctx, localArtPath, unarchivedArtPath)
	if err != nil {
		return "", "", err
	}
	// Delete the tarball
	err = os.Remove(localArtPath)
	if err != nil {
		return "", "", argoerrs.InternalWrapError(err)
	}
	isDir, err := file.IsDirectory(unarchivedArtPath)
	if err != nil {
		return "", "", argoerrs.InternalWrapError(err)
	}
	fileName = filepath.Base(art.Path)
	if isDir {
		localArtPath = unarchivedArtPath
	} else {
		// If we are uploading a single file, we need to preserve original filename so that
		// 1. minio client can infer its mime-type, based on file extension
		// 2. the original filename is incorporated into the final path
		localArtPath = path.Join(we.outputArtifactsDir(), fileName)
		err = os.Rename(unarchivedArtPath, localArtPath)
		if err != nil {
			return "", "", argoerrs.InternalWrapError(err)
		}
	}
	// In the future, if we were to support other compression formats (e.g. bzip2) or options
	// the logic would go here, and compression would be moved out of the executors
	if strategy.Zip != nil {
		fileName = fmt.Sprintf("%s.zip", art.Name)
		localArtPath = filepath.Join(we.outputArtifactsDir(), fileName)
		f, err := os.Create(localArtPath)
		if err != nil {
			return "", "", argoerrs.InternalWrapError(err)
		}
		zw := zip.NewWriter(f)
		defer zw.Close()
		err = archive.ZipToWriter(ctx, unarchivedArtPath, zw)
		if err != nil {
			return "", "", err
		}
		logger.WithFields(logging.Fields{"unarchivedArtPath": unarchivedArtPath, "localArtPath": localArtPath}).Info(ctx, "Successfully zipped")
		return fileName, localArtPath, nil
	}
	return fileName, localArtPath, nil
}

// isBaseImagePath checks if the given artifact path resides in the base image layer of the container
// versus a shared volume mount between the wait and main container
func (we *WorkflowExecutor) isBaseImagePath(path string) bool {
	// first check if path overlaps with a user-specified volumeMount
	if common.FindOverlappingVolume(&we.Template, path) != nil {
		return false
	}
	// next check if path overlaps with a shared input-artifact emptyDir mounted by argo
	for _, inArt := range we.Template.Inputs.Artifacts {
		if path == inArt.Path {
			// The input artifact may have been optional and not supplied. If this is the case, the file won't exist on
			// the input artifact volume. Since this function was called, we know that we want to use this path as an
			// output artifact, so we should look for it in the base image path.
			if inArt.Optional && !inArt.HasLocationOrKey() {
				return true
			}
			// When input artifacts are linked (an init-less or pool pod) the
			// input is a symlink into the input-artifacts directory rather than a
			// per-artifact SubPath bind mount, and there is no /mainctrfs mirror
			// for this path. A user that replaces the file — rm + recreate, or the
			// idiomatic write-temp-then-rename — leaves a regular file in main's
			// own filesystem while the input-artifacts directory still holds the
			// original input. Reading that would silently upload the stale input as
			// the output. Main's output stager (the emissary inside main) has
			// already tarred the live file under
			// outputs/artifacts and the runtime executor reads it from there, so
			// treat this as a base image path. (Legacy mode keeps reading the shared mount: there the
			// SubPath bind mount makes main's writes land in the emptyDir, and rm
			// fails with EBUSY, so the mount is always current.)
			return we.layout.linksInputArtifacts()
		}
		if strings.HasPrefix(path, inArt.Path+"/") {
			// Output nested under an input artifact directory: the same reasoning
			// as the exact-match case above applies.
			return we.layout.linksInputArtifacts()
		}
	}
	return true
}

// SaveParameters will save the content in the specified file path as output parameter value
func (we *WorkflowExecutor) SaveParameters(ctx context.Context) error {
	logger := logging.RequireLoggerFromContext(ctx)
	outputs := we.capturedOutputs()
	if len(outputs.Parameters) == 0 {
		logger.Info(ctx, "No output parameters")
		return nil
	}
	logger.Info(ctx, "Saving output parameters")
	for i, param := range outputs.Parameters {
		logger.WithField("name", param.Name).Info(ctx, "Saving path output parameter")
		// Determine the file path of where to find the parameter
		if param.ValueFrom == nil || param.ValueFrom.Path == "" {
			continue
		}

		var output *wfv1.AnyString
		if we.isBaseImagePath(param.ValueFrom.Path) {
			logger.WithField("path", param.ValueFrom.Path).Info(ctx, "Copying from base image layer")
			fileContents, err := we.RuntimeExecutor.GetFileContents(common.MainContainerName, param.ValueFrom.Path)
			if err != nil {
				// We have a default value to use instead of returning an error
				if param.ValueFrom.Default == nil {
					return err
				}
				output = param.ValueFrom.Default
			} else {
				output = wfv1.AnyStringPtr(fileContents)
			}
		} else {
			logger.WithField("path", param.ValueFrom.Path).Info(ctx, "Copying from volume mount")
			mountedPath := filepath.Join(we.paths.MainFS, param.ValueFrom.Path)
			data, err := os.ReadFile(filepath.Clean(mountedPath))
			if err != nil {
				// We have a default value to use instead of returning an error
				if param.ValueFrom.Default == nil {
					return err
				}
				output = param.ValueFrom.Default
			} else {
				output = wfv1.AnyStringPtr(string(data))
			}
		}

		// Trims off a single newline for user convenience
		output = wfv1.AnyStringPtr(strings.TrimSuffix(output.String(), "\n"))
		outputs.Parameters[i].Value = output
		logger.WithField("name", param.Name).Info(ctx, "Successfully saved output parameter")
	}
	return nil
}

func (we *WorkflowExecutor) SaveLogs(ctx context.Context) []wfv1.Artifact {
	ctx, span := we.Tracing.StartSaveLogs(ctx)
	defer span.End()

	var logArtifacts []wfv1.Artifact
	tempLogsDir := path.Join(we.paths.Scratch, "outputs", "logs")

	if we.Template.SaveLogsAsArtifact() {
		err := os.MkdirAll(tempLogsDir, os.ModePerm)
		if err != nil {
			we.AddError(ctx, argoerrs.InternalWrapError(err))
		}

		containerNames := we.Template.GetMainContainerNames()
		logArtifacts = make([]wfv1.Artifact, 0)

		for _, containerName := range containerNames {
			// Saving logs
			art, err := we.saveContainerLogs(ctx, tempLogsDir, containerName)
			switch {
			case err == nil:
				logArtifacts = append(logArtifacts, *art)
			case errors.Is(err, fs.ErrNotExist):
				// The container produced no log file. This happens when it was
				// killed before its command ran (e.g. a containerSet member whose
				// dependency failed and was then SIGTERM'd). There are simply no
				// logs to save, so skip it rather than failing the executor — in
				// init-less mode a returned error crash-loops the supervisor and
				// the pod never completes.
				logging.RequireLoggerFromContext(ctx).WithField("container", containerName).
					Warn(ctx, "no logs to save: container produced no output")
			default:
				we.AddError(ctx, err)
			}
		}
	}

	return logArtifacts
}

// saveContainerLogs saves a single container's log into a file
func (we *WorkflowExecutor) saveContainerLogs(ctx context.Context, tempLogsDir, containerName string) (*wfv1.Artifact, error) {
	ctx, span := we.Tracing.StartSaveContainerLogs(ctx, containerName)
	defer span.End()

	fileName := containerName + ".log"
	filePath := path.Join(tempLogsDir, fileName)
	err := we.saveLogToFile(ctx, containerName, filePath)
	if err != nil {
		return nil, err
	}

	art := &wfv1.Artifact{Name: containerName + "-logs"}
	err = we.saveArtifactFromFile(ctx, art, fileName, filePath)
	if err != nil {
		return nil, err
	}

	return art, nil
}

// GetSecret will retrieve the Secrets from VolumeMount
func (we *WorkflowExecutor) GetSecret(ctx context.Context, accessKeyName string, accessKey string) (string, error) {
	file, err := os.ReadFile(filepath.Clean(filepath.Join(common.SecretVolMountPath, accessKeyName, accessKey)))
	if err != nil {
		return "", err
	}
	return string(file), nil
}

// saveLogToFile saves the entire log output of a container to a local file
func (we *WorkflowExecutor) saveLogToFile(ctx context.Context, containerName, path string) error {
	outFile, err := os.Create(path)
	if err != nil {
		return argoerrs.InternalWrapError(err)
	}
	defer func() { _ = outFile.Close() }()
	reader, err := we.RuntimeExecutor.GetOutputStream(ctx, containerName, true)
	if err != nil {
		return err
	}
	defer func() { _ = reader.Close() }()
	_, err = io.Copy(outFile, reader)
	if err != nil {
		return argoerrs.InternalWrapError(err)
	}
	return nil
}

func (we *WorkflowExecutor) newDriverArt(art *wfv1.Artifact) (*wfv1.Artifact, error) {
	driverArt := art.DeepCopy()
	err := driverArt.Relocate(we.Template.ArchiveLocation)
	return driverArt, err
}

// InitDriver initializes an instance of an artifact driver
func (we *WorkflowExecutor) InitDriver(ctx context.Context, art *wfv1.Artifact) (artifactcommon.ArtifactDriver, error) {
	driver, err := artifacts.NewDriver(ctx, art, we)
	if errors.Is(err, artifacts.ErrUnsupportedDriver) {
		return nil, argoerrs.Errorf(argoerrs.CodeBadRequest, "Unsupported artifact driver for %s", art.Name)
	}
	return driver, err
}

// GetConfigMapKey retrieves a configmap value and memoizes the result.
// Safe to call concurrently from multiple plugin-load goroutines in init-less
// mode; memoizedMu serializes map access.
func (we *WorkflowExecutor) GetConfigMapKey(ctx context.Context, name, key string) (string, error) {
	namespace := we.Namespace
	cachedKey := fmt.Sprintf("%s/%s/%s", namespace, name, key)
	we.memoizedMu.Lock()
	if val, ok := we.memoizedConfigMaps[cachedKey]; ok {
		we.memoizedMu.Unlock()
		return val, nil
	}
	we.memoizedMu.Unlock()
	configmapsIf := we.ClientSet.CoreV1().ConfigMaps(namespace)
	var configmap *apiv1.ConfigMap
	err := waitutil.Backoff(retry.DefaultRetry(ctx), func() (bool, error) {
		var err error
		configmap, err = configmapsIf.Get(ctx, name, metav1.GetOptions{})
		return !errorsutil.IsTransientErr(ctx, err), err
	})
	if err != nil {
		return "", argoerrs.InternalWrapError(err)
	}
	// memoize all keys in the configmap since it's highly likely we will need to get a
	// subsequent key in the configmap (e.g. username + password) and we can save an API call
	we.memoizedMu.Lock()
	for k, v := range configmap.Data {
		we.memoizedConfigMaps[fmt.Sprintf("%s/%s/%s", namespace, name, k)] = v
	}
	val, ok := we.memoizedConfigMaps[cachedKey]
	we.memoizedMu.Unlock()
	if !ok {
		return "", argoerrs.Errorf(argoerrs.CodeBadRequest, "configmap '%s' does not have the key '%s'", name, key)
	}
	return val, nil
}

// CaptureScriptResult will add the stdout of a script template as output result
func (we *WorkflowExecutor) CaptureScriptResult(ctx context.Context) error {
	ctx, span := we.Tracing.StartCaptureScriptResult(ctx)
	defer span.End()

	logger := logging.RequireLoggerFromContext(ctx)
	if !we.IncludeScriptOutput {
		logger.Info(ctx, "No Script output reference in workflow. Capturing script output ignored")
		return nil
	}
	if !we.Template.HasOutput() {
		logger.Info(ctx, "Template type is neither of Script, Container, or Pod. Capturing script output ignored")
		return nil
	}
	logger.Info(ctx, "Capturing script output")
	reader, err := we.RuntimeExecutor.GetOutputStream(ctx, common.MainContainerName, false)
	if err != nil {
		return err
	}
	defer func() { _ = reader.Close() }()
	bytes, err := io.ReadAll(reader)
	if err != nil {
		return argoerrs.InternalWrapError(err)
	}
	out := string(bytes)
	// Trims off a single newline for user convenience
	outputLen := len(out)
	if outputLen > 0 && out[outputLen-1] == '\n' {
		out = out[0 : outputLen-1]
	}

	const maxAnnotationSize int = 256 * (1 << 10) // 256 kB
	// A character in a string is a byte
	if len(out) > maxAnnotationSize {
		logger.Warn(ctx, "Output is larger than the maximum allowed size of 256 kB, only the last 256 kB were saved")
		out = out[len(out)-maxAnnotationSize:]
	}

	we.capturedOutputs().Result = &out
	return nil
}

// FinalizeOutput writes the task's final result and marks its outputs as
// completely reported, in one write.
func (we *WorkflowExecutor) FinalizeOutput(ctx context.Context) {
	if err := we.sink.Finalize(ctx); err != nil {
		we.AddError(ctx, err)
	}
}

// FinalizeOutputFor is FinalizeOutput for a command that runs outside the
// harness and whose own error is err. It returns err or, if err is nil, the
// first recorded error, so a failed final write fails the command: otherwise
// the pod succeeds without its outputs, or with its result never marked
// complete.
func (we *WorkflowExecutor) FinalizeOutputFor(ctx context.Context, err error) error {
	we.FinalizeOutput(ctx)
	if err != nil {
		return err
	}
	return we.HasError()
}

// InitializeOutput records the task's placeholder result.
func (we *WorkflowExecutor) InitializeOutput(ctx context.Context) {
	if err := we.sink.Start(ctx); err != nil {
		we.AddError(ctx, err)
	}
}

// ReportOutputs reports the captured outputs. A final report is written by
// FinalizeOutput, in the same write that marks the outputs complete; the
// caller passes final=false only when another container finalizes the task
// result, and then the outputs are written straight away.
func (we *WorkflowExecutor) ReportOutputs(ctx context.Context, artifacts []wfv1.Artifact, final bool) error {
	outputs := we.capturedOutputs().DeepCopy()
	outputs.Artifacts = artifacts
	result := wfv1.NodeResult{Outputs: outputs}
	if !final {
		return we.sink.Send(ctx, result)
	}
	return we.sink.Report(ctx, result)
}

// ReportOutputsLogs reports the log artifacts, for FinalizeOutput to write.
func (we *WorkflowExecutor) ReportOutputsLogs(ctx context.Context) error {
	var outputs wfv1.Outputs
	artifacts := wfv1.Artifacts{}
	logArtifacts := we.SaveLogs(ctx)
	artifacts = append(artifacts, logArtifacts...)
	outputs.Artifacts = artifacts
	return we.sink.Report(ctx, wfv1.NodeResult{Outputs: &outputs})
}

// AddError adds an error to the list of encountered errors during execution
func (we *WorkflowExecutor) AddError(ctx context.Context, err error) {
	logging.RequireLoggerFromContext(ctx).WithError(err).Error(ctx, "executor error")
	we.errors = append(we.errors, err)
}

// HasError return the first error if exist
func (we *WorkflowExecutor) HasError() error {
	if len(we.errors) > 0 {
		return we.errors[0]
	}
	return nil
}

// AddAnnotation adds an annotation to the workflow pod
func (we *WorkflowExecutor) AddAnnotation(ctx context.Context, key, value string) error {
	data, err := json.Marshal(map[string]any{"metadata": metav1.ObjectMeta{
		Annotations: map[string]string{
			key: value,
		},
	}})
	if err != nil {
		return err
	}
	_, err = we.ClientSet.CoreV1().Pods(we.Namespace).Patch(ctx, we.PodName, types.MergePatchType, data, metav1.PatchOptions{})
	return err
}

// isTarball returns whether or not the file is a tarball
func isTarball(ctx context.Context, filePath string) (bool, error) {
	logger := logging.RequireLoggerFromContext(ctx)
	logger.WithField("path", filePath).Info(ctx, "Detecting if file is a tarball")
	f, err := os.Open(filepath.Clean(filePath))
	if err != nil {
		return false, err
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			logger.WithField("path", filePath).WithError(closeErr).Error(ctx, "Error closing file")
			os.Exit(1)
		}
	}()
	gzr, err := gzip.NewReader(f)
	if err != nil {
		return false, nil
	}
	defer gzr.Close()
	tarr := tar.NewReader(gzr)
	_, err = tarr.Next()
	return err == nil, nil
}

// untar extracts a tarball to a temporary directory,
// renaming it to the desired location
func untar(ctx context.Context, tarPath string, destPath string) error {
	logger := logging.RequireLoggerFromContext(ctx)
	decompressor := func(src string, dest string) error {
		f, err := os.Open(src)
		if err != nil {
			return err
		}
		defer f.Close()
		gzr, err := file.GetGzipReader(f)
		if err != nil {
			return err
		}
		defer gzr.Close()
		tr := tar.NewReader(gzr)
		for {
			header, err := tr.Next()
			switch {
			case errors.Is(err, io.EOF):
				return nil
			case err != nil:
				return err
			case header == nil:
				continue
			}
			target := filepath.Join(dest, filepath.Clean(header.Name))
			cleanDest := filepath.Clean(dest)
			if target == cleanDest && header.Typeflag == tar.TypeDir {
				logger.WithFields(logging.Fields{"target": target, "typeflag": header.Typeflag}).Debug(ctx, "extracted archive root directory entry matches destination, skipping")
				continue
			}
			if !strings.HasPrefix(target, cleanDest+string(os.PathSeparator)) {
				return fmt.Errorf("illegal file path: %s", header.Name)
			}
			switch header.Typeflag {
			case tar.TypeSymlink:
				// Validate symlink target before creating it
				linkTarget := header.Linkname
				if !filepath.IsAbs(linkTarget) {
					linkTarget = filepath.Join(filepath.Dir(target), header.Linkname)
				}
				if !strings.HasPrefix(filepath.Clean(linkTarget), filepath.Clean(dest)+string(os.PathSeparator)) {
					return fmt.Errorf("illegal symlink target: %s -> %s", header.Name, header.Linkname)
				}
				// Create parent directory if needed
				if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
					return err
				}
				err := os.Symlink(header.Linkname, target)
				if err != nil {
					return err
				}
			case tar.TypeDir:
				if err := os.MkdirAll(target, 0o755); err != nil {
					return err
				}
			case tar.TypeReg:
				// Before writing the file, check if the parent directory resolves outside dest
				parentDir := filepath.Dir(target)

				// Resolve the destination directory
				resolvedDest, err := filepath.EvalSymlinks(dest)
				if err != nil {
					return err
				}

				// Check if parent exists and if so, verify it doesn't resolve outside dest
				if _, lstatErr := os.Lstat(parentDir); lstatErr == nil {
					// Parent exists, resolve it to check for symlink traversal
					resolvedParent, evalErr := filepath.EvalSymlinks(parentDir)
					if evalErr != nil {
						return evalErr
					}
					// Check if resolved parent is outside dest
					if !strings.HasPrefix(resolvedParent+string(os.PathSeparator), resolvedDest+string(os.PathSeparator)) && resolvedParent != resolvedDest {
						return fmt.Errorf("illegal file path after symlink resolution: %s resolves outside destination", header.Name)
					}
				} else if !os.IsNotExist(lstatErr) {
					return lstatErr
				} else {
					// Parent doesn't exist, create it
					if mkdirErr := os.MkdirAll(parentDir, 0o755); mkdirErr != nil {
						return mkdirErr
					}
				}

				f, err := os.OpenFile(target, os.O_CREATE|os.O_RDWR, os.FileMode(header.Mode))
				if err != nil {
					return err
				}
				if _, err := io.Copy(f, tr); err != nil {
					return err
				}
				if err := f.Close(); err != nil {
					return err
				}
				if err := os.Chtimes(target, header.AccessTime, header.ModTime); err != nil {
					return err
				}
			}
		}
	}

	return unpack(tarPath, destPath, decompressor)
}

// unzip extracts a zip folder to a temporary directory,
// renaming it to the desired location
func unzip(ctx context.Context, zipPath string, destPath string) error {
	decompressor := func(src string, dest string) error {
		r, err := zip.OpenReader(src)
		if err != nil {
			return err
		}
		defer func() {
			if err := r.Close(); err != nil {
				panic(err)
			}
		}()

		// Closure to address file descriptors issue with all the deferred .Close() methods
		extractAndWriteFile := func(f *zip.File) error {
			rc, err := f.Open()
			if err != nil {
				return err
			}
			defer func() {
				if closeErr := rc.Close(); closeErr != nil {
					panic(closeErr)
				}
			}()

			path := filepath.Join(dest, f.Name)
			if !strings.HasPrefix(path, filepath.Clean(dest)+string(os.PathSeparator)) {
				return fmt.Errorf("%s: Illegal file path", path)
			}

			if f.FileInfo().IsDir() {
				if err = os.MkdirAll(path, f.Mode()); err != nil {
					return err
				}
			} else {
				if err = os.MkdirAll(filepath.Dir(path), f.Mode()); err != nil {
					return err
				}
				outFile, openErr := os.OpenFile(filepath.Clean(path), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, f.Mode())
				if openErr != nil {
					return openErr
				}
				defer func() {
					if closeErr := outFile.Close(); closeErr != nil {
						panic(closeErr)
					}
				}()

				_, err = io.Copy(outFile, rc)
				if err != nil {
					return err
				}
			}
			return nil
		}

		logger := logging.RequireLoggerFromContext(ctx)
		for _, f := range r.File {
			if err := extractAndWriteFile(f); err != nil {
				return err
			}
			logger.WithFields(logging.Fields{"name": f.Name, "src": src}).Info(ctx, "Extracting file")
		}

		logger.WithField("src", src).Info(ctx, "Extraction finished")

		return nil
	}

	return unpack(zipPath, destPath, decompressor)
}

// unpack unpacks a compressed file (tarball or zip file) to a temporary directory,
// renaming it to the desired location
// decompression is done using the decompressor closure, that should decompress a tarball or zip file
func unpack(srcPath string, destPath string, decompressor func(string, string) error) error {
	// first extract the tar into a temporary dir
	tmpDir := destPath + ".tmpdir"
	err := os.MkdirAll(tmpDir, os.ModePerm)
	if err != nil {
		return argoerrs.InternalWrapError(err)
	}
	if decompressor != nil {
		if err = decompressor(srcPath, tmpDir); err != nil {
			return err
		}
	}
	// next, decide how we wish to rename the file/dir
	// to the destination path.
	files, err := os.ReadDir(tmpDir)
	if err != nil {
		return argoerrs.InternalWrapError(err)
	}
	if len(files) == 1 {
		// if the tar is comprised of single file or directory,
		// rename that file to the desired location
		filePath := path.Join(tmpDir, files[0].Name())
		err = os.Rename(filePath, destPath)
		if err != nil {
			return argoerrs.InternalWrapError(err)
		}
		err = os.Remove(tmpDir)
		if err != nil {
			return argoerrs.InternalWrapError(err)
		}
	} else {
		// the tar extracted into multiple files. In this case,
		// just rename the temp directory to the dest path
		err = os.Rename(tmpDir, destPath)
		if err != nil {
			return argoerrs.InternalWrapError(err)
		}
	}
	return nil
}

const (
	// defaultArtifactFileMode is applied to the files of an input artifact that does not
	// set `mode`. It is world-readable rather than owner-only because an artifact-plugin
	// output step reads the file from a separate sidecar container, which is not
	// guaranteed to run as the same user as the container that loaded the artifact.
	defaultArtifactFileMode = 0o644
	// defaultArtifactDirMode is defaultArtifactFileMode with the execute bit added, as a
	// directory has to be traversable to be of any use.
	defaultArtifactDirMode = 0o755
)

// chmodDefault gives an input artifact that does not set `mode` a well known set of
// permissions: defaultArtifactFileMode for its files and defaultArtifactDirMode for its
// directories. Without it an artifact keeps whatever permissions its archive strategy
// happened to carry - a tarball restores the modes recorded in its headers, while an
// artifact stored as-is only has the modes its driver created the files with, as object
// stores do not store permissions - so the same artifact arrives with different
// permissions depending on how the template that produced it chose to store it.
//
// This covers the whole artifact rather than just its root, because an artifact stored
// as-is can be a directory too. `recurseMode` is deliberately not consulted: it selects
// how an explicit `mode` is applied, and these are the defaults for its absence.
//
// Symlinks are skipped, as os.Chmod follows them and untar preserves the symlinks within
// an artifact, so following one could change the permissions of a file outside it.
func chmodDefault(artPath string) error {
	err := filepath.WalkDir(artPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			return os.Chmod(path, defaultArtifactDirMode)
		case d.Type().IsRegular():
			return os.Chmod(path, defaultArtifactFileMode)
		default:
			return nil
		}
	})
	if err != nil {
		return argoerrs.InternalWrapError(err)
	}
	return nil
}

func chmod(artPath string, mode int32, recurse bool) error {
	err := os.Chmod(artPath, os.FileMode(mode))
	if err != nil {
		return argoerrs.InternalWrapError(err)
	}

	if recurse {
		err = filepath.Walk(artPath, func(path string, f os.FileInfo, err error) error {
			return os.Chmod(path, os.FileMode(mode))
		})
		if err != nil {
			return argoerrs.InternalWrapError(err)
		}
	}

	return nil
}

// Wait is the sidecar container logic which waits for the main container to complete.
// Also monitors for updates in the pod annotations which may change (e.g. terminate)
// Upon completion, kills any sidecars after it finishes.
func (we *WorkflowExecutor) Wait(ctx context.Context) error {
	logger := logging.RequireLoggerFromContext(ctx)
	ctx, span := we.Tracing.StartWaitWorkload(ctx)
	defer span.End()
	containerNames := we.Template.GetMainContainerNames()
	stopProgress := we.startProgressMonitor(ctx)
	defer stopProgress()

	go we.monitorDeadline(ctx, containerNames)

	err := retryutil.OnError(we.retryBackoff, func(err error) bool {
		return errorsutil.IsTransientErr(ctx, err)
	}, func() error {
		return we.waitMainContainers(ctx, containerNames)
	})

	logger.WithError(err).Info(ctx, "Main container completed")

	if err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("failed to wait for main container to complete: %w", err)
	}
	return nil
}

// startProgressMonitor monitors the task's progress, if both tick durations
// are set, until the returned function is called. That function also waits
// out any progress report in flight: the final reports that follow write
// the same task result and must not overlap it.
func (we *WorkflowExecutor) startProgressMonitor(ctx context.Context) (stop func()) {
	if !common.ProgressMonitored(we.annotationPatchTickDuration, we.readProgressFileTickDuration) {
		logging.RequireLoggerFromContext(ctx).WithField("annotationPatchTickDuration", we.annotationPatchTickDuration).WithField("readProgressFileTickDuration", we.readProgressFileTickDuration).Info(ctx, "monitoring progress disabled")
		return func() {}
	}
	progressCtx, stopProgress := context.WithCancel(ctx)
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		we.monitorProgress(progressCtx, we.progressFile)
	}()
	return func() {
		stopProgress()
		<-progressDone
	}
}

// waitMainContainers blocks until the given containers have completed, as
// signalled by the emissary's per-container exit-code files.
func (we *WorkflowExecutor) waitMainContainers(ctx context.Context, containerNames []string) error {
	return we.RuntimeExecutor.Wait(ctx, containerNames)
}

// monitorProgress monitors for self-reported progress in the progressFile and patches the pod annotations with the parsed progress.
//
// The function watches the `progressFile` via inotify and re-parses the last line on every write.
// If the line matches `N/M`, will set the progress annotation to the parsed progress value.
// Every `annotationPatchTickDuration` the pod is patched with the updated annotations. This way the controller
// gets notified of new self reported progress.
func (we *WorkflowExecutor) monitorProgress(ctx context.Context, progressFile string) {
	logger := logging.RequireLoggerFromContext(ctx)
	annotationPatchTicker := time.NewTicker(we.annotationPatchTickDuration)
	defer annotationPatchTicker.Stop()

	progressFile = filepath.Clean(progressFile)

	// Ensure the parent directory exists so WatchFile can install its inotify
	// watch. The progress file itself may never be created (the user's script
	// is optional here), but its parent needs to be there for the watcher.
	if err := os.MkdirAll(filepath.Dir(progressFile), 0o755); err != nil {
		logger.WithError(err).WithField("file", progressFile).Info(ctx, "cannot create progress file parent dir, progress monitoring disabled")
		return
	}

	// we.progress is read by the patch ticker (in this goroutine) and written
	// by the inotify callback below (in another goroutine).
	var mu sync.Mutex

	go func() {
		lastLine := ""
		err := file.WatchFile(ctx, progressFile, func() {
			data, readErr := os.ReadFile(progressFile)
			if readErr != nil {
				if !errors.Is(readErr, fs.ErrNotExist) {
					logger.WithError(readErr).WithField("file", progressFile).Info(ctx, "unable to read progress file")
				}
				return
			}
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			mostRecent := strings.TrimSpace(lines[len(lines)-1])

			if mostRecent == "" || mostRecent == lastLine {
				return
			}
			lastLine = mostRecent

			if progress, ok := wfv1.ParseProgress(lastLine); ok {
				logger.WithField("progress", progress).Info(ctx, "")
				mu.Lock()
				we.progress = progress
				mu.Unlock()
			} else {
				logger.WithField("line", lastLine).Info(ctx, "unable to parse progress")
			}
		})
		if err != nil && !errors.Is(err, context.Canceled) {
			logger.WithError(err).WithField("file", progressFile).Info(ctx, "progress file watcher exited")
		}
	}()

	for {
		select {
		case <-ctx.Done():
			logger.WithError(ctx.Err()).Info(ctx, "stopping progress monitor (context done)")
			return
		case <-annotationPatchTicker.C:
			mu.Lock()
			current := we.progress
			mu.Unlock()
			if current == "" {
				continue
			}
			if err := we.sink.Progress(ctx, current); err != nil {
				logger.WithError(err).Info(ctx, "failed to report progress")
			} else {
				mu.Lock()
				if we.progress == current {
					we.progress = ""
				}
				mu.Unlock()
			}
		}
	}
}

// monitorDeadline checks to see if we exceeded the deadline for the step and
// terminates the main container if we did
func (we *WorkflowExecutor) monitorDeadline(ctx context.Context, containerNames []string) {
	deadlineExceeded := make(chan bool, 1)
	if !we.Deadline.IsZero() {
		t := time.AfterFunc(time.Until(we.Deadline), func() {
			deadlineExceeded <- true
		})
		defer t.Stop()
	}

	var message string
	logger := logging.RequireLoggerFromContext(ctx)
	logger.WithField("containers", containerNames).Info(ctx, "Starting deadline monitor")
	select {
	case <-ctx.Done():
		logger.Info(ctx, "Deadline monitor stopped")
		return
	case <-deadlineExceeded:
		message = common.DeadlineExceededMessage
	}
	logger.Info(ctx, message)
	// Fail before the kill, as before the sink existed. Only pods monitor
	// the deadline here, and there Fail just writes the termination
	// message; once main is killed this process finishes the task and
	// exits, and nothing waits for this goroutine, so a message written
	// after the kill could be lost.
	we.sink.Fail(ctx, errors.New(message)) //nolint:staticcheck // the message is shown to users as is

	containerNames = slices.DeleteFunc(containerNames, common.IsArtifactPluginSidecar)
	we.killContainers(ctx, containerNames)
}

func (we *WorkflowExecutor) killContainers(ctx context.Context, containerNames []string) {
	logger := logging.RequireLoggerFromContext(ctx)
	logger.WithField("containerNames", containerNames).Info(ctx, "Killing containers")
	if err := we.RuntimeExecutor.Kill(ctx, containerNames, we.terminationGracePeriod); err != nil {
		logger.WithField("containerNames", containerNames).WithError(err).Warn(ctx, "Failed to kill")
	}
}

func (we *WorkflowExecutor) Init() error {
	if i, ok := we.RuntimeExecutor.(Initializer); ok {
		return i.Init(we.Template)
	}
	return nil
}

// WriteTemplate writes the template JSON to the shared volume without
// copying the argoexec binary. Used by the init-less supervisor, where
// the binary is delivered via a Kubernetes image volume.
func (we *WorkflowExecutor) WriteTemplate() error {
	if w, ok := we.RuntimeExecutor.(TemplateWriter); ok {
		return w.WriteTemplate(we.Template)
	}
	return nil
}

func (we *WorkflowExecutor) KillArtifactSidecars(ctx context.Context) error {
	logger := logging.RequireLoggerFromContext(ctx)
	if we.artifactPluginNames == "" {
		logger.Info(ctx, "no artifact sidecars to kill")
		return nil
	}
	artifactSidecars := common.SplitPluginNames(we.artifactPluginNames)
	logger.WithFields(logging.Fields{"numSidecars": len(artifactSidecars), "artifactSidecars": artifactSidecars}).Info(ctx, "killing artifact sidecars")
	err := we.RuntimeExecutor.Kill(ctx, artifactSidecars, we.terminationGracePeriod)
	if err != nil {
		logger.WithError(err).WithFields(logging.Fields{"artifactSidecars": artifactSidecars}).Error(ctx, "failed to kill artifact sidecars")
		return err
	}
	logger.WithFields(logging.Fields{"artifactSidecars": artifactSidecars}).Info(ctx, "artifact sidecars killed")
	return nil
}
