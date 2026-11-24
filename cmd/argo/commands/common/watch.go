package common

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-workflows/v4/pkg/apiclient/k8sproto"
	workflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util"
	argoerrors "github.com/argoproj/argo-workflows/v4/util/errors"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/packer"
)

func WatchWorkflow(ctx context.Context, serviceClient workflowpkg.WorkflowServiceClient, namespace string, workflow string, getArgs GetFlags) error {
	req := &workflowpkg.WatchWorkflowsRequest{
		Namespace: namespace,
		ListOptions: k8sproto.ListOptionsFrom(&metav1.ListOptions{
			FieldSelector:   util.GenerateFieldSelectorFromWorkflowName(workflow),
			ResourceVersion: "0",
		}),
	}
	stream, err := serviceClient.WatchWorkflows(ctx, req)
	if err != nil {
		return err
	}

	wfChan := make(chan *wfv1.Workflow)
	go func() {
		for {
			event, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				logger := logging.RequireLoggerFromContext(ctx)
				logger.Debug(ctx, "Re-establishing workflow watch")
				stream, err = serviceClient.WatchWorkflows(ctx, req)
				argoerrors.CheckError(ctx, err)
				continue
			}
			argoerrors.CheckError(ctx, err)
			if event == nil {
				continue
			}
			wfChan <- event.Object
		}
	}()

	var wf *wfv1.Workflow
	ticker := time.NewTicker(time.Second)
	for {
		select {
		case newWf := <-wfChan:
			// If we get a new event, update our workflow
			if newWf == nil {
				return nil
			}
			wf = newWf
		case <-ticker.C:
			// If we don't, refresh the workflow screen every second
		case <-ctx.Done():
			// When the context gets canceled
			return nil
		}

		err := printWorkflowStatus(ctx, wf, getArgs)
		if err != nil {
			return err
		}
		if wf != nil && !wf.Status.FinishedAt.IsZero() {
			return nil
		}
	}
}

func printWorkflowStatus(ctx context.Context, wf *wfv1.Workflow, getArgs GetFlags) error {
	if wf == nil {
		return nil
	}
	if err := packer.DecompressWorkflow(ctx, wf); err != nil {
		return err
	}
	print("\033[H\033[2J")
	print("\033[0;0H")
	fmt.Print(PrintWorkflowHelper(wf, getArgs))
	return nil
}
