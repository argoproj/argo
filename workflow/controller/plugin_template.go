package controller

import (
	"context"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/workflow/validate"
)

func (woc *wfOperationCtx) executePluginTemplate(ctx context.Context, nodeName string, templateScope string, tmpl *wfv1.Template, orgTmpl wfv1.TemplateReferenceHolder, opts *executeTemplateOpts) (*wfv1.NodeStatus, error) {
	node, err := woc.wf.GetNodeByName(nodeName)
	if err != nil {
		if opts.boundaryID == "" {
			woc.log.Debug(ctx, "boundaryID was nil")
		}
		_, node = woc.initializeExecutableNode(ctx, nodeName, wfv1.NodeTypePlugin, templateScope, tmpl, orgTmpl, opts.boundaryID, wfv1.NodePending, opts.nodeFlag, true)
	}
	if !node.Fulfilled() {
		task := *tmpl
		if err := woc.addPluginArchiveLocation(ctx, nodeName, &task); err != nil {
			return node, err
		}
		woc.taskSet[node.ID] = task
	}
	return node, nil
}

// addPluginArchiveLocation gives a plugin template with artifacts the archive
// location the agent stores them in, as addArchiveLocation does for a pod's
// template; the agent archives no logs. There is no pod per plugin node, so
// {{pod.name}} and {{node.taskName}} in the location are the name the node's
// pod would have.
func (woc *wfOperationCtx) addPluginArchiveLocation(ctx context.Context, nodeName string, tmpl *wfv1.Template) error {
	if len(tmpl.Inputs.Artifacts) == 0 && len(tmpl.Outputs.Artifacts) == 0 {
		return nil
	}
	addArchiveLocation(ctx, tmpl, woc.artifactRepository, false)
	if tmpl.ArchiveLocation == nil {
		return nil
	}
	location, err := substituteParams(ctx, tmpl.ArchiveLocation, woc.globalParams(), tmpl, woc.getPodName(nodeName, tmpl.Name))
	if err != nil {
		return err
	}
	if err := validate.VerifyResolvedVariables(location); err != nil {
		return err
	}
	tmpl.ArchiveLocation = location
	return nil
}
