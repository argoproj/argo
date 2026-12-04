package cron

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-workflows/v4/cmd/argo/commands/common"
	cronworkflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/cronworkflow"
	cronworkflowmocks "github.com/argoproj/argo-workflows/v4/pkg/apiclient/cronworkflow/mocks"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

const updatedCronWf = `
apiVersion: argoproj.io/v1alpha1
kind: CronWorkflow
metadata:
  name: my-cron
  namespace: argo
spec:
  schedules:
    - "5 5 5 * *"
  workflowSpec:
    entrypoint: main
    templates:
      - name: main
        container:
          image: argoproj/argosay:v2
`

func Test_updateCronWorkflows(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	file := filepath.Join(t.TempDir(), "cron.yaml")
	require.NoError(t, os.WriteFile(file, []byte(updatedCronWf), 0o600))

	current := &wfv1.CronWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "my-cron", Namespace: "argo", ResourceVersion: "42"},
		Status: wfv1.CronWorkflowStatus{
			LastScheduledTime: &metav1.Time{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
			Succeeded:         3,
		},
	}
	c := cronworkflowmocks.NewCronWorkflowServiceClient(t)
	c.On("GetCronWorkflow", mock.Anything, mock.Anything).Return(current, nil)
	var sent *wfv1.CronWorkflow
	c.On("UpdateCronWorkflow", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			sent = args.Get(1).(*cronworkflowpkg.UpdateCronWorkflowRequest).CronWorkflow
		}).
		Return(&wfv1.CronWorkflow{}, nil)

	opts := cliUpdateOpts{output: common.NewPrintWorkflowOutputValue(""), strict: true}
	require.NoError(t, updateCronWorkflows(ctx, c, []string{file}, &opts, &wfv1.SubmitOpts{}))

	require.NotNil(t, sent)
	assert.Equal(t, "42", sent.ResourceVersion)
	assert.Equal(t, current.Status, sent.Status)
	assert.Equal(t, []string{"5 5 5 * *"}, sent.Spec.Schedules)
}
