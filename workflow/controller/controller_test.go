package controller

import (
	"context"
	"errors"
	"fmt"
	gosync "sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/argoproj/pkg/sync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kwait "k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"

	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/persist/sqldb"
	sqldbmocks "github.com/argoproj/argo-workflows/v4/persist/sqldb/mocks"
	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/scheme"
	wfextv "github.com/argoproj/argo-workflows/v4/pkg/client/informers/externalversions"
	envutil "github.com/argoproj/argo-workflows/v4/util/env"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/telemetry"
	armocks "github.com/argoproj/argo-workflows/v4/workflow/artifactrepositories/mocks"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	controllercache "github.com/argoproj/argo-workflows/v4/workflow/controller/cache"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/entrypoint"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/estimation"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/indexes"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/pod"
	"github.com/argoproj/argo-workflows/v4/workflow/events"
	hydratorfake "github.com/argoproj/argo-workflows/v4/workflow/hydrator/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/metrics"
	"github.com/argoproj/argo-workflows/v4/workflow/namespacedefaults"
	"github.com/argoproj/argo-workflows/v4/workflow/tracing"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
)

const helloWorldWf = "@testdata/controller/hello-world.yaml"

const fromExrpessingWf = "@testdata/controller/from-expressing.yaml"

const helloDaemonWf = "@testdata/controller/hello-daemon.yaml"

const testDefaultWf = "@testdata/controller/test-default.yaml"

const testDefaultVolumeClaimTemplateWf = "@testdata/controller/test-default-volume-claim-template.yaml"

const testDefaultWfTTL = "@testdata/controller/test-default-ttl.yaml"

const testLongArgumentsWorkflow = "@testdata/controller/test-long-arguments.yaml"

type testEventRecorderManager struct {
	eventRecorder *record.FakeRecorder
}

func (t testEventRecorderManager) Get(_ context.Context, _ string) record.EventRecorder {
	return t.eventRecorder
}

var _ events.EventRecorderManager = &testEventRecorderManager{}

var defaultServiceAccount = &apiv1.ServiceAccount{
	ObjectMeta: metav1.ObjectMeta{
		Name:      "default",
		Namespace: "default",
	},
	Secrets: []apiv1.ObjectReference{{}},
}

// test exporter extract metric values from the metrics subsystem
var testExporter *telemetry.TestMetricsExporter

// newController builds a test controller from fake API objects and configuration
// callbacks, then starts and syncs its informers. The returned cancel function
// stops background work and shuts down the workflow queue.
func newController(ctx context.Context, options ...any) (context.CancelFunc, *WorkflowController) {
	// get all the objects and add to the fake
	var objects, coreObjects []runtime.Object
	for _, opt := range options {
		switch v := opt.(type) {
		case *apiv1.ServiceAccount:
			coreObjects = append(coreObjects, v)
		case runtime.Object:
			objects = append(objects, v)
		}
	}
	wfclientset := fakewfclientset.NewClientset(objects...)
	dynamicClient := dynamicfake.NewSimpleDynamicClient(scheme.Scheme, objects...)
	informerFactory := wfextv.NewSharedInformerFactory(wfclientset, 0)
	ctx, cancel := context.WithCancel(ctx)
	kube := fake.NewClientset(coreObjects...)
	metadataScheme := metadatafake.NewTestScheme()
	if err := metav1.AddMetaToScheme(metadataScheme); err != nil {
		panic(err)
	}
	metadataClient := metadatafake.NewSimpleMetadataClient(metadataScheme)
	wfc := &WorkflowController{
		Config: config.Config{
			Images: map[string]config.Image{
				"my-image": {
					Entrypoint: []string{"my-entrypoint"},
					Cmd:        []string{"my-cmd"},
				},
				"argoproj/argosay:v2":    {Cmd: []string{""}},
				"docker/whalesay:latest": {Cmd: []string{""}},
				"busybox":                {Cmd: []string{""}},
			},
		},
		artifactRepositories: armocks.DummyArtifactRepositories(&wfv1.ArtifactRepository{
			S3: &wfv1.S3ArtifactRepository{
				S3Bucket: wfv1.S3Bucket{Endpoint: "my-endpoint", Bucket: "my-bucket"},
			},
		}),
		cliExecutorLogFormat:       "text",
		kubeclientset:              kube,
		dynamicInterface:           dynamicClient,
		metadataInterface:          metadataClient,
		wfclientset:                wfclientset,
		workflowKeyLock:            sync.NewKeyLock(),
		wfArchive:                  sqldb.NullWorkflowArchive,
		hydrator:                   hydratorfake.Noop,
		estimatorFactory:           estimation.DummyEstimatorFactory,
		eventRecorderManager:       &testEventRecorderManager{eventRecorder: record.NewFakeRecorder(64)},
		archiveLabelSelector:       labels.Everything(),
		cacheFactory:               controllercache.NewCacheFactory(kube, "default"),
		progressPatchTickDuration:  envutil.LookupEnvDurationOr(ctx, common.EnvVarProgressPatchTickDuration, 1*time.Minute),
		progressFileTickDuration:   envutil.LookupEnvDurationOr(ctx, common.EnvVarProgressFileTickDuration, 3*time.Second),
		maxStackDepth:              maxAllowedStackDepth,
		indexWorkflowSemaphoreKeys: true,
		cacheGCPeriod:              0,
		semaphoreNotifyDelay:       time.Second,
		gcAfterNotHitDuration:      30 * time.Second,
		healthzAge:                 5 * time.Minute,
		maxOperationTime:           30 * time.Second,
		requeueTime:                10 * time.Second,
		completionDutyCyclePercent: 20,
		lastWrittenVersions: lastWrittenVersions{
			versions: make(map[types.UID]lastWrittenVersion),
		},
		enableWorkflowLevelExecutorPlugins: true,
	}

	wfc.namespaceDefaults = namespacedefaults.New(func() cache.Indexer {
		if wfc.typedConfigMapInformer == nil {
			return nil
		}
		return wfc.typedConfigMapInformer.GetIndexer()
	}, indexes.ConfigMapLabelsIndex)

	for _, opt := range options {
		// any post-processing
		if v, ok := opt.(func(workflowController *WorkflowController)); ok {
			v(wfc)
		}
	}

	// always compare to NewWorkflowController to see what this block of code should be doing
	{
		wfc.metrics, testExporter, _ = metrics.CreateDefaultTestMetrics(ctx)
		wfc.entrypoint = entrypoint.New(kube, wfc.Config.Images)
		wfc.wfQueue = workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
		wfc.wfArchiveQueue = workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
		wfc.throttler = wfc.newThrottler()
		wfc.rateLimiter = wfc.newRateLimiter()
	}
	wfc.tracing, _ = tracing.New(ctx, telemetry.TestScopeName)

	// always compare to WorkflowController.Run to see what this block of code should be doing
	{
		wfc.wfInformer = util.NewWorkflowInformer(ctx, dynamicClient, "", 0, wfc.tweakListRequestListOptions, wfc.tweakWatchRequestListOptions, newIndexers(wfc.indexWorkflowSemaphoreKeys))
		wfc.wfTaskSetInformer = informerFactory.Argoproj().V1alpha1().WorkflowTaskSets()
		wfc.artGCTaskInformer = informerFactory.Argoproj().V1alpha1().WorkflowArtifactGCTasks()
		wfc.taskResultInformer = wfc.newWorkflowTaskResultInformer(ctx)
		wfc.wftmplInformer = informerFactory.Argoproj().V1alpha1().WorkflowTemplates()
		_ = wfc.addWorkflowInformerHandlers(ctx)
		wfc.PodController = pod.NewController(ctx, &wfc.Config, wfc.restConfig, "", wfc.kubeclientset, wfc.wfInformer, wfc.metrics,
			wfc.enqueueWfFromPodLabel)

		wfc.typedConfigMapInformer = wfc.newTypedConfigMapInformer(ctx)
		wfc.createSynchronizationManager(ctx)
		_ = wfc.initManagers(ctx)

		go wfc.wfInformer.Run(ctx.Done())
		go wfc.wftmplInformer.Informer().Run(ctx.Done())
		go wfc.PodController.Run(ctx, 0) // Zero workers so we can manually process next item
		go wfc.wfTaskSetInformer.Informer().Run(ctx.Done())
		go wfc.artGCTaskInformer.Informer().Run(ctx.Done())
		go wfc.taskResultInformer.Run(ctx.Done())
		wfc.cwftmplInformer = informerFactory.Argoproj().V1alpha1().ClusterWorkflowTemplates()
		go wfc.cwftmplInformer.Informer().Run(ctx.Done())
		go wfc.typedConfigMapInformer.Run(ctx.Done())
		// wfc.waitForCacheSync() takes minimum 100ms, we can be faster
		for _, c := range []cache.SharedIndexInformer{
			wfc.wfInformer,
			wfc.wftmplInformer.Informer(),
			wfc.PodController.TestingPodInformer(),
			wfc.cwftmplInformer.Informer(),
			wfc.wfTaskSetInformer.Informer(),
			wfc.artGCTaskInformer.Informer(),
			wfc.taskResultInformer,
			wfc.typedConfigMapInformer,
		} {
			for !c.HasSynced() {
				time.Sleep(5 * time.Millisecond)
			}
		}
	}
	return func() {
		cancel()
		wfc.wfQueue.ShutDown()
	}, wfc
}

func newControllerWithDefaults(ctx context.Context) (context.CancelFunc, *WorkflowController) {
	cancel, controller := newController(ctx, func(controller *WorkflowController) {
		controller.Config.WorkflowDefaults = &wfv1.Workflow{
			Spec: wfv1.WorkflowSpec{HostNetwork: new(true)},
		}
	})
	return cancel, controller
}

func newControllerWithComplexDefaults(ctx context.Context) (context.CancelFunc, *WorkflowController) {
	cancel, controller := newController(ctx, func(controller *WorkflowController) {
		controller.Config.WorkflowDefaults = &wfv1.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					"annotation": "value",
				},
				Labels: map[string]string{
					"label": "value",
				},
			},
			Spec: wfv1.WorkflowSpec{
				HostNetwork:        new(true),
				Entrypoint:         "good_entrypoint",
				ServiceAccountName: "my_service_account",
				TTLStrategy: &wfv1.TTLStrategy{
					SecondsAfterCompletion: new(int32(10)),
					SecondsAfterSuccess:    new(int32(10)),
					SecondsAfterFailure:    new(int32(10)),
				},
			},
		}
	})
	return cancel, controller
}

func newControllerWithDefaultsVolumeClaimTemplate(ctx context.Context) (context.CancelFunc, *WorkflowController) {
	cancel, controller := newController(ctx, func(controller *WorkflowController) {
		controller.Config.WorkflowDefaults = &wfv1.Workflow{
			Spec: wfv1.WorkflowSpec{
				VolumeClaimTemplates: []apiv1.PersistentVolumeClaim{{
					ObjectMeta: metav1.ObjectMeta{
						Name: "workdir",
					},
					Spec: apiv1.PersistentVolumeClaimSpec{
						AccessModes: []apiv1.PersistentVolumeAccessMode{apiv1.ReadWriteOnce},
						Resources: apiv1.VolumeResourceRequirements{
							Requests: apiv1.ResourceList{
								apiv1.ResourceStorage: resource.MustParse("1Mi"),
							},
						},
						StorageClassName: new("local-path"),
					},
				}},
			},
		}
	})
	return cancel, controller
}

func unmarshalArtifact(yamlStr string) *wfv1.Artifact {
	var artifact wfv1.Artifact
	wfv1.MustUnmarshal([]byte(yamlStr), &artifact)
	return &artifact
}

func expectWorkflow(ctx context.Context, controller *WorkflowController, name string, test func(wf *wfv1.Workflow)) {
	wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows("").Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		panic(err)
	}
	test(wf)
}

func expectNamespacedWorkflow(ctx context.Context, controller *WorkflowController, namespace, name string, test func(wf *wfv1.Workflow)) {
	wf, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		panic(err)
	}
	test(wf)
}

func getPod(ctx context.Context, woc *wfOperationCtx, name string) (*apiv1.Pod, error) {
	return woc.controller.kubeclientset.CoreV1().Pods(woc.wf.Namespace).Get(ctx, name, metav1.GetOptions{})
}

func listPods(ctx context.Context, woc *wfOperationCtx) (*apiv1.PodList, error) {
	return woc.controller.kubeclientset.CoreV1().Pods(woc.wf.Namespace).List(ctx, metav1.ListOptions{})
}

type with func(pod *apiv1.Pod, woc *wfOperationCtx)

func withOutputs(ctx context.Context, outputs wfv1.Outputs) with {
	return func(pod *apiv1.Pod, woc *wfOperationCtx) {
		nodeID := woc.nodeID(pod)
		taskResult := &wfv1.WorkflowTaskResult{
			TypeMeta: metav1.TypeMeta{
				APIVersion: workflow.APIVersion,
				Kind:       workflow.WorkflowTaskResultKind,
			},
			ObjectMeta: metav1.ObjectMeta{
				Name: nodeID,
				Labels: map[string]string{
					common.LabelKeyWorkflow:               woc.wf.Name,
					common.LabelKeyReportOutputsCompleted: "true",
				},
			},
			NodeResult: wfv1.NodeResult{
				Phase:   wfv1.NodeSucceeded,
				Outputs: &outputs,
			},
		}
		created, err := woc.controller.wfclientset.ArgoprojV1alpha1().WorkflowTaskResults(woc.wf.Namespace).
			Create(
				ctx,
				taskResult,
				metav1.CreateOptions{},
			)
		if err != nil {
			panic(err)
		}
		// wait for the informer to see the task result, so the next operate() is
		// guaranteed to observe the outputs
		waitForInformer(ctx, woc.controller.taskResultInformer, created, func(any) bool { return true })
	}
}

// waitForInformer waits until the informer store contains obj (keyed by
// namespace/name) and upToDate returns true for the stored copy. Test helpers
// must not write to a running informer's store directly: the informer delivers
// watch events from the fake clientset asynchronously, so a direct store write
// races with the delivery of an earlier event, which would overwrite the store
// with a stale copy of the object. Instead, write through the fake clientset
// and use this to wait for the change to be reflected. If the informer is
// stopped (e.g. newWoc cancels the controller), no events will ever arrive and
// nothing races with us, so write the store directly.
func waitForInformer(ctx context.Context, informer cache.SharedIndexInformer, obj any, upToDate func(obj any) bool) {
	key, err := cache.MetaNamespaceKeyFunc(obj)
	if err != nil {
		panic(err)
	}
	err = kwait.PollUntilContextTimeout(ctx, time.Millisecond, 10*time.Second, true, func(context.Context) (bool, error) {
		if informer.IsStopped() {
			return true, informer.GetStore().Update(obj)
		}
		stored, exists, getErr := informer.GetStore().GetByKey(key)
		if getErr != nil || !exists {
			return false, getErr
		}
		return upToDate(stored), nil
	})
	if err != nil {
		panic(fmt.Sprintf("informer did not catch up for %q: %v", key, err))
	}
}

func withExitCode(v int32) with {
	return func(pod *apiv1.Pod, _ *wfOperationCtx) {
		for _, c := range pod.Spec.Containers {
			pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, apiv1.ContainerStatus{
				Name: c.Name,
				State: apiv1.ContainerState{
					Terminated: &apiv1.ContainerStateTerminated{
						ExitCode: v,
					},
				},
			})
		}
	}
}

// createRunningPods creates the pods that are marked as running in a given test so that they can be accessed by the
// pod assessor
func createRunningPods(ctx context.Context, woc *wfOperationCtx) {
	podcs := woc.controller.kubeclientset.CoreV1().Pods(woc.wf.GetNamespace())
	for _, node := range woc.wf.Status.Nodes {
		if node.Type == wfv1.NodeTypePod && node.Phase == wfv1.NodeRunning {
			pod, _ := podcs.Create(ctx, &apiv1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: node.ID,
					Annotations: map[string]string{
						"workflows.argoproj.io/node-name": node.Name,
					},
					Labels: map[string]string{
						"workflows.argoproj.io/workflow": woc.wf.Name,
					},
				},
				Status: apiv1.PodStatus{
					Phase: apiv1.PodRunning,
				},
			}, metav1.CreateOptions{})
			_ = woc.controller.PodController.TestingPodInformer().GetStore().Add(pod)
		}
	}
}

func syncPodsInformer(ctx context.Context, woc *wfOperationCtx, podObjs ...apiv1.Pod) {
	podcs := woc.controller.kubeclientset.CoreV1().Pods(woc.wf.GetNamespace())
	pods, err := podcs.List(ctx, metav1.ListOptions{})
	if err != nil {
		panic(err)
	}
	podObjs = append(podObjs, pods.Items...)
	for _, pod := range podObjs {
		err = woc.controller.PodController.TestingPodInformer().GetIndexer().Add(&pod)
		if err != nil {
			panic(err)
		}
	}
}

// makePodsPhase acts like a pod controller and simulates the transition of pods transitioning into a specified state
func makePodsPhase(ctx context.Context, woc *wfOperationCtx, phase apiv1.PodPhase, with ...with) {
	setPodPhases(ctx, woc, func(*wfv1.NodeStatus) apiv1.PodPhase { return phase }, with...)
}

// setPodPhases acts like a pod controller, but decides the phase per pod from the node it belongs to.
// Returning an empty phase leaves the pod alone.
func setPodPhases(ctx context.Context, woc *wfOperationCtx, decide func(node *wfv1.NodeStatus) apiv1.PodPhase, with ...with) {
	podcs := woc.controller.kubeclientset.CoreV1().Pods(woc.wf.GetNamespace())
	pods, err := podcs.List(ctx, metav1.ListOptions{})
	if err != nil {
		panic(err)
	}
	for _, pod := range pods.Items {
		nodeID := woc.nodeID(&pod)
		node := woc.wf.Status.Nodes[nodeID]
		phase := decide(&node)
		if phase == "" || pod.Status.Phase == phase {
			continue
		}
		pod.Status.Phase = phase
		if phase == apiv1.PodFailed {
			pod.Status.Message = "Pod failed"
		}
		for _, w := range with {
			w(&pod, woc)
		}
		updatedPod, err := podcs.Update(ctx, &pod, metav1.UpdateOptions{})
		if err != nil {
			panic(err)
		}
		// wait for the pod informer to deliver the update instead of writing
		// to its store directly: a direct write races with the informer's
		// async delivery of the pod's earlier create event, which would put
		// the stale pod back in the store
		waitForInformer(ctx, woc.controller.PodController.TestingPodInformer(), updatedPod, func(obj any) bool {
			return obj.(*apiv1.Pod).Status.Phase == phase
		})
		if phase == apiv1.PodSucceeded {
			woc.wf.Status.MarkTaskResultComplete(ctx, nodeID)
		}
	}
}

// forceNodePhaseForTest directly overwrites a node's phase in wf.Status.Nodes
// without going through markNodePhase. Tests use this when they need to
// simulate state transitions (e.g. demoting a retry parent from Succeeded
// back to Running, or rewinding a child between attempts) that production
// code does not perform. Production code must continue to use markNodePhase
// so the node phase SM is enforced; this helper is only for synthetic test
// setup of pre-existing recorded state.
func forceNodePhaseForTest(woc *wfOperationCtx, nodeName string, phase wfv1.NodePhase) {
	nodeID := woc.wf.NodeID(nodeName)
	node, ok := woc.wf.Status.Nodes[nodeID]
	if !ok {
		panic(fmt.Sprintf("forceNodePhaseForTest: node %q not found", nodeName))
	}
	node.Phase = phase
	woc.wf.Status.Nodes[nodeID] = node
}

func deletePods(ctx context.Context, woc *wfOperationCtx) {
	for _, obj := range woc.controller.PodController.TestingPodInformer().GetStore().List() {
		pod := obj.(*apiv1.Pod)
		err := woc.controller.kubeclientset.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{})
		if err != nil {
			panic(err)
		}
		err = woc.controller.PodController.TestingPodInformer().GetStore().Delete(obj)
		if err != nil {
			panic(err)
		}
	}
}

func TestAddingWorkflowDefaultValueIfValueNotExist(t *testing.T) {
	ans := true
	t.Run("WithoutDefaults", func(t *testing.T) {
		cancel, controller := newController(logging.TestContext(t.Context()))
		defer cancel()
		workflow := wfv1.MustUnmarshalWorkflow(helloWorldWf)
		err := controller.setWorkflowDefaults(logging.TestContext(t.Context()), workflow)
		require.NoError(t, err)
		assert.Equal(t, workflow, wfv1.MustUnmarshalWorkflow(helloWorldWf))
	})
	t.Run("WithDefaults", func(t *testing.T) {
		cancel, controller := newControllerWithDefaults(logging.TestContext(t.Context()))
		defer cancel()
		defaultWorkflowSpec := wfv1.MustUnmarshalWorkflow(helloWorldWf)
		err := controller.setWorkflowDefaults(logging.TestContext(t.Context()), defaultWorkflowSpec)
		require.NoError(t, err)
		assert.Equal(t, defaultWorkflowSpec.Spec.HostNetwork, &ans)
		assert.NotEqual(t, defaultWorkflowSpec, wfv1.MustUnmarshalWorkflow(helloWorldWf))
		assert.True(t, *defaultWorkflowSpec.Spec.HostNetwork)
	})
}

func TestAddingWorkflowDefaultComplex(t *testing.T) {
	cancel, controller := newControllerWithComplexDefaults(logging.TestContext(t.Context()))
	defer cancel()
	workflow := wfv1.MustUnmarshalWorkflow(testDefaultWf)
	var ten int32 = 10
	assert.Equal(t, "whalesay", workflow.Spec.Entrypoint)
	assert.Nil(t, workflow.Spec.TTLStrategy)
	assert.Contains(t, workflow.Labels, "foo")
	err := controller.setWorkflowDefaults(logging.TestContext(t.Context()), workflow)
	require.NoError(t, err)
	assert.NotEqual(t, workflow, wfv1.MustUnmarshalWorkflow(testDefaultWf))
	assert.Equal(t, "whalesay", workflow.Spec.Entrypoint)
	assert.Equal(t, "whalesay", workflow.Spec.ServiceAccountName)
	assert.Equal(t, *workflow.Spec.TTLStrategy.SecondsAfterFailure, ten)
	assert.Contains(t, workflow.Labels, "foo")
	assert.Contains(t, workflow.Labels, "label")
	assert.Contains(t, workflow.Annotations, "annotation")
}

func TestAddingWorkflowDefaultComplexTwo(t *testing.T) {
	cancel, controller := newControllerWithComplexDefaults(logging.TestContext(t.Context()))
	defer cancel()
	workflow := wfv1.MustUnmarshalWorkflow(testDefaultWfTTL)
	var ten int32 = 10
	var five int32 = 5
	err := controller.setWorkflowDefaults(logging.TestContext(t.Context()), workflow)
	require.NoError(t, err)
	assert.NotEqual(t, workflow, wfv1.MustUnmarshalWorkflow(testDefaultWfTTL))
	assert.Equal(t, "whalesay", workflow.Spec.Entrypoint)
	assert.Equal(t, "whalesay", workflow.Spec.ServiceAccountName)
	assert.Equal(t, *workflow.Spec.TTLStrategy.SecondsAfterCompletion, five)
	assert.Equal(t, *workflow.Spec.TTLStrategy.SecondsAfterFailure, ten)
	assert.NotContains(t, workflow.Labels, "foo")
	assert.Contains(t, workflow.Labels, "label")
	assert.Contains(t, workflow.Annotations, "annotation")
}

func TestAddingWorkflowDefaultVolumeClaimTemplate(t *testing.T) {
	cancel, controller := newControllerWithDefaultsVolumeClaimTemplate(logging.TestContext(t.Context()))
	defer cancel()
	workflow := wfv1.MustUnmarshalWorkflow(testDefaultWf)
	err := controller.setWorkflowDefaults(logging.TestContext(t.Context()), workflow)
	require.NoError(t, err)
	assert.Equal(t, workflow, wfv1.MustUnmarshalWorkflow(testDefaultVolumeClaimTemplateWf))
}

func TestNamespacedController(t *testing.T) {
	kubeClient := fake.Clientset{}
	allowed := false
	kubeClient.AddReactor("create", "selfsubjectaccessreviews", func(action k8stesting.Action) (handled bool, ret runtime.Object, err error) {
		return true, &authorizationv1.SelfSubjectAccessReview{
			Status: authorizationv1.SubjectAccessReviewStatus{Allowed: allowed},
		}, nil
	})

	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()
	controller.kubeclientset = kubernetes.Interface(&kubeClient)
	controller.cwftmplInformer = nil

	ctx := logging.TestContext(t.Context())

	controller.createClusterWorkflowTemplateInformer(ctx)
	assert.Nil(t, controller.cwftmplInformer)
}

func TestClusterController(t *testing.T) {
	kubeClient := fake.Clientset{}
	allowed := true
	kubeClient.AddReactor("create", "selfsubjectaccessreviews", func(action k8stesting.Action) (handled bool, ret runtime.Object, err error) {
		return true, &authorizationv1.SelfSubjectAccessReview{
			Status: authorizationv1.SubjectAccessReviewStatus{Allowed: allowed},
		}, nil
	})

	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()
	controller.kubeclientset = kubernetes.Interface(&kubeClient)
	controller.cwftmplInformer = nil

	ctx := logging.TestContext(t.Context())

	controller.createClusterWorkflowTemplateInformer(ctx)
	assert.NotNil(t, controller.cwftmplInformer)
}

func TestParallelism(t *testing.T) {
	for tt, f := range map[string]func(controller *WorkflowController){
		"Parallelism": func(x *WorkflowController) {
			x.Config.Parallelism = 1
		},
		"NamespaceParallelism": func(x *WorkflowController) {
			x.Config.NamespaceParallelism = 1
		},
	} {
		t.Run(tt, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			cancel, controller := newController(ctx,
				wfv1.MustUnmarshalWorkflow(`
metadata:
  name: my-wf-0
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: my-image
`),
				wfv1.MustUnmarshalWorkflow(`
metadata:
  name: my-wf-1
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: my-image
`),
				wfv1.MustUnmarshalWorkflow(`
metadata:
  name: my-wf-2
spec:
  shutdown: Terminate
  entrypoint: main
  templates:
    - name: main
      container:
        image: my-image
`),
				f,
			)
			defer cancel()

			assert.True(t, controller.processNextItem(ctx))
			assert.True(t, controller.processNextItem(ctx))
			assert.True(t, controller.processNextItem(ctx))

			expectWorkflow(ctx, controller, "my-wf-0", func(wf *wfv1.Workflow) {
				require.NotNil(t, wf)
				assert.Equal(t, wfv1.WorkflowRunning, wf.Status.Phase)
			})
			expectWorkflow(ctx, controller, "my-wf-1", func(wf *wfv1.Workflow) {
				require.NotNil(t, wf)
				assert.Equal(t, wfv1.WorkflowPending, wf.Status.Phase)
				assert.Equal(t, "Workflow processing has been postponed because too many workflows are already running", wf.Status.Message)
			})
			expectWorkflow(ctx, controller, "my-wf-2", func(wf *wfv1.Workflow) {
				require.NotNil(t, wf)
				assert.Equal(t, wfv1.WorkflowFailed, wf.Status.Phase)
			})
		})
	}
}

// A Running workflow that has been dropped from the throttler (e.g. an archive attempt
// failed mid-flight after throttler.Remove) must not be postponed by the parallelism
// limit: it must still be reconciled, or its pods are orphaned. Regression test for
// #14123; the fix from #14606 was accidentally reverted by the slog refactor (#14527).
func TestParallelismDoesNotPostponeRunningWorkflows(t *testing.T) {
	for tt, f := range map[string]func(controller *WorkflowController){
		"Parallelism": func(x *WorkflowController) {
			x.Config.Parallelism = 1
		},
		"NamespaceParallelism": func(x *WorkflowController) {
			x.Config.NamespaceParallelism = 1
		},
	} {
		t.Run(tt, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			cancel, controller := newController(ctx,
				wfv1.MustUnmarshalWorkflow(`
metadata:
  name: my-wf-0
  labels:
    workflows.argoproj.io/phase: Running
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: my-image
status:
  phase: Running
`),
				wfv1.MustUnmarshalWorkflow(`
metadata:
  name: my-wf-1
  labels:
    workflows.argoproj.io/phase: Running
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: my-image
status:
  phase: Running
`),
				f,
			)
			defer cancel()

			// Both workflows are admitted at startup by throttler.Init. Simulate my-wf-1
			// being dropped mid-life, as the archived-workflow path does.
			controller.throttler.Remove("my-wf-1")

			// my-wf-0 is still admitted and occupies the only slot.
			assert.True(t, controller.processNextItem(ctx))

			// my-wf-1 is Running but no longer admitted; it must be reconciled anyway,
			// not postponed. Reconciliation creates its entrypoint node.
			assert.True(t, controller.processNextItem(ctx))
			expectWorkflow(ctx, controller, "my-wf-1", func(wf *wfv1.Workflow) {
				require.NotNil(t, wf)
				assert.Equal(t, wfv1.WorkflowRunning, wf.Status.Phase)
				assert.NotEmpty(t, wf.Status.Nodes)
			})
		})
	}
}

func TestWorkflowController_archivedWorkflowGarbageCollector(t *testing.T) {
	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()

	controller.archivedWorkflowGarbageCollector(logging.TestContext(t.Context()))
}

func TestWorkflowController_deleteOffloadedNodesForWorkflow_InvokesDeleteIfOld(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	t.Run("MissingWorkflow", func(t *testing.T) {
		cancel, controller := newController(ctx)
		defer cancel()

		mockRepo := &sqldbmocks.OffloadNodeStatusRepo{}
		mockRepo.On("DeleteIfOld", "missing-uid", "v1").Return(nil)
		mockRepo.On("DeleteIfOld", "missing-uid", "v2").Return(nil)
		controller.offloadNodeStatusRepo = mockRepo

		err := controller.deleteOffloadedNodesForWorkflow(ctx, "missing-uid", []string{"v1", "v2"})
		require.NoError(t, err)
		mockRepo.AssertExpectations(t)
	})

	t.Run("LiveWorkflowSkipsCurrentVersion", func(t *testing.T) {
		wf := &wfv1.Workflow{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "live-wf",
				Namespace: "argo",
				UID:       "live-uid",
			},
			Status: wfv1.WorkflowStatus{
				OffloadNodeStatusVersion: "v2",
			},
		}
		cancel, controller := newController(ctx, wf)
		defer cancel()

		mockRepo := &sqldbmocks.OffloadNodeStatusRepo{}
		// v2 is live so it must NOT be deleted. Only v1 (old) should be deleted with DeleteIfOld.
		mockRepo.On("DeleteIfOld", "live-uid", "v1").Return(nil)
		controller.offloadNodeStatusRepo = mockRepo

		err := controller.deleteOffloadedNodesForWorkflow(ctx, "live-uid", []string{"v1", "v2"})
		require.NoError(t, err)
		mockRepo.AssertExpectations(t)
	})
}

// TestWorkflowController_archiveWorkflowAux_ArchivesOnce pins that a successfully
// archived workflow is written to the archive exactly once. archiveWorkflow used
// to call archiveWorkflowAux a second time on the success path, archiving every
// workflow twice.
func TestWorkflowController_archiveWorkflowAux_ArchivesOnce(t *testing.T) {
	wf := &wfv1.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "my-wf", Namespace: "argo"},
		Status:     wfv1.WorkflowStatus{Phase: wfv1.WorkflowSucceeded},
	}
	ctx := logging.TestContext(t.Context())
	archive := sqldbmocks.NewWorkflowArchive(t)
	archive.EXPECT().ArchiveWorkflow(mock.Anything, mock.Anything).Return(nil)
	cancel, controller := newController(ctx, wf, func(wfc *WorkflowController) {
		wfc.wfArchive = archive
	})
	defer cancel()

	un, err := util.ToUnstructured(wf)
	require.NoError(t, err)

	err = controller.archiveWorkflowAux(ctx, un)
	require.NoError(t, err)
	archive.AssertNumberOfCalls(t, "ArchiveWorkflow", 1)
}

// TestWorkflowController_archiveWorkflowAux_ReturnsArchiveError pins that a failed
// archive is attempted exactly once and that the error reaches the caller, so
// processNextArchiveItem can requeue it. The retry added in #15780 never fired,
// because a first-attempt failure returned nil and only the duplicate second
// attempt could surface an error.
func TestWorkflowController_archiveWorkflowAux_ReturnsArchiveError(t *testing.T) {
	wf := &wfv1.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "my-wf", Namespace: "argo"},
		Status:     wfv1.WorkflowStatus{Phase: wfv1.WorkflowSucceeded},
	}
	ctx := logging.TestContext(t.Context())
	archive := sqldbmocks.NewWorkflowArchive(t)
	// The transient failure #15780 was written for.
	deadlock := errors.New("Error 1213 (40001): Deadlock found when trying to get lock; try restarting transaction")
	archive.EXPECT().ArchiveWorkflow(mock.Anything, mock.Anything).Return(deadlock)
	cancel, controller := newController(ctx, wf, func(wfc *WorkflowController) {
		wfc.wfArchive = archive
	})
	defer cancel()

	un, err := util.ToUnstructured(wf)
	require.NoError(t, err)

	err = controller.archiveWorkflowAux(ctx, un)
	require.ErrorIs(t, err, deadlock)
	archive.AssertNumberOfCalls(t, "ArchiveWorkflow", 1)
}

// pendingArchiveWorkflow returns a completed workflow labelled the way the
// operator labels one it has queued for archiving, which is what the archive
// queue's informer filter matches on.
func pendingArchiveWorkflow() *wfv1.Workflow {
	return &wfv1.Workflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-wf",
			Namespace: "argo",
			Labels: map[string]string{
				common.LabelKeyCompleted:               "true",
				common.LabelKeyWorkflowArchivingStatus: "Pending",
			},
		},
		Status: wfv1.WorkflowStatus{Phase: wfv1.WorkflowSucceeded},
	}
}

// TestWorkflowController_processNextArchiveItem_RequeuesThenForgets pins the
// other half of that retry: a failure requeues the key rate-limited rather than
// dropping it until the controller restarts, and a later success clears the
// backoff the rate limiter recorded, so its per-key state does not accumulate.
func TestWorkflowController_processNextArchiveItem_RequeuesThenForgets(t *testing.T) {
	wf := pendingArchiveWorkflow()
	ctx := logging.TestContext(t.Context())
	archive := sqldbmocks.NewWorkflowArchive(t)
	archive.EXPECT().ArchiveWorkflow(mock.Anything, mock.Anything).
		Return(errors.New("Error 1213 (40001): Deadlock found when trying to get lock; try restarting transaction")).Once()
	archive.EXPECT().ArchiveWorkflow(mock.Anything, mock.Anything).Return(nil).Once()
	cancel, controller := newController(ctx, wf, func(wfc *WorkflowController) {
		wfc.wfArchive = archive
	})
	defer cancel()
	defer controller.wfArchiveQueue.ShutDown()

	key, err := cache.MetaNamespaceKeyFunc(wf)
	require.NoError(t, err)
	controller.wfArchiveQueue.Add(key)

	// The deadlock puts the key back on the queue instead of dropping it.
	assert.True(t, controller.processNextArchiveItem(ctx))
	assert.Equal(t, 1, controller.wfArchiveQueue.NumRequeues(key))

	// The requeued key archives cleanly, and its backoff is forgotten.
	assert.True(t, controller.processNextArchiveItem(ctx))
	assert.Equal(t, 0, controller.wfArchiveQueue.NumRequeues(key))

	// The archive is only half the work: the workflow must also be labelled, or
	// it stays Pending and is archived again on the next resync.
	got, err := controller.wfclientset.ArgoprojV1alpha1().Workflows(wf.Namespace).Get(ctx, wf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "Archived", got.Labels[common.LabelKeyWorkflowArchivingStatus])
}

// TestWorkflowController_processNextArchiveItem_RejectsStaleInformerCopy pins the
// isOutdated guard on the archive path. The label check reads the informer, so a
// copy that was Pending when written still looks Pending after the workflow has
// moved on; processNextItem rejects such copies (#15090) and this worker has to
// do the same, or an informer that regresses re-archives the workflow and
// re-patches whatever currently holds that name.
func TestWorkflowController_processNextArchiveItem_RejectsStaleInformerCopy(t *testing.T) {
	wf := pendingArchiveWorkflow()
	wf.UID = "uid-1"
	wf.ResourceVersion = "100"
	ctx := logging.TestContext(t.Context())
	archive := sqldbmocks.NewWorkflowArchive(t)
	cancel, controller := newController(ctx, wf, func(wfc *WorkflowController) {
		wfc.wfArchive = archive
	})
	defer cancel()
	defer controller.wfArchiveQueue.ShutDown()

	// The controller has already written a newer version of this workflow.
	// Recorded through the production helper rather than by writing the map:
	// newController has started the workflow informer, whose FilterFunc calls
	// recordWorkflowCompleted for a completed workflow, so an unguarded write
	// here races that goroutine. Going through the helper also keeps this
	// deterministic if the informer records resourceVersion 100 afterwards,
	// since the helper never regresses the recorded version.
	newer := wf.DeepCopy()
	newer.ResourceVersion = "200"
	controller.recordWorkflowCompleted(newer)

	key, err := cache.MetaNamespaceKeyFunc(wf)
	require.NoError(t, err)
	controller.wfArchiveQueue.Add(key)
	assert.True(t, controller.processNextArchiveItem(ctx))

	// The mock has no ArchiveWorkflow expectation, so any call fails the test.
	archive.AssertNotCalled(t, "ArchiveWorkflow")
	// Requeued rather than dropped: the workflow still needs archiving once the
	// informer catches up, and dropping it would wait for the next resync.
	assert.Equal(t, 1, controller.wfArchiveQueue.NumRequeues(key))

	// Once the informer holds a copy at least as new as the last write, the
	// same key archives normally.
	archive.EXPECT().ArchiveWorkflow(mock.Anything, mock.Anything).Return(nil).Once()
	current := wf.DeepCopy()
	current.ResourceVersion = "200"
	currentUn, err := util.ToUnstructured(current)
	require.NoError(t, err)
	require.NoError(t, controller.wfInformer.GetIndexer().Update(currentUn))
	assert.True(t, controller.processNextArchiveItem(ctx))
	archive.AssertNumberOfCalls(t, "ArchiveWorkflow", 1)
	assert.Equal(t, 0, controller.wfArchiveQueue.NumRequeues(key))
}

// TestWorkflowController_processNextArchiveItem_SkipsRetriedWorkflow pins that a
// rate-limited key is re-checked against the current object before it is
// archived. The queue holds only namespace/name, so between the failed attempt
// and the retry the workflow can be retried, which removes the archiving-status
// label and puts it back to Unknown. Archiving it then would write a running
// workflow to the archive and label it Archived. The same applies to a
// same-named workflow recreated after the original was deleted.
func TestWorkflowController_processNextArchiveItem_SkipsRetriedWorkflow(t *testing.T) {
	wf := pendingArchiveWorkflow()
	ctx := logging.TestContext(t.Context())
	archive := sqldbmocks.NewWorkflowArchive(t)
	// The only archive attempt is the first one, which fails.
	archive.EXPECT().ArchiveWorkflow(mock.Anything, mock.Anything).
		Return(errors.New("Error 1213 (40001): Deadlock found when trying to get lock; try restarting transaction")).Once()
	cancel, controller := newController(ctx, wf, func(wfc *WorkflowController) {
		wfc.wfArchive = archive
	})
	defer cancel()
	defer controller.wfArchiveQueue.ShutDown()

	key, err := cache.MetaNamespaceKeyFunc(wf)
	require.NoError(t, err)
	controller.wfArchiveQueue.Add(key)
	assert.True(t, controller.processNextArchiveItem(ctx))
	assert.Equal(t, 1, controller.wfArchiveQueue.NumRequeues(key))

	// `argo retry` on the same object: createNewRetryWorkflow drops both labels
	// and resets the phase, so the informer now holds a running workflow under
	// the key the archive queue is still holding.
	retried := wf.DeepCopy()
	delete(retried.Labels, common.LabelKeyCompleted)
	delete(retried.Labels, common.LabelKeyWorkflowArchivingStatus)
	retried.Status.Phase = wfv1.WorkflowUnknown
	retriedUn, err := util.ToUnstructured(retried)
	require.NoError(t, err)
	require.NoError(t, controller.wfInformer.GetIndexer().Update(retriedUn))

	// The delayed retry must drop the key instead of archiving the running
	// workflow, and must clear the backoff rather than requeue forever.
	assert.True(t, controller.processNextArchiveItem(ctx))
	archive.AssertNumberOfCalls(t, "ArchiveWorkflow", 1)
	assert.Equal(t, 0, controller.wfArchiveQueue.NumRequeues(key))
}

const wfWithTmplRef = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: workflow-template-hello-world
  namespace: default
spec:
  entrypoint: whalesay-template
  arguments:
    parameters:
    - name: message
      value: "test"
  workflowTemplateRef:
    name: workflow-template-whalesay-template
`

const wfTmpl = `
apiVersion: argoproj.io/v1alpha1
kind: WorkflowTemplate
metadata:
  name: workflow-template-whalesay-template
  namespace: default
spec:
  serviceAccountName: my-sa
  priority: 77
  templates:
  - name: whalesay-template
    inputs:
      parameters:
      - name: message
    container:
      image: docker/whalesay
      command: [cowsay]
      args: ["{{inputs.parameters.message}}"]
  volumes:
  - name: data
    emptyDir: {}
`

func TestCheckAndInitWorkflowTmplRef(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(wfWithTmplRef)
	wftmpl := wfv1.MustUnmarshalWorkflowTemplate(wfTmpl)
	cancel, controller := newController(logging.TestContext(t.Context()), wf, wftmpl)
	defer cancel()

	ctx := logging.TestContext(t.Context())

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	_, err := woc.setExecWorkflow(ctx)
	require.NoError(t, err)
	assert.Equal(t, wftmpl.Spec.Templates, woc.execWf.Spec.Templates)
}

const wfWithInvalidMetadataLabelsFrom = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: invalid-labels-from
spec:
  serviceAccountName: my-sa
  entrypoint: test-container
  arguments:
    parameters:
      - name: execution_label
        value: some/special/char
  workflowMetadata:
    labelsFrom:
      execution_label:
        expression: workflow.parameters.execution_label
  templates:
  - name: test-container
    container:
      image: alpine:3.23
      command: ["echo", "bye"]
`

const wfWithInvalidMetadataLabels = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: invalid-labels
spec:
  serviceAccountName: my-sa
  entrypoint: test-container
  workflowMetadata:
    labels:
      test: $INVALID
  templates:
  - name: test-container
    container:
      image: alpine:3.23
      command: ["echo", "bye"]
`

func TestInvalidWorkflowMetadata(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	wf := wfv1.MustUnmarshalWorkflow(wfWithInvalidMetadataLabelsFrom)
	cancel, controller := newController(logging.TestContext(t.Context()), wf)
	defer cancel()
	woc := newWorkflowOperationCtx(ctx, wf, controller)
	_, err := woc.setExecWorkflow(ctx)
	require.ErrorContains(t, err, "invalid label value")

	wf = wfv1.MustUnmarshalWorkflow(wfWithInvalidMetadataLabels)
	cancel, controller = newController(logging.TestContext(t.Context()), wf)
	defer cancel()
	woc = newWorkflowOperationCtx(ctx, wf, controller)
	_, err = woc.setExecWorkflow(ctx)
	require.ErrorContains(t, err, "invalid label value")
}

func TestIsArchivable(t *testing.T) {
	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()
	var lblSelector metav1.LabelSelector
	lblSelector.MatchLabels = make(map[string]string)
	lblSelector.MatchLabels["workflows.argoproj.io/archive-strategy"] = "true"

	workflow := wfv1.MustUnmarshalWorkflow(helloWorldWf)
	t.Run("EverythingSelector", func(t *testing.T) {
		controller.archiveLabelSelector = labels.Everything()
		assert.True(t, controller.isArchivable(workflow))
	})
	t.Run("NothingSelector", func(t *testing.T) {
		controller.archiveLabelSelector = labels.Nothing()
		assert.False(t, controller.isArchivable(workflow))
	})
	t.Run("ConfiguredSelector", func(t *testing.T) {
		selector, err := metav1.LabelSelectorAsSelector(&lblSelector)
		require.NoError(t, err)
		controller.archiveLabelSelector = selector
		assert.False(t, controller.isArchivable(workflow))
		workflow.Labels = make(map[string]string)
		workflow.Labels["workflows.argoproj.io/archive-strategy"] = "true"
		assert.True(t, controller.isArchivable(workflow))
	})
}

func TestReleaseAllWorkflowLocks(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	cancel, controller := newController(logging.TestContext(t.Context()))
	defer cancel()
	// The "otherObject" case this used to carry is gone: the parameter is
	// typed now, so a non-workflow cannot reach here for the function to
	// warn about. What is left is what it can still be handed.
	t.Run("nilObject", func(t *testing.T) {
		controller.releaseAllWorkflowLocks(ctx, nil)
	})
	t.Run("unStructuredObject", func(t *testing.T) {
		un := &unstructured.Unstructured{}
		controller.releaseAllWorkflowLocks(ctx, un)
	})
	t.Run("releasesAHeldSemaphore", func(t *testing.T) {
		wf := wfv1.MustUnmarshalWorkflow(wfWithSema)
		wf.Status.Synchronization = &wfv1.SynchronizationStatus{
			Semaphore: &wfv1.SemaphoreStatus{
				Holding: []wfv1.SemaphoreHolding{{
					Semaphore: "default/configmap/my-config/workflow",
					Holders:   []string{wf.Name},
				}},
			},
		}
		controller.releaseAllWorkflowLocks(ctx, unstructuredWorkflow(t, wf))
	})
}

const wfWithSema = "@testdata/controller/workflow-with-semaphore.yaml"

func TestNotifySemaphoreConfigUpdate(t *testing.T) {
	assert := assert.New(t)
	wf := wfv1.MustUnmarshalWorkflow(wfWithSema)
	wf1 := wf.DeepCopy()
	wf1.Name = "one"
	wf2 := wf.DeepCopy()
	wf2.Name = "two"
	wf2.Spec.Synchronization = nil

	cancel, controller := newController(logging.TestContext(t.Context()), wf, wf1, wf2)
	defer cancel()

	// the informer handlers enqueue asynchronously, after HasSynced flips
	require.Eventually(t, func() bool { return controller.wfQueue.Len() == 3 }, 10*time.Second, 100*time.Millisecond)

	// Remove all Wf from Worker queue
	for range 3 {
		key, _ := controller.wfQueue.Get()
		controller.wfQueue.Done(key)
		controller.wfQueue.Forget(key)
	}
	assert.Equal(0, controller.wfQueue.Len())

	ctx := logging.TestContext(t.Context())

	controller.notifySemaphoreConfigUpdate(ctx, "default", "my-config")
	require.Eventually(t, func() bool { return controller.wfQueue.Len() == 2 }, 10*time.Second, 100*time.Millisecond)
}

func TestSemaphoreConfigMapInformer(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(wfWithSema)
	otherWf := wf.DeepCopy()
	otherWf.Name = "other-wf"
	otherWf.Spec.Synchronization.Semaphores[0].ConfigMapKeyRef.Name = "other-config"
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx, wf, otherWf)
	defer cancel()

	// the informer handlers enqueue asynchronously, after HasSynced flips
	require.Eventually(t, func() bool { return controller.wfQueue.Len() == 2 }, 10*time.Second, 100*time.Millisecond)
	for range 2 {
		key, _ := controller.wfQueue.Get()
		controller.wfQueue.Done(key)
		controller.wfQueue.Forget(key)
	}

	allowSelfSubjectAccessReviews(controller.kubeclientset.(*fake.Clientset))

	// the informer is metadata-only, so it is fed PartialObjectMetadata, not full configmaps
	gvr := apiv1.SchemeGroupVersion.WithResource("configmaps")
	fakeClient := controller.metadataInterface.(*metadatafake.FakeMetadataClient)
	cm := &metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: "my-config", Namespace: "default", ResourceVersion: "1", Labels: map[string]string{"argo": "config"}},
	}
	require.NoError(t, fakeClient.Tracker().Add(cm))
	otherCM := &metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: "other-config", Namespace: "default", ResourceVersion: "1"},
	}
	require.NoError(t, fakeClient.Tracker().Add(otherCM))

	// signal once the informer's watch is established so the update below cannot race it
	watchEstablished := make(chan struct{})
	var watchOnce gosync.Once
	fakeClient.PrependWatchReactor("configmaps", func(action k8stesting.Action) (bool, watch.Interface, error) {
		w, watchErr := fakeClient.Tracker().Watch(action.GetResource(), action.GetNamespace())
		if watchErr != nil {
			return false, nil, watchErr
		}
		watchOnce.Do(func() { close(watchEstablished) })
		return true, w, nil
	})

	informer := controller.newSemaphoreConfigMapInformer(ctx)
	go informer.Run(ctx.Done())
	require.True(t, cache.WaitForCacheSync(ctx.Done(), informer.HasSynced))

	// the add events from the initial sync notify the workflows waiting on the semaphores
	require.Eventually(t, func() bool { return controller.wfQueue.Len() == 2 }, 10*time.Second, 100*time.Millisecond)
	for range 2 {
		key, _ := controller.wfQueue.Get()
		controller.wfQueue.Done(key)
		controller.wfQueue.Forget(key)
	}

	// the transform keeps only identifying metadata in the cache
	obj, exists, err := informer.GetStore().GetByKey("default/my-config")
	require.NoError(t, err)
	require.True(t, exists)
	cached, ok := obj.(*metav1.PartialObjectMetadata)
	require.True(t, ok)
	assert.Equal(t, "my-config", cached.Name)
	assert.Equal(t, "default", cached.Namespace)
	assert.Equal(t, "1", cached.ResourceVersion)
	assert.Empty(t, cached.Labels)

	select {
	case <-watchEstablished:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the informer's watch to be established")
	}
	cm.ResourceVersion = "2"
	require.NoError(t, fakeClient.Tracker().Update(gvr, cm, "default"))

	// the update event notifies only the workflow waiting on the updated semaphore
	require.Eventually(t, func() bool { return controller.wfQueue.Len() == 1 }, 10*time.Second, 100*time.Millisecond)
	key, _ := controller.wfQueue.Get()
	assert.Equal(t, "default/hello-world", key)
	controller.wfQueue.Done(key)
	controller.wfQueue.Forget(key)
}

// allowSelfSubjectAccessReviews makes the fake clientset grant all RBAC self-checks,
// which it denies by default.
func allowSelfSubjectAccessReviews(clientset *fake.Clientset) {
	clientset.PrependReactor("create", "selfsubjectaccessreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authorizationv1.SelfSubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{Allowed: true}}, nil
	})
}

// recordingConfigController is a config.Controller that counts config reloads.
type recordingConfigController struct {
	namespace string
	name      string
	reloads   atomic.Int32
}

func (c *recordingConfigController) Get(_ context.Context) (*config.Config, error) {
	c.reloads.Add(1)
	return &config.Config{}, nil
}

func (c *recordingConfigController) Parse(_ *apiv1.ConfigMap) (*config.Config, error) {
	c.reloads.Add(1)
	return &config.Config{}, nil
}

func (c *recordingConfigController) GetNamespace() string { return c.namespace }
func (c *recordingConfigController) GetName() string      { return c.name }

func TestControllerConfigMapInformer(t *testing.T) {
	ctx := logging.TestContext(t.Context())

	cc := &recordingConfigController{namespace: "default", name: "workflow-controller-configmap"}
	// a minimal controller: Run waits for the initial config reload before starting
	// anything that reads the config, so nothing else runs alongside the informer here
	controller := &WorkflowController{
		kubeclientset:    fake.NewClientset(),
		configController: cc,
	}
	allowSelfSubjectAccessReviews(controller.kubeclientset.(*fake.Clientset))

	cm := &apiv1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "workflow-controller-configmap", Namespace: "default", ResourceVersion: "1"},
	}
	_, err := controller.kubeclientset.CoreV1().ConfigMaps("default").Create(ctx, cm, metav1.CreateOptions{})
	require.NoError(t, err)

	// signal once the informer's watch is established so the update below cannot race it
	watchEstablished := make(chan struct{})
	var watchOnce gosync.Once
	fakeClient := controller.kubeclientset.(*fake.Clientset)
	fakeClient.PrependWatchReactor("configmaps", func(action k8stesting.Action) (bool, watch.Interface, error) {
		w, watchErr := fakeClient.Tracker().Watch(action.GetResource(), action.GetNamespace())
		if watchErr != nil {
			return false, nil, watchErr
		}
		watchOnce.Do(func() { close(watchEstablished) })
		return true, w, nil
	})

	informer, handlerSynced := controller.newControllerConfigMapInformer(ctx)
	go informer.Run(ctx.Done())

	// handlerSynced reports true only once the initial sync events have been delivered,
	// so the config reload that picks up edits made between the load at process start
	// and the informer starting on leadership has happened by then
	require.True(t, cache.WaitForCacheSync(ctx.Done(), handlerSynced))
	assert.Equal(t, int32(1), cc.reloads.Load())

	select {
	case <-watchEstablished:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the informer's watch to be established")
	}
	cm.ResourceVersion = "2"
	cm.Data = map[string]string{"parallelism": "42"}
	_, err = controller.kubeclientset.CoreV1().ConfigMaps("default").Update(ctx, cm, metav1.UpdateOptions{})
	require.NoError(t, err)

	// the update event reloads the config again
	require.Eventually(t, func() bool { return cc.reloads.Load() == 2 }, 10*time.Second, 100*time.Millisecond)

	// an update event with an unchanged resource version (a resync, or a no-op write)
	// must not reload; a spurious reload here fails the exact counts asserted below
	_, err = controller.kubeclientset.CoreV1().ConfigMaps("default").Update(ctx, cm, metav1.UpdateOptions{})
	require.NoError(t, err)

	// deletion also triggers a reload attempt: in production the fetch of the deleted
	// configmap fails fatally, surfacing the deletion immediately; the recording fake
	// here always succeeds, so it just counts
	require.NoError(t, controller.kubeclientset.CoreV1().ConfigMaps("default").Delete(ctx, cm.Name, metav1.DeleteOptions{}))
	require.Eventually(t, func() bool { return cc.reloads.Load() == 3 }, 10*time.Second, 100*time.Millisecond)

	// recreation reloads the config via the add event
	cm.ResourceVersion = "3"
	_, err = controller.kubeclientset.CoreV1().ConfigMaps("default").Create(ctx, cm, metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return cc.reloads.Load() == 4 }, 10*time.Second, 100*time.Millisecond)
}

// without list/watch access to configmaps the informers are skipped, rather than hanging
// startup on a list that can never succeed
func TestConfigMapInformersNoRBACAccess(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// the fake clientset denies SelfSubjectAccessReviews by default
	controller := &WorkflowController{
		kubeclientset:    fake.NewClientset(),
		configController: &recordingConfigController{namespace: "default", name: "workflow-controller-configmap"},
	}

	informer, handlerSynced := controller.newControllerConfigMapInformer(ctx)
	assert.Nil(t, informer)
	assert.Nil(t, handlerSynced)

	assert.Nil(t, controller.newSemaphoreConfigMapInformer(ctx))
}

func TestParallelismWithInitializeRunningWorkflows(t *testing.T) {
	for tt, f := range map[string]func(controller *WorkflowController){
		"Parallelism": func(x *WorkflowController) {
			x.Config.Parallelism = 1
		},
	} {
		t.Run(tt, func(t *testing.T) {
			cancel, controller := newController(logging.TestContext(t.Context()),
				wfv1.MustUnmarshalWorkflow(`
metadata:
  name: my-wf-0
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: my-image
`),
				wfv1.MustUnmarshalWorkflow(`
metadata:
  name: my-wf-1
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: my-image
`),
				wfv1.MustUnmarshalWorkflow(`
metadata:
  name: my-wf-2
  labels:
    workflows.argoproj.io/phase: Running
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: my-image
status:
  phase: Running
`),
				f,
			)
			defer cancel()

			ctx := logging.TestContext(t.Context())

			// process my-wf-0; update status to Pending
			assert.True(t, controller.processNextItem(ctx))
			expectWorkflow(ctx, controller, "my-wf-0", func(wf *wfv1.Workflow) {
				require.NotNil(t, wf)
				assert.Equal(t, wfv1.WorkflowPending, wf.Status.Phase)
				assert.Equal(t, "Workflow processing has been postponed because too many workflows are already running", wf.Status.Message)
			})

			// process my-wf-1; update status to Pending
			assert.True(t, controller.processNextItem(ctx))
			expectWorkflow(ctx, controller, "my-wf-1", func(wf *wfv1.Workflow) {
				require.NotNil(t, wf)
				assert.Equal(t, wfv1.WorkflowPending, wf.Status.Phase)
				assert.Equal(t, "Workflow processing has been postponed because too many workflows are already running", wf.Status.Message)
			})
		})
	}
}

func TestNamespaceParallelismWithInitializeRunningWorkflows(t *testing.T) {
	for tt, f := range map[string]func(controller *WorkflowController){
		"NamespaceParallelism": func(x *WorkflowController) {
			x.Config.NamespaceParallelism = 1
		},
	} {
		t.Run(tt, func(t *testing.T) {
			cancel, controller := newController(logging.TestContext(t.Context()),
				wfv1.MustUnmarshalWorkflow(`
metadata:
  name: my-ns-0-wf-0
  namespace: ns-0
  creationTimestamp: 2023-06-13T16:39:00Z
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: my-image
`),
				wfv1.MustUnmarshalWorkflow(`
metadata:
  name: my-ns-1-wf-0
  namespace: ns-1
  creationTimestamp: 2023-06-13T16:40:00Z
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: my-image
`),
				wfv1.MustUnmarshalWorkflow(`
metadata:
  name: my-ns-0-wf-1
  namespace: ns-0
  creationTimestamp: 2023-06-13T16:41:00Z
  labels:
    workflows.argoproj.io/phase: Running
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: my-image
status:
  phase: Running
`),
				wfv1.MustUnmarshalWorkflow(`
metadata:
  name: my-ns-1-wf-1
  namespace: ns-1
  creationTimestamp: 2023-06-13T16:42:00Z
  labels:
    workflows.argoproj.io/phase: Running
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: my-image
status:
  phase: Running
`),
				f,
			)
			defer cancel()

			ctx := logging.TestContext(t.Context())

			ns0PendingWfTested := false
			ns1PendingWfTested := false
			for {
				assert.True(t, controller.processNextItem(ctx))
				if !ns0PendingWfTested {
					expectNamespacedWorkflow(ctx, controller, "ns-0", "my-ns-0-wf-0", func(wf *wfv1.Workflow) {
						require.NotNil(t, wf)
						if wf.Status.Phase != "" {
							assert.Equal(t, wfv1.WorkflowPending, wf.Status.Phase)
							assert.Equal(t, "Workflow processing has been postponed because too many workflows are already running", wf.Status.Message)
							ns0PendingWfTested = true
						}
					})
				}
				if !ns1PendingWfTested {
					expectNamespacedWorkflow(ctx, controller, "ns-1", "my-ns-1-wf-0", func(wf *wfv1.Workflow) {
						require.NotNil(t, wf)
						if wf.Status.Phase != "" {
							assert.Equal(t, wfv1.WorkflowPending, wf.Status.Phase)
							assert.Equal(t, "Workflow processing has been postponed because too many workflows are already running", wf.Status.Message)
							ns1PendingWfTested = true
						}
					})
				}
				if ns0PendingWfTested && ns1PendingWfTested {
					break
				}
			}
		})
	}
}

func TestPodCleanupRetryIsReset(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(`
metadata:
  name: my-wf
  namespace: test
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: my-image
  `)
	cancel, controller := newController(logging.TestContext(t.Context()), wf)
	defer cancel()

	ctx := logging.TestContext(t.Context())
	assert.True(t, controller.processNextItem(ctx))

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)
	makePodsPhase(ctx, woc, apiv1.PodSucceeded)

	woc.operate(ctx)
	assert.True(t, controller.PodController.TestingProcessNextItem(ctx))
	assert.Equal(t, wfv1.WorkflowSucceeded, woc.wf.Status.Phase)
	podCleanupKey := "test/my-wf/labelPodCompleted"
	assert.Equal(t, 0, controller.PodController.TestingQueueNumRequeues(podCleanupKey))
}

func TestPodCleanupDeletePendingPodWhenTerminate(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(`
metadata:
  name: my-wf
  namespace: test
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: my-image
  `)
	cancel, controller := newController(logging.TestContext(t.Context()), wf)
	defer cancel()

	ctx := logging.TestContext(t.Context())
	assert.True(t, controller.processNextItem(ctx))

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)
	makePodsPhase(ctx, woc, apiv1.PodPending)
	woc.execWf.Spec.Shutdown = wfv1.ShutdownStrategyTerminate
	woc.operate(ctx)
	assert.True(t, controller.PodController.TestingProcessNextItem(ctx))
	assert.True(t, controller.PodController.TestingProcessNextItem(ctx))
	assert.True(t, controller.PodController.TestingProcessNextItem(ctx))
	assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
	pods, err := listPods(ctx, woc)
	require.NoError(t, err)
	assert.Empty(t, pods.Items)
}

func TestPendingPodWhenTerminate(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(helloWorldWf)
	wf.Spec.Shutdown = wfv1.ShutdownStrategyTerminate
	wf.Status.Phase = wfv1.WorkflowPending

	cancel, controller := newController(logging.TestContext(t.Context()), wf)
	defer cancel()

	ctx := logging.TestContext(t.Context())
	assert.True(t, controller.processNextItem(ctx))

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowFailed, woc.wf.Status.Phase)
	for _, node := range woc.wf.Status.Nodes {
		assert.Equal(t, wfv1.NodeFailed, node.Phase)
	}
}

func TestWorkflowReferItselfFromExpression(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(fromExrpessingWf)
	cancel, controller := newController(logging.TestContext(t.Context()), wf)
	defer cancel()

	ctx := logging.TestContext(t.Context())
	assert.True(t, controller.processNextItem(ctx))

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)
	makePodsPhase(ctx, woc, apiv1.PodSucceeded)

	woc.operate(ctx)
	assert.True(t, controller.PodController.TestingProcessNextItem(ctx))
	assert.Equal(t, wfv1.WorkflowSucceeded, woc.wf.Status.Phase)
}

func TestWorkflowWithLongArguments(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(testLongArgumentsWorkflow)
	cancel, controller := newController(logging.TestContext(t.Context()), wf)
	defer cancel()

	ctx := logging.TestContext(t.Context())
	assert.True(t, controller.processNextItem(ctx))

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)

	cms, err := controller.kubeclientset.CoreV1().ConfigMaps(woc.wf.ObjectMeta.Namespace).List(ctx, metav1.ListOptions{LabelSelector: common.LabelKeyWorkflow + "=" + woc.wf.Name})
	require.NoError(t, err)
	assert.Len(t, cms.Items, 1)
	assert.Contains(t, cms.Items[0].Data, common.EnvVarTemplate)

	podcs := woc.controller.kubeclientset.CoreV1().Pods(woc.wf.GetNamespace())
	pods, err := podcs.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, pods.Items, 1)
	pod := pods.Items[0]
	found := false
	for _, vol := range pod.Spec.Volumes {
		if vol.Name == "argo-env-config" {
			assert.Equal(t, cms.Items[0].Name, vol.ConfigMap.Name)
			found = true
		}
	}
	assert.True(t, found)
	makePodsPhase(ctx, woc, apiv1.PodSucceeded)

	woc.operate(ctx)
	assert.True(t, controller.PodController.TestingProcessNextItem(ctx))
	assert.Equal(t, wfv1.WorkflowSucceeded, woc.wf.Status.Phase)
}

const podSpecPatchTemplateLevelWf = `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  generateName: wf-
spec:
  entrypoint: wf
  templates:
  - name: wf
    steps:

    - - name: run-task1
        template: run-task
        arguments:
          parameters:
            - name: memreqnum
              value: '25'
            - name: memrequnit
              value: Mi
            - name: message
              value: "hello from run-task1"
  - name: run-task
    inputs:
      parameters:
        - name: memreqnum
        - name: memrequnit
        - name: message
    retryStrategy:
      limit: "2"
      retryPolicy: "Always"
      expression: 'lastRetry.status == "Error" or (lastRetry.status == "Failed" and asInt(lastRetry.exitCode) not in [1,2,127])'
    podSpecPatch: |
      containers:
      - name: main
        resources:
          requests:
            memory: "{{=(sprig.int(retries)+1)*sprig.int(inputs.parameters.memreqnum)}}{{inputs.parameters.memrequnit}}"
    container:
      image: docker/whalesay
      command: [cowsay]
      args: ["{{inputs.parameters.message}}"]
`

func TestPodSpecPatchTemplateLevel(t *testing.T) {
	wf := wfv1.MustUnmarshalWorkflow(podSpecPatchTemplateLevelWf)
	cancel, controller := newController(logging.TestContext(t.Context()), wf)
	defer cancel()

	ctx := logging.TestContext(t.Context())
	assert.True(t, controller.processNextItem(ctx))

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)
	assert.Equal(t, wfv1.WorkflowRunning, woc.wf.Status.Phase)

	podcs := woc.controller.kubeclientset.CoreV1().Pods(woc.wf.GetNamespace())
	pods, err := podcs.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, pods.Items, 1)

	pod := pods.Items[0]
	var mainContainer apiv1.Container
	for _, container := range pod.Spec.Containers {
		if container.Name == "main" {
			mainContainer = container
		}
	}
	require.NotNil(t, mainContainer)
	assert.Equal(t, "25Mi", mainContainer.Resources.Requests.Memory().String())
}

func TestIsOutdated(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()

	obj := func(uid types.UID, rv string) metav1.Object {
		return &metav1.ObjectMeta{UID: uid, ResourceVersion: rv}
	}
	assertOutdated := func(t *testing.T, wantOutdated, wantCompleted bool, wf metav1.Object) {
		t.Helper()
		outdated, completed := controller.isOutdated(ctx, wf)
		assert.Equal(t, wantOutdated, outdated, "outdated")
		assert.Equal(t, wantCompleted, completed, "completed")
	}

	// workflows the controller has never written are always processed
	assertOutdated(t, false, false, obj("wf-1", "99"))

	controller.recordWorkflowWrite(obj("wf-1", "100"))
	assertOutdated(t, true, false, obj("wf-1", "99"))
	assertOutdated(t, false, false, obj("wf-1", "100"))
	// a newer version written by another actor is not outdated
	assertOutdated(t, false, false, obj("wf-1", "101"))

	// incomparable resourceVersions must fail open and process the workflow
	assertOutdated(t, false, false, obj("wf-1", "not-a-number"))

	// stale copy of a completed workflow is rejected: regression test for
	// https://github.com/argoproj/argo-workflows/issues/16305
	controller.recordWorkflowCompleted(obj("wf-1", "110"))
	assertOutdated(t, true, true, obj("wf-1", "99"))
	// a retried workflow keeps its UID but has a newer resourceVersion
	assertOutdated(t, false, true, obj("wf-1", "120"))
	// a recreated workflow with the same name has a different UID
	assertOutdated(t, false, false, obj("wf-2", "50"))

	// a stale completion event must not regress the recorded version
	controller.recordWorkflowCompleted(obj("wf-1", "105"))
	assertOutdated(t, true, true, obj("wf-1", "109"))

	// the controller's first write of a retried workflow clears the
	// completed state, restoring requeue rather than drop for stale copies
	controller.recordWorkflowWrite(obj("wf-1", "160"))
	assertOutdated(t, true, false, obj("wf-1", "150"))
}

func TestExpireCompletedVersions(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newController(ctx)
	defer cancel()

	inFlight := &metav1.ObjectMeta{UID: "wf-in-flight", ResourceVersion: "100"}
	completed := &metav1.ObjectMeta{UID: "wf-completed", ResourceVersion: "200"}
	controller.recordWorkflowWrite(inFlight)
	controller.recordWorkflowCompleted(completed)

	// age the completed record beyond retention and force a cleanup scan
	controller.lastWrittenVersions.mutex.Lock()
	last := controller.lastWrittenVersions.versions[completed.UID]
	last.completedAt = time.Now().Add(-completedVersionRetention - time.Minute)
	controller.lastWrittenVersions.versions[completed.UID] = last
	controller.lastWrittenVersions.nextCleanup = time.Time{}
	controller.lastWrittenVersions.mutex.Unlock()

	controller.recordWorkflowWrite(&metav1.ObjectMeta{UID: "wf-other", ResourceVersion: "300"})

	outdated, completedWf := controller.isOutdated(ctx, &metav1.ObjectMeta{UID: completed.UID, ResourceVersion: "199"})
	assert.False(t, outdated, "expired completed record should be forgotten")
	assert.False(t, completedWf)
	outdated, _ = controller.isOutdated(ctx, &metav1.ObjectMeta{UID: inFlight.UID, ResourceVersion: "99"})
	assert.True(t, outdated, "in-flight records must not expire")
}

// A delete delivered after a watch gap arrives as a cache.DeletedFinalStateUnknown
// holding the last known object. Before #14750 the workflow informer's FilterFunc
// asserted *unstructured.Unstructured directly and returned false for a tombstone,
// which made client-go's FilteringResourceEventHandler.OnDelete return early, so
// DeleteFunc never ran and throttler.Remove was never called. The workflow then
// counted against total parallelism for as long as the controller lived.
func TestWorkflowFromInformerObj(t *testing.T) {
	wf := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Workflow",
		"metadata":   map[string]any{"name": "my-wf", "namespace": "argo"},
	}}

	t.Run("unstructured", func(t *testing.T) {
		got, ok := workflowFromInformerObj(wf)
		require.True(t, ok)
		assert.Same(t, wf, got)
	})
	t.Run("tombstone carrying the last known workflow", func(t *testing.T) {
		got, ok := workflowFromInformerObj(cache.DeletedFinalStateUnknown{Key: "argo/my-wf", Obj: wf})
		require.True(t, ok, "a tombstone delete must not be dropped, or the throttler slot leaks")
		assert.Same(t, wf, got)
		assert.Equal(t, "my-wf", got.GetName(), "DeleteFunc needs the name to clear pod finalizers")
	})
	t.Run("tombstone carrying something else", func(t *testing.T) {
		_, ok := workflowFromInformerObj(cache.DeletedFinalStateUnknown{Key: "argo/my-wf", Obj: "not a workflow"})
		assert.False(t, ok)
	})
	t.Run("neither", func(t *testing.T) {
		_, ok := workflowFromInformerObj("not a workflow")
		assert.False(t, ok)
	})
}

// recordingInformer captures the handlers addWorkflowInformerHandlers registers
// so a test can deliver an event to the real ones.
type recordingInformer struct {
	cache.SharedIndexInformer
	handlers []cache.ResourceEventHandler
}

func (r *recordingInformer) AddEventHandler(h cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	r.handlers = append(r.handlers, h)
	return nil, nil
}

func unstructuredWorkflow(t *testing.T, wf *wfv1.Workflow) *unstructured.Unstructured {
	t.Helper()
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(wf)
	require.NoError(t, err)
	return &unstructured.Unstructured{Object: obj}
}

// TestTombstoneDeleteReleasesThrottlerSlot drives the handler the controller
// actually registers, with a tombstone of the kind a watch gap produces.
//
// The earlier version of this test only exercised client-go: it checked that
// DeletionHandlingMetaNamespaceKeyFunc returns the tombstone's Key, which it
// does by construction, so the test could not fail even with the bare type
// assertion back in FilterFunc.
func TestTombstoneDeleteReleasesThrottlerSlot(t *testing.T) {
	deliverTombstone := func(t *testing.T, running *wfv1.Workflow) *WorkflowController {
		t.Helper()
		ctx := logging.TestContext(t.Context())
		cancel, controller := newController(ctx, func(c *WorkflowController) {
			c.Config.Parallelism = 1
		})
		defer cancel()

		recorder := &recordingInformer{SharedIndexInformer: controller.wfInformer}
		controller.wfInformer = recorder
		require.NoError(t, controller.addWorkflowInformerHandlers(ctx))
		require.NotEmpty(t, recorder.handlers)

		un := unstructuredWorkflow(t, running)
		key, err := cache.MetaNamespaceKeyFunc(un)
		require.NoError(t, err)
		controller.throttler.Add(key, 0, time.Now())
		controller.throttler.Add("argo/wf-2", 0, time.Now())
		require.True(t, controller.throttler.Admit(key), "wf-1 should hold the only slot")
		require.False(t, controller.throttler.Admit("argo/wf-2"), "wf-2 should be throttled behind it")

		// The shape a delete takes when the watch missed it: the object is
		// gone from the API server and client-go hands over its last known
		// state wrapped in a tombstone.
		recorder.handlers[0].OnDelete(cache.DeletedFinalStateUnknown{Key: key, Obj: un})
		return controller
	}

	t.Run("running workflow", func(t *testing.T) {
		controller := deliverTombstone(t, wfv1.MustUnmarshalWorkflow(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: wf-1
  namespace: argo
status:
  phase: Running
`))
		assert.True(t, controller.throttler.Admit("argo/wf-2"),
			"the tombstone should have released wf-1's slot")
	})

	// A mutex rather than a semaphore, so the lock is really held in the
	// sync manager and the release is observable: no ConfigMap is needed to
	// give a mutex its capacity of one.
	t.Run("releases synchronization locks", func(t *testing.T) {
		mutex := func(name string) *wfv1.Workflow {
			return wfv1.MustUnmarshalWorkflow(fmt.Sprintf(`
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: %s
  namespace: argo
spec:
  synchronization:
    mutexes:
    - name: my-mutex
status:
  phase: Running
`, name))
		}
		wf1, wf2 := mutex("wf-1"), mutex("wf-2")

		ctx := logging.TestContext(t.Context())
		cancel, controller := newController(ctx, func(c *WorkflowController) {
			c.Config.Parallelism = 1
		})
		defer cancel()
		recorder := &recordingInformer{SharedIndexInformer: controller.wfInformer}
		controller.wfInformer = recorder
		require.NoError(t, controller.addWorkflowInformerHandlers(ctx))

		acquired, _, _, _, err := controller.syncManager.TryAcquire(ctx, wf1, "", wf1.Spec.Synchronization)
		require.NoError(t, err)
		require.True(t, acquired, "wf-1 should take the mutex")
		acquired, _, _, _, err = controller.syncManager.TryAcquire(ctx, wf2, "", wf2.Spec.Synchronization)
		require.NoError(t, err)
		require.False(t, acquired, "wf-2 should be blocked while wf-1 holds it")

		recorder.handlers[0].OnDelete(cache.DeletedFinalStateUnknown{
			Key: "argo/wf-1", Obj: unstructuredWorkflow(t, wf1),
		})

		acquired, _, _, _, err = controller.syncManager.TryAcquire(ctx, wf2, "", wf2.Spec.Synchronization)
		require.NoError(t, err)
		assert.True(t, acquired, "the tombstone should have released wf-1's mutex")
	})
}

func TestNamespaceWorkflowDefaults(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// newControllerWithDefaults sets hostNetwork: true at the controller level. The
	// namespace defaults below set it to false, so the assertion on it distinguishes
	// which layer wins rather than merely proving that some default was applied.
	cancel, controller := newControllerWithDefaults(ctx)
	defer cancel()

	addNamespaceDefaults(t, controller, "default", "my-defaults",
		"spec:\n  serviceAccountName: from-namespace\n  entrypoint: from-namespace\n  hostNetwork: false\n")

	workflow := wfv1.MustUnmarshalWorkflow(helloWorldWf)
	workflow.Namespace = "default"
	require.NoError(t, controller.setWorkflowDefaults(ctx, workflow))

	// A field only the namespace sets is applied.
	assert.Equal(t, "from-namespace", workflow.Spec.ServiceAccountName)

	// A field both layers set takes the namespace value, not the controller one.
	require.NotNil(t, workflow.Spec.HostNetwork)
	assert.False(t, *workflow.Spec.HostNetwork, "namespace defaults must win over controller defaults")

	// A field the workflow itself sets is untouched by either layer.
	assert.Equal(t, wfv1.MustUnmarshalWorkflow(helloWorldWf).Spec.Entrypoint, workflow.Spec.Entrypoint,
		"the workflow's own value must win over namespace defaults")
}

// newControllerWithDefaults only sets hostNetwork, which the namespace overrides, so it
// cannot show that a controller-only default still applies. newControllerWithComplexDefaults
// has a TTL, a label and an annotation the namespace layer leaves alone.
func TestNamespaceWorkflowDefaultsKeepControllerDefaults(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newControllerWithComplexDefaults(ctx)
	defer cancel()

	addNamespaceDefaults(t, controller, "default", "my-defaults",
		"spec:\n  serviceAccountName: from-namespace\n")

	workflow := wfv1.MustUnmarshalWorkflow(helloWorldWf)
	workflow.Namespace = "default"
	require.NoError(t, controller.setWorkflowDefaults(ctx, workflow))

	// The namespace layer wins where both set a field.
	assert.Equal(t, "from-namespace", workflow.Spec.ServiceAccountName)

	// Everything only the controller sets must still survive: namespace defaults layer
	// on top of controller defaults, they do not replace them.
	require.NotNil(t, workflow.Spec.TTLStrategy)
	require.NotNil(t, workflow.Spec.TTLStrategy.SecondsAfterCompletion)
	assert.Equal(t, int32(10), *workflow.Spec.TTLStrategy.SecondsAfterCompletion)
	assert.Equal(t, "value", workflow.Labels["label"])
	assert.Equal(t, "value", workflow.Annotations["annotation"])
}

// Workflows using workflowTemplateRef never reach setWorkflowDefaults - they go through
// setStoredWfSpec instead - so this is the only thing proving namespace defaults reach them.
func TestNamespaceWorkflowDefaultsWithWorkflowTemplateRef(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(wfWithTmplRef)
	cancel, controller := newController(ctx, wf, wfv1.MustUnmarshalWorkflowTemplate(wfTmpl))
	defer cancel()

	addNamespaceDefaults(t, controller, wf.Namespace, "my-defaults",
		"spec:\n  activeDeadlineSeconds: 5\n")

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	require.NotNil(t, woc.execWf.Spec.ActiveDeadlineSeconds,
		"namespace defaults must reach workflows using workflowTemplateRef")
	assert.Equal(t, int64(5), *woc.execWf.Spec.ActiveDeadlineSeconds)
}

// Which of two labelled ConfigMaps wins is not something the controller should arbitrate,
// so every workflow in the namespace errors instead.
func TestNamespaceWorkflowDefaultsMoreThanOneConfigMap(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cancel, controller := newControllerWithDefaults(ctx)
	defer cancel()

	addNamespaceDefaults(t, controller, "default", "a-defaults",
		"spec:\n  serviceAccountName: from-a\n")
	addNamespaceDefaults(t, controller, "default", "b-defaults",
		"spec:\n  serviceAccountName: from-b\n")

	workflow := wfv1.MustUnmarshalWorkflow(helloWorldWf)
	workflow.Namespace = "default"
	err := controller.setWorkflowDefaults(ctx, workflow)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "a-defaults")
	assert.Contains(t, err.Error(), "b-defaults")
}

// Namespace defaults keep their labels, but labels the controller owns must not come from
// them: a completed label would make the operator treat every new workflow in the namespace
// as already finished, so none of them would ever run. The document is rejected rather than
// stripped, so the workflow fails loudly instead of silently never starting.
func TestNamespaceWorkflowDefaultsCannotMarkWorkflowCompleted(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	wf := wfv1.MustUnmarshalWorkflow(helloWorldWf)
	wf.Namespace = "default"
	cancel, controller := newController(ctx, wf)
	defer cancel()

	addNamespaceDefaults(t, controller, wf.Namespace, "my-defaults",
		"metadata:\n  labels:\n    "+common.LabelKeyCompleted+": \"true\"\n")

	woc := newWorkflowOperationCtx(ctx, wf, controller)
	woc.operate(ctx)

	// Error rather than Running: the document is rejected, so the workflow fails with a
	// message naming the label instead of being quietly treated as already finished. The
	// completed label is set on the workflow afterwards, but by the controller marking an
	// errored workflow complete, which is why there is nothing useful to assert about it.
	assert.Equal(t, wfv1.WorkflowError, woc.wf.Status.Phase,
		"a completed label from namespace defaults must be rejected, not applied")
	assert.Contains(t, woc.wf.Status.Message, common.LabelKeyCompleted,
		"the error must name the label that caused it")
}

// addNamespaceDefaults seeds a labelled workflow defaults ConfigMap into the controller's
// typed ConfigMap informer. It writes to the indexer directly rather than through the
// clientset, because the informer has already listed by the time a test runs and a later
// Create would race the watch.
func addNamespaceDefaults(t *testing.T, controller *WorkflowController, namespace, name, value string) {
	t.Helper()
	require.NoError(t, controller.typedConfigMapInformer.GetIndexer().Add(&apiv1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				common.LabelKeyConfigMapType: common.LabelValueTypeConfigMapWorkflowDefaults,
			},
		},
		Data: map[string]string{namespacedefaults.Key: value},
	}))
}
