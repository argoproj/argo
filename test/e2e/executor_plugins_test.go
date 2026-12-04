//go:build plugins

package e2e

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/test/e2e/fixtures"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

type ExecutorPluginsSuite struct {
	fixtures.E2ESuite
}

func (s *ExecutorPluginsSuite) TestTemplateExecutor() {
	s.Given().
		Workflow("@testdata/plugins/executor/template-executor-workflow.yaml").
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeSucceeded).
		Then().
		ExpectWorkflow(func(t *testing.T, md *metav1.ObjectMeta, s *wfv1.WorkflowStatus) {
			n := s.Nodes[md.Name]
			assert.Contains(t, n.Message, "Hello")
			assert.Len(t, n.Outputs.Parameters, 1)
		}).
		ExpectPods(func(t *testing.T, pods []apiv1.Pod) {
			require.Len(t, pods, 1)
			pod := pods[0]
			spec := pod.Spec
			assert.Equal(t, new(false), spec.AutomountServiceAccountToken)
			assert.Equal(t, &apiv1.PodSecurityContext{
				RunAsUser:      new(int64(8737)),
				RunAsNonRoot:   new(true),
				SeccompProfile: &apiv1.SeccompProfile{Type: "RuntimeDefault"},
			}, spec.SecurityContext)
			// volumes and mounts are found by name, not by count or position:
			// the e2e coverage admission policy (test/e2e/manifests/coverage)
			// adds one of each to every pod and container
			volumes := volumeNames(spec.Volumes)
			assert.Contains(t, volumes, "var-run-argo")
			assert.Contains(t, volumes, "argo-workflows-agent-ca-certificates")
			assert.Len(t, namesWithPrefix(volumes, "kube-api-access-"), 2)

			require.Len(t, spec.Containers, 3)
			{
				plug := requireFindContainerByName(t, spec.Containers, "hello-executor-plugin")
				require.NotNil(t, plug)
				require.Equal(t, "hello-executor-plugin", plug.Name)
				mounts := volumeMountNames(plug.VolumeMounts)
				assert.Contains(t, mounts, "var-run-argo")
				assert.Len(t, namesWithPrefix(mounts, "kube-api-access-"), 1)
				assert.NotContains(t, mounts, "argo-workflows-agent-ca-certificates")
			}
			{
				agent := requireFindContainerByName(t, spec.Containers, "main")
				require.Equal(t, "main", agent.Name)
				mounts := volumeMountNames(agent.VolumeMounts)
				assert.Contains(t, mounts, "var-run-argo")
				assert.Len(t, namesWithPrefix(mounts, "kube-api-access-"), 1)
				assert.Contains(t, mounts, "argo-workflows-agent-ca-certificates")
				assert.Equal(t, &apiv1.SecurityContext{
					RunAsUser:                new(int64(8737)),
					RunAsNonRoot:             new(true),
					AllowPrivilegeEscalation: new(false),
					ReadOnlyRootFilesystem:   new(true),
					Privileged:               new(false),
					Capabilities:             &apiv1.Capabilities{Drop: []apiv1.Capability{"ALL"}},
					SeccompProfile:           &apiv1.SeccompProfile{Type: "RuntimeDefault"},
				}, agent.SecurityContext)
			}
		}).
		ExpectWorkflowTaskSet(func(t *testing.T, wfts *wfv1.WorkflowTaskSet) {
			assert.NotNil(t, wfts)
			assert.Empty(t, wfts.Spec.Tasks)
			assert.Empty(t, wfts.Status.Nodes)
			assert.Equal(t, "true", wfts.Labels[common.LabelKeyCompleted])
		})
}

func (s *ExecutorPluginsSuite) TestCompressedTemplateExecutor_WorkflowTaskSetIsProperlyCleaned() {
	s.Given().
		Workflow("@testdata/plugins/executor/massive-executor-workflow.yaml").
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeSucceeded).
		Then().
		ExpectWorkflowCompressed().
		ExpectWorkflowTaskSet(func(t *testing.T, wfts *wfv1.WorkflowTaskSet) {
			assert.NotNil(t, wfts)
			assert.Empty(t, wfts.Status.Nodes)
			assert.Empty(t, wfts.Spec.Tasks)
			assert.Equal(t, "true", wfts.Labels[common.LabelKeyCompleted])
		})
}

func (s *ExecutorPluginsSuite) TestWorkflowLevelTemplateExecutor() {
	s.Given().
		Workflow("@testdata/plugins/executor/workflow-level-template-executor-workflow.yaml").
		When().
		SubmitWorkflow().
		WaitForWorkflow(fixtures.ToBeSucceeded).
		Then().
		ExpectWorkflow(func(t *testing.T, md *metav1.ObjectMeta, s *wfv1.WorkflowStatus) {
			n := s.Nodes[md.Name]
			assert.Contains(t, n.Message, "Workflow-level hello")
			assert.Len(t, n.Outputs.Parameters, 1)
			assert.Equal(t, "workflow-level-foo", n.Outputs.Parameters[0].Name)
			assert.Equal(t, "workflow-level-bar", n.Outputs.Parameters[0].Value.String())
		}).
		ExpectPods(func(t *testing.T, pods []apiv1.Pod) {
			require.Len(t, pods, 1)
			containers := pods[0].Spec.Containers

			var containerNames []string
			for _, container := range containers {
				containerNames = append(containerNames, container.Name)
			}
			assert.ElementsMatch(t, []string{"workflow-level-hello-executor-plugin", "main"}, containerNames)
		}).
		ExpectWorkflowTaskSet(func(t *testing.T, wfts *wfv1.WorkflowTaskSet) {
			assert.NotNil(t, wfts)
			assert.Empty(t, wfts.Status.Nodes)
			assert.Empty(t, wfts.Spec.Tasks)
			assert.Equal(t, "true", wfts.Labels[common.LabelKeyCompleted])
		})
}

func TestExecutorPluginsSuite(t *testing.T) {
	suite.Run(t, new(ExecutorPluginsSuite))
}

func requireFindContainerByName(t *testing.T, containers []apiv1.Container, name string) *apiv1.Container {
	var result *apiv1.Container
	for _, container := range containers {
		if container.Name == name {
			result = &container
			break
		}
	}
	require.NotNil(t, result, "could not find container %s", name)
	return result
}

func volumeNames(volumes []apiv1.Volume) []string {
	var names []string
	for _, v := range volumes {
		names = append(names, v.Name)
	}
	return names
}

func volumeMountNames(mounts []apiv1.VolumeMount) []string {
	var names []string
	for _, m := range mounts {
		names = append(names, m.Name)
	}
	return names
}

func namesWithPrefix(names []string, prefix string) []string {
	var matching []string
	for _, name := range names {
		if strings.HasPrefix(name, prefix) {
			matching = append(matching, name)
		}
	}
	return matching
}
