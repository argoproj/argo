package cron

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Knetic/govaluate"
	"github.com/robfig/cron/v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	argoerrs "github.com/argoproj/argo-workflows/v4/errors"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned"
	typed "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/typed/workflow/v1alpha1"
	wfextvv1alpha1 "github.com/argoproj/argo-workflows/v4/pkg/client/informers/externalversions/workflow/v1alpha1"
	errorsutil "github.com/argoproj/argo-workflows/v4/util/errors"
	"github.com/argoproj/argo-workflows/v4/util/expr/argoexpr"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/retry"
	"github.com/argoproj/argo-workflows/v4/util/template"
	varkeys "github.com/argoproj/argo-workflows/v4/util/variables/keys"
	waitutil "github.com/argoproj/argo-workflows/v4/util/wait"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/metrics"
	"github.com/argoproj/argo-workflows/v4/workflow/namespacedefaults"

	"github.com/argoproj/argo-workflows/v4/workflow/controller/informer"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
	"github.com/argoproj/argo-workflows/v4/workflow/validate"
)

const (
	variablePrefix string = `cronworkflow`
)

type cronWfOperationCtx struct {
	// CronWorkflow is the CronWorkflow to be run
	cronWf          *v1alpha1.CronWorkflow
	wfClientset     versioned.Interface
	wfClient        typed.WorkflowInterface
	wfDefaults      namespacedefaults.Func
	cronWfIf        typed.CronWorkflowInterface
	wftmplInformer  wfextvv1alpha1.WorkflowTemplateInformer
	cwftmplInformer wfextvv1alpha1.ClusterWorkflowTemplateInformer
	log             logging.Logger
	metrics         *metrics.Metrics
	// cronWfIndexer is the informer's index of live CronWorkflows. run
	// consults it before submitting so a job that fires after its
	// CronWorkflow was deleted - queued as a tombstone delete during a
	// watch gap, not yet processed (#17442) - does not submit an orphan
	// Workflow. A nil indexer disables the check.
	cronWfIndexer cache.Indexer
	// scheduledTimeFunc returns the last scheduled time when it is called
	scheduledTimeFunc ScheduledTimeFunc
	//nolint: containedctx
	ctx context.Context
}

func newCronWfOperationCtx(ctx context.Context, cronWorkflow *v1alpha1.CronWorkflow, wfClientset versioned.Interface,
	metrics *metrics.Metrics, wftmplInformer wfextvv1alpha1.WorkflowTemplateInformer,
	cwftmplInformer wfextvv1alpha1.ClusterWorkflowTemplateInformer, wfDefaults namespacedefaults.Func,
	cronWfIndexer cache.Indexer,
) *cronWfOperationCtx {
	log := logging.RequireLoggerFromContext(ctx)
	return &cronWfOperationCtx{
		cronWf:          cronWorkflow,
		wfClientset:     wfClientset,
		wfClient:        wfClientset.ArgoprojV1alpha1().Workflows(cronWorkflow.Namespace),
		wfDefaults:      wfDefaults,
		cronWfIf:        wfClientset.ArgoprojV1alpha1().CronWorkflows(cronWorkflow.Namespace),
		wftmplInformer:  wftmplInformer,
		cwftmplInformer: cwftmplInformer,
		log: log.WithFields(logging.Fields{
			"workflow":  cronWorkflow.Name,
			"namespace": cronWorkflow.Namespace,
		}),
		metrics:       metrics,
		cronWfIndexer: cronWfIndexer,
		// inferScheduledTime returns an inferred scheduled time based on the current time and only works if it is called
		// within 59 seconds of the scheduled time. Here it acts as a placeholder until it is replaced by a similar
		// function that returns the last scheduled time deterministically from the cron engine. Since we are only able
		// to generate the latter function after the job is scheduled, there is a tiny chance that the job is run before
		// the deterministic function is supplanted. If that happens, we use the infer function as the next-best thing
		scheduledTimeFunc: inferScheduledTime,
		ctx:               ctx,
	}
}

// Run handles the running of a cron workflow
// It fits the github.com/robfig/cron.Job interface
func (woc *cronWfOperationCtx) Run() {
	woc.run(woc.ctx, woc.scheduledTimeFunc(woc.ctx))
}

func (woc *cronWfOperationCtx) run(ctx context.Context, scheduledRuntime time.Time) {
	// Backstop for deletes that arrive as tombstones during a watch gap
	// (#17442): the scheduled job is only removed once the queued delete key
	// is processed, so a job firing in that window would otherwise submit a
	// Workflow owned by a CronWorkflow that no longer exists - Kubernetes
	// garbage-collects it, but not before the workflow controller may have
	// started its pods. The informer drops an object only once it is really
	// gone, so if it is not in the index, do not submit. An indexer error
	// keeps the old behaviour: submit rather than skip on a failure that
	// cannot be interpreted. This runs before persistUpdate so a skipped run
	// does not patch a CronWorkflow that has been deleted.
	if woc.cronWfIndexer != nil {
		key := woc.cronWf.Namespace + "/" + woc.cronWf.Name
		if _, exists, err := woc.cronWfIndexer.GetByKey(key); err != nil {
			woc.log.WithError(err).Warn(ctx, "Failed to look up CronWorkflow in the informer, running anyway")
		} else if !exists {
			woc.log.Info(ctx, "CronWorkflow is no longer in the informer, skipping run")
			return
		}
	}

	defer woc.persistUpdate(ctx)

	woc.log.Info(ctx, "Running")

	// If the cron workflow has a schedule that was just updated, update its annotation
	if woc.cronWf.IsUsingNewSchedule() {
		woc.cronWf.SetSchedule(woc.cronWf.Spec.GetScheduleWithTimezoneString())
	}

	err := woc.validateCronWorkflow(ctx)
	if err != nil {
		return
	}

	completed, err := woc.checkStopingCondition()
	if err != nil {
		woc.reportCronWorkflowError(ctx, v1alpha1.ConditionTypeSpecError, fmt.Sprintf("failed to check CronWorkflow '%s' stopping condition: %s", woc.cronWf.Name, err))
		return
	} else if completed {
		woc.setAsCompleted()
	}

	proceed, err := woc.enforceRuntimePolicy(ctx)
	if err != nil {
		woc.reportCronWorkflowError(ctx, v1alpha1.ConditionTypeSubmissionError, fmt.Sprintf("run policy error: %s", err))
		return
	} else if !proceed {
		return
	}

	woc.metrics.CronWfTrigger(ctx, woc.cronWf.Name, woc.cronWf.Namespace)

	wf := common.ConvertCronWorkflowToWorkflowWithProperties(ctx, woc.cronWf, getChildWorkflowName(woc.cronWf.Name, scheduledRuntime), scheduledRuntime)

	wfDefaults, err := woc.workflowDefaults(ctx)
	if err != nil {
		woc.reportCronWorkflowError(ctx, v1alpha1.ConditionTypeSubmissionError, fmt.Sprintf("Failed to resolve workflow defaults: %s", err))
		return
	}

	runWf, err := util.SubmitWorkflow(ctx, woc.wfClient, woc.wfClientset, woc.cronWf.Namespace, wf, wfDefaults, &v1alpha1.SubmitOpts{})
	if err != nil {
		// If the workflow already exists (i.e. this is a duplicate submission), do not report an error.
		// The name is derived from the scheduled time, so the run happened and only the status update
		// was lost. Record it, or this run is seen as missed again and resubmitted once the workflow is gone.
		if apierrors.IsAlreadyExists(err) {
			last := woc.cronWf.Status.LastScheduledTime
			if last == nil || last.Before(&v1.Time{Time: scheduledRuntime}) {
				woc.cronWf.Status.LastScheduledTime = &v1.Time{Time: scheduledRuntime}
			}
			return
		}
		woc.reportCronWorkflowError(ctx, v1alpha1.ConditionTypeSubmissionError, fmt.Sprintf("Failed to submit Workflow: %s", err))
		return
	}

	woc.cronWf.Status.Active = append(woc.cronWf.Status.Active, getWorkflowObjectReference(wf, runWf))
	woc.cronWf.Status.Phase = v1alpha1.ActivePhase
	woc.cronWf.Status.LastScheduledTime = &v1.Time{Time: scheduledRuntime}
	woc.cronWf.Status.Conditions.RemoveCondition(v1alpha1.ConditionTypeSubmissionError)
}

// workflowDefaults resolves the defaults for this CronWorkflow's namespace. It tolerates a
// nil resolver so a cronWfOperationCtx built without one still works.
func (woc *cronWfOperationCtx) workflowDefaults(ctx context.Context) (*v1alpha1.Workflow, error) {
	return namespacedefaults.Resolve(ctx, woc.wfDefaults, woc.cronWf.Namespace)
}

func (woc *cronWfOperationCtx) validateCronWorkflow(ctx context.Context) error {
	wfDefaults, err := woc.workflowDefaults(ctx)
	if err != nil {
		woc.reportCronWorkflowError(ctx, v1alpha1.ConditionTypeSpecError, fmt.Sprint(err))
		return err
	}
	wftmplGetter := informer.NewWorkflowTemplateFromInformerGetter(woc.wftmplInformer, woc.cronWf.Namespace)
	cwftmplGetter := informer.NewClusterWorkflowTemplateFromInformerGetter(woc.cwftmplInformer)
	err = validate.CronWorkflow(ctx, wftmplGetter, cwftmplGetter, woc.cronWf, wfDefaults)
	if err != nil {
		woc.reportCronWorkflowError(ctx, v1alpha1.ConditionTypeSpecError, fmt.Sprint(err))
	} else {
		woc.cronWf.Status.Conditions.RemoveCondition(v1alpha1.ConditionTypeSpecError)
	}
	return err
}

func getWorkflowObjectReference(wf *v1alpha1.Workflow, runWf *v1alpha1.Workflow) corev1.ObjectReference {
	// This is a bit of a hack. Ideally we'd use ref.GetReference, but for some reason the `runWf` object is coming back
	// without `Kind` and `APIVersion` set (even though it it set on `wf`). To fix this, we hard code those values.
	return corev1.ObjectReference{
		Kind:            wf.Kind,
		APIVersion:      wf.APIVersion,
		Name:            runWf.GetName(),
		Namespace:       runWf.GetNamespace(),
		UID:             runWf.GetUID(),
		ResourceVersion: runWf.GetResourceVersion(),
	}
}

func (woc *cronWfOperationCtx) persistUpdate(ctx context.Context) {
	woc.patch(ctx, map[string]any{"status": woc.cronWf.Status, "metadata": map[string]any{"annotations": woc.cronWf.Annotations, "labels": woc.cronWf.Labels}})
}

func (woc *cronWfOperationCtx) persistCurrentWorkflowStatus(ctx context.Context) {
	woc.patch(ctx, map[string]any{"status": map[string]any{"active": woc.cronWf.Status.Active, "succeeded": woc.cronWf.Status.Succeeded, "failed": woc.cronWf.Status.Failed, "phase": woc.cronWf.Status.Phase}})
}

func (woc *cronWfOperationCtx) patch(ctx context.Context, patch map[string]any) {
	data, err := json.Marshal(patch)
	if err != nil {
		woc.log.WithError(err).Error(ctx, "failed to marshall cron workflow status.active data")
		return
	}
	err = waitutil.Backoff(retry.DefaultRetry(ctx), func() (bool, error) {
		cronWf, patchErr := woc.cronWfIf.Patch(ctx, woc.cronWf.Name, types.MergePatchType, data, v1.PatchOptions{})
		if patchErr != nil {
			return !errorsutil.IsTransientErr(ctx, patchErr), patchErr
		}
		woc.cronWf = cronWf
		return true, nil
	})
	if err != nil {
		woc.log.WithError(err).Error(ctx, "failed to update cron workflow")
		return
	}
}

// TODO: refactor shouldExecute in steps.go
func shouldExecute(when string) (bool, error) {
	if when == "" {
		return true, nil
	}
	expression, err := govaluate.NewEvaluableExpression(when)
	if err != nil {
		return false, err
	}

	result, err := expression.Evaluate(nil)
	if err != nil {
		return false, err
	}

	boolRes, ok := result.(bool)
	if !ok {
		return false, argoerrs.Errorf(argoerrs.CodeBadRequest, "Expected boolean evaluation for '%s'. Got %v", when, result)
	}
	return boolRes, nil
}

func evalWhen(ctx context.Context, cron *v1alpha1.CronWorkflow) (bool, error) {
	if cron.Spec.When == "" {
		return true, nil
	}

	t, err := template.NewTemplate(cron.Spec.When)
	if err != nil {
		return false, err
	}
	env := make(map[string]any)
	setField := func(name string, value any) {
		// `name` is the full canonical "cronworkflow.X" — store flat for
		// template substitution against {{cronworkflow.X}}.
		env[name] = value
	}
	err = expressionEnv(cron, setField)
	if err != nil {
		return false, err
	}
	newWhenStr, err := t.Replace(ctx, env, false)
	if err != nil {
		return false, err
	}
	newCron := cron.DeepCopy()
	newCron.Spec.When = newWhenStr

	return shouldExecute(newCron.Spec.When)
}

func (woc *cronWfOperationCtx) enforceRuntimePolicy(ctx context.Context) (bool, error) {
	if woc.cronWf.Spec.Suspend {
		woc.log.Info(ctx, "CronWorkflow suspended, skipping execution")
		return false, nil
	}

	if woc.cronWf.Status.Phase == v1alpha1.StoppedPhase {
		woc.log.Info(ctx, "CronWorkflow is marked as stopped since it achieved the stopping condition")
		return false, nil
	}

	canProceed, err := evalWhen(ctx, woc.cronWf)
	if err != nil || !canProceed {
		return canProceed, err
	}

	if woc.cronWf.Spec.ConcurrencyPolicy != "" {
		switch woc.cronWf.Spec.ConcurrencyPolicy {
		case v1alpha1.AllowConcurrent, "":
			// Do nothing
		case v1alpha1.ForbidConcurrent:
			if len(woc.cronWf.Status.Active) > 0 {
				woc.metrics.CronWfPolicy(ctx, woc.cronWf.Name, woc.cronWf.Namespace, v1alpha1.ForbidConcurrent)
				woc.log.Info(ctx, "'ConcurrencyPolicy: Forbid' and has an active Workflow so it was not run")
				return false, nil
			}
		case v1alpha1.ReplaceConcurrent:
			if len(woc.cronWf.Status.Active) > 0 {
				woc.metrics.CronWfPolicy(ctx, woc.cronWf.Name, woc.cronWf.Namespace, v1alpha1.ReplaceConcurrent)
				woc.log.Info(ctx, "'ConcurrencyPolicy: Replace' and has active Workflows")
				err := woc.terminateOutstandingWorkflows(ctx)
				if err != nil {
					return false, err
				}
			}
		default:
			return false, fmt.Errorf("invalid ConcurrencyPolicy: %s", woc.cronWf.Spec.ConcurrencyPolicy)
		}
	}
	return true, nil
}

func (woc *cronWfOperationCtx) terminateOutstandingWorkflows(ctx context.Context) error {
	for _, wfObjectRef := range woc.cronWf.Status.Active {
		woc.log.WithField("name", wfObjectRef.Name).Info(ctx, "stopping")
		err := util.TerminateWorkflow(ctx, woc.wfClient, wfObjectRef.Name)
		if err != nil {
			if apierrors.IsNotFound(err) {
				woc.log.WithField("name", wfObjectRef.Name).Warn(ctx, "workflow not found when trying to terminate outstanding workflows")
				continue
			}
			if alreadyShutdownErr, ok := errors.AsType[util.AlreadyShutdownError](err); ok {
				woc.log.Warn(ctx, alreadyShutdownErr.Error())
				continue
			}
			return fmt.Errorf("error stopping workflow %s: %w", wfObjectRef.Name, err)
		}
	}
	return nil
}

func (woc *cronWfOperationCtx) runOutstandingWorkflows(ctx context.Context) (bool, error) {
	missedExecutionTime, err := woc.shouldOutstandingWorkflowsBeRun(ctx)
	if err != nil {
		return false, err
	}
	if !missedExecutionTime.IsZero() {
		woc.run(ctx, missedExecutionTime)
		return true, nil
	}
	return false, nil
}

func (woc *cronWfOperationCtx) shouldOutstandingWorkflowsBeRun(ctx context.Context) (time.Time, error) {
	// If the CronWorkflow schedule was just updated, then do not run any outstanding workflows.
	if woc.cronWf.IsUsingNewSchedule() {
		return time.Time{}, nil
	}
	// If this CronWorkflow has been run before, check if we have missed any scheduled executions
	if woc.cronWf.Status.LastScheduledTime != nil {
		for _, schedule := range woc.cronWf.Spec.GetSchedulesWithTimezone() {
			var now time.Time
			var cronSchedule cron.Schedule
			now = time.Now()
			cronSchedule, err := cron.ParseStandard(schedule)
			if err != nil {
				return time.Time{}, err
			}

			var missedExecutionTime time.Time
			nextScheduledRunTime := cronSchedule.Next(woc.cronWf.Status.LastScheduledTime.Time)
			// Workflow should have ran
			for nextScheduledRunTime.Before(now) {
				missedExecutionTime = nextScheduledRunTime
				nextScheduledRunTime = cronSchedule.Next(missedExecutionTime)
			}

			// We missed the latest execution time
			if !missedExecutionTime.IsZero() {
				// if missedExecutionTime is within StartDeadlineSeconds, We are still within the deadline window, run the Workflow
				if woc.cronWf.Spec.StartingDeadlineSeconds != nil && now.Before(missedExecutionTime.Add(time.Duration(*woc.cronWf.Spec.StartingDeadlineSeconds)*time.Second)) {
					woc.log.WithFields(logging.Fields{"name": woc.cronWf.Name, "missedExecutionTime": missedExecutionTime.Format("Mon Jan _2 15:04:05 2006")}).Info(ctx, "missed an execution and is within StartingDeadline")
					return missedExecutionTime, nil
				}
			}
		}
	}
	return time.Time{}, nil
}

type fulfilledWfsPhase struct {
	fulfilled bool
	phase     v1alpha1.WorkflowPhase
}

func (woc *cronWfOperationCtx) reconcileActiveWfs(ctx context.Context, workflows []v1alpha1.Workflow) error {
	updated := false
	currentWfsFulfilled := make(map[types.UID]fulfilledWfsPhase, len(workflows))
	for _, wf := range workflows {
		currentWfsFulfilled[wf.UID] = fulfilledWfsPhase{
			fulfilled: wf.Status.Fulfilled(),
			phase:     wf.Status.Phase,
		}
		if !woc.cronWf.Status.HasActiveUID(wf.UID) && !wf.Status.Fulfilled() {
			updated = true
			woc.cronWf.Status.Active = append(woc.cronWf.Status.Active, getWorkflowObjectReference(&wf, &wf))
		}
	}

	for _, objectRef := range woc.cronWf.Status.Active {
		if fulfilled, found := currentWfsFulfilled[objectRef.UID]; !found || fulfilled.fulfilled {
			updated = true
			woc.removeFromActiveList(objectRef.UID)
			if found && fulfilled.fulfilled {
				woc.updateWfPhaseCounter(fulfilled.phase)
				completed, err := woc.checkStopingCondition()
				if err != nil {
					return fmt.Errorf("failed to check CronWorkflow '%s' stopping condition: %w", woc.cronWf.Name, err)
				} else if completed {
					woc.setAsCompleted()
				}
			}
		}
	}

	if updated {
		woc.persistCurrentWorkflowStatus(ctx)
	}

	return nil
}

func (woc *cronWfOperationCtx) removeFromActiveList(uid types.UID) {
	var newActive []corev1.ObjectReference
	for _, ref := range woc.cronWf.Status.Active {
		if ref.UID != uid {
			newActive = append(newActive, ref)
		}
	}
	woc.cronWf.Status.Active = newActive
}

func (woc *cronWfOperationCtx) enforceHistoryLimit(ctx context.Context, workflows []v1alpha1.Workflow) error {
	woc.log.WithField("name", woc.cronWf.Name).Debug(ctx, "Enforcing history limit")

	var successfulWorkflows []v1alpha1.Workflow
	var failedWorkflows []v1alpha1.Workflow
	for _, wf := range workflows {
		if wf.Labels[common.LabelKeyCronWorkflow] != woc.cronWf.Name {
			continue
		}
		if wf.Status.Fulfilled() {
			if wf.Status.Successful() {
				successfulWorkflows = append(successfulWorkflows, wf)
			} else {
				failedWorkflows = append(failedWorkflows, wf)
			}
		}
	}

	workflowsToKeep := int32(3)
	if woc.cronWf.Spec.SuccessfulJobsHistoryLimit != nil && *woc.cronWf.Spec.SuccessfulJobsHistoryLimit >= 0 {
		workflowsToKeep = *woc.cronWf.Spec.SuccessfulJobsHistoryLimit
	}
	err := woc.deleteOldestWorkflows(ctx, successfulWorkflows, int(workflowsToKeep))
	if err != nil {
		return fmt.Errorf("unable to delete Successful Workflows of CronWorkflow '%s': %w", woc.cronWf.Name, err)
	}

	workflowsToKeep = int32(1)
	if woc.cronWf.Spec.FailedJobsHistoryLimit != nil && *woc.cronWf.Spec.FailedJobsHistoryLimit >= 0 {
		workflowsToKeep = *woc.cronWf.Spec.FailedJobsHistoryLimit
	}
	err = woc.deleteOldestWorkflows(ctx, failedWorkflows, int(workflowsToKeep))
	if err != nil {
		return fmt.Errorf("unable to delete Failed Workflows of CronWorkflow '%s': %w", woc.cronWf.Name, err)
	}
	return nil
}

func (woc *cronWfOperationCtx) deleteOldestWorkflows(ctx context.Context, jobList []v1alpha1.Workflow, workflowsToKeep int) error {
	if workflowsToKeep >= len(jobList) {
		return nil
	}

	sort.SliceStable(jobList, func(i, j int) bool {
		return jobList[i].Status.FinishedAt.After(jobList[j].Status.FinishedAt.Time)
	})

	for _, wf := range jobList[workflowsToKeep:] {
		err := woc.wfClient.Delete(ctx, wf.Name, v1.DeleteOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				woc.log.WithField("workflow", wf.Name).Info(ctx, "Workflow was already deleted")
				continue
			}
			return fmt.Errorf("error deleting workflow '%s': %w", wf.Name, err)
		}
		woc.log.WithField("workflow", wf.Name).Info(ctx, "Deleted Workflow due to CronWorkflow history limit")
	}
	return nil
}

func (woc *cronWfOperationCtx) reportCronWorkflowError(ctx context.Context, conditionType v1alpha1.ConditionType, errString string) {
	woc.log.WithField("conditionType", conditionType).Error(ctx, errString)
	woc.cronWf.Status.Conditions.UpsertCondition(v1alpha1.Condition{
		Type:    conditionType,
		Message: errString,
		Status:  v1.ConditionTrue,
	})
	if conditionType == v1alpha1.ConditionTypeSpecError {
		woc.metrics.CronWorkflowSpecError(ctx)
	} else {
		if conditionType == v1alpha1.ConditionTypeSubmissionError {
			woc.cronWf.Status.Failed++
		}
		woc.metrics.CronWorkflowSubmissionError(ctx)
	}
}

func (woc *cronWfOperationCtx) updateWfPhaseCounter(phase v1alpha1.WorkflowPhase) {
	switch phase {
	case v1alpha1.WorkflowError, v1alpha1.WorkflowFailed:
		woc.cronWf.Status.Failed++
	case v1alpha1.WorkflowSucceeded:
		woc.cronWf.Status.Succeeded++
	}
}

// expressionEnv populates a CronWorkflow expression scope. The setField
// callback receives the full canonical name (e.g. "cronworkflow.failed")
// drawn from util/variables/keys; how it stores the entry — flat for
// template substitution, or nested under "cronworkflow" for expr-lang
// member-access — is the caller's choice.
func expressionEnv(cron *v1alpha1.CronWorkflow, setField func(name string, value any)) error {
	setField(varkeys.CronWorkflowName.Template(), cron.Name)
	setField(varkeys.CronWorkflowNamespace.Template(), cron.Namespace)
	setField(varkeys.CronWorkflowLabels.Template(), cron.Labels)
	setField(varkeys.CronWorkflowAnnotations.Template(), cron.Labels)
	setField(varkeys.CronWorkflowFailed.Template(), cron.Status.Failed)
	setField(varkeys.CronWorkflowSucceeded.Template(), cron.Status.Succeeded)

	labelsStr, err := json.Marshal(&cron.Labels)
	if err != nil {
		return err
	}

	annotationsStr, err := json.Marshal(&cron.Annotations)
	if err != nil {
		return err
	}

	setField(varkeys.CronWorkflowAnnotationsJSON.Template(), annotationsStr)
	setField(varkeys.CronWorkflowLabelsJSON.Template(), labelsStr)

	var tm *time.Time
	tm = nil

	if cron.Status.LastScheduledTime != nil {
		tm = &cron.Status.LastScheduledTime.Time
	}

	setField(varkeys.CronWorkflowLastScheduledTime.Template(), tm)

	return nil
}

func (woc *cronWfOperationCtx) checkStopingCondition() (bool, error) {
	if woc.cronWf.Spec.StopStrategy == nil {
		return false, nil
	}
	prefixedEnv := make(map[string]any)
	prefix := variablePrefix + "."
	setField := func(name string, value any) {
		// `name` is the canonical "cronworkflow.X". Strip the
		// "cronworkflow." prefix because we expose the inner map under the
		// "cronworkflow" key for expr-lang member access.
		prefixedEnv[strings.TrimPrefix(name, prefix)] = value
	}
	env := make(map[string]any)
	env[variablePrefix] = prefixedEnv
	err := expressionEnv(woc.cronWf, setField)
	if err != nil {
		return false, err
	}

	suspend, err := argoexpr.EvalBool(woc.cronWf.Spec.StopStrategy.Expression, env)
	if err != nil {
		return false, fmt.Errorf("failed to evaluate stop expression: %w", err)
	}
	return suspend, nil
}

func (woc *cronWfOperationCtx) setAsCompleted() {
	woc.cronWf.Status.Phase = v1alpha1.StoppedPhase
	if woc.cronWf.Labels == nil {
		woc.cronWf.Labels = map[string]string{}
	}
	woc.cronWf.Labels[common.LabelKeyCronWorkflowCompleted] = "true"
}

func inferScheduledTime(ctx context.Context) time.Time {
	// Infer scheduled runtime by getting current time and zeroing out current seconds and nanoseconds
	// This works because the finest possible scheduled runtime is a minute. It is unlikely to ever be used, since this
	// function is quickly supplanted by a deterministic function from the cron engine.
	now := time.Now().UTC()
	scheduledTime := time.Date(now.Year(), now.Month(), now.Day(), now.Hour(), now.Minute(), 0, 0, now.Location())

	log := logging.RequireLoggerFromContext(ctx)
	log.WithField("scheduledTime", scheduledTime).Info(ctx, "inferred scheduled time")
	return scheduledTime
}

func getChildWorkflowName(cronWorkflowName string, scheduledRuntime time.Time) string {
	return fmt.Sprintf("%s-%d", cronWorkflowName, scheduledRuntime.Unix())
}
