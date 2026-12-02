package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	errorsutil "github.com/argoproj/argo-workflows/v4/util/errors"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	varkeys "github.com/argoproj/argo-workflows/v4/util/variables/keys"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	controllercache "github.com/argoproj/argo-workflows/v4/workflow/controller/cache"
	wfsync "github.com/argoproj/argo-workflows/v4/workflow/sync"
	"github.com/argoproj/argo-workflows/v4/workflow/templateresolution"
	wfutil "github.com/argoproj/argo-workflows/v4/workflow/util"
)

// prepareNode returns the node named nodeName, if it exists, with the
// display name of processedTmpl's workflows.argoproj.io/display-name
// annotation applied (or marked Error if that name is invalid).
func (woc *wfOperationCtx) prepareNode(ctx context.Context, nodeName string, tmplCtx *templateresolution.TemplateContext, processedTmpl *wfv1.Template, orgTmpl wfv1.TemplateReferenceHolder, boundaryID string, nodeFlag *wfv1.NodeFlag) (*wfv1.NodeStatus, error) {
	// A missing node will be initialized via woc.initializeNodeOrMarkError
	node, _ := woc.wf.GetNodeByName(nodeName)

	if displayName := processedTmpl.GetDisplayName(); node != nil && displayName != "" {
		if !displayNameRegex.MatchString(displayName) {
			return woc.initializeNodeOrMarkError(ctx, node, nodeName, tmplCtx.GetTemplateScope(), orgTmpl, boundaryID, nodeFlag, fmt.Errorf("displayName must match the regex %s", displayNameRegex.String())), fmt.Errorf("displayName must match the regex %s", displayNameRegex.String())
		}

		woc.log.WithFields(logging.Fields{"nodeName": nodeName, "displayName": displayName}).Debug(ctx, "Updating node display name")
		woc.setNodeDisplayName(ctx, node, displayName)
	}
	return node, nil
}

// checkDeadline returns ErrDeadlineExceeded, and requeues the workflow, once
// this operation has run past its deadline, so the operation yields before
// starting more work.
func (woc *wfOperationCtx) checkDeadline(ctx context.Context) error {
	if !woc.deadlineExceeded() {
		return nil
	}
	woc.log.Warn(ctx, "Deadline exceeded")
	woc.requeue()
	return ErrDeadlineExceeded
}

// checkConstraints checks deadline and parallelism.
func (woc *wfOperationCtx) checkConstraints(ctx context.Context, nodeName string, node *wfv1.NodeStatus, processedTmpl *wfv1.Template, boundaryID string) error {
	if err := woc.checkDeadline(ctx); err != nil {
		return err
	}

	// Check the timeout and pendingTimeout deadlines for Pending nodes.
	tmplToCheck := processedTmpl
	if woc.retryStrategy(processedTmpl) != nil {
		// retry variables are bound per attempt in handleRetries; check
		// against the first attempt's values
		var err error
		if tmplToCheck, err = woc.resolveTimeoutWithRetries(ctx, processedTmpl, "0"); err != nil {
			return err
		}
	}
	if err := woc.enforceTemplateTimeouts(ctx, nodeName, node, tmplToCheck); err != nil {
		return err
	}

	if err := woc.checkParallelism(ctx, processedTmpl, node, boundaryID); err != nil {
		return err
	}
	return nil
}

// enforceTemplateTimeouts fails node if the template's timeout or
// pendingTimeout has passed, and otherwise requeues for the earlier of the two
// so the check runs again on time.
//
// It covers the resource-forbidden and synchronization scenarios as well, where
// only the node exists, in a pending state, with no pod created.
//
// This is called from two places because a retried template is reached twice.
// checkConstraints only ever sees a retried template's Retry node, which is
// always Running, while both timeout checks act on a Pending node; the attempt
// node that is actually Pending is chosen later, in handleRetries. Calling it
// there too is what makes timeout and pendingTimeout behave the same with a
// retryStrategy as without one (#17258).
//
// processedTmpl must already have its retry variables bound. checkConstraints
// resolves them against attempt 0 (#17356), because the Retry node it sees has
// no attempt of its own; handleRetries calls SubstituteParams for the real
// attempt before reaching here.
func (woc *wfOperationCtx) enforceTemplateTimeouts(ctx context.Context, nodeName string, node *wfv1.NodeStatus, processedTmpl *wfv1.Template) error {
	deadline, pendingDeadline, err := templateTimeoutDeadlines(processedTmpl, node, time.Now().UTC())
	if err != nil {
		return woc.markTimeoutError(ctx, processedTmpl, node, nodeName, err)
	}
	// Ensure that we will check again soon after the earliest deadline
	if deadline == nil || (pendingDeadline != nil && pendingDeadline.Before(*deadline)) {
		deadline = pendingDeadline
	}
	if deadline != nil && time.Now().Before(*deadline) {
		woc.requeueAfter(time.Until(*deadline))
	}
	return nil
}

// resolveTimeoutWithRetries resolves the template timeout with the given retry count
func (woc *wfOperationCtx) resolveTimeoutWithRetries(ctx context.Context, tmpl *wfv1.Template, retries string) (*wfv1.Template, error) {
	localParams := map[string]string{
		varkeys.Retries.Template():             retries,
		varkeys.RetriesLastExitCode.Template(): "0",
		varkeys.RetriesLastStatus.Template():   "",
		varkeys.RetriesLastDuration.Template(): "0",
		varkeys.RetriesLastMessage.Template():  "",
	}
	globalParams := woc.globalParams()
	allParams := make(map[string]string)
	maps.Copy(allParams, globalParams)
	maps.Copy(allParams, localParams)
	return common.SubstituteParams(ctx, tmpl.DeepCopy(), allParams, nil)
}

// markTimeoutError marks a node as failed/error due to timeout and returns the error
func (woc *wfOperationCtx) markTimeoutError(ctx context.Context, processedTmpl *wfv1.Template, node *wfv1.NodeStatus, nodeName string, err error) error {
	woc.log.WithField("template", processedTmpl.Name).Warn(ctx, "Template exceeded its deadline")
	if node != nil && node.Type == wfv1.NodeTypePod {
		if pod, exists, podErr := woc.podExists(node.ID); podErr != nil {
			woc.log.WithError(podErr).Warn(ctx, "failed to check pod existence while cleaning up timed-out node")
		} else if exists {
			woc.controller.PodController.DeletePodByUID(ctx, pod.Namespace, pod.Name, string(pod.UID))
		}
	}
	phase := wfv1.NodeFailed
	if node != nil && node.NodeFlag != nil && node.NodeFlag.Hooked {
		phase = wfv1.NodeError
	}
	_ = woc.markNodePhase(ctx, nodeName, phase, err.Error())
	return err
}

// handleSynchronization attempts to acquire the lock.
func (woc *wfOperationCtx) handleSynchronization(ctx context.Context, nodeName string, node *wfv1.NodeStatus, processedTmpl *wfv1.Template, templateScope string, orgTmpl wfv1.TemplateReferenceHolder, boundaryID string, opts *executeTemplateOpts) (bool, *wfv1.NodeStatus, error) {
	if processedTmpl.Synchronization == nil {
		return false, node, nil
	}

	lockNodeID := woc.wf.ResolveNodeID(nodeName)
	lockCtx, lockSpan := woc.controller.tracing.StartTryAcquireLock(ctx, lockNodeID, false)
	lockAcquired, wfUpdated, msg, failedLockName, err := woc.controller.syncManager.TryAcquire(lockCtx, woc.wf, lockNodeID, processedTmpl.Synchronization)
	lockSpan.SetAttributes(attribute.Bool("LockAcquired", lockAcquired))
	lockSpan.End()
	if err != nil {
		if wfsync.IsRetryableSyncError(err) || errorsutil.IsTransientErr(ctx, err) {
			// Transient failure in the lock backend: leave the node pending
			// and try again on a later reconcile instead of erroring it.
			woc.requeue()
			if node == nil {
				_, node = woc.initializeExecutableNode(ctx, nodeName, wfutil.GetNodeType(processedTmpl), templateScope, processedTmpl, orgTmpl, boundaryID, wfv1.NodePending, opts.nodeFlag, false, err.Error())
			}
			return false, node, nil
		}
		return false, woc.initializeNodeOrMarkError(ctx, node, nodeName, templateScope, orgTmpl, boundaryID, opts.nodeFlag, err), err
	}
	woc.updated = woc.updated || wfUpdated

	if !lockAcquired {
		if node == nil {
			_, node = woc.initializeExecutableNode(ctx, nodeName, wfutil.GetNodeType(processedTmpl), templateScope, processedTmpl, orgTmpl, boundaryID, wfv1.NodePending, opts.nodeFlag, false, msg)
		}
		woc.log.WithField("lockName", failedLockName).Info(ctx, "Could not acquire lock")
		n, lockErr := woc.markNodeWaitingForLock(ctx, node.Name, failedLockName, msg)
		return false, n, lockErr
	}

	woc.log.WithField("nodeName", nodeName).Info(ctx, "Node acquired synchronization lock")
	if node != nil {
		node, err = woc.markNodeWaitingForLock(ctx, node.Name, "", "")
		if err != nil {
			woc.log.WithField("nodeName", nodeName).WithField("lockName", "").Error(ctx, "markNodeWaitingForLock returned err")
			return true, nil, err
		}
	}
	return true, node, nil
}

// handleMemoization checks the cache.
func (woc *wfOperationCtx) handleMemoization(ctx context.Context, nodeName string, node *wfv1.NodeStatus, processedTmpl *wfv1.Template, templateScope string, orgTmpl wfv1.TemplateReferenceHolder, boundaryID string, nodeFlag *wfv1.NodeFlag, unlockedNode bool) (bool, *wfv1.NodeStatus, error) {
	if processedTmpl.Memoize == nil {
		return false, node, nil
	}

	if node == nil || unlockedNode {
		memoizationCache := woc.controller.cacheFactory.GetCache(controllercache.ConfigMapCache, processedTmpl.Memoize.Cache.ConfigMap.Name)
		if memoizationCache == nil {
			err := fmt.Errorf("cache could not be found or created")
			woc.log.WithFields(logging.Fields{"cacheName": processedTmpl.Memoize.Cache.ConfigMap.Name}).WithError(err).Error(ctx, "memoization cache could not be found or created")
			return true, woc.initializeNodeOrMarkError(ctx, node, nodeName, templateScope, orgTmpl, boundaryID, nodeFlag, err), err
		}

		entry, err := memoizationCache.Load(ctx, processedTmpl.Memoize.Key)
		if err != nil {
			return true, woc.initializeNodeOrMarkError(ctx, node, nodeName, templateScope, orgTmpl, boundaryID, nodeFlag, err), err
		}

		hit := entry.Hit()
		var outputs *wfv1.Outputs
		if processedTmpl.Memoize.MaxAge != "" {
			maxAge, err := time.ParseDuration(processedTmpl.Memoize.MaxAge)
			if err != nil {
				err = fmt.Errorf("invalid maxAge: %w", err)
				return true, woc.initializeNodeOrMarkError(ctx, node, nodeName, templateScope, orgTmpl, boundaryID, nodeFlag, err), err
			}
			maxAgeOutputs, ok := entry.GetOutputsWithMaxAge(maxAge)
			if !ok {
				hit = false
			}
			outputs = maxAgeOutputs
		} else {
			outputs = entry.GetOutputs()
		}

		memoizationStatus := &wfv1.MemoizationStatus{
			Hit:       hit,
			Key:       processedTmpl.Memoize.Key,
			CacheName: processedTmpl.Memoize.Cache.ConfigMap.Name,
		}
		if hit {
			if node == nil {
				_, node = woc.initializeCacheHitNode(ctx, nodeName, processedTmpl, templateScope, orgTmpl, boundaryID, outputs, memoizationStatus, nodeFlag)
			} else {
				woc.log.WithField("nodeName", nodeName).Info(ctx, "Node is using mutex with memoize. Cache is hit.")
				woc.updateAsCacheHitNode(ctx, node, outputs, memoizationStatus)
			}
		} else {
			if node == nil {
				_, node = woc.initializeCacheNode(ctx, nodeName, processedTmpl, templateScope, orgTmpl, boundaryID, memoizationStatus, nodeFlag)
			} else {
				woc.log.WithField("nodeName", nodeName).Info(ctx, "Node is using mutex with memoize. Cache is NOT hit")
				woc.updateAsCacheNode(ctx, node, memoizationStatus)
			}
		}
		woc.wf.Status.Nodes.Set(ctx, node.ID, *node)
		woc.updated = true
	}
	return false, node, nil
}

// emitPassedAttemptMetrics emits tmpl's completion metrics for attempt, the
// retry's last attempt, as the retry moves past it: in the step that links
// the next attempt, which happens once and is saved with the workflow, after
// any backoff and whenever the retry is next walked. A non-final attempt is
// counted only here, with its own status and exit code (#8207, #10463); the
// final attempt is counted by its Retry node, and handleNodeFulfilled counts
// no attempt (isRetryAttempt).
func (woc *wfOperationCtx) emitPassedAttemptMetrics(ctx context.Context, attempt *wfv1.NodeStatus, tmpl *wfv1.Template) {
	if attempt == nil || tmpl.Metrics == nil {
		return
	}
	localScope, realTimeScope := woc.prepareMetricScope(attempt)
	woc.computeMetrics(ctx, tmpl.Metrics.Prometheus, localScope, realTimeScope, false)
}

// isRetryAttempt reports whether node is an attempt of a Retry node: named
// "<retry node>(N)" and listed in that Retry node's children.
// (NodeFlag.Retried alone does not tell: a hook's Retry node saved by an
// older controller can carry it too.)
func (woc *wfOperationCtx) isRetryAttempt(node *wfv1.NodeStatus) bool {
	open := strings.LastIndexByte(node.Name, '(')
	if open < 0 || !isRetryAttemptName(node.Name[:open], node.Name) {
		return false
	}
	retry, err := woc.wf.GetNodeByName(node.Name[:open])
	return err == nil && retry.Type == wfv1.NodeTypeRetry && slices.Contains(retry.Children, node.ID)
}

// executeTemplateFunc is a function type for executing a template (used in retries)
type executeTemplateFunc func(ctx context.Context, nodeName string, tmpl *wfv1.Template, orgTmpl wfv1.TemplateReferenceHolder, opts *executeTemplateOpts) (*wfv1.NodeStatus, error)

// handleRetries handles retry logic.
func (woc *wfOperationCtx) handleRetries(ctx context.Context, node *wfv1.NodeStatus, nodeName string, processedTmpl *wfv1.Template, templateScope string, orgTmpl wfv1.TemplateReferenceHolder, opts *executeTemplateOpts, next executeTemplateFunc) (*wfv1.NodeStatus, error) {
	if woc.retryStrategy(processedTmpl) == nil {
		return next(ctx, nodeName, processedTmpl, orgTmpl, opts)
	}

	retryNodeName := nodeName
	retryParentNode := node
	if retryParentNode == nil {
		woc.log.WithField("nodeName", retryNodeName).Debug(ctx, "Inject a retry node")
		_, retryParentNode = woc.initializeExecutableNode(ctx, retryNodeName, wfv1.NodeTypeRetry, templateScope, processedTmpl, orgTmpl, opts.boundaryID, wfv1.NodeRunning, opts.nodeFlag, true)
	}
	// The attempts get their own flag: sharing it would also flag the Retry
	// node, which would then count as an attempt of its parent.
	attemptFlag := opts.nodeFlag.DeepCopy()
	if attemptFlag == nil {
		attemptFlag = &wfv1.NodeFlag{}
	}
	attemptFlag.Retried = true
	opts.nodeFlag = attemptFlag
	processedRetryParentNode, continueExecution, err := woc.processNodeRetries(ctx, retryParentNode, *woc.retryStrategy(processedTmpl), opts)
	if err != nil {
		return woc.markNodeError(ctx, retryNodeName, err), err
	} else if !continueExecution {
		return retryParentNode, nil
	}
	retryParentNode = processedRetryParentNode
	childNodeIDs, lastChildNode := getChildNodeIdsAndLastRetriedNode(retryParentNode, woc.wf.Status.Nodes)

	// A Retry node the retry policy has finished is done once its last
	// attempt is: it goes on only to re-enter an attempt still running, never
	// to start another. Its other children (its hooks, the next StepGroup
	// hung off it) do not hold it back.
	if retryParentNode.Fulfilled() && (lastChildNode == nil || lastChildNode.Fulfilled() || (retryParentNode.IsDaemoned() && retryParentNode.FailedOrError())) {
		if lastChildNode != nil {
			retryParentNode.Outputs = lastChildNode.Outputs.DeepCopy()
			woc.wf.Status.Nodes.Set(ctx, retryParentNode.ID, *retryParentNode)
		}
		woc.handleNodeFulfilled(ctx, retryParentNode, processedTmpl)
		return retryParentNode, nil
	}
	// Attempts are numbered from the last one, not by counting them: an older
	// controller counted a retried hook as an attempt, so a saved workflow can
	// skip a number, e.g. "step(0)", "step(2)".
	lastAttemptNumber := len(childNodeIDs) - 1
	if lastChildNode != nil {
		if n, ok := retryAttemptNum(retryParentNode.Name, lastChildNode.Name); ok {
			lastAttemptNumber = n
		}
	}
	var retryNum int
	// Whether this call re-enters an attempt that already exists rather than
	// starting a new one. The template's timeout and pendingTimeout are about
	// that attempt, and it is checked below once the retry parameters have been
	// substituted into the template.
	reenteringAttempt := false
	if lastChildNode != nil && !lastChildNode.Phase.Fulfilled(lastChildNode.TaskResultSynced) {
		nodeName = lastChildNode.Name
		node = lastChildNode
		retryNum = lastAttemptNumber
		reenteringAttempt = true
	} else {
		retryNum = lastAttemptNumber + 1
		nodeName = fmt.Sprintf("%s(%d)", retryNodeName, retryNum)
		// We need to check if the node already exists in case we are re-processing
		node, _ = woc.wf.GetNodeByName(nodeName)
	}

	localParams := make(map[string]string)
	if processedTmpl.IsPodType() {
		setPodNameParams(localParams, woc.getPodName(nodeName, processedTmpl.Name))
	}
	localParams[varkeys.Retries.Template()] = strconv.Itoa(retryNum)

	// The first attempt has no previous child to read lastRetry variables
	// from; exitCode and duration must default to "0" so numeric expressions
	// (e.g. asInt(lastRetry.exitCode)) resolve (#10364, #14450).
	exitCode := "0"
	status := ""
	duration := "0"
	message := ""

	if lastChildNode != nil {
		if lastChildNode.Outputs != nil && lastChildNode.Outputs.ExitCode != nil {
			exitCode = *lastChildNode.Outputs.ExitCode
		}
		status = string(lastChildNode.Phase)
		duration = fmt.Sprint(lastChildNode.GetDuration().Seconds())
		message = lastChildNode.Message
	}

	localParams[varkeys.RetriesLastExitCode.Template()] = exitCode
	localParams[varkeys.RetriesLastStatus.Template()] = status
	localParams[varkeys.RetriesLastDuration.Template()] = duration
	localParams[varkeys.RetriesLastMessage.Template()] = message

	// Save the unsubstituted template for potential recursive retry calls.
	// SubstituteParams replaces {{retries}} etc. in-place, so the recursive call
	// needs the original template to correctly substitute the next retry's values.
	unsubstitutedTmpl := processedTmpl.DeepCopy()

	// Always substitute retry params.
	// This is needed even when re-executing an existing Pending child (e.g. exceeded quota)
	// because {{retries}} and {{pod.name}} must be resolved before pod creation.
	processedTmpl, err = common.SubstituteParams(ctx, processedTmpl, woc.globalParams(), localParams)
	if errorsutil.IsTransientErr(ctx, err) {
		return node, err
	}
	if err != nil {
		errNode := woc.initializeNodeOrMarkError(ctx, node, nodeName, templateScope, orgTmpl, opts.boundaryID, opts.nodeFlag, err)
		if node == nil {
			// the attempt node was just created; link it or the next
			// reconcile re-derives the same attempt name and panics
			woc.emitPassedAttemptMetrics(ctx, lastChildNode, unsubstitutedTmpl)
			woc.addChildNode(ctx, retryNodeName, nodeName)
		}
		return errNode, err
	}

	// The attempt about to be re-entered is the node the template's timeout and
	// pendingTimeout are about: checkConstraints saw only the Retry node, which
	// is always Running, so neither check could fire. Without this a Pending
	// attempt that never starts -- an Unschedulable pod, unmet quota -- is
	// re-entered forever (#17258).
	//
	// This has to come after SubstituteParams, not before it. The timeout
	// fields may reference retry variables (`pendingTimeout: "1{{retries}}s"`),
	// and templateTimeoutDeadlines reports an unparseable duration the same way
	// it reports an expired one, so checking first failed such a template on
	// its own placeholder instead of on its deadline.
	if reenteringAttempt {
		if timeoutErr := woc.enforceTemplateTimeouts(ctx, nodeName, node, processedTmpl); timeoutErr != nil {
			timedOut, _ := woc.wf.GetNodeByName(nodeName)
			return timedOut, timeoutErr
		}
	}

	// Link a new retry attempt only now that nothing can return before the
	// dispatch below creates its node: an edge persisted for a node that is
	// never created (the parameter substitution above can return on transient
	// errors) can later be claimed by a colliding name (#16376). It still
	// precedes dispatch so FindRetryNode (used by scheduleOnDifferentHost for
	// nodeAntiAffinity) can locate the retry parent during pod creation.
	// Linking the next attempt moves the retry past its last one, which is
	// counted now, once (emitPassedAttemptMetrics).
	if node == nil {
		woc.emitPassedAttemptMetrics(ctx, lastChildNode, unsubstitutedTmpl)
		woc.addChildNode(ctx, retryNodeName, nodeName)
	}

	childNode, err := next(ctx, nodeName, processedTmpl, orgTmpl, opts)
	if err != nil {
		return woc.markNodeError(ctx, retryParentNode.Name, err), err
	}

	woc.addChildNode(ctx, retryParentNode.Name, childNode.Name)

	if !childNode.Phase.Fulfilled(childNode.TaskResultSynced) && childNode.IsDaemoned() {
		retryParentNode = woc.markRetryNodeDaemoned(ctx, retryParentNode.Name, childNode.Phase)
	}

	// Re-fetch the child node since dispatch (next) may have updated it in-place
	// (e.g., a Steps/DAG child that completed during executeSteps).
	if retrieved, err := woc.wf.GetNodeByName(childNode.Name); err == nil {
		childNode = retrieved
	}

	// If the child became fulfilled during this dispatch, re-enter the retry handler.
	// Re-entering when a retry child completes lets retries progress within a
	// single operate cycle. This covers both cases: re-executing an existing child
	// that transitions to a terminal phase, and new children that complete instantly.
	//
	// The re-entry is a nested template call, so it gets the checks
	// executeProcessedTemplate makes before any template runs: it counts
	// against the stack depth, and it stops at the operation deadline.
	// Neither touches the attempt just finished. Past the deadline the Retry
	// node stays as it is, and the next operation starts the next attempt.
	if childNode.Phase.Fulfilled(childNode.TaskResultSynced) {
		retryParentNode, _ = woc.wf.GetNodeByName(retryParentNode.Name)
		if retryParentNode != nil && !retryParentNode.Phase.Fulfilled(retryParentNode.TaskResultSynced) {
			woc.currentStackDepth++
			defer func() { woc.currentStackDepth-- }()
			if woc.stackDepthExceeded() {
				return woc.markNodeError(ctx, retryNodeName, ErrMaxDepthExceeded), ErrMaxDepthExceeded
			}
			if err := woc.checkDeadline(ctx); err != nil {
				return retryParentNode, err
			}
			return woc.handleRetries(ctx, retryParentNode, retryNodeName, unsubstitutedTmpl, templateScope, orgTmpl, opts, next)
		}
	}

	return retryParentNode, nil
}

// postExecutionHandling handles error checking, sync release, and metrics.
func (woc *wfOperationCtx) postExecutionHandling(ctx context.Context, node *wfv1.NodeStatus, nodeName string, processedTmpl *wfv1.Template, err error) (*wfv1.NodeStatus, error) {
	if err != nil {
		node = woc.markNodeError(ctx, nodeName, err)

		retryStrategy := woc.retryStrategy(processedTmpl)
		release := false
		if retryStrategy == nil {
			release = true
		} else {
			retryPolicy := retryStrategy.RetryPolicyActual()
			if retryPolicy != wfv1.RetryPolicyAlways &&
				retryPolicy != wfv1.RetryPolicyOnError &&
				retryPolicy != wfv1.RetryPolicyOnTransientError {
				release = true
			}
		}
		if release {
			woc.controller.syncManager.Release(ctx, woc.wf, node.ID, processedTmpl.Synchronization)
			return node, err
		}
	}

	// Task-result placeholder nodes have empty Type AND empty Phase — they are
	// pre-synced outputs whose real node was never initialized (e.g. a workflow
	// labelled completed while still Running, #12615). This error is fatal by
	// design: the reconciler's recordTaskError records it as an Error node in
	// the placeholder's slot, so the task fails rather than reconciling an
	// uninitializable node forever (see TestWorkflowRunningButLabelCompleted).
	// We only return the error — the callers, not this function, record it.
	// Note: we check both Type=="" and Phase=="" to distinguish placeholders from
	// legitimately initialized nodes that happen to have empty Type (e.g., nodes
	// from FormulateResubmitWorkflow where the YAML didn't specify Type).
	if node.Type == "" && node.Phase == "" {
		return node, fmt.Errorf("task result placeholder node has empty type")
	}

	retrieveNode, err := woc.wf.GetNodeByName(node.Name)
	if err != nil {
		err := fmt.Errorf("no Node found by the name of %s;  wf.Status.Nodes=%+v", node.Name, woc.wf.Status.Nodes)
		woc.log.Error(ctx, err.Error())
		woc.markWorkflowError(ctx, err)
		return node, err
	}
	node = retrieveNode

	// A node this dispatch completed (a nested template, a suspend whose
	// duration passed) is finished here. Realtime metric registration moved
	// out of here to emitNodeMetrics, on the node executeProcessedTemplate
	// finally returns: for a retried template that is always the Retry
	// node, not each attempt this dispatch may be handling.
	woc.handleNodeFulfilled(ctx, node, processedTmpl)
	return node, nil
}
