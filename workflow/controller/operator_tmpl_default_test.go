package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	intstrutil "github.com/argoproj/argo-workflows/v4/util/intstr"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestSetTemplateDefault(t *testing.T) {
	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()
	ctx := logging.TestContext(t.Context())
	controller.Config.WorkflowDefaults = &wfv1.Workflow{
		Spec: wfv1.WorkflowSpec{
			TemplateDefaults: &wfv1.Template{
				ActiveDeadlineSeconds: intstrutil.ParsePtr("110"),
				Container: &apiv1.Container{
					ImagePullPolicy: "Never",
				},
			},
		},
	}
	t.Run("tmplDefaultInConfig", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow("@testdata/operator_tmpl_default/default.yaml")
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		_, err := woc.setExecWorkflow(ctx)
		require.NoError(t, err)
		tmpl := woc.execWf.Spec.Templates[0]
		err = woc.mergedTemplateDefaultsInto(&tmpl)
		require.NoError(t, err)
		assert.NotNil(t, tmpl)
		assert.Equal(t, intstrutil.ParsePtr("110"), tmpl.ActiveDeadlineSeconds)
		assert.Equal(t, apiv1.PullNever, tmpl.Container.ImagePullPolicy)
	})
	t.Run("tmplDefaultInWf", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow("@testdata/operator_tmpl_default/default.yaml")
		envs := []apiv1.EnvVar{
			{
				Name: "test",
			},
		}
		wf.Spec.TemplateDefaults = &wfv1.Template{
			ActiveDeadlineSeconds: intstrutil.ParsePtr("150"),
			Script: &wfv1.ScriptTemplate{
				Source: "Test",
			},
			Container: &apiv1.Container{
				ImagePullPolicy: apiv1.PullIfNotPresent,
				Env:             envs,
			},
		}
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		_, err := woc.setExecWorkflow(ctx)
		require.NoError(t, err)
		tmpl := woc.execWf.Spec.Templates[0]
		err = woc.mergedTemplateDefaultsInto(&tmpl)
		require.NoError(t, err)
		assert.NotNil(t, tmpl)
		assert.Equal(t, intstrutil.ParsePtr("150"), tmpl.ActiveDeadlineSeconds)
		assert.Equal(t, apiv1.PullIfNotPresent, tmpl.Container.ImagePullPolicy)
		assert.Len(t, tmpl.Container.Env, 1)
		assert.Equal(t, "test", tmpl.Container.Env[0].Name)
		assert.Nil(t, tmpl.Script)
	})
	t.Run("stepTmplDefaultWf", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow("@testdata/operator_tmpl_default/step.yaml")
		envs := []apiv1.EnvVar{
			{
				Name: "test",
			},
		}
		wf.Spec.TemplateDefaults = &wfv1.Template{
			ActiveDeadlineSeconds: intstrutil.ParsePtr("150"),
			Script: &wfv1.ScriptTemplate{
				Source: "Test",
			},
			Container: &apiv1.Container{
				ImagePullPolicy: apiv1.PullIfNotPresent,
				Env:             envs,
			},
		}
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		_, err := woc.setExecWorkflow(ctx)
		require.NoError(t, err)
		tmpl := woc.execWf.Spec.Templates[0]
		err = woc.mergedTemplateDefaultsInto(&tmpl)

		require.NoError(t, err)
		assert.NotNil(t, tmpl)
		assert.Equal(t, intstrutil.ParsePtr("150"), tmpl.ActiveDeadlineSeconds)
		assert.Nil(t, tmpl.Container)
		assert.Equal(t, wfv1.TemplateTypeSteps, tmpl.GetType())

		tmpl1 := woc.execWf.Spec.Templates[1]
		err = woc.mergedTemplateDefaultsInto(&tmpl1)
		require.NoError(t, err)
		assert.NotNil(t, tmpl1)
		assert.Equal(t, intstrutil.ParsePtr("150"), tmpl1.ActiveDeadlineSeconds)
		assert.Equal(t, apiv1.PullIfNotPresent, tmpl1.Container.ImagePullPolicy)
		assert.Len(t, tmpl1.Container.Env, 1)
		assert.Equal(t, "test", tmpl1.Container.Env[0].Name)
		assert.Nil(t, tmpl1.Script)
	})
	t.Run("DagTmplDefaultWf", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow("@testdata/operator_tmpl_default/dag.yaml")
		envs := []apiv1.EnvVar{
			{
				Name: "test",
			},
		}
		wf.Spec.TemplateDefaults = &wfv1.Template{
			ActiveDeadlineSeconds: intstrutil.ParsePtr("150"),
			Script: &wfv1.ScriptTemplate{
				Container: apiv1.Container{
					Env: envs,
				},
			},
			Container: &apiv1.Container{
				ImagePullPolicy: apiv1.PullIfNotPresent,
				Env:             envs,
			},
		}
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		_, err := woc.setExecWorkflow(ctx)
		require.NoError(t, err)
		tmpl := woc.execWf.Spec.Templates[0]
		err = woc.mergedTemplateDefaultsInto(&tmpl)

		require.NoError(t, err)
		assert.NotNil(t, tmpl)
		assert.Equal(t, intstrutil.ParsePtr("150"), tmpl.ActiveDeadlineSeconds)
		assert.Nil(t, tmpl.Container)
		assert.Equal(t, wfv1.TemplateTypeDAG, tmpl.GetType())

		tmpl1 := woc.execWf.Spec.Templates[2]
		err = woc.mergedTemplateDefaultsInto(&tmpl1)
		require.NoError(t, err)
		assert.NotNil(t, tmpl1)
		assert.Equal(t, intstrutil.ParsePtr("150"), tmpl1.ActiveDeadlineSeconds)
		assert.NotNil(t, tmpl1.Script)
		assert.Len(t, tmpl1.Script.Env, 1)
		assert.Equal(t, "test", tmpl1.Script.Env[0].Name)

		tmpl2 := woc.execWf.Spec.Templates[3]
		err = woc.mergedTemplateDefaultsInto(&tmpl2)
		require.NoError(t, err)
		assert.NotNil(t, tmpl2)
		assert.Equal(t, intstrutil.ParsePtr("150"), tmpl2.ActiveDeadlineSeconds)
		assert.Equal(t, apiv1.PullIfNotPresent, tmpl2.Container.ImagePullPolicy)
		assert.Len(t, tmpl2.Container.Env, 1)
		assert.Equal(t, "test", tmpl2.Container.Env[0].Name)
		assert.Nil(t, tmpl2.Script)
	})
	t.Run("HTTPTmplDefaultWf", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow("@testdata/operator_tmpl_default/http.yaml")
		wf.Spec.TemplateDefaults = &wfv1.Template{
			Container: &apiv1.Container{
				ImagePullPolicy: apiv1.PullIfNotPresent,
			},
		}
		woc := newWorkflowOperationCtx(ctx, wf, controller)
		_, err := woc.setExecWorkflow(ctx)
		require.NoError(t, err)
		tmpl := woc.execWf.Spec.Templates[0]
		err = woc.mergedTemplateDefaultsInto(&tmpl)
		require.NoError(t, err)
		assert.NotNil(t, tmpl)
		assert.Equal(t, wfv1.TemplateTypeHTTP, tmpl.GetType())
		assert.Nil(t, tmpl.Container)
	})
}
