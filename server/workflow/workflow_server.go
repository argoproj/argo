package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"

	"github.com/argoproj/argo-workflows/v4/errors"
	"github.com/argoproj/argo-workflows/v4/persist/sqldb"
	workflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow"
	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned"
	"github.com/argoproj/argo-workflows/v4/server/auth"
	servertypes "github.com/argoproj/argo-workflows/v4/server/types"
	sutils "github.com/argoproj/argo-workflows/v4/server/utils"
	"github.com/argoproj/argo-workflows/v4/server/workflow/store"
	argoutil "github.com/argoproj/argo-workflows/v4/util"
	"github.com/argoproj/argo-workflows/v4/util/fields"
	"github.com/argoproj/argo-workflows/v4/util/instanceid"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/logs"
	"github.com/argoproj/argo-workflows/v4/workflow/artifactrepositories"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/creator"
	"github.com/argoproj/argo-workflows/v4/workflow/hydrator"
	"github.com/argoproj/argo-workflows/v4/workflow/namespacedefaults"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
	"github.com/argoproj/argo-workflows/v4/workflow/validate"
)

const (
	latestAlias                  = "@latest"
	reSyncDuration               = 20 * time.Minute
	workflowTemplateResyncPeriod = 20 * time.Minute
)

// Server is the interface for the workflow server.
type Server interface {
	workflowpkg.WorkflowServiceServer
	Run(stopCh <-chan struct{})
}

type workflowServer struct {
	instanceIDService     instanceid.Service
	offloadNodeStatusRepo sqldb.OffloadNodeStatusRepo
	hydrator              hydrator.Interface
	wfArchive             sqldb.WorkflowArchive
	wfLister              store.WorkflowLister
	wfReflector           *cache.Reflector
	wftmplStore           servertypes.WorkflowTemplateStore
	cwftmplStore          servertypes.ClusterWorkflowTemplateStore
	wfDefaults            namespacedefaults.Func
	artifactRepositories  artifactrepositories.Interface
}

var _ Server = &workflowServer{}

// NewServer returns a new Server
func NewServer(ctx context.Context, instanceIDService instanceid.Service, offloadNodeStatusRepo sqldb.OffloadNodeStatusRepo, wfArchive sqldb.WorkflowArchive, wfClientSet versioned.Interface, wfLister store.WorkflowLister, wfStore store.WorkflowStore, wftmplStore servertypes.WorkflowTemplateStore, cwftmplStore servertypes.ClusterWorkflowTemplateStore, wfDefaults namespacedefaults.Func, namespace *string, artifactRepositories artifactrepositories.Interface) Server {
	ws := &workflowServer{
		instanceIDService:     instanceIDService,
		offloadNodeStatusRepo: offloadNodeStatusRepo,
		hydrator:              hydrator.New(offloadNodeStatusRepo),
		wfArchive:             wfArchive,
		wfLister:              wfLister,
		wftmplStore:           wftmplStore,
		cwftmplStore:          cwftmplStore,
		wfDefaults:            wfDefaults,
		artifactRepositories:  artifactRepositories,
	}
	if wfStore != nil && namespace != nil {
		lw := &cache.ListWatch{
			ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
				return wfClientSet.ArgoprojV1alpha1().Workflows(*namespace).List(ctx, options)
			},
			WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
				return wfClientSet.ArgoprojV1alpha1().Workflows(*namespace).Watch(ctx, options)
			},
		}
		wfReflector := cache.NewReflector(lw, &wfv1.Workflow{}, wfStore, reSyncDuration)
		ws.wfReflector = wfReflector
	}
	return ws
}

func (s *workflowServer) Run(stopCh <-chan struct{}) {
	if s.wfReflector != nil {
		s.wfReflector.Run(stopCh)
	}
}

func (s *workflowServer) CreateWorkflow(ctx context.Context, req *workflowpkg.WorkflowCreateRequest) (*wfv1.Workflow, error) {
	wfClient := auth.GetWfClient(ctx)

	if req.Workflow == nil {
		return nil, sutils.ToStatusError(fmt.Errorf("workflow body not specified"), codes.InvalidArgument)
	}

	if req.Workflow.Namespace == "" {
		req.Workflow.Namespace = req.Namespace
	}

	s.instanceIDService.Label(req.Workflow)
	creator.LabelCreator(ctx, req.Workflow)

	wftmplGetter := s.wftmplStore.Getter(ctx, req.Workflow.Namespace)
	cwftmplGetter := s.cwftmplStore.Getter(ctx)

	wfDefaults, err := namespacedefaults.Resolve(ctx, s.wfDefaults, req.Workflow.Namespace)
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}

	err = validate.Workflow(ctx, wftmplGetter, cwftmplGetter, req.Workflow, wfDefaults, validate.Opts{})
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.InvalidArgument)
	}

	// if we are doing a normal dryRun, just return the workflow un-altered
	if req.CreateOptions != nil && len(req.CreateOptions.DryRun) > 0 {
		return req.Workflow, nil
	}
	if req.ServerDryRun {
		workflow, dryRunErr := util.CreateServerDryRun(ctx, req.Workflow, wfClient)
		if dryRunErr != nil {
			return nil, sutils.ToStatusError(dryRunErr, codes.InvalidArgument)
		}
		return workflow, nil
	}

	wf, err := wfClient.ArgoprojV1alpha1().Workflows(req.Namespace).Create(ctx, req.Workflow, metav1.CreateOptions{})
	logger := logging.RequireLoggerFromContext(ctx)
	if err != nil {
		if apierr.IsServerTimeout(err) && req.Workflow.GenerateName != "" && req.Workflow.Name != "" {
			errWithHint := fmt.Errorf(`create request failed due to timeout, but it's possible that workflow "%s" already exists. Original error: %w`, req.Workflow.Name, err)
			logger.WithError(err).Error(ctx, errWithHint.Error())
			return nil, sutils.ToStatusError(errWithHint, codes.DeadlineExceeded)
		}
		logger.WithError(err).Error(ctx, "Create request failed")
		return nil, sutils.ToStatusError(err, codes.Internal)
	}

	return wf, nil
}

func (s *workflowServer) GetWorkflow(ctx context.Context, req *workflowpkg.WorkflowGetRequest) (*wfv1.Workflow, error) {
	wfGetOption := metav1.GetOptions{}
	if req.GetOptions != nil {
		wfGetOption = *req.GetOptions
	}
	wfClient := auth.GetWfClient(ctx)
	wf, err := s.getWorkflow(ctx, wfClient, req.Namespace, req.Name, req.Uid, wfGetOption)
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}
	err = s.validateWorkflow(wf)
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.InvalidArgument)
	}
	cleaner := fields.NewCleaner(req.Fields)
	if !cleaner.WillExclude("status.nodes") {
		if err := s.hydrator.Hydrate(ctx, wf); err != nil {
			return nil, sutils.ToStatusError(err, codes.Internal)
		}
	}
	newWf := &wfv1.Workflow{}
	if ok, err := cleaner.Clean(wf, &newWf); err != nil {
		// should this be InvalidArgument?
		return nil, sutils.ToStatusError(fmt.Errorf("unable to CleanFields in request: %w", err), codes.Internal)
	} else if ok {
		return newWf, nil
	}
	return wf, nil
}

func (s *workflowServer) ListWorkflows(ctx context.Context, req *workflowpkg.WorkflowListRequest) (*wfv1.WorkflowList, error) {
	listOption := metav1.ListOptions{}
	if req.ListOptions != nil {
		listOption = *req.ListOptions
	}
	s.instanceIDService.With(&listOption)

	options, err := sutils.BuildListOptions(listOption, req.Namespace, "", req.NameFilter, req.CreatedAfter, req.FinishedBefore)

	if err != nil {
		return nil, err
	}

	// verify if we have permission to list Workflows
	targetNamespace := options.Namespace
	if options.NamespaceFilter == "NotEquals" {
		targetNamespace = ""
	}
	allowed, err := auth.CanI(ctx, "list", workflow.WorkflowPlural, targetNamespace, "")
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}

	if !allowed {
		return nil, status.Error(codes.PermissionDenied, fmt.Sprintf("Permission denied, you are not allowed to list workflows in namespace \"%s\". Maybe you want to specify a namespace with query parameter `.namespace=%s`?", targetNamespace, targetNamespace))
	}

	var wfs wfv1.Workflows
	liveWfCount, err := s.wfLister.CountWorkflows(ctx, req.Namespace, req.NameFilter, req.CreatedAfter, req.FinishedBefore, listOption)
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}

	// Only calculate archivedCount when it's actually needed
	// This avoids expensive COUNT queries when not necessary
	var archivedCount int64
	var totalCount int64
	if options.ShowRemainingItemCount {
		archivedCount, err = s.wfArchive.CountWorkflows(ctx, options)
		if err != nil {
			return nil, sutils.ToStatusError(err, codes.Internal)
		}
		totalCount = liveWfCount + archivedCount
	} else {
		// For pagination without remaining count, we can use a more efficient approach
		// Just check if there are more items beyond the current page
		totalCount = liveWfCount // Start with live count, will be updated if needed
	}

	// first fetch live workflows
	liveWfList := &wfv1.WorkflowList{}
	if liveWfCount > 0 && (options.Limit == 0 || options.Offset < int(liveWfCount)) {
		liveWfList, err = s.wfLister.ListWorkflows(ctx, req.Namespace, req.NameFilter, req.CreatedAfter, req.FinishedBefore, listOption)
		if err != nil {
			return nil, sutils.ToStatusError(err, codes.Internal)
		}
		wfs = append(wfs, liveWfList.Items...)
	}

	// then fetch archived workflows
	if options.Limit == 0 ||
		int64(options.Offset+options.Limit) > liveWfCount {
		archivedOffset := options.Offset - int(liveWfCount)
		archivedLimit := options.Limit
		if archivedOffset < 0 {
			archivedOffset = 0
			archivedLimit = options.Limit - len(liveWfList.Items)
		}
		archivedWfList, err := s.wfArchive.ListWorkflows(ctx, options.WithLimit(archivedLimit).WithOffset(archivedOffset))
		if err != nil {
			return nil, sutils.ToStatusError(err, codes.Internal)
		}
		wfs = append(wfs, archivedWfList...)
	}
	meta := metav1.ListMeta{ResourceVersion: liveWfList.ResourceVersion}
	if s.wfReflector != nil {
		meta.ResourceVersion = s.wfReflector.LastSyncResourceVersion()
	}
	var remainCount int64
	if options.ShowRemainingItemCount {
		// Calculate exact remaining count when requested
		remainCount = max(totalCount-int64(options.Offset)-int64(len(wfs)), 0)
		meta.RemainingItemCount = &remainCount
	} else {
		// For pagination without remaining count, use the efficient HasMoreWorkflows method
		// This avoids expensive COUNT queries
		hasMore, err := s.wfArchive.HasMoreWorkflows(ctx, options)
		if err != nil {
			return nil, sutils.ToStatusError(err, codes.Internal)
		}
		if hasMore {
			remainCount = 1 // There are more items
		} else {
			remainCount = 0 // No more items
		}
	}

	if remainCount > 0 {
		meta.Continue = fmt.Sprintf("%v", options.Offset+len(wfs))
	}

	cleaner := fields.NewCleaner(req.Fields)
	logger := logging.RequireLoggerFromContext(ctx)
	if s.offloadNodeStatusRepo.IsEnabled() && !cleaner.WillExclude("items.status.nodes") {
		offloadedNodes, err := s.offloadNodeStatusRepo.List(ctx, req.Namespace)
		if err != nil {
			return nil, sutils.ToStatusError(err, codes.Internal)
		}
		for i, wf := range wfs {
			if wf.Status.IsOffloadNodeStatus() {
				if s.offloadNodeStatusRepo.IsEnabled() {
					wfs[i].Status.Nodes = offloadedNodes[sqldb.UUIDVersion{UID: string(wf.UID), Version: wf.GetOffloadNodeStatusVersion()}]
				} else {
					logger.WithFields(logging.Fields{"namespace": wf.Namespace, "name": wf.Name}).Warn(ctx, sqldb.OffloadNodeStatusDisabled)
				}
			}
		}
	}

	// we make no promises about the overall list sorting, we just sort each page
	sort.Sort(wfs)

	res := &wfv1.WorkflowList{ListMeta: meta, Items: wfs}
	newRes := &wfv1.WorkflowList{}
	if ok, err := cleaner.Clean(res, &newRes); err != nil {
		return nil, sutils.ToStatusError(fmt.Errorf("unable to CleanFields in request: %w", err), codes.Internal)
	} else if ok {
		return newRes, nil
	}
	return res, nil
}

func (s *workflowServer) WatchWorkflows(req *workflowpkg.WatchWorkflowsRequest, ws workflowpkg.WorkflowService_WatchWorkflowsServer) error {
	ctx := ws.Context()
	wfClient := auth.GetWfClient(ctx)
	opts := &metav1.ListOptions{}
	if req.ListOptions != nil {
		opts = req.ListOptions
		wfName := argoutil.RecoverWorkflowNameFromSelectorStringIfAny(opts.FieldSelector)
		if wfName != "" {
			// If we are using an alias (such as `@latest`) we need to dereference it.
			// s.getWorkflow does that for us
			wf, err := s.getWorkflow(ctx, wfClient, req.Namespace, wfName, "", metav1.GetOptions{})
			if err != nil {
				return sutils.ToStatusError(err, codes.Internal)
			}
			opts.FieldSelector = argoutil.GenerateFieldSelectorFromWorkflowName(wf.Name)
		}
	}
	s.instanceIDService.With(opts)
	wfIf := wfClient.ArgoprojV1alpha1().Workflows(req.Namespace)
	watch, err := wfIf.Watch(ctx, *opts)
	if err != nil {
		return sutils.ToStatusError(err, codes.Internal)
	}
	defer watch.Stop()
	cleaner := fields.NewCleaner(req.Fields).WithoutPrefix("result.object.")

	clean := func(x *wfv1.Workflow) (*wfv1.Workflow, error) {
		y := &wfv1.Workflow{}
		if clean, cleanErr := cleaner.Clean(x, y); cleanErr != nil {
			return nil, sutils.ToStatusError(cleanErr, codes.Internal)
		} else if clean {
			return y, nil
		}
		return x, nil
	}
	logger := logging.RequireLoggerFromContext(ctx)
	logger.Debug(ctx, "Piping events to channel")
	defer logger.Debug(ctx, "Result channel done")

	// Eagerly send the headers so that we can begin our keepalive loop if no results are received
	// immediately.  Without this, we cannot detect a streaming response, and we can't write to the
	// response since a subsequent write by the stream causes an error.
	err = ws.SendHeader(metadata.MD{})

	if err != nil {
		return err
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case event, open := <-watch.ResultChan():
			if !open {
				return sutils.ToStatusError(io.EOF, codes.ResourceExhausted)
			}
			logger.Debug(ctx, "Received workflow event")
			wf, ok := event.Object.(*wfv1.Workflow)
			if !ok {
				// object is probably metav1.Status, `FromObject` can deal with anything
				return sutils.ToStatusError(apierr.FromObject(event.Object), codes.Internal)
			}
			if !cleaner.WillExclude("status.nodes") {
				if err := s.hydrator.Hydrate(ctx, wf); err != nil {
					return sutils.ToStatusError(err, codes.Internal)
				}
			}
			newWf, err := clean(wf)
			if err != nil {
				return sutils.ToStatusError(fmt.Errorf("unable to CleanFields in request: %w", err), codes.Internal)
			}
			logger.WithFields(logging.Fields{"workflow": wf.Name, "type": event.Type, "phase": wf.Status.Phase}).Debug(ctx, "Sending workflow event")
			err = ws.Send(&workflowpkg.WorkflowWatchEvent{Type: string(event.Type), Object: newWf})
			if err != nil {
				return sutils.ToStatusError(err, codes.Internal)
			}
		}
	}
}

func (s *workflowServer) WatchEvents(req *workflowpkg.WatchEventsRequest, ws workflowpkg.WorkflowService_WatchEventsServer) error {
	ctx := ws.Context()
	kubeClient := auth.GetKubeClient(ctx)
	opts := &metav1.ListOptions{}
	if req.ListOptions != nil {
		opts = req.ListOptions
	}
	s.instanceIDService.With(opts)
	eventInterface := kubeClient.CoreV1().Events(req.Namespace)
	watch, err := eventInterface.Watch(ctx, *opts)
	if err != nil {
		return sutils.ToStatusError(err, codes.Internal)
	}
	defer watch.Stop()

	logger := logging.RequireLoggerFromContext(ctx)
	logger.Debug(ctx, "Piping events to channel")
	defer logger.Debug(ctx, "Result channel done")

	err = ws.SendHeader(metadata.MD{})

	if err != nil {
		return sutils.ToStatusError(err, codes.Internal)
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case event, open := <-watch.ResultChan():
			if !open {
				return sutils.ToStatusError(io.EOF, codes.ResourceExhausted)
			}
			logger.Debug(ctx, "Received event")
			e, ok := event.Object.(*corev1.Event)
			if !ok {
				// object is probably metav1.Status, `FromObject` can deal with anything
				return sutils.ToStatusError(apierr.FromObject(event.Object), codes.Internal)
			}
			logger.Debug(ctx, "Sending event")
			err = ws.Send(&workflowpkg.EventWatchEvent{
				Type:   string(event.Type),
				Object: e,
			})
			if err != nil {
				return sutils.ToStatusError(err, codes.Internal)
			}
		}
	}
}

func (s *workflowServer) DeleteWorkflow(ctx context.Context, req *workflowpkg.WorkflowDeleteRequest) (*workflowpkg.WorkflowDeleteResponse, error) {
	wfClient := auth.GetWfClient(ctx)
	wf, err := s.getWorkflow(ctx, wfClient, req.Namespace, req.Name, "", metav1.GetOptions{})
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}
	err = s.validateWorkflow(wf)
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.InvalidArgument)
	}
	if req.Force {
		_, patchErr := auth.GetWfClient(ctx).ArgoprojV1alpha1().Workflows(wf.Namespace).Patch(ctx, wf.Name, types.MergePatchType, []byte("{\"metadata\":{\"finalizers\":null}}"), metav1.PatchOptions{})
		if patchErr != nil {
			return nil, sutils.ToStatusError(patchErr, codes.Internal)
		}
	}
	err = auth.GetWfClient(ctx).ArgoprojV1alpha1().Workflows(wf.Namespace).Delete(ctx, wf.Name, metav1.DeleteOptions{PropagationPolicy: argoutil.GetDeletePropagation()})
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}
	return &workflowpkg.WorkflowDeleteResponse{}, nil
}

func errorFromChannel(errCh <-chan error) error {
	select {
	case err := <-errCh:
		return err
	default:
	}
	return nil
}

func (s *workflowServer) RetryWorkflow(ctx context.Context, req *workflowpkg.WorkflowRetryRequest) (*wfv1.Workflow, error) {
	logger := logging.RequireLoggerFromContext(ctx)
	wfClient := auth.GetWfClient(ctx)
	kubeClient := auth.GetKubeClient(ctx)

	wf, err := s.getWorkflow(ctx, wfClient, req.Namespace, req.Name, "", metav1.GetOptions{})
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}

	err = s.validateWorkflow(wf)
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.InvalidArgument)
	}

	err = s.hydrator.Hydrate(ctx, wf)
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}

	wf, podsToDelete, err := util.FormulateRetryWorkflow(ctx, wf, req.RestartSuccessful, req.NodeFieldSelector, req.Parameters)
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}

	errCh := make(chan error, len(podsToDelete))
	var wg sync.WaitGroup
	for _, podName := range podsToDelete {
		logger.WithFields(logging.Fields{"podDeleted": podName}).Info(ctx, "Deleting pod")
		wg.Go(func() {
			deleteErr := kubeClient.CoreV1().Pods(wf.Namespace).Delete(ctx, podName, metav1.DeleteOptions{})
			if deleteErr != nil && !apierr.IsNotFound(deleteErr) {
				errCh <- deleteErr
				return
			}
		})
	}
	wg.Wait()

	err = errorFromChannel(errCh)
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}

	err = s.hydrator.Dehydrate(ctx, wf)
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}

	creator.LabelActor(ctx, wf, creator.ActionRetry)

	wf, err = wfClient.ArgoprojV1alpha1().Workflows(req.Namespace).Update(ctx, wf, metav1.UpdateOptions{})
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}

	return wf, nil
}

func (s *workflowServer) ResubmitWorkflow(ctx context.Context, req *workflowpkg.WorkflowResubmitRequest) (*wfv1.Workflow, error) {
	wfClient := auth.GetWfClient(ctx)
	wf, err := s.getWorkflow(ctx, wfClient, req.Namespace, req.Name, "", metav1.GetOptions{})
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}

	err = s.validateWorkflow(wf)
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.InvalidArgument)
	}

	newWF, err := util.FormulateResubmitWorkflow(ctx, wf, req.Memoized, req.Parameters)
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}
	creator.LabelCreator(ctx, newWF)

	wfDefaults, err := namespacedefaults.Resolve(ctx, s.wfDefaults, req.Namespace)
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}

	created, err := util.SubmitWorkflow(ctx, wfClient.ArgoprojV1alpha1().Workflows(req.Namespace), wfClient, req.Namespace, newWF, wfDefaults, &wfv1.SubmitOpts{})
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}
	return created, nil
}

// workflowActionTimeout is how long the action endpoints wait for the controller to perform a
// requested action before returning DeadlineExceeded. A variable so tests can shorten it.
var workflowActionTimeout = 30 * time.Second

// performAction requests a workflow lifecycle action by creating a WorkflowAction (using the
// caller's own client, so RBAC maps to the requester) and watching it until the controller
// records a terminal phase. On success the freshly updated Workflow is returned, preserving the
// endpoints' existing response shape.
func (s *workflowServer) performAction(ctx context.Context, wf *wfv1.Workflow, spec wfv1.WorkflowActionSpec, action creator.ActionType) (*wfv1.Workflow, error) {
	wfClient := auth.GetWfClient(ctx)
	a := &wfv1.WorkflowAction{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: actionGenerateName(wf.Name, spec.Action),
			Namespace:    wf.Namespace,
			Labels:       map[string]string{common.LabelKeyWorkflow: wf.Name},
		},
		Spec: spec,
	}
	creator.LabelActor(ctx, a, action)
	s.instanceIDService.Label(a)
	created, err := wfClient.ArgoprojV1alpha1().WorkflowActions(wf.Namespace).Create(ctx, a, metav1.CreateOptions{})
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}
	callerCtx := ctx
	ctx, cancel := context.WithTimeout(ctx, workflowActionTimeout)
	defer cancel()
	w, err := wfClient.ArgoprojV1alpha1().WorkflowActions(wf.Namespace).Watch(ctx, metav1.ListOptions{
		FieldSelector:   "metadata.name=" + created.Name,
		ResourceVersion: created.ResourceVersion,
	})
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}
	defer w.Stop()
	// The controller may have recorded a terminal phase between the create and the watch
	// starting; check once so that case cannot wait out the timeout.
	if latest, getErr := wfClient.ArgoprojV1alpha1().WorkflowActions(wf.Namespace).Get(ctx, created.Name, metav1.GetOptions{}); getErr == nil && latest.Status.Fulfilled() {
		return s.actionOutcome(ctx, wfClient, wf, latest)
	}
	for {
		select {
		case <-ctx.Done():
			if callerCtx.Err() != nil {
				// the caller went away or hit its own deadline; do not report a controller timeout
				return nil, status.FromContextError(callerCtx.Err()).Err()
			}
			return nil, status.Errorf(codes.DeadlineExceeded,
				"timed out waiting for the workflow controller to perform %s; the request is recorded as WorkflowAction %q and may still be applied", spec.Action, created.Name)
		case ev, ok := <-w.ResultChan():
			if !ok {
				return nil, status.Error(codes.Internal, "watch on WorkflowAction closed unexpectedly")
			}
			switch ev.Type {
			case watch.Error:
				// e.g. 410 Gone: surface the API server's reason rather than a closed channel
				return nil, sutils.ToStatusError(apierr.FromObject(ev.Object), codes.Internal)
			case watch.Deleted:
				return nil, status.Errorf(codes.Aborted, "WorkflowAction %q was deleted before the workflow controller performed %s", created.Name, spec.Action)
			}
			got, ok := ev.Object.(*wfv1.WorkflowAction)
			if !ok || got.Name != created.Name || !got.Status.Fulfilled() {
				continue
			}
			return s.actionOutcome(ctx, wfClient, wf, got)
		}
	}
}

func (s *workflowServer) actionOutcome(ctx context.Context, wfClient versioned.Interface, wf *wfv1.Workflow, a *wfv1.WorkflowAction) (*wfv1.Workflow, error) {
	if a.Status.Phase == wfv1.WorkflowActionFailed {
		return nil, actionFailureError(a)
	}
	return s.getWorkflow(ctx, wfClient, wf.Namespace, wf.Name, "", metav1.GetOptions{})
}

// actionFailureError maps a Failed WorkflowAction's reason to a gRPC code: NotFound for a missing
// target, FailedPrecondition for a completed one, InvalidArgument for anything the controller
// rejected. (The direct-mutation implementation was inconsistent here, returning InvalidArgument
// or Internal for a completed workflow depending on the action.)
func actionFailureError(a *wfv1.WorkflowAction) error {
	msg := a.Status.Message
	if msg == "" {
		msg = a.Status.Reason
	}
	switch a.Status.Reason {
	case wfv1.WorkflowActionReasonWorkflowNotFound:
		return status.Error(codes.NotFound, msg)
	case wfv1.WorkflowActionReasonWorkflowCompleted:
		return status.Error(codes.FailedPrecondition, msg)
	default:
		return status.Error(codes.InvalidArgument, msg)
	}
}

func actionGenerateName(wfName string, action wfv1.WorkflowActionType) string {
	prefix := fmt.Sprintf("%s-%s-", wfName, strings.ToLower(string(action)))
	if len(prefix) > 240 {
		prefix = prefix[:240]
	}
	return prefix
}

// actionRef pins the action to the workflow the caller just looked at, by UID as well as name, so
// that a workflow recreated under the same name in the meantime is not acted on by mistake.
func actionRef(wf *wfv1.Workflow) wfv1.WorkflowActionRef {
	return wfv1.WorkflowActionRef{Name: wf.Name, UID: wf.UID}
}

// actionTarget fetches and validates the workflow an action endpoint was called for. Only live
// workflows are considered: unlike getWorkflow it does not fall back to the archive, since the
// controller can only act on a live workflow and would just fail the action as not found.
func (s *workflowServer) actionTarget(ctx context.Context, namespace, name string) (*wfv1.Workflow, error) {
	wfClient := auth.GetWfClient(ctx)
	var wf *wfv1.Workflow
	var err error
	if name == latestAlias {
		wf, err = getLatestWorkflow(ctx, wfClient, namespace)
	} else {
		wf, err = wfClient.ArgoprojV1alpha1().Workflows(namespace).Get(ctx, name, metav1.GetOptions{})
	}
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}
	if err := s.validateWorkflow(wf); err != nil {
		return nil, sutils.ToStatusError(err, codes.InvalidArgument)
	}
	return wf, nil
}

func (s *workflowServer) ResumeWorkflow(ctx context.Context, req *workflowpkg.WorkflowResumeRequest) (*wfv1.Workflow, error) {
	wf, err := s.actionTarget(ctx, req.Namespace, req.Name)
	if err != nil {
		return nil, err
	}
	spec := wfv1.WorkflowActionSpec{WorkflowRef: actionRef(wf), Action: wfv1.ActionTypeResume}
	if req.NodeFieldSelector != "" {
		spec.Resume = &wfv1.ResumeAction{NodeFieldSelector: req.NodeFieldSelector}
	}
	return s.performAction(ctx, wf, spec, creator.ActionResume)
}

func (s *workflowServer) SuspendWorkflow(ctx context.Context, req *workflowpkg.WorkflowSuspendRequest) (*wfv1.Workflow, error) {
	wf, err := s.actionTarget(ctx, req.Namespace, req.Name)
	if err != nil {
		return nil, err
	}
	return s.performAction(ctx, wf, wfv1.WorkflowActionSpec{WorkflowRef: actionRef(wf), Action: wfv1.ActionTypeSuspend}, creator.ActionSuspend)
}

func (s *workflowServer) TerminateWorkflow(ctx context.Context, req *workflowpkg.WorkflowTerminateRequest) (*wfv1.Workflow, error) {
	wf, err := s.actionTarget(ctx, req.Namespace, req.Name)
	if err != nil {
		return nil, err
	}
	return s.performAction(ctx, wf, wfv1.WorkflowActionSpec{WorkflowRef: actionRef(wf), Action: wfv1.ActionTypeTerminate}, creator.ActionTerminate)
}

func (s *workflowServer) StopWorkflow(ctx context.Context, req *workflowpkg.WorkflowStopRequest) (*wfv1.Workflow, error) {
	wf, err := s.actionTarget(ctx, req.Namespace, req.Name)
	if err != nil {
		return nil, err
	}
	spec := wfv1.WorkflowActionSpec{WorkflowRef: actionRef(wf), Action: wfv1.ActionTypeStop}
	if req.NodeFieldSelector != "" || req.Message != "" {
		spec.Stop = &wfv1.StopAction{Message: req.Message, NodeFieldSelector: req.NodeFieldSelector}
	}
	return s.performAction(ctx, wf, spec, creator.ActionStop)
}

func (s *workflowServer) SetWorkflow(ctx context.Context, req *workflowpkg.WorkflowSetRequest) (*wfv1.Workflow, error) {
	wfClient := auth.GetWfClient(ctx)
	wf, err := s.getWorkflow(ctx, wfClient, req.Namespace, req.Name, "", metav1.GetOptions{})
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}
	err = s.validateWorkflow(wf)
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.InvalidArgument)
	}

	phaseToSet := wfv1.NodePhase(req.Phase)
	switch phaseToSet {
	case wfv1.NodeSucceeded, wfv1.NodeFailed, wfv1.NodeError, "":
		// Do nothing, passes validation
	default:
		return nil, sutils.ToStatusError(fmt.Errorf("%s is an invalid phase to set to", req.Phase), codes.InvalidArgument)
	}

	outputParams := make(map[string]string)
	if req.OutputParameters != "" {
		err = json.Unmarshal([]byte(req.OutputParameters), &outputParams)
		if err != nil {
			return nil, sutils.ToStatusError(fmt.Errorf("unable to parse output parameter set request: %w", err), codes.InvalidArgument)
		}
	}

	operation := util.SetOperationValues{
		Phase:            phaseToSet,
		Message:          req.Message,
		OutputParameters: outputParams,
	}

	err = util.SetWorkflow(ctx, wfClient.ArgoprojV1alpha1().Workflows(req.Namespace), s.hydrator, wf.Name, req.NodeFieldSelector, operation)
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}

	wf, err = wfClient.ArgoprojV1alpha1().Workflows(req.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}
	return wf, nil
}

func (s *workflowServer) LintWorkflow(ctx context.Context, req *workflowpkg.WorkflowLintRequest) (*wfv1.Workflow, error) {
	if req.Workflow == nil {
		return nil, fmt.Errorf("unable to get a workflow")
	}
	wftmplGetter := s.wftmplStore.Getter(ctx, req.Workflow.Namespace)
	cwftmplGetter := s.cwftmplStore.Getter(ctx)
	s.instanceIDService.Label(req.Workflow)
	creator.LabelCreator(ctx, req.Workflow)

	// A lint request may carry the namespace on the request rather than in the workflow
	// body, as CreateWorkflow allows. Without this the lookup would run with an empty
	// namespace.
	namespace := req.Workflow.Namespace
	if namespace == "" {
		namespace = req.Namespace
	}
	wfDefaults, err := namespacedefaults.Resolve(ctx, s.wfDefaults, namespace)
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}

	err = validate.Workflow(ctx, wftmplGetter, cwftmplGetter, req.Workflow, wfDefaults, validate.Opts{Lint: true})
	if err != nil {
		return nil, err
	}

	return req.Workflow, nil
}

func (s *workflowServer) PodLogs(req *workflowpkg.WorkflowLogRequest, ws workflowpkg.WorkflowService_PodLogsServer) error {
	ctx := ws.Context()
	wfClient := auth.GetWfClient(ctx)
	kubeClient := auth.GetKubeClient(ctx)
	wf, err := s.getWorkflow(ctx, wfClient, req.Namespace, req.Name, "", metav1.GetOptions{})
	if err != nil {
		return sutils.ToStatusError(err, codes.Internal)
	}
	err = s.validateWorkflow(wf)
	if err != nil {
		return sutils.ToStatusError(err, codes.InvalidArgument)
	}
	req.Name = wf.Name

	err = ws.SendHeader(metadata.MD{})
	if err != nil {
		return sutils.ToStatusError(err, codes.Internal)
	}

	err = logs.WorkflowLogs(ctx, wfClient, kubeClient, req, ws)
	return sutils.ToStatusError(err, codes.Internal)
}

func (s *workflowServer) WorkflowLogs(req *workflowpkg.WorkflowLogRequest, ws workflowpkg.WorkflowService_WorkflowLogsServer) error {
	return sutils.ToStatusError(s.PodLogs(req, ws), codes.Internal)
}

func (s *workflowServer) getWorkflow(ctx context.Context, wfClient versioned.Interface, namespace string, name string, uid string, options metav1.GetOptions) (*wfv1.Workflow, error) {
	logger := logging.RequireLoggerFromContext(ctx)
	if name == latestAlias {
		latest, err := getLatestWorkflow(ctx, wfClient, namespace)
		if err != nil {
			return nil, sutils.ToStatusError(err, codes.Internal)
		}
		logger.WithFields(logging.Fields{"alias": latestAlias, "workflow": latest.Name}).Debug(ctx, "Resolved alias to workflow")
		return latest, nil
	}

	wf, origErr := wfClient.ArgoprojV1alpha1().Workflows(namespace).Get(ctx, name, options)
	// fallback to retrieve from archived workflows
	if wf == nil || origErr != nil || (uid != "" && string(wf.UID) != uid) {
		allowed, err := auth.CanI(ctx, "get", workflow.WorkflowPlural, namespace, name)
		if err != nil {
			return nil, getWorkflowOrigErr(ctx, origErr, err)
		}
		if !allowed {
			err = status.Error(codes.PermissionDenied, "permission denied")
			return nil, getWorkflowOrigErr(ctx, origErr, err)
		}

		wf, err = s.wfArchive.GetWorkflow(ctx, uid, namespace, name)
		if wf == nil || err != nil {
			return nil, getWorkflowOrigErr(ctx, origErr, err)
		}
	}
	return wf, nil
}

// getWorkflowOrigErr only returns the original error to preserve the original status code
// it logs out the new error
func getWorkflowOrigErr(ctx context.Context, origErr error, err error) error {
	logger := logging.RequireLoggerFromContext(ctx)
	logger.WithFields(logging.Fields{"liveError": origErr, "archivedError": err}).Error(ctx, "failed to get live workflow and failed to get archived workflow")
	return sutils.ToStatusError(origErr, codes.Internal)
}

func (s *workflowServer) validateWorkflow(wf *wfv1.Workflow) error {
	return sutils.ToStatusError(s.instanceIDService.Validate(wf), codes.InvalidArgument)
}

func getLatestWorkflow(ctx context.Context, wfClient versioned.Interface, namespace string) (*wfv1.Workflow, error) {
	wfList, err := wfClient.ArgoprojV1alpha1().Workflows(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}
	if len(wfList.Items) < 1 {
		return nil, sutils.ToStatusError(fmt.Errorf("no workflows found"), codes.NotFound)
	}
	latest := wfList.Items[0]
	for _, wf := range wfList.Items {
		if latest.CreationTimestamp.Before(&wf.CreationTimestamp) {
			latest = wf
		}
	}
	return &latest, nil
}

func (s *workflowServer) SubmitWorkflow(ctx context.Context, req *workflowpkg.WorkflowSubmitRequest) (*wfv1.Workflow, error) {
	wfClient := auth.GetWfClient(ctx)
	var wf *wfv1.Workflow
	switch req.ResourceKind {
	case workflow.CronWorkflowKind, workflow.CronWorkflowSingular, workflow.CronWorkflowPlural, workflow.CronWorkflowShortName:
		cronWf, err := wfClient.ArgoprojV1alpha1().CronWorkflows(req.Namespace).Get(ctx, req.ResourceName, metav1.GetOptions{})
		if err != nil {
			return nil, sutils.ToStatusError(err, codes.Internal)
		}
		wf = common.ConvertCronWorkflowToWorkflow(cronWf)
	case workflow.WorkflowTemplateKind, workflow.WorkflowTemplateSingular, workflow.WorkflowTemplatePlural, workflow.WorkflowTemplateShortName:
		wf = common.NewWorkflowFromWorkflowTemplate(req.ResourceName, false)
	case workflow.ClusterWorkflowTemplateKind, workflow.ClusterWorkflowTemplateSingular, workflow.ClusterWorkflowTemplatePlural, workflow.ClusterWorkflowTemplateShortName:
		wf = common.NewWorkflowFromWorkflowTemplate(req.ResourceName, true)
	default:
		err := errors.Errorf(errors.CodeBadRequest, "Resource kind '%s' is not supported for submitting", req.ResourceKind)
		err = sutils.ToStatusError(err, codes.InvalidArgument)
		return nil, err
	}

	s.instanceIDService.Label(wf)
	creator.LabelCreator(ctx, wf)

	logger := logging.RequireLoggerFromContext(ctx)

	// Validate SubmitOpts.Artifacts syntax up front so a malformed entry surfaces as
	// InvalidArgument regardless of whether ApplySubmitOpts (non-templateRef path) or
	// the templateRef branch below is the one that would consume it.
	if req.SubmitOptions != nil && len(req.SubmitOptions.Artifacts) > 0 {
		if _, parseErr := util.ParseArtifactOverrides(req.SubmitOptions.Artifacts); parseErr != nil {
			return nil, sutils.ToStatusError(parseErr, codes.InvalidArgument)
		}
	}

	err := util.ApplySubmitOpts(wf, req.SubmitOptions)
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}

	// Handle artifact overrides for workflowTemplateRef workflows
	// When using workflowTemplateRef, wf.Spec.Arguments.Artifacts is empty,
	// so we need to copy artifacts from the template and override the keys
	if req.SubmitOptions != nil && len(req.SubmitOptions.Artifacts) > 0 && wf.Spec.WorkflowTemplateRef != nil {
		logger.WithFields(logging.Fields{
			"artifacts":           req.SubmitOptions.Artifacts,
			"workflowTemplateRef": wf.Spec.WorkflowTemplateRef.Name,
		}).Debug(ctx, "Processing artifact overrides for workflowTemplateRef")
		var tmplArtifacts []wfv1.Artifact
		var artifactRepositoryRef *wfv1.ArtifactRepositoryRef
		if wf.Spec.WorkflowTemplateRef.ClusterScope {
			cwftmpl, getErr := wfClient.ArgoprojV1alpha1().ClusterWorkflowTemplates().Get(ctx, wf.Spec.WorkflowTemplateRef.Name, metav1.GetOptions{})
			if getErr != nil {
				return nil, sutils.ToStatusError(fmt.Errorf("failed to get ClusterWorkflowTemplate for artifact override: %w", getErr), codes.Internal)
			}
			// This Get bypasses the instance-ID-filtered template store, so enforce the
			// instance-ID boundary here to avoid copying artifact config from a template
			// managed by a different Argo Server instance.
			if validateErr := s.instanceIDService.Validate(cwftmpl); validateErr != nil {
				return nil, sutils.ToStatusError(fmt.Errorf("ClusterWorkflowTemplate %q not found", wf.Spec.WorkflowTemplateRef.Name), codes.NotFound)
			}
			tmplArtifacts = cwftmpl.Spec.Arguments.Artifacts
			artifactRepositoryRef = cwftmpl.Spec.ArtifactRepositoryRef
		} else {
			wftmpl, getErr := wfClient.ArgoprojV1alpha1().WorkflowTemplates(req.Namespace).Get(ctx, wf.Spec.WorkflowTemplateRef.Name, metav1.GetOptions{})
			if getErr != nil {
				return nil, sutils.ToStatusError(fmt.Errorf("failed to get WorkflowTemplate for artifact override: %w", getErr), codes.Internal)
			}
			if validateErr := s.instanceIDService.Validate(wftmpl); validateErr != nil {
				return nil, sutils.ToStatusError(fmt.Errorf("WorkflowTemplate %q not found", wf.Spec.WorkflowTemplateRef.Name), codes.NotFound)
			}
			tmplArtifacts = wftmpl.Spec.Arguments.Artifacts
			artifactRepositoryRef = wftmpl.Spec.ArtifactRepositoryRef
		}

		overrides, parseErr := util.ParseArtifactOverrides(req.SubmitOptions.Artifacts)
		if parseErr != nil {
			return nil, sutils.ToStatusError(parseErr, codes.InvalidArgument)
		}

		// Resolve the default artifact repository location for overridden artifacts that
		// don't already have one, before handing off to the pure ApplyOverridesToTemplateArtifacts.
		resolvedTmplArtifacts := make([]wfv1.Artifact, len(tmplArtifacts))
		copy(resolvedTmplArtifacts, tmplArtifacts)
		if s.artifactRepositories != nil {
			for i := range resolvedTmplArtifacts {
				if _, overridden := overrides[resolvedTmplArtifacts[i].Name]; !overridden || resolvedTmplArtifacts[i].HasLocation() {
					continue
				}
				archiveLocation, resolveErr := sutils.ResolveArtifactLocation(ctx, s.artifactRepositories, artifactRepositoryRef, req.Namespace)
				if resolveErr != nil {
					logger.WithError(resolveErr).Debug(ctx, "Failed to resolve artifact repository for artifact override")
					continue
				}
				if archiveLocation != nil && archiveLocation.HasLocation() {
					resolvedTmplArtifacts[i].ArtifactLocation = *archiveLocation.DeepCopy()
				}
			}
		}

		appliedArtifacts, applyErr := util.ApplyOverridesToTemplateArtifacts(resolvedTmplArtifacts, overrides)
		if applyErr != nil {
			// applyErr is driven by the client's override input (an override naming an unknown
			// artifact, or a key that fails SetKey), so it is InvalidArgument, not Internal.
			return nil, sutils.ToStatusError(applyErr, codes.InvalidArgument)
		}
		for _, art := range appliedArtifacts {
			key, _ := art.GetKey()
			if validateErr := sutils.ValidateUploadedArtifactKey(req.Namespace, key); validateErr != nil {
				return nil, sutils.ToStatusError(fmt.Errorf("invalid artifact key override for %s: %w", art.Name, validateErr), codes.InvalidArgument)
			}
			wf.Spec.Arguments.Artifacts = append(wf.Spec.Arguments.Artifacts, art)
		}

		logger.WithFields(logging.Fields{
			"totalArtifacts": len(wf.Spec.Arguments.Artifacts),
		}).Debug(ctx, "Completed artifact override processing")
	}

	wftmplGetter := s.wftmplStore.Getter(ctx, req.Namespace)
	cwftmplGetter := s.cwftmplStore.Getter(ctx)

	wfDefaults, err := namespacedefaults.Resolve(ctx, s.wfDefaults, req.Namespace)
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.Internal)
	}

	err = validate.Workflow(ctx, wftmplGetter, cwftmplGetter, wf, wfDefaults, validate.Opts{Submit: true})
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.InvalidArgument)
	}

	// if we are doing a normal dryRun, just return the workflow un-altered
	if req.SubmitOptions != nil && req.SubmitOptions.DryRun {
		return wf, nil
	}
	if req.SubmitOptions != nil && req.SubmitOptions.ServerDryRun {
		// For a server dry run we require a namespace
		if wf.Namespace == "" {
			wf.Namespace = req.Namespace
		}
		workflow, dryRunErr := util.CreateServerDryRun(ctx, wf, wfClient)
		if dryRunErr != nil {
			return nil, sutils.ToStatusError(dryRunErr, codes.InvalidArgument)
		}
		return workflow, nil
	}

	wf, err = wfClient.ArgoprojV1alpha1().Workflows(req.Namespace).Create(ctx, wf, metav1.CreateOptions{})
	if err != nil {
		return nil, sutils.ToStatusError(err, codes.InvalidArgument)
	}
	return wf, nil
}
