package pod

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

func newCleanupTestController(t *testing.T) (*Controller, *apiv1.Pod, *fake.Clientset) {
	t.Helper()
	pod := &apiv1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "ns", Name: "pod", UID: "original-uid", ResourceVersion: "123",
		Labels:     map[string]string{common.LabelKeyCompleted: "true"},
		Finalizers: []string{common.FinalizerPodStatus, "example.com/retain"},
	}}
	client := fake.NewClientset(pod.DeepCopy())
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	t.Cleanup(queue.ShutDown)
	return &Controller{
		config: &config.Config{}, kubeclientset: client, workqueue: queue,
		podInformer: cache.NewSharedIndexInformer(&cache.ListWatch{}, &apiv1.Pod{}, 0, cache.Indexers{}),
		log:         logging.RequireLoggerFromContext(logging.TestContext(t.Context())),
	}, pod, client
}

func TestRemoveFinalizerByUID(t *testing.T) {
	t.Setenv(common.EnvVarPodStatusCaptureFinalizer, "false")
	for _, tc := range []struct {
		name, queuedUID string
		wantFinalizers  []string
	}{
		{"outside informer", "original-uid", []string{"example.com/retain"}},
		{"replacement", "stale-uid", []string{common.FinalizerPodStatus, "example.com/retain"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			controller, pod, client := newCleanupTestController(t)
			controller.RemoveFinalizer(ctx, pod.Namespace, pod.Name, tc.queuedUID)
			require.True(t, controller.processNextPodCleanupItem(ctx))
			updated, err := client.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tc.wantFinalizers, updated.Finalizers)
		})
	}
}

func TestDeletePodByUIDCleanup(t *testing.T) {
	t.Setenv(common.EnvVarPodStatusCaptureFinalizer, "false")
	for _, tc := range []struct {
		name                     string
		wantPatches, wantDeletes int
	}{
		{"outside informer", 1, 1},
		{"replacement", 0, 0},
		{"replaced before patch", 1, 0},
		{"replaced before delete", 1, 1},
		{"missing UID", 0, 0},
		{"other instance", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			controller, target, client := newCleanupTestController(t)
			queuedUID := string(target.UID)
			switch tc.name {
			case "replacement":
				queuedUID = "stale-uid"
			case "missing UID":
				controller.DeletePodByUID(ctx, target.Namespace, target.Name, "")
				controller.RemoveFinalizer(ctx, target.Namespace, target.Name, "")
				require.Zero(t, controller.workqueue.Len())
				return
			case "other instance":
				target.Labels[common.LabelKeyControllerInstanceID] = "other"
				require.NoError(t, client.Tracker().Update(apiv1.SchemeGroupVersion.WithResource("pods"), target, target.Namespace))
			}
			if tc.name != "outside informer" {
				require.NoError(t, controller.podInformer.GetStore().Add(target.DeepCopy()))
			}
			replacePod := func(requestUID types.UID) error {
				replacement := target.DeepCopy()
				replacement.UID = "replacement-uid"
				require.NoError(t, client.Tracker().Update(apiv1.SchemeGroupVersion.WithResource("pods"), replacement, replacement.Namespace))
				require.NotEqual(t, replacement.UID, requestUID)
				return apierr.NewConflict(apiv1.Resource("pods"), replacement.Name, errors.New("UID changed"))
			}
			patchCount, deleteCount := 0, 0
			client.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
				patchCount++
				var patch apiv1.Pod
				require.NoError(t, json.Unmarshal(action.(k8stesting.PatchAction).GetPatch(), &patch))
				assert.Equal(t, types.UID(queuedUID), patch.UID)
				assert.Equal(t, "123", patch.ResourceVersion)
				if tc.name == "replaced before patch" {
					return true, nil, replacePod(patch.UID)
				}
				return false, nil, nil
			})
			client.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
				deleteCount++
				preconditions := action.(k8stesting.DeleteAction).GetDeleteOptions().Preconditions
				require.NotNil(t, preconditions)
				require.NotNil(t, preconditions.UID)
				assert.Equal(t, types.UID(queuedUID), *preconditions.UID)
				if tc.name == "replaced before delete" {
					return true, nil, replacePod(*preconditions.UID)
				}
				return true, nil, nil
			})

			controller.DeletePodByUID(ctx, target.Namespace, target.Name, queuedUID)
			require.True(t, controller.processNextPodCleanupItem(ctx))
			updated, err := client.CoreV1().Pods(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tc.wantPatches, patchCount)
			assert.Equal(t, tc.wantDeletes, deleteCount)
			if tc.name == "outside informer" {
				assert.Equal(t, []string{"example.com/retain"}, updated.Finalizers)
			} else {
				assert.Equal(t, target.Finalizers, updated.Finalizers)
			}
		})
	}
}
