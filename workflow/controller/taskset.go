package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"

	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	argoerrors "github.com/argoproj/argo-workflows/v4/errors"
	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	argokubeerr "github.com/argoproj/argo-workflows/v4/util/kube/errors"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// onWorkflowTaskSetUpdate keeps routine updates rate-limited, but optionally
// applies a minimum completion delay, capped at the default requeue delay,
// when a task result first becomes terminal.
// Updates without a valid object key are ignored; repeated terminal results
// retain normal rate limiting rather than triggering the completion delay again.
func (wfc *WorkflowController) onWorkflowTaskSetUpdate(ctx context.Context, old, newObj any) {
	key, err := cache.MetaNamespaceKeyFunc(newObj)
	if err != nil {
		return
	}
	if wfc.minCompletionRequeueDelay != nil {
		previous := old.(*wfv1.WorkflowTaskSet)
		current := newObj.(*wfv1.WorkflowTaskSet)
		for id, result := range current.Status.Nodes {
			if result.Phase.Fulfilled(nil) && !previous.Status.Nodes[id].Phase.Fulfilled(nil) {
				wfc.enqueueNodeCompletion(ctx, key, current.OwnerReferences)
				return
			}
		}
	}
	wfc.wfQueue.AddRateLimited(key)
}

func (woc *wfOperationCtx) mergePatchTaskSet(ctx context.Context, patch any, subresources ...string) error {
	if err := woc.checkAgentTaskSetName(); err != nil {
		return err
	}
	patchByte, err := json.Marshal(patch)
	if err != nil {
		return argoerrors.InternalWrapError(err)
	}
	_, err = woc.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(woc.wf.Namespace).Patch(ctx, woc.wf.Name, types.MergePatchType, patchByte, metav1.PatchOptions{}, subresources...)
	if err != nil {
		return fmt.Errorf("failed patching taskset: %w", err)
	}
	return nil
}

func (woc *wfOperationCtx) getDeleteTaskAndNodePatch(nodes wfv1.Nodes) (tasksPatch map[string]any, nodesPatch map[string]any) {
	deletedNode := make(map[string]any)
	for _, node := range nodes {
		if node.IsTaskSetNode() && node.Fulfilled() {
			deletedNode[node.ID] = nil
		}
	}

	// Delete the completed Tasks and nodes status
	tasksPatch = map[string]any{
		"spec": map[string]any{
			"tasks": deletedNode,
		},
	}
	nodesPatch = map[string]any{
		"status": map[string]any{
			"nodes": deletedNode,
		},
	}
	return
}

func (woc *wfOperationCtx) markTaskSetNodesError(ctx context.Context, err error) {
	for _, node := range woc.wf.Status.Nodes {
		if node.IsTaskSetNode() && !node.Fulfilled() {
			woc.markNodeError(ctx, node.Name, err)
		}
	}
}

// markUnwrittenTaskSetNodesError marks the nodes dispatched this operation
// whose tasks are not yet in the WorkflowTaskSet as Error, after writing them
// failed. Tasks already in the taskset are left to the agent. The taskset is
// read from the API server rather than the informer, which may not have seen
// an earlier write yet; if it can't be read, nothing is marked and the next
// reconcile tries the write again.
func (woc *wfOperationCtx) markUnwrittenTaskSetNodesError(ctx context.Context, err error) {
	var written map[string]wfv1.Template
	workflowTaskSet, getErr := woc.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(woc.wf.Namespace).Get(ctx, woc.wf.Name, metav1.GetOptions{})
	switch {
	case apierr.IsNotFound(getErr):
	case getErr != nil:
		woc.log.WithError(getErr).Warn(ctx, "failed to get workflowtaskset, not marking unwritten taskset nodes as error")
		return
	default:
		written = workflowTaskSet.Spec.Tasks
	}
	for nodeID := range woc.taskSet {
		if _, ok := written[nodeID]; ok {
			continue
		}
		node, getErr := woc.wf.Status.Nodes.Get(nodeID)
		if getErr != nil || node.Fulfilled() {
			continue
		}
		woc.markNodeError(ctx, node.Name, err)
	}
}

func (woc *wfOperationCtx) hasTaskSetNodes() bool {
	return woc.wf.Status.Nodes.Any(func(node wfv1.NodeStatus) bool {
		return node.IsTaskSetNode()
	})
}

func (woc *wfOperationCtx) removeCompletedTaskSetStatus(ctx context.Context, nodes wfv1.Nodes) error {
	// Avoid sending empty patches when there are no completed taskset nodes to remove.
	if !nodes.Any(func(node wfv1.NodeStatus) bool {
		return node.IsTaskSetNode() && node.Fulfilled()
	}) {
		return nil
	}
	tasksPatch, nodesPatch := woc.getDeleteTaskAndNodePatch(nodes)
	if woc.wf.Status.Fulfilled() {
		tasksPatch["metadata"] = metav1.ObjectMeta{
			Labels: map[string]string{
				common.LabelKeyCompleted: "true",
			},
		}
	}
	if err := woc.mergePatchTaskSet(ctx, nodesPatch, "status"); err != nil {
		return err
	}
	return woc.mergePatchTaskSet(ctx, tasksPatch)
}

func (woc *wfOperationCtx) getWorkflowTaskSet() (*wfv1.WorkflowTaskSet, error) {
	taskSet, exists, err := woc.controller.wfTaskSetInformer.Informer().GetIndexer().GetByKey(woc.wf.Namespace + "/" + woc.wf.Name)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	return taskSet.(*wfv1.WorkflowTaskSet), nil
}

// errPooledTaskSetName is a workflow's agent TaskSet name being a pooled
// task's TaskSet.
var errPooledTaskSetName = errors.New("is a pooled task's, not this workflow's: rename the workflow")

// checkAgentTaskSetName fails with errPooledTaskSetName if the TaskSet named
// after the workflow, which every write of its agent tasks patches, is a
// pooled task's: a pooled task's TaskSet is named after its node, so a
// workflow can be named like one, and patching it would hand this workflow's
// agent tasks to it and mark it completed. The pooled TaskSet informer holds
// every pooled TaskSet of this controller instance, so the check reads
// nothing: only a pooled TaskSet created so recently that it isn't cached
// yet, under exactly this workflow's name, would be missed.
func (woc *wfOperationCtx) checkAgentTaskSetName() error {
	_, pooled, err := woc.controller.pooledTaskSetInformer.GetStore().GetByKey(woc.wf.Namespace + "/" + woc.wf.Name)
	switch {
	case err != nil:
		return fmt.Errorf("looking up WorkflowTaskSet %s/%s: %w", woc.wf.Namespace, woc.wf.Name, err)
	case pooled:
		return fmt.Errorf("WorkflowTaskSet %s/%s %w", woc.wf.Namespace, woc.wf.Name, errPooledTaskSetName)
	}
	return nil
}

// taskSetResultReconciliation merges the agent's results for HTTP and plugin
// nodes into the workflow. operate calls it before reconcileTemplate, next to
// taskResultReconciliation for pod nodes, so the reconcile that sees a node
// complete also starts the nodes that depend on it.
func (woc *wfOperationCtx) taskSetResultReconciliation(ctx context.Context) {
	if err := woc.mergeTaskSetResults(ctx); err != nil {
		woc.log.WithError(err).Error(ctx, "error merging workflowtaskset results")
	}
}

// taskSetReconciliation hands the HTTP and plugin nodes dispatched this
// operation to the agent: it writes them to the WorkflowTaskSet and makes sure
// the agent pod exists. It runs after reconcileTemplate has created them.
func (woc *wfOperationCtx) taskSetReconciliation(ctx context.Context) {
	if err := woc.createTaskSet(ctx); err != nil {
		woc.log.WithError(err).Error(ctx, "error in workflowtaskset reconciliation")
		// The same write fails on every reconcile, so error the tasks that do not
		// fit rather than leave them pending with no message.
		switch {
		case argokubeerr.IsRequestEntityTooLargeErr(err):
			woc.markUnwrittenTaskSetNodesError(ctx, fmt.Errorf("WorkflowTaskSet would exceed the Kubernetes object size limit; reduce the number or size of HTTP and plugin templates running at once: %w", err))
		case errors.Is(err, errPooledTaskSetName):
			woc.markUnwrittenTaskSetNodesError(ctx, err)
		}
		return
	}
	if err := woc.reconcileAgentPod(ctx); err != nil {
		woc.log.WithError(err).Error(ctx, "error in agent pod reconciliation")
		woc.markTaskSetNodesError(ctx, fmt.Errorf(`create agent pod failed with reason:"%w"`, err))
		return
	}
}

func (woc *wfOperationCtx) nodeRequiresTaskSetReconciliation(ctx context.Context, nodeName string) bool {
	node, err := woc.wf.GetNodeByName(nodeName)
	if err != nil {
		return false
	}
	// If this node is of type HTTP, it will need an HTTP reconciliation
	if node.IsTaskSetNode() {
		return true
	}
	for _, child := range node.Children {
		// If any of the node's children need an HTTP reconciliation, the parent node will also need one
		childNodeName, err := woc.wf.Status.Nodes.GetName(child)
		if err != nil {
			woc.log.WithField("nodeID", child).Error(ctx, "was unable to get child node name for nodeID")
			os.Exit(1)
		}
		if woc.nodeRequiresTaskSetReconciliation(ctx, childNodeName) {
			return true
		}
	}
	// If neither of the children need one -- or if there are no children -- no HTTP reconciliation is needed.
	return false
}

// mergeTaskSetResults copies the results the agent has reported in the
// WorkflowTaskSet onto their nodes, and finishes the nodes they complete.
func (woc *wfOperationCtx) mergeTaskSetResults(ctx context.Context) error {
	workflowTaskSet, err := woc.getWorkflowTaskSet()
	if err != nil {
		return err
	}

	if workflowTaskSet != nil && len(workflowTaskSet.Status.Nodes) > 0 {
		woc.log.Debug(ctx, "Merging TaskSet results")
		for nodeID, taskResult := range workflowTaskSet.Status.Nodes {
			node, err := woc.wf.Status.Nodes.Get(nodeID)
			if err != nil {
				woc.log.Warn(ctx, "returning but assumed validity before")
				woc.log.WithField("nodeID", nodeID).Error(ctx, "was unable to obtain node for nodeID")
				return err
			}
			// A node already finished, e.g. errored because the agent pod
			// failed, must not be overwritten by a stale result.
			if node.Fulfilled() {
				continue
			}

			node.Outputs = taskResult.Outputs.DeepCopy()
			node.Phase = taskResult.Phase
			node.Message = taskResult.Message
			node.FinishedAt = metav1.Now()

			woc.wf.Status.Nodes.Set(ctx, nodeID, *node)
			// The node is finished with the template it was dispatched with,
			// which the task set holds.
			tmpl := workflowTaskSet.Spec.Tasks[nodeID]
			woc.handleNodeFulfilled(ctx, node, &tmpl)
			// A failed save is only logged: the node is finished already.
			_ = woc.saveMemoizedOutputs(ctx, node)
			woc.updated = true
		}
	}
	return nil
}

func (woc *wfOperationCtx) createTaskSet(ctx context.Context) error {
	if len(woc.taskSet) == 0 {
		return nil
	}

	woc.log.Info(ctx, "Creating TaskSet")
	labels := map[string]string{}
	if woc.controller.Config.InstanceID != "" {
		labels[common.LabelKeyControllerInstanceID] = woc.controller.Config.InstanceID
	}
	taskSet := wfv1.WorkflowTaskSet{
		TypeMeta: metav1.TypeMeta{
			Kind:       workflow.WorkflowTaskSetKind,
			APIVersion: workflow.APIVersion,
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: woc.wf.Namespace,
			Name:      woc.wf.Name,
			Labels:    labels,
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: woc.wf.APIVersion,
					Kind:       woc.wf.Kind,
					UID:        woc.wf.UID,
					Name:       woc.wf.Name,
				},
			},
		},
		Spec: wfv1.WorkflowTaskSetSpec{
			Tasks: woc.taskSet,
		},
	}
	woc.log.Debug(ctx, "creating new taskset")

	_, err := woc.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskSets(woc.wf.Namespace).Create(ctx, &taskSet, metav1.CreateOptions{})

	if apierr.IsConflict(err) || apierr.IsAlreadyExists(err) {
		woc.log.Debug(ctx, "patching the exiting taskset")
		spec := map[string]any{
			"metadata": metav1.ObjectMeta{
				Labels: map[string]string{
					common.LabelKeyCompleted: strconv.FormatBool(woc.wf.Status.Fulfilled()),
				},
			},
			"spec": wfv1.WorkflowTaskSetSpec{Tasks: woc.taskSet},
		}
		// patch the new templates into taskset
		err = woc.mergePatchTaskSet(ctx, spec)
		if err != nil {
			woc.log.WithError(err).Error(ctx, "Failed to patch WorkflowTaskSet")
			return fmt.Errorf("failed to patch TaskSet. %w", err)
		}
	} else if err != nil {
		woc.log.WithError(err).Error(ctx, "Failed to create WorkflowTaskSet")
		return err
	}
	return nil
}
