package workflow

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/argoproj/argo-workflows/v4/persist/sqldb"
	"github.com/argoproj/argo-workflows/v4/persist/sqldb/mocks"
	workflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow"
	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned"
	v1alpha "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/server/auth"
	"github.com/argoproj/argo-workflows/v4/server/auth/types"
	"github.com/argoproj/argo-workflows/v4/server/clusterworkflowtemplate"
	sutils "github.com/argoproj/argo-workflows/v4/server/utils"
	"github.com/argoproj/argo-workflows/v4/server/workflow/store"
	"github.com/argoproj/argo-workflows/v4/server/workflowtemplate"
	"github.com/argoproj/argo-workflows/v4/util"
	"github.com/argoproj/argo-workflows/v4/util/instanceid"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/artifactrepositories"
	armocks "github.com/argoproj/argo-workflows/v4/workflow/artifactrepositories/mocks"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/creator"
)

const unlabelled = `{
  "apiVersion": "argoproj.io/v1alpha1",
  "kind": "Workflow",
  "metadata": {
    "namespace": "workflows",
    "name": "unlabelled",
    "labels": {
      "workflows.argoproj.io/phase": "Failed"
    }
  },
  "spec": {
    "entrypoint": "whalesay",
    "templates": [
      {
        "container": {
          "image": "docker/whalesay:latest"
        },
        "name": "whalesay"
      }
    ]
  },
  "status": {
    "phase": "Failed"
  }
}
`

const wf1 = `
{
    "apiVersion": "argoproj.io/v1alpha1",
    "kind": "Workflow",
    "metadata": {
        "creationTimestamp": "2019-12-13T23:36:32Z",
        "generateName": "hello-world-",
        "generation": 5,
        "labels": {
            "workflows.argoproj.io/controller-instanceid": "my-instanceid",
            "workflows.argoproj.io/completed": "true",
            "workflows.argoproj.io/phase": "Succeeded"
        },
        "name": "hello-world-9tql2",
        "namespace": "workflows",
        "resourceVersion": "53020772",
        "selfLink": "/apis/argoproj.io/v1alpha1/namespaces/workflows/workflows/hello-world-9tql2",
        "uid": "6522aff1-1e01-11ea-b443-42010aa80075"
    },
    "spec": {
        "entrypoint": "whalesay",
        "templates": [
            {
                "container": {
                    "args": [
                        "hello world"
                    ],
                    "command": [
                        "cowsay"
                    ],
                    "image": "docker/whalesay:latest",
                    "name": "",
                    "resources": {}
                },
                "inputs": {},
                "metadata": {},
                "name": "whalesay",
                "outputs": {}
            }
        ]
    },
    "status": {
        "finishedAt": "2019-12-13T23:36:40Z",
        "nodes": {
            "hello-world-9tql2": {
                "displayName": "hello-world-9tql2",
                "finishedAt": "2019-12-13T23:36:39Z",
                "id": "hello-world-9tql2",
                "name": "hello-world-9tql2",
                "phase": "Succeeded",
                "startedAt": "2019-12-13T23:36:32Z",
                "templateName": "whalesay",
                "type": "Pod"
            }
        },
        "phase": "Succeeded",
        "startedAt": "2019-12-13T23:36:32Z"
    }
}
`

const wf2 = `
{
    "apiVersion": "argoproj.io/v1alpha1",
    "kind": "Workflow",
    "metadata": {
        "creationTimestamp": "2019-12-13T19:12:55Z",
        "generateName": "hello-world-",
        "generation": 5,
        "labels": {
            "workflows.argoproj.io/controller-instanceid": "my-instanceid",
            "workflows.argoproj.io/completed": "true",
            "workflows.argoproj.io/phase": "Succeeded"
        },
        "name": "hello-world-b6h5m",
        "namespace": "workflows",
        "resourceVersion": "52919656",
        "selfLink": "/apis/argoproj.io/v1alpha1/namespaces/workflows/workflows/hello-world-b6h5m",
        "uid": "91066a6c-1ddc-11ea-b443-42010aa80074"
    },
    "spec": {

        "entrypoint": "whalesay",
        "templates": [
            {

                "container": {
                    "args": [
                        "hello world"
                    ],
                    "command": [
                        "cowsay"
                    ],
                    "image": "docker/whalesay:latest",
                    "name": "",
                    "resources": {}
                },
                "inputs": {},
                "metadata": {},
                "name": "whalesay",
                "outputs": {}
            }
        ]
    },
    "status": {
        "finishedAt": "2019-12-13T19:12:59Z",
        "nodes": {
            "hello-world-b6h5m": {
                "displayName": "hello-world-b6h5m",
                "finishedAt": "2019-12-13T19:12:58Z",
                "id": "hello-world-b6h5m",
                "name": "hello-world-b6h5m",
                "phase": "Succeeded",
                "startedAt": "2019-12-13T19:12:55Z",
                "templateName": "whalesay",
                "type": "Pod"
            }
        },
        "phase": "Succeeded",
        "startedAt": "2019-12-13T19:12:55Z"
    }
}
`

const wf3 = `
{
    "apiVersion": "argoproj.io/v1alpha1",
    "kind": "Workflow",
    "metadata": {
        "creationTimestamp": "2019-12-13T23:36:32Z",
        "generateName": "hello-world-",
        "generation": 5,
        "labels": {
            "workflows.argoproj.io/controller-instanceid": "my-instanceid",
            "workflows.argoproj.io/completed": "true",
            "workflows.argoproj.io/phase": "Succeeded"
        },
        "name": "hello-world-9tql2-test",
        "namespace": "test",
        "resourceVersion": "53020772",
        "selfLink": "/apis/argoproj.io/v1alpha1/namespaces/workflows/workflows/hello-world-9tql2",
        "uid": "6522aff1-1e01-11ea-b443-42010aa80074"
    },
    "spec": {

        "entrypoint": "whalesay",
        "templates": [
            {

                "container": {
                    "args": [
                        "hello world"
                    ],
                    "command": [
                        "cowsay"
                    ],
                    "image": "docker/whalesay:latest",
                    "name": "",
                    "resources": {}
                },
                "inputs": {},
                "metadata": {},
                "name": "whalesay",
                "outputs": {}
            }
        ]
    },
    "status": {
        "finishedAt": "2019-12-13T23:36:40Z",
        "nodes": {
            "hello-world-9tql2": {
                "displayName": "hello-world-9tql2",
                "finishedAt": "2019-12-13T23:36:39Z",
                "id": "hello-world-9tql2",
                "name": "hello-world-9tql2",
                "phase": "Succeeded",
                "startedAt": "2019-12-13T23:36:32Z",
                "templateName": "whalesay",
                "type": "Pod"
            }
        },
        "phase": "Succeeded",
        "startedAt": "2019-12-13T23:36:32Z"
    }
}
`

const wf4 = `
{
    "apiVersion": "argoproj.io/v1alpha1",
    "kind": "Workflow",
    "metadata": {
        "creationTimestamp": "2019-12-13T19:12:55Z",
        "generateName": "hello-world-",
        "generation": 5,
        "labels": {
            "workflows.argoproj.io/controller-instanceid": "my-instanceid",
            "workflows.argoproj.io/completed": "true",
            "workflows.argoproj.io/phase": "Succeeded"
        },
        "name": "hello-world-b6h5m-test",
        "namespace": "test",
        "resourceVersion": "52919656",
        "selfLink": "/apis/argoproj.io/v1alpha1/namespaces/workflows/workflows/hello-world-b6h5m",
        "uid": "91066a6c-1ddc-11ea-b443-42010aa80075"
    },
    "spec": {

        "entrypoint": "whalesay",
        "templates": [
            {

                "container": {
                    "args": [
                        "hello world"
                    ],
                    "command": [
                        "cowsay"
                    ],
                    "image": "docker/whalesay:latest",
                    "name": "",
                    "resources": {}
                },
                "inputs": {},
                "metadata": {},
                "name": "whalesay",
                "outputs": {}
            }
        ]
    },
    "status": {
        "finishedAt": "2019-12-13T19:12:59Z",
        "nodes": {
            "hello-world-b6h5m": {
                "displayName": "hello-world-b6h5m",
                "finishedAt": "2019-12-13T19:12:58Z",
                "id": "hello-world-b6h5m",
                "name": "hello-world-b6h5m",
                "phase": "Succeeded",
                "startedAt": "2019-12-13T19:12:55Z",
                "templateName": "whalesay",
                "type": "Pod"
            }
        },
        "phase": "Succeeded",
        "startedAt": "2019-12-13T19:12:55Z"
    }
}
`

const wf5 = `
{
    "apiVersion": "argoproj.io/v1alpha1",
    "kind": "Workflow",
    "metadata": {
        "creationTimestamp": "2019-12-13T23:36:32Z",
        "generateName": "hello-world-",
        "generation": 5,
        "labels": {
            "workflows.argoproj.io/controller-instanceid": "my-instanceid",
            "workflows.argoproj.io/completed": "false",
            "workflows.argoproj.io/phase": "Running"
        },
        "name": "hello-world-9tql2-run",
        "namespace": "workflows",
        "resourceVersion": "53020772",
        "selfLink": "/apis/argoproj.io/v1alpha1/namespaces/workflows/workflows/hello-world-9tql2",
        "uid": "6522aff1-1e01-11ea-b443-42010aa80073"
    },
    "spec": {

        "entrypoint": "whalesay",
        "templates": [
            {

                "container": {
                    "args": [
                        "hello world"
                    ],
                    "command": [
                        "cowsay"
                    ],
                    "image": "docker/whalesay:latest",
                    "name": "",
                    "resources": {}
                },
                "inputs": {},
                "metadata": {},
                "name": "whalesay",
                "outputs": {}
            }
        ]
    },
    "status": {
        "finishedAt": "2019-12-13T23:36:40Z",
        "nodes": {
            "hello-world-9tql2": {
                "displayName": "hello-world-9tql2-run",
                "finishedAt": "2019-12-13T23:36:39Z",
                "id": "hello-world-9tql2",
                "name": "hello-world-9tql2",
                "phase": "Running",
                "startedAt": "2019-12-13T23:36:32Z",
                "templateName": "whalesay",
                "type": "Pod"
            }
        },
        "phase": "Running",
        "startedAt": "2019-12-13T23:36:32Z"
    }
}
`

const failedWf = `
{
    "apiVersion": "argoproj.io/v1alpha1",
    "kind": "Workflow",
    "metadata": {
        "name": "failed",
        "namespace": "workflows",
        "labels": {
            "workflows.argoproj.io/controller-instanceid": "my-instanceid"
        }
    },
    "spec": {
        "entrypoint": "whalesay",
        "templates": [
            {
                "container": {
                    "image": "docker/whalesay:latest"
                },
                "name": "whalesay"
            }
        ]
    },
    "status": {
        "phase": "Failed"
    }
}
`

const workflow1 = `
{
  "namespace": "default",
  "workflow": {
    "apiVersion": "argoproj.io/v1alpha1",
    "kind": "Workflow",
    "metadata": {
	  "generateName": "hello-world-"
    },
    "spec": {
      "entrypoint": "whalesay",
      "templates": [
        {
          "name": "whalesay",
          "container": {
            "image": "docker/whalesay:latest",
            "command": [
              "cowsay"
            ],
            "args": [
              "hello world"
            ]
          }
        }
      ]
    }
  }
}
`

const workflowtmpl = `
{
  "apiVersion": "argoproj.io/v1alpha1",
  "kind": "WorkflowTemplate",
  "metadata": {
    "name": "workflow-template-whalesay-template",
    "namespace": "workflows"
  },
  "spec": {
	"workflowMetadata": {
	 "Labels": {
		"labelTest": "test"
	 },
	 "annotations": {
		"annotationTest": "test"
	 }
	},
    "entrypoint": "whalesay-template",
    "arguments": {
      "parameters": [
        {
          "name": "message"
        }
      ]
    },
    "templates": [
      {
        "name": "whalesay-template",
        "inputs": {
          "parameters": [
            {
              "name": "message"
            }
          ]
        },
        "container": {
          "image": "docker/whalesay",
          "command": [
            "cowsay"
          ],
          "args": [
            "{{inputs.parameters.message}}"
          ]
        }
      }
    ]
  }
}
`

const cronwf = `
{
  "apiVersion": "argoproj.io/v1alpha1",
  "kind": "CronWorkflow",
  "metadata": {
    "name": "hello-world",
	"namespace": "workflows"
  },
  "spec": {
    "schedules": ["* * * * *"],
    "timezone": "America/Los_Angeles",
    "startingDeadlineSeconds": 0,
    "concurrencyPolicy": "Replace",
    "successfulJobsHistoryLimit": 4,
    "failedJobsHistoryLimit": 4,
    "suspend": false,
    "workflowSpec": {
      "entrypoint": "whalesay",
      "templates": [
        {
          "name": "whalesay",
          "container": {
            "image": "docker/whalesay:latest",
            "command": [
              "cowsay"
            ],
            "args": [
              "🕓 hello world"
            ]
          }
        }
      ]
    }
  }
}
`

const clusterworkflowtmpl = `
{
  "apiVersion": "argoproj.io/v1alpha1",
  "kind": "ClusterWorkflowTemplate",
  "metadata": {
    "name": "cluster-workflow-template-whalesay-template"
  },
  "spec": {
	"workflowMetadata": {
	 "Labels": {
		"labelTest": "test"
	 },
	 "annotations": {
		"annotationTest": "test"
	 }
	},
    "entrypoint": "whalesay-template",
    "arguments": {
      "parameters": [
        {
          "name": "message",
          "value": "hello world"
        }
      ]
    },
    "templates": [
      {
        "name": "whalesay-template",
        "inputs": {
          "parameters": [
            {
              "name": "message"
            }
          ]
        },
        "container": {
          "image": "docker/whalesay",
          "command": [
            "cowsay"
          ],
          "args": [
            "{{inputs.parameters.message}}"
          ]
        }
      }
    ]
  }
}
`

const userEmailLabel = "my-sub.at.your.org"

func getWorkflowServer(t *testing.T) (workflowpkg.WorkflowServiceServer, context.Context) {
	t.Helper()
	return newWorkflowServer(t, true)
}

// newWorkflowServer builds the test server; withController also starts the simulated workflow
// controller that settles WorkflowActions.
func newWorkflowServer(t *testing.T, withController bool) (workflowpkg.WorkflowServiceServer, context.Context) {
	t.Helper()
	var unlabelledObj, wfObj1, wfObj2, wfObj3, wfObj4, wfObj5, failedWfObj v1alpha1.Workflow
	var wftmpl v1alpha1.WorkflowTemplate
	var cwfTmpl v1alpha1.ClusterWorkflowTemplate
	var cronwfObj v1alpha1.CronWorkflow

	v1alpha1.MustUnmarshal(unlabelled, &unlabelledObj)
	v1alpha1.MustUnmarshal(wf1, &wfObj1)
	v1alpha1.MustUnmarshal(wf2, &wfObj2)
	v1alpha1.MustUnmarshal(wf3, &wfObj3)
	v1alpha1.MustUnmarshal(wf4, &wfObj4)
	v1alpha1.MustUnmarshal(wf5, &wfObj5)
	v1alpha1.MustUnmarshal(failedWf, &failedWfObj)
	v1alpha1.MustUnmarshal(workflowtmpl, &wftmpl)
	v1alpha1.MustUnmarshal(cronwf, &cronwfObj)
	v1alpha1.MustUnmarshal(clusterworkflowtmpl, &cwfTmpl)

	offloadNodeStatusRepo := &mocks.OffloadNodeStatusRepo{}
	offloadNodeStatusRepo.On("IsEnabled", mock.Anything).Return(true)
	offloadNodeStatusRepo.On("List", mock.Anything).Return(map[sqldb.UUIDVersion]v1alpha1.Nodes{}, nil)

	archivedRepo := &mocks.WorkflowArchive{}

	archivedRepo.On("GetWorkflow", mock.Anything, "", "test", "hello-world-9tql2-test").Return(&v1alpha1.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "hello-world-9tql2-test", Namespace: "test"},
		Spec: v1alpha1.WorkflowSpec{
			Entrypoint: "my-entrypoint",
			Templates: []v1alpha1.Template{
				{Name: "my-entrypoint", Container: &corev1.Container{}},
			},
		},
	}, nil)
	archivedRepo.On("GetWorkflow", mock.Anything, "", "test", "archived-only").Return(&v1alpha1.Workflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "archived-only",
			Namespace: "test",
			UID:       "archived-only-uid",
			Labels:    map[string]string{common.LabelKeyControllerInstanceID: "my-instanceid"},
		},
	}, nil)
	archivedRepo.On("GetWorkflow", mock.Anything, "", "test", "not-found").Return(nil, nil)
	archivedRepo.On("GetWorkflow", mock.Anything, "", "test", "unlabelled").Return(nil, nil)
	archivedRepo.On("GetWorkflow", mock.Anything, "", "workflows", "latest").Return(nil, nil)
	archivedRepo.On("GetWorkflow", mock.Anything, "", "workflows", "hello-world-9tql2-not").Return(nil, nil)
	// Mock for UID-based lookups on archive
	archivedRepo.On("GetWorkflow", mock.Anything, "91066a6c-1ddc-11ea-b443-42010aa80099", "test", "hello-world-9tql2-test").Return(&v1alpha1.Workflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hello-world-9tql2-test",
			Namespace: "test",
			UID:       "91066a6c-1ddc-11ea-b443-42010aa80099",
			Labels: map[string]string{
				common.LabelKeyControllerInstanceID: "my-instanceid", // necessary to pass validation
			},
		},
	}, nil)
	r, err := labels.ParseToRequirements("workflows.argoproj.io/controller-instanceid=my-instanceid")
	if err != nil {
		panic(err)
	}
	archivedRepo.On("CountWorkflows", mock.Anything, sutils.ListOptions{Namespace: "workflows", LabelRequirements: r}).Return(int64(2), nil)
	archivedRepo.On("ListWorkflows", mock.Anything, sutils.ListOptions{Namespace: "workflows", Limit: -2, LabelRequirements: r}).Return(v1alpha1.Workflows{wfObj2, failedWfObj}, nil)
	archivedRepo.On("HasMoreWorkflows", mock.Anything, sutils.ListOptions{Namespace: "workflows", LabelRequirements: r}).Return(false, nil)
	archivedRepo.On("CountWorkflows", mock.Anything, sutils.ListOptions{Namespace: "test", LabelRequirements: r}).Return(int64(1), nil)
	archivedRepo.On("ListWorkflows", mock.Anything, sutils.ListOptions{Namespace: "test", Limit: -1, LabelRequirements: r}).Return(v1alpha1.Workflows{wfObj4}, nil)
	archivedRepo.On("HasMoreWorkflows", mock.Anything, sutils.ListOptions{Namespace: "test", LabelRequirements: r}).Return(false, nil)

	kubeClientSet := fake.NewClientset()
	kubeClientSet.PrependReactor("create", "selfsubjectaccessreviews", func(action ktesting.Action) (handled bool, ret runtime.Object, err error) {
		return true, &authorizationv1.SelfSubjectAccessReview{
			Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true},
		}, nil
	})
	wfClientset := v1alpha.NewClientset(&unlabelledObj, &wfObj1, &wfObj2, &wfObj3, &wfObj4, &wfObj5, &failedWfObj, &wftmpl, &cronwfObj, &cwfTmpl)
	wfClientset.PrependReactor("create", "workflows", generateNameReactor)
	wfClientset.PrependReactor("create", "workflowactions", generateNameActionReactor)
	ctx := logging.TestContext(t.Context())
	ctx = context.WithValue(context.WithValue(context.WithValue(ctx, auth.WfKey, wfClientset), auth.KubeKey, kubeClientSet), auth.ClaimsKey, &types.Claims{Claims: jwt.Claims{Subject: "my-sub"}, Email: "my-sub@your.org"})
	listOptions := &metav1.ListOptions{}
	instanceIDSvc := instanceid.NewService("my-instanceid")
	instanceIDSvc.With(listOptions)
	wfStore, err := store.NewSQLiteStore(instanceIDSvc)
	if err != nil {
		panic(err)
	}
	if err = wfStore.Add(&wfObj1); err != nil {
		panic(err)
	}
	if err = wfStore.Add(&wfObj3); err != nil {
		panic(err)
	}
	if err = wfStore.Add(&wfObj5); err != nil {
		panic(err)
	}
	namespaceAll := metav1.NamespaceAll
	wftmplStore := workflowtemplate.NewClientStore()
	cwftmplStore := clusterworkflowtemplate.NewClientStore()
	server := NewServer(ctx, instanceIDSvc, offloadNodeStatusRepo, archivedRepo, wfClientset, wfStore, wfStore, wftmplStore, cwftmplStore, nil, &namespaceAll, nil)
	if withController {
		startFakeActionController(ctx, t, wfClientset)
	}
	return server, ctx
}

// startFakeActionController simulates the workflow controller's WorkflowAction handling against
// the fake clientset: it watches actions and immediately records a terminal phase, applying the
// action's effect to the workflow the way the real controller's drain does.
func startFakeActionController(ctx context.Context, t *testing.T, clientset *v1alpha.Clientset) {
	t.Helper()
	w, err := clientset.ArgoprojV1alpha1().WorkflowActions(metav1.NamespaceAll).Watch(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		defer w.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-w.ResultChan():
				if !ok {
					return
				}
				a, ok := ev.Object.(*v1alpha1.WorkflowAction)
				if !ok || a.Status.Fulfilled() {
					continue
				}
				a = a.DeepCopy()
				wfIf := clientset.ArgoprojV1alpha1().Workflows(a.Namespace)
				wf, err := wfIf.Get(ctx, a.Spec.WorkflowRef.Name, metav1.GetOptions{})
				switch {
				case err != nil:
					a.Status = v1alpha1.WorkflowActionStatus{Phase: v1alpha1.WorkflowActionFailed, Reason: v1alpha1.WorkflowActionReasonWorkflowNotFound, Message: "workflow not found"}
				case wf.Status.Fulfilled():
					a.Status = v1alpha1.WorkflowActionStatus{Phase: v1alpha1.WorkflowActionFailed, Reason: v1alpha1.WorkflowActionReasonWorkflowCompleted, Message: "workflow is completed"}
				default:
					switch a.Spec.Action {
					case v1alpha1.ActionTypeTerminate:
						wf.Status.Shutdown = v1alpha1.ShutdownStrategyTerminate
					case v1alpha1.ActionTypeStop:
						wf.Status.Shutdown = v1alpha1.ShutdownStrategyStop
					case v1alpha1.ActionTypeSuspend:
						wf.Spec.Suspend = new(true)
						wf.Status.Suspended = true
					case v1alpha1.ActionTypeResume:
						wf.Spec.Suspend = nil
						wf.Status.Suspended = false
					}
					// the real controller copies the actor labels from the action to the workflow
					for k, v := range a.Labels {
						if k == common.LabelKeyAction || strings.HasPrefix(k, common.LabelKeyActor) {
							if wf.Labels == nil {
								wf.Labels = map[string]string{}
							}
							wf.Labels[k] = v
						}
					}
					if _, err := wfIf.Update(ctx, wf, metav1.UpdateOptions{}); err != nil {
						a.Status = v1alpha1.WorkflowActionStatus{Phase: v1alpha1.WorkflowActionFailed, Reason: v1alpha1.WorkflowActionReasonInvalidAction, Message: err.Error()}
					} else {
						a.Status = v1alpha1.WorkflowActionStatus{Phase: v1alpha1.WorkflowActionSucceeded}
					}
				}
				now := metav1.Now()
				a.Status.CompletionTime = &now
				//nolint:errcheck // best-effort in tests; assertions read the resulting state
				clientset.ArgoprojV1alpha1().WorkflowActions(a.Namespace).UpdateStatus(ctx, a, metav1.UpdateOptions{})
			}
		}
	}()
}

// generateNameActionReactor is generateNameReactor for WorkflowActions.
func generateNameActionReactor(action ktesting.Action) (handled bool, ret runtime.Object, err error) {
	a := action.(ktesting.CreateAction).GetObject().(*v1alpha1.WorkflowAction)
	if a.Name == "" && a.GenerateName != "" {
		a.Name = fmt.Sprintf("%s%s", a.GenerateName, rand.String(5))
	}
	return false, nil, nil
}

// generateNameReactor implements the logic required for the GenerateName field to work when using
// the fake client. Add it with client.PrependReactor to your fake client.
func generateNameReactor(action ktesting.Action) (handled bool, ret runtime.Object, err error) {
	wf := action.(ktesting.CreateAction).GetObject().(*v1alpha1.Workflow)
	if wf.Name == "" && wf.GenerateName != "" {
		wf.Name = fmt.Sprintf("%s%s", wf.GenerateName, rand.String(5))
	}
	return false, nil, nil
}

func getWorkflow(ctx context.Context, server workflowpkg.WorkflowServiceServer, namespace string, wfName string) (*v1alpha1.Workflow, error) {
	return server.GetWorkflow(ctx, &workflowpkg.WorkflowGetRequest{Name: wfName, Namespace: namespace})
}

func getWorkflowList(ctx context.Context, server workflowpkg.WorkflowServiceServer, namespace string) (*v1alpha1.WorkflowList, error) {
	return server.ListWorkflows(ctx, &workflowpkg.WorkflowListRequest{Namespace: namespace})
}

func TestCreateWorkflow(t *testing.T) {
	server, ctx := getWorkflowServer(t)
	var req workflowpkg.WorkflowCreateRequest
	v1alpha1.MustUnmarshal(workflow1, &req)
	wf, err := server.CreateWorkflow(ctx, &req)
	require.NoError(t, err)
	assert.NotNil(t, wf)
	assert.Contains(t, wf.Labels, common.LabelKeyControllerInstanceID)
	assert.Contains(t, wf.Labels, common.LabelKeyCreator)
	assert.Equal(t, userEmailLabel, wf.Labels[common.LabelKeyCreatorEmail])
}

type testWatchWorkflowServer struct {
	testServerStream
}

func (t testWatchWorkflowServer) Send(*workflowpkg.WorkflowWatchEvent) error {
	panic("implement me")
}

func TestWatchWorkflows(t *testing.T) {
	server, ctx := getWorkflowServer(t)
	wf := &v1alpha1.Workflow{
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowSucceeded},
	}
	v1alpha1.MustUnmarshal([]byte(wf1), &wf)
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		err := server.WatchWorkflows(&workflowpkg.WatchWorkflowsRequest{}, &testWatchWorkflowServer{testServerStream{ctx}})
		assert.NoError(t, err)
	}()
	cancel()
}

func TestWatchLatestWorkflow(t *testing.T) {
	server, ctx := getWorkflowServer(t)
	wf := &v1alpha1.Workflow{
		Status: v1alpha1.WorkflowStatus{Phase: v1alpha1.WorkflowSucceeded},
	}
	v1alpha1.MustUnmarshal([]byte(wf1), &wf)
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		err := server.WatchWorkflows(&workflowpkg.WatchWorkflowsRequest{
			ListOptions: &metav1.ListOptions{
				FieldSelector: util.GenerateFieldSelectorFromWorkflowName("@latest"),
			},
		}, &testWatchWorkflowServer{testServerStream{ctx}})
		assert.NoError(t, err)
	}()
	cancel()
}

func TestGetWorkflowWithNotFound(t *testing.T) {
	server, ctx := getWorkflowServer(t)
	t.Run("Labelled", func(t *testing.T) {
		wf, err := getWorkflow(ctx, server, "test", "not-found")
		require.Error(t, err)
		assert.Nil(t, wf)
	})
	t.Run("Unlabelled", func(t *testing.T) {
		_, err := getWorkflow(ctx, server, "test", "unlabelled")
		require.Error(t, err)
	})
}

func TestGetLatestWorkflow(t *testing.T) {
	_, ctx := getWorkflowServer(t)
	wfClient := ctx.Value(auth.WfKey).(versioned.Interface)
	wf, err := getLatestWorkflow(ctx, wfClient, "test")
	require.NoError(t, err)
	assert.Equal(t, "hello-world-9tql2-test", wf.Name)
}

func TestGetWorkflow(t *testing.T) {
	server, ctx := getWorkflowServer(t)
	s := server.(*workflowServer)
	wfClient := auth.GetWfClient(ctx)
	wf, err := s.getWorkflow(ctx, wfClient, "test", "hello-world-9tql2-test", "", metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotNil(t, wf)
	wf, err = s.getWorkflow(ctx, wfClient, "test", "hello-world-9tql2-test", "", metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotNil(t, wf)
}

func TestValidateWorkflow(t *testing.T) {
	server, ctx := getWorkflowServer(t)
	s := server.(*workflowServer)
	wfClient := auth.GetWfClient(ctx)
	wf, err := s.getWorkflow(ctx, wfClient, "test", "hello-world-9tql2-test", "", metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, s.validateWorkflow(wf))
}

func TestGetWorkflowByUID(t *testing.T) {
	server, ctx := getWorkflowServer(t)
	s := server.(*workflowServer)
	wfClient := auth.GetWfClient(ctx)

	t.Run("GetWorkflowWithValidUID", func(t *testing.T) {
		wf, err := s.getWorkflow(ctx, wfClient, "test", "hello-world-9tql2-test", "6522aff1-1e01-11ea-b443-42010aa80074", metav1.GetOptions{})
		require.NoError(t, err)
		assert.NotNil(t, wf)
		assert.Equal(t, "hello-world-9tql2-test", wf.Name)
		assert.Equal(t, "6522aff1-1e01-11ea-b443-42010aa80074", string(wf.UID))
	})

	t.Run("GetWorkflowWithUIDMatchesClusterUID", func(t *testing.T) {
		wfWithUID, err := s.getWorkflow(ctx, wfClient, "test", "hello-world-9tql2-test", "6522aff1-1e01-11ea-b443-42010aa80074", metav1.GetOptions{})
		require.NoError(t, err)
		assert.NotNil(t, wfWithUID)
		wfWithoutUID, err := s.getWorkflow(ctx, wfClient, "test", "hello-world-9tql2-test", "", metav1.GetOptions{})
		require.NoError(t, err)
		assert.NotNil(t, wfWithoutUID)
		assert.Equal(t, wfWithoutUID, wfWithUID)
	})

	t.Run("GetWorkflowWithMismatchedUID", func(t *testing.T) {
		// The cluster has uid "6522aff1-1e01-11ea-b443-42010aa80074"
		// archive has uid "91066a6c-1ddc-11ea-b443-42010aa80099"
		wf, err := s.getWorkflow(ctx, wfClient, "test", "hello-world-9tql2-test", "91066a6c-1ddc-11ea-b443-42010aa80099", metav1.GetOptions{})
		require.NoError(t, err)
		assert.NotNil(t, wf)
		assert.Equal(t, "91066a6c-1ddc-11ea-b443-42010aa80099", string(wf.UID))
	})

	t.Run("GetClusterWorkflowViaAPI", func(t *testing.T) {
		// Test the full API with UID parameter
		wf, err := server.GetWorkflow(ctx, &workflowpkg.WorkflowGetRequest{
			Name:      "hello-world-9tql2-test",
			Namespace: "test",
			Uid:       "6522aff1-1e01-11ea-b443-42010aa80074",
		})
		require.NoError(t, err)
		assert.NotNil(t, wf)
		assert.Equal(t, "hello-world-9tql2-test", wf.Name)
		assert.Equal(t, "6522aff1-1e01-11ea-b443-42010aa80074", string(wf.UID))
	})

	t.Run("GetClusterWorkflowViaAPIWithoutUID", func(t *testing.T) {
		// Test the full API without UID parameter
		wf, err := server.GetWorkflow(ctx, &workflowpkg.WorkflowGetRequest{
			Name:      "hello-world-9tql2-test",
			Namespace: "test",
			Uid:       "",
		})
		require.NoError(t, err)
		assert.NotNil(t, wf)
		assert.Equal(t, "hello-world-9tql2-test", wf.Name)
		assert.Equal(t, "6522aff1-1e01-11ea-b443-42010aa80074", string(wf.UID))
	})

	t.Run("GetArchivedWorkflowViaAPI", func(t *testing.T) {
		wf, err := server.GetWorkflow(ctx, &workflowpkg.WorkflowGetRequest{
			Name:      "hello-world-9tql2-test",
			Namespace: "test",
			Uid:       "91066a6c-1ddc-11ea-b443-42010aa80099",
		})
		require.NoError(t, err)
		assert.NotNil(t, wf)
		assert.Equal(t, "91066a6c-1ddc-11ea-b443-42010aa80099", string(wf.UID))
	})
}

func TestListWorkflow(t *testing.T) {
	server, ctx := getWorkflowServer(t)
	wfl, err := getWorkflowList(ctx, server, "workflows")
	require.NoError(t, err)
	assert.NotNil(t, wfl)
	assert.Len(t, wfl.Items, 4)
	wfl, err = getWorkflowList(ctx, server, "test")
	require.NoError(t, err)
	assert.NotNil(t, wfl)
	assert.Len(t, wfl.Items, 2)
}

func TestDeleteWorkflow(t *testing.T) {
	server, ctx := getWorkflowServer(t)
	t.Run("Labelled", func(t *testing.T) {
		delRsp, err := server.DeleteWorkflow(ctx, &workflowpkg.WorkflowDeleteRequest{Name: "hello-world-b6h5m", Namespace: "workflows"})
		require.NoError(t, err)
		assert.NotNil(t, delRsp)
	})
	t.Run("Unlabelled", func(t *testing.T) {
		_, err := server.DeleteWorkflow(ctx, &workflowpkg.WorkflowDeleteRequest{Name: "unlabelled", Namespace: "workflows"})
		require.Error(t, err)
	})
	t.Run("Latest", func(t *testing.T) {
		_, err := server.DeleteWorkflow(ctx, &workflowpkg.WorkflowDeleteRequest{Name: "@latest", Namespace: "workflows"})
		require.NoError(t, err)
	})
}

func TestRetryWorkflow(t *testing.T) {
	server, ctx := getWorkflowServer(t)
	t.Run("Labelled", func(t *testing.T) {
		retried, err := server.RetryWorkflow(ctx, &workflowpkg.WorkflowRetryRequest{Name: "failed", Namespace: "workflows"})
		require.NoError(t, err)
		assert.NotNil(t, retried)
		assert.Equal(t, string(creator.ActionRetry), retried.Labels[common.LabelKeyAction])
	})
	t.Run("Unlabelled", func(t *testing.T) {
		_, err := server.RetryWorkflow(ctx, &workflowpkg.WorkflowRetryRequest{Name: "unlabelled", Namespace: "workflows"})
		require.Error(t, err)
	})
	t.Run("Latest", func(t *testing.T) {
		_, err := server.RetryWorkflow(ctx, &workflowpkg.WorkflowRetryRequest{Name: "latest", Namespace: "workflows"})
		require.Error(t, err)
	})
}

func TestSuspendResumeWorkflow(t *testing.T) {
	server, ctx := getWorkflowServer(t)
	wf, err := server.SuspendWorkflow(ctx, &workflowpkg.WorkflowSuspendRequest{Name: "hello-world-9tql2-run", Namespace: "workflows"})
	require.NoError(t, err)
	assert.NotNil(t, wf)
	assert.True(t, wf.Status.Suspended)
	assert.Contains(t, wf.Labels, common.LabelKeyActor)
	assert.Equal(t, string(creator.ActionSuspend), wf.Labels[common.LabelKeyAction])
	assert.Equal(t, userEmailLabel, wf.Labels[common.LabelKeyActorEmail])
	wf, err = server.ResumeWorkflow(ctx, &workflowpkg.WorkflowResumeRequest{Name: wf.Name, Namespace: wf.Namespace})
	require.NoError(t, err)
	assert.NotNil(t, wf)
	assert.Contains(t, wf.Labels, common.LabelKeyActor)
	assert.Equal(t, string(creator.ActionResume), wf.Labels[common.LabelKeyAction])
	assert.Equal(t, userEmailLabel, wf.Labels[common.LabelKeyActorEmail])
	assert.Nil(t, wf.Spec.Suspend)
	assert.False(t, wf.Status.Suspended)
}

func TestActionTimesOutWithoutController(t *testing.T) {
	previous := workflowActionTimeout
	workflowActionTimeout = 200 * time.Millisecond
	t.Cleanup(func() { workflowActionTimeout = previous })
	server, ctx := newWorkflowServer(t, false)

	_, err := server.SuspendWorkflow(ctx, &workflowpkg.WorkflowSuspendRequest{Name: "hello-world-9tql2-run", Namespace: "workflows"})
	require.Error(t, err)
	assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
	assert.Contains(t, err.Error(), "recorded as WorkflowAction")

	// the request was recorded, pinned to the workflow the caller looked at, and is left for the
	// controller to apply
	wfClient := auth.GetWfClient(ctx)
	wf, err := wfClient.ArgoprojV1alpha1().Workflows("workflows").Get(ctx, "hello-world-9tql2-run", metav1.GetOptions{})
	require.NoError(t, err)
	actions, err := wfClient.ArgoprojV1alpha1().WorkflowActions("workflows").List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, actions.Items, 1)
	a := actions.Items[0]
	assert.Equal(t, v1alpha1.ActionTypeSuspend, a.Spec.Action)
	assert.Equal(t, wf.Name, a.Spec.WorkflowRef.Name)
	assert.Equal(t, wf.UID, a.Spec.WorkflowRef.UID)
	assert.False(t, a.Status.Fulfilled())
	assert.Equal(t, "my-instanceid", a.Labels[common.LabelKeyControllerInstanceID])
}

func TestStopActionCarriesRequestParameters(t *testing.T) {
	previous := workflowActionTimeout
	workflowActionTimeout = 100 * time.Millisecond
	t.Cleanup(func() { workflowActionTimeout = previous })
	server, ctx := newWorkflowServer(t, false)

	_, err := server.StopWorkflow(ctx, &workflowpkg.WorkflowStopRequest{Name: "hello-world-9tql2-run", Namespace: "workflows", Message: "enough", NodeFieldSelector: "displayName=approve"})
	require.Error(t, err)
	assert.Equal(t, codes.DeadlineExceeded, status.Code(err))

	// the simulated controller ignores the parameter blocks, so assert them on the action itself
	actions, err := auth.GetWfClient(ctx).ArgoprojV1alpha1().WorkflowActions("workflows").List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, actions.Items, 1)
	a := actions.Items[0]
	assert.Equal(t, v1alpha1.ActionTypeStop, a.Spec.Action)
	require.NotNil(t, a.Spec.Stop)
	assert.Equal(t, "enough", a.Spec.Stop.Message)
	assert.Equal(t, "displayName=approve", a.Spec.Stop.NodeFieldSelector)
	assert.Equal(t, "my-sub", a.Labels[common.LabelKeyActor])
	assert.Equal(t, string(creator.ActionStop), a.Labels[common.LabelKeyAction])
}

func TestActionCancelledByCaller(t *testing.T) {
	server, ctx := newWorkflowServer(t, false)
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	_, err := server.SuspendWorkflow(ctx, &workflowpkg.WorkflowSuspendRequest{Name: "hello-world-9tql2-run", Namespace: "workflows"})
	require.Error(t, err)
	// a caller going away is not a controller timeout
	assert.Equal(t, codes.Canceled, status.Code(err))
}

func TestActionCallerDeadline(t *testing.T) {
	server, ctx := newWorkflowServer(t, false)
	// the caller's own deadline is shorter than workflowActionTimeout
	ctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()

	_, err := server.SuspendWorkflow(ctx, &workflowpkg.WorkflowSuspendRequest{Name: "hello-world-9tql2-run", Namespace: "workflows"})
	require.Error(t, err)
	assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
	// a caller deadline is not a controller timeout
	assert.NotContains(t, err.Error(), "timed out waiting for the workflow controller")
}

func TestActionOnArchivedOnlyWorkflow(t *testing.T) {
	previous := workflowActionTimeout
	workflowActionTimeout = 100 * time.Millisecond
	t.Cleanup(func() { workflowActionTimeout = previous })
	server, ctx := newWorkflowServer(t, false)

	_, err := server.SuspendWorkflow(ctx, &workflowpkg.WorkflowSuspendRequest{Name: "archived-only", Namespace: "test"})
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, status.Code(err))

	// no action is created for a workflow the controller cannot act on
	actions, err := auth.GetWfClient(ctx).ArgoprojV1alpha1().WorkflowActions("test").List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, actions.Items)
}

func TestSuspendResumeWorkflowWithNotFound(t *testing.T) {
	server, ctx := getWorkflowServer(t)

	susWfReq := workflowpkg.WorkflowSuspendRequest{
		Name:      "hello-world-9tql2-not",
		Namespace: "workflows",
	}
	wf, err := server.SuspendWorkflow(ctx, &susWfReq)
	assert.Nil(t, wf)
	require.Error(t, err)
	rsmWfReq := workflowpkg.WorkflowResumeRequest{
		Name:      "hello-world-9tql2-not",
		Namespace: "workflows",
	}
	wf, err = server.ResumeWorkflow(ctx, &rsmWfReq)
	assert.Nil(t, wf)
	require.Error(t, err)
}

func TestTerminateWorkflow(t *testing.T) {
	server, ctx := getWorkflowServer(t)

	wf, err := getWorkflow(ctx, server, "workflows", "hello-world-9tql2-run")
	require.NoError(t, err)
	rsmWfReq := workflowpkg.WorkflowTerminateRequest{
		Name:      wf.Name,
		Namespace: wf.Namespace,
	}
	wf, err = server.TerminateWorkflow(ctx, &rsmWfReq)
	assert.NotNil(t, wf)
	assert.Equal(t, v1alpha1.ShutdownStrategyTerminate, wf.Status.Shutdown)
	assert.Contains(t, wf.Labels, common.LabelKeyActor)
	assert.Equal(t, string(creator.ActionTerminate), wf.Labels[common.LabelKeyAction])
	assert.Equal(t, userEmailLabel, wf.Labels[common.LabelKeyActorEmail])
	require.NoError(t, err)

	rsmWfReq = workflowpkg.WorkflowTerminateRequest{
		Name:      "hello-world-9tql2-not",
		Namespace: "workflows",
	}
	wf, err = server.TerminateWorkflow(ctx, &rsmWfReq)
	assert.Nil(t, wf)
	require.Error(t, err)
}

func TestStopWorkflow(t *testing.T) {
	server, ctx := getWorkflowServer(t)
	wf, err := getWorkflow(ctx, server, "workflows", "hello-world-9tql2-run")
	require.NoError(t, err)
	rsmWfReq := workflowpkg.WorkflowStopRequest{Name: wf.Name, Namespace: wf.Namespace}
	wf, err = server.StopWorkflow(ctx, &rsmWfReq)
	require.NoError(t, err)
	assert.NotNil(t, wf)
	assert.Equal(t, v1alpha1.WorkflowRunning, wf.Status.Phase)
	assert.Equal(t, v1alpha1.ShutdownStrategyStop, wf.Status.Shutdown)
	assert.Contains(t, wf.Labels, common.LabelKeyActor)
	assert.Equal(t, string(creator.ActionStop), wf.Labels[common.LabelKeyAction])
	assert.Equal(t, userEmailLabel, wf.Labels[common.LabelKeyActorEmail])
}

func TestTerminateCompletedWorkflow(t *testing.T) {
	server, ctx := getWorkflowServer(t)
	wf, err := server.TerminateWorkflow(ctx, &workflowpkg.WorkflowTerminateRequest{
		Name:      "failed",
		Namespace: "workflows",
	})
	assert.Nil(t, wf)
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
}

func TestResubmitWorkflow(t *testing.T) {
	server, ctx := getWorkflowServer(t)
	t.Run("Labelled", func(t *testing.T) {
		wf, err := server.ResubmitWorkflow(ctx, &workflowpkg.WorkflowResubmitRequest{Name: "hello-world-9tql2", Namespace: "workflows"})
		require.NoError(t, err)
		assert.NotNil(t, wf)
		assert.Contains(t, wf.Labels, common.LabelKeyCreator)
		assert.Equal(t, userEmailLabel, wf.Labels[common.LabelKeyCreatorEmail])
	})
	t.Run("Unlabelled", func(t *testing.T) {
		_, err := server.ResubmitWorkflow(ctx, &workflowpkg.WorkflowResubmitRequest{Name: "unlabelled", Namespace: "workflows"})
		require.Error(t, err)
	})
	t.Run("Latest", func(t *testing.T) {
		wf, err := server.ResubmitWorkflow(ctx, &workflowpkg.WorkflowResubmitRequest{Name: "@latest", Namespace: "workflows"})
		require.NoError(t, err)
		assert.NotNil(t, wf)
	})
}

func TestLintWorkflow(t *testing.T) {
	server, ctx := getWorkflowServer(t)
	wf := &v1alpha1.Workflow{}
	v1alpha1.MustUnmarshal(unlabelled, &wf)
	linted, err := server.LintWorkflow(ctx, &workflowpkg.WorkflowLintRequest{Workflow: wf})
	require.NoError(t, err)
	assert.NotNil(t, linted)
	assert.Contains(t, linted.Labels, common.LabelKeyControllerInstanceID)
	assert.Contains(t, linted.Labels, common.LabelKeyCreator)
}

type testPodLogsServer struct {
	testServerStream
}

func (t testPodLogsServer) Send(*workflowpkg.LogEntry) error {
	panic("implement me")
}

func TestPodLogs(t *testing.T) {
	server, ctx := getWorkflowServer(t)
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		err := server.PodLogs(&workflowpkg.WorkflowLogRequest{ //nolint:staticcheck // tests the deprecated RPC
			Name:       "hello-world-9tql2",
			Namespace:  "workflows",
			LogOptions: &corev1.PodLogOptions{},
		}, &testPodLogsServer{testServerStream{ctx}})
		assert.NoError(t, err)
	}()
	cancel()
}

func TestSubmitWorkflowFromResource(t *testing.T) {
	server, ctx := getWorkflowServer(t)
	t.Run("SubmitFromWorkflowTemplate fails if missing parameters", func(t *testing.T) {
		_, err := server.SubmitWorkflow(ctx, &workflowpkg.WorkflowSubmitRequest{
			Namespace:    "workflows",
			ResourceKind: "workflowtemplate",
			ResourceName: "workflow-template-whalesay-template",
		})
		require.EqualError(t, err, "rpc error: code = InvalidArgument desc = spec.arguments.message.value or spec.arguments.message.valueFrom is required")
	})
	t.Run("SubmitFromWorkflowTemplate", func(t *testing.T) {
		opts := v1alpha1.SubmitOpts{
			Parameters: []string{
				"message=hello",
			},
		}
		wf, err := server.SubmitWorkflow(ctx, &workflowpkg.WorkflowSubmitRequest{
			Namespace:     "workflows",
			ResourceKind:  "workflowtemplate",
			ResourceName:  "workflow-template-whalesay-template",
			SubmitOptions: &opts,
		})
		require.NoError(t, err)
		assert.NotNil(t, wf)
		assert.Contains(t, wf.Labels, common.LabelKeyControllerInstanceID)
		assert.Contains(t, wf.Labels, common.LabelKeyCreator)
		assert.Equal(t, userEmailLabel, wf.Labels[common.LabelKeyCreatorEmail])
	})
	t.Run("SubmitFromCronWorkflow", func(t *testing.T) {
		wf, err := server.SubmitWorkflow(ctx, &workflowpkg.WorkflowSubmitRequest{
			Namespace:    "workflows",
			ResourceKind: "cronworkflow",
			ResourceName: "hello-world",
		})
		require.NoError(t, err)
		assert.NotNil(t, wf)
		assert.Contains(t, wf.Labels, common.LabelKeyControllerInstanceID)
		assert.Contains(t, wf.Labels, common.LabelKeyCreator)
		assert.Equal(t, userEmailLabel, wf.Labels[common.LabelKeyCreatorEmail])
	})
	t.Run("SubmitFromClusterWorkflowTemplate", func(t *testing.T) {
		wf, err := server.SubmitWorkflow(ctx, &workflowpkg.WorkflowSubmitRequest{
			Namespace:    "workflows",
			ResourceKind: "ClusterWorkflowTemplate",
			ResourceName: "cluster-workflow-template-whalesay-template",
		})
		require.NoError(t, err)
		assert.NotNil(t, wf)
		assert.Contains(t, wf.Labels, common.LabelKeyControllerInstanceID)
		assert.Contains(t, wf.Labels, common.LabelKeyCreator)
		assert.Equal(t, userEmailLabel, wf.Labels[common.LabelKeyCreatorEmail])
	})
}

// TestSubmitWorkflowWithArtifactOverride tests artifact override functionality during workflow submission
func TestSubmitWorkflowWithArtifactOverride(t *testing.T) {
	// WorkflowTemplate with artifact in arguments (has full location)
	wftWithArtifact := &v1alpha1.WorkflowTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test-ns",
			Name:      "wft-with-artifact",
			Labels:    map[string]string{common.LabelKeyControllerInstanceID: "my-instanceid"},
		},
		Spec: v1alpha1.WorkflowSpec{
			Entrypoint: "main",
			Arguments: v1alpha1.Arguments{
				Artifacts: []v1alpha1.Artifact{
					{
						Name: "input-artifact",
						ArtifactLocation: v1alpha1.ArtifactLocation{
							S3: &v1alpha1.S3Artifact{
								S3Bucket: v1alpha1.S3Bucket{
									Endpoint: "s3.amazonaws.com",
									Bucket:   "my-bucket",
								},
								Key: "original/key.zip",
							},
						},
					},
				},
			},
			Templates: []v1alpha1.Template{
				{
					Name: "main",
					Container: &corev1.Container{
						Image:   "alpine",
						Command: []string{"cat"},
						Args:    []string{"/tmp/input"},
					},
					Inputs: v1alpha1.Inputs{
						Artifacts: v1alpha1.Artifacts{
							{
								Name: "input-artifact",
								Path: "/tmp/input",
							},
						},
					},
				},
			},
		},
	}

	// WorkflowTemplate without location (relies on default repository)
	wftNoLocation := &v1alpha1.WorkflowTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test-ns",
			Name:      "wft-no-location",
			Labels:    map[string]string{common.LabelKeyControllerInstanceID: "my-instanceid"},
		},
		Spec: v1alpha1.WorkflowSpec{
			Entrypoint: "main",
			Arguments: v1alpha1.Arguments{
				Artifacts: []v1alpha1.Artifact{
					{
						Name: "input-artifact",
						// No ArtifactLocation - relies on default repository
					},
				},
			},
			Templates: []v1alpha1.Template{
				{
					Name: "main",
					Container: &corev1.Container{
						Image:   "alpine",
						Command: []string{"cat"},
						Args:    []string{"/tmp/input"},
					},
					Inputs: v1alpha1.Inputs{
						Artifacts: v1alpha1.Artifacts{
							{
								Name: "input-artifact",
								Path: "/tmp/input",
							},
						},
					},
				},
			},
		},
	}

	t.Run("Override artifact key with full location in template", func(t *testing.T) {
		server, ctx := getWorkflowServerWithArtifacts(t, wftWithArtifact, nil)

		wf, err := server.SubmitWorkflow(ctx, &workflowpkg.WorkflowSubmitRequest{
			Namespace:    "test-ns",
			ResourceKind: "WorkflowTemplate",
			ResourceName: "wft-with-artifact",
			SubmitOptions: &v1alpha1.SubmitOpts{
				Artifacts: []string{"input-artifact=uploads/test-ns/12345678-1234-4234-8234-123456789012/uploaded-file.zip"},
			},
		})
		require.NoError(t, err)
		assert.NotNil(t, wf)

		// Verify artifact key was overridden
		require.Len(t, wf.Spec.Arguments.Artifacts, 1)
		key, err := wf.Spec.Arguments.Artifacts[0].GetKey()
		require.NoError(t, err)
		assert.Equal(t, "uploads/test-ns/12345678-1234-4234-8234-123456789012/uploaded-file.zip", key)

		// Verify original location settings are preserved
		assert.Equal(t, "s3.amazonaws.com", wf.Spec.Arguments.Artifacts[0].S3.Endpoint)
		assert.Equal(t, "my-bucket", wf.Spec.Arguments.Artifacts[0].S3.Bucket)
	})

	t.Run("Override artifact key with default repository resolution", func(t *testing.T) {
		artifactRepo := &v1alpha1.ArtifactRepository{
			S3: &v1alpha1.S3ArtifactRepository{
				S3Bucket: v1alpha1.S3Bucket{
					Endpoint: "default-endpoint",
					Bucket:   "default-bucket",
				},
			},
		}
		server, ctx := getWorkflowServerWithArtifacts(t, wftNoLocation, artifactRepo)

		wf, err := server.SubmitWorkflow(ctx, &workflowpkg.WorkflowSubmitRequest{
			Namespace:    "test-ns",
			ResourceKind: "WorkflowTemplate",
			ResourceName: "wft-no-location",
			SubmitOptions: &v1alpha1.SubmitOpts{
				Artifacts: []string{"input-artifact=uploads/test-ns/87654321-4321-4321-8321-210987654321/uploaded-file.zip"},
			},
		})
		require.NoError(t, err)
		assert.NotNil(t, wf)

		// Verify artifact key was overridden
		require.Len(t, wf.Spec.Arguments.Artifacts, 1)
		key, err := wf.Spec.Arguments.Artifacts[0].GetKey()
		require.NoError(t, err)
		assert.Equal(t, "uploads/test-ns/87654321-4321-4321-8321-210987654321/uploaded-file.zip", key)

		// Verify location was resolved from default repository
		assert.Equal(t, "default-endpoint", wf.Spec.Arguments.Artifacts[0].S3.Endpoint)
		assert.Equal(t, "default-bucket", wf.Spec.Arguments.Artifacts[0].S3.Bucket)
	})

	t.Run("Submit without artifact override", func(t *testing.T) {
		server, ctx := getWorkflowServerWithArtifacts(t, wftWithArtifact, nil)

		wf, err := server.SubmitWorkflow(ctx, &workflowpkg.WorkflowSubmitRequest{
			Namespace:    "test-ns",
			ResourceKind: "WorkflowTemplate",
			ResourceName: "wft-with-artifact",
		})
		require.NoError(t, err)
		assert.NotNil(t, wf)

		// Artifact override processing should not happen - artifacts will be empty
		// because workflowTemplateRef is used and no override was provided
		assert.Empty(t, wf.Spec.Arguments.Artifacts)
	})

	for name, key := range map[string]string{
		"traversal":               "uploads/test-ns/12345678-1234-4234-8234-123456789012/../../../etc/passwd",
		"wrong namespace":         "uploads/other-ns/12345678-1234-4234-8234-123456789012/file.zip",
		"bad uuid segment":        "uploads/test-ns/not-a-uuid/file.zip",
		"missing uploads/ prefix": "some/other/key/file.zip",
	} {
		t.Run("Reject override with "+name, func(t *testing.T) {
			server, ctx := getWorkflowServerWithArtifacts(t, wftWithArtifact, nil)

			_, err := server.SubmitWorkflow(ctx, &workflowpkg.WorkflowSubmitRequest{
				Namespace:    "test-ns",
				ResourceKind: "WorkflowTemplate",
				ResourceName: "wft-with-artifact",
				SubmitOptions: &v1alpha1.SubmitOpts{
					Artifacts: []string{"input-artifact=" + key},
				},
			})
			require.Error(t, err)
			assert.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}

// TestSubmitWorkflowWithArtifactOverride_ClusterScope tests that submitting a workflow
// from a ClusterWorkflowTemplate resolves the template artifacts via the cluster-scoped
// client (not the namespace-scoped one) and applies the override the same way.
func TestSubmitWorkflowWithArtifactOverride_ClusterScope(t *testing.T) {
	cwftWithArtifact := &v1alpha1.ClusterWorkflowTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "cwft-with-artifact",
			Labels: map[string]string{common.LabelKeyControllerInstanceID: "my-instanceid"},
		},
		Spec: v1alpha1.WorkflowSpec{
			Entrypoint: "main",
			Arguments: v1alpha1.Arguments{
				Artifacts: []v1alpha1.Artifact{
					{
						Name: "input-artifact",
						ArtifactLocation: v1alpha1.ArtifactLocation{
							S3: &v1alpha1.S3Artifact{
								S3Bucket: v1alpha1.S3Bucket{
									Endpoint: "s3.amazonaws.com",
									Bucket:   "my-bucket",
								},
								Key: "original/key.zip",
							},
						},
					},
				},
			},
			Templates: []v1alpha1.Template{
				{
					Name: "main",
					Container: &corev1.Container{
						Image:   "alpine",
						Command: []string{"cat"},
						Args:    []string{"/tmp/input"},
					},
					Inputs: v1alpha1.Inputs{
						Artifacts: v1alpha1.Artifacts{
							{Name: "input-artifact", Path: "/tmp/input"},
						},
					},
				},
			},
		},
	}

	server, ctx := getWorkflowServerWithArtifacts(t, cwftWithArtifact, nil)

	wf, err := server.SubmitWorkflow(ctx, &workflowpkg.WorkflowSubmitRequest{
		Namespace:    "test-ns",
		ResourceKind: "ClusterWorkflowTemplate",
		ResourceName: "cwft-with-artifact",
		SubmitOptions: &v1alpha1.SubmitOpts{
			Artifacts: []string{"input-artifact=uploads/test-ns/12345678-1234-4234-8234-123456789012/uploaded-file.zip"},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, wf)

	// Cluster-scoped template artifact should be copied into the workflow with its key overridden
	// and its non-key S3 location fields (endpoint, bucket) preserved.
	require.Len(t, wf.Spec.Arguments.Artifacts, 1)
	key, err := wf.Spec.Arguments.Artifacts[0].GetKey()
	require.NoError(t, err)
	assert.Equal(t, "uploads/test-ns/12345678-1234-4234-8234-123456789012/uploaded-file.zip", key)
	assert.Equal(t, "s3.amazonaws.com", wf.Spec.Arguments.Artifacts[0].S3.Endpoint)
	assert.Equal(t, "my-bucket", wf.Spec.Arguments.Artifacts[0].S3.Bucket)
}

// TestSubmitWorkflowWithArtifactOverride_MalformedOverride tests that malformed
// SubmitOpts.Artifacts entries (missing `=`, empty name, empty key) are rejected
// with codes.InvalidArgument by the ParseArtifactOverrides fail-fast semantics.
func TestSubmitWorkflowWithArtifactOverride_MalformedOverride(t *testing.T) {
	wftWithArtifact := &v1alpha1.WorkflowTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test-ns",
			Name:      "wft-with-artifact",
			Labels:    map[string]string{common.LabelKeyControllerInstanceID: "my-instanceid"},
		},
		Spec: v1alpha1.WorkflowSpec{
			Entrypoint: "main",
			Arguments: v1alpha1.Arguments{
				Artifacts: []v1alpha1.Artifact{
					{
						Name: "input-artifact",
						ArtifactLocation: v1alpha1.ArtifactLocation{
							S3: &v1alpha1.S3Artifact{
								S3Bucket: v1alpha1.S3Bucket{Endpoint: "s3.amazonaws.com", Bucket: "my-bucket"},
								Key:      "original/key.zip",
							},
						},
					},
				},
			},
			Templates: []v1alpha1.Template{
				{
					Name:      "main",
					Container: &corev1.Container{Image: "alpine", Command: []string{"cat"}, Args: []string{"/tmp/input"}},
					Inputs:    v1alpha1.Inputs{Artifacts: v1alpha1.Artifacts{{Name: "input-artifact", Path: "/tmp/input"}}},
				},
			},
		},
	}

	// Each entry is a single malformed value that should trip ParseArtifactOverrides fail-fast.
	for name, override := range map[string]string{
		"no equals sign": "input-artifact",
		"empty name":     "=uploads/test-ns/12345678-1234-4234-8234-123456789012/file.zip",
		"empty key":      "input-artifact=",
	} {
		t.Run(name, func(t *testing.T) {
			server, ctx := getWorkflowServerWithArtifacts(t, wftWithArtifact, nil)

			_, err := server.SubmitWorkflow(ctx, &workflowpkg.WorkflowSubmitRequest{
				Namespace:    "test-ns",
				ResourceKind: "WorkflowTemplate",
				ResourceName: "wft-with-artifact",
				SubmitOptions: &v1alpha1.SubmitOpts{
					Artifacts: []string{override},
				},
			})
			require.Error(t, err)
			assert.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}

// TestSubmitWorkflowWithArtifactOverride_OtherInstanceRejected tests that the artifact-override
// path does not copy artifact config from a WorkflowTemplate managed by a different Argo Server
// instance. The override branch Gets the template via the raw client, bypassing the
// instance-ID-filtered store, so it must enforce the instance-ID boundary itself and return
// NotFound for a template labeled with another instance ID.
func TestSubmitWorkflowWithArtifactOverride_OtherInstanceRejected(t *testing.T) {
	wftOtherInstance := &v1alpha1.WorkflowTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test-ns",
			Name:      "wft-with-artifact",
			Labels:    map[string]string{common.LabelKeyControllerInstanceID: "other-instanceid"},
		},
		Spec: v1alpha1.WorkflowSpec{
			Entrypoint: "main",
			Arguments: v1alpha1.Arguments{
				Artifacts: []v1alpha1.Artifact{
					{
						Name: "input-artifact",
						ArtifactLocation: v1alpha1.ArtifactLocation{
							S3: &v1alpha1.S3Artifact{
								S3Bucket: v1alpha1.S3Bucket{Endpoint: "s3.amazonaws.com", Bucket: "other-bucket"},
								Key:      "original/key.zip",
							},
						},
					},
				},
			},
			Templates: []v1alpha1.Template{
				{
					Name:      "main",
					Container: &corev1.Container{Image: "alpine", Command: []string{"cat"}, Args: []string{"/tmp/input"}},
					Inputs:    v1alpha1.Inputs{Artifacts: v1alpha1.Artifacts{{Name: "input-artifact", Path: "/tmp/input"}}},
				},
			},
		},
	}

	server, ctx := getWorkflowServerWithArtifacts(t, wftOtherInstance, nil)

	_, err := server.SubmitWorkflow(ctx, &workflowpkg.WorkflowSubmitRequest{
		Namespace:    "test-ns",
		ResourceKind: "WorkflowTemplate",
		ResourceName: "wft-with-artifact",
		SubmitOptions: &v1alpha1.SubmitOpts{
			Artifacts: []string{"input-artifact=uploads/test-ns/12345678-1234-4234-8234-123456789012/uploaded-file.zip"},
		},
	})
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, status.Code(err))
}

// TestSubmitWorkflowWithArtifactOverride_UnmatchedRejected tests that an override whose
// name matches no template artifact is rejected with InvalidArgument instead of being
// silently dropped (which would run the workflow with the template's default key after the
// UI reported the upload as successful).
func TestSubmitWorkflowWithArtifactOverride_UnmatchedRejected(t *testing.T) {
	wftWithArtifact := &v1alpha1.WorkflowTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test-ns",
			Name:      "wft-with-artifact",
			Labels:    map[string]string{common.LabelKeyControllerInstanceID: "my-instanceid"},
		},
		Spec: v1alpha1.WorkflowSpec{
			Entrypoint: "main",
			Arguments: v1alpha1.Arguments{
				Artifacts: []v1alpha1.Artifact{
					{
						Name: "input-artifact",
						ArtifactLocation: v1alpha1.ArtifactLocation{
							S3: &v1alpha1.S3Artifact{
								S3Bucket: v1alpha1.S3Bucket{Endpoint: "s3.amazonaws.com", Bucket: "my-bucket"},
								Key:      "original/key.zip",
							},
						},
					},
				},
			},
			Templates: []v1alpha1.Template{
				{
					Name:      "main",
					Container: &corev1.Container{Image: "alpine", Command: []string{"cat"}, Args: []string{"/tmp/input"}},
					Inputs:    v1alpha1.Inputs{Artifacts: v1alpha1.Artifacts{{Name: "input-artifact", Path: "/tmp/input"}}},
				},
			},
		},
	}

	server, ctx := getWorkflowServerWithArtifacts(t, wftWithArtifact, nil)

	_, err := server.SubmitWorkflow(ctx, &workflowpkg.WorkflowSubmitRequest{
		Namespace:    "test-ns",
		ResourceKind: "WorkflowTemplate",
		ResourceName: "wft-with-artifact",
		SubmitOptions: &v1alpha1.SubmitOpts{
			Artifacts: []string{"wrong-name=uploads/test-ns/12345678-1234-4234-8234-123456789012/uploaded-file.zip"},
		},
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

// getWorkflowServerWithArtifacts creates a workflow server with artifact support for testing.
// Pass either a *v1alpha1.WorkflowTemplate or *v1alpha1.ClusterWorkflowTemplate (or both)
// so the same helper can back namespaced- and cluster-scoped tests.
func getWorkflowServerWithArtifacts(t *testing.T, template runtime.Object, defaultRepo *v1alpha1.ArtifactRepository) (workflowpkg.WorkflowServiceServer, context.Context) {
	t.Helper()

	offloadNodeStatusRepo := &mocks.OffloadNodeStatusRepo{}
	offloadNodeStatusRepo.On("IsEnabled", mock.Anything).Return(true)
	offloadNodeStatusRepo.On("List", mock.Anything).Return(map[sqldb.UUIDVersion]v1alpha1.Nodes{}, nil)

	archivedRepo := &mocks.WorkflowArchive{}

	kubeClientSet := fake.NewSimpleClientset()
	kubeClientSet.PrependReactor("create", "selfsubjectaccessreviews", func(action ktesting.Action) (handled bool, ret runtime.Object, err error) {
		return true, &authorizationv1.SelfSubjectAccessReview{
			Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true},
		}, nil
	})

	wfClientset := v1alpha.NewClientset(template)
	wfClientset.PrependReactor("create", "workflows", generateNameReactor)

	ctx := logging.TestContext(t.Context())
	ctx = context.WithValue(ctx, auth.WfKey, wfClientset)
	ctx = context.WithValue(ctx, auth.KubeKey, kubeClientSet)
	ctx = context.WithValue(ctx, auth.ClaimsKey, &types.Claims{Claims: jwt.Claims{Subject: "my-sub"}})

	wfStore, err := store.NewSQLiteStore(instanceid.NewService("my-instanceid"))
	require.NoError(t, err)

	wftmplStore := workflowtemplate.NewClientStore()
	cwftmplStore := clusterworkflowtemplate.NewClientStore()

	var artifactRepos artifactrepositories.Interface
	if defaultRepo != nil {
		artifactRepos = armocks.DummyArtifactRepositories(defaultRepo)
	}

	namespaceAll := metav1.NamespaceAll
	server := NewServer(ctx, instanceid.NewService("my-instanceid"), offloadNodeStatusRepo, archivedRepo, wfClientset, wfStore, wfStore, wftmplStore, cwftmplStore, nil, &namespaceAll, artifactRepos)

	return server, ctx
}
