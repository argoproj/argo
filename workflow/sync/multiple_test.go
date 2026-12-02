package sync

import (
	"fmt"
	"testing"

	"github.com/argoproj/argo-workflows/v4/util/logging"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

var wfTmpl = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: %s
  namespace: default
spec:
  entrypoint: whalesay
  synchronization:
%s
  templates:
  - name: whalesay
    container:
      image: docker/whalesay:latest
      command: [cowsay]
      args: ["hello world"]
`

func templatedWorkflow(name string, syncBlock string) *wfv1.Workflow {
	return wfv1.MustUnmarshalWorkflow(fmt.Sprintf(wfTmpl, name, syncBlock))
}

func TestMultipleMutexLock(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	kube := fake.NewClientset()
	syncLimitFunc := GetSyncLimitFunc(kube)
	t.Run("MultipleMutex", func(t *testing.T) {
		syncManager, err := NewLockManager(ctx, kube, "", nil, syncLimitFunc, func(key string) {},
			WorkflowExistenceFunc, false)
		require.NoError(t, err)

		wfall := templatedWorkflow("all",
			`    mutexes:
      - name: one
      - name: two
      - name: three
`)
		wf1 := templatedWorkflow("one",
			`    mutexes:
      - name: one
`)
		wf2 := templatedWorkflow("two",
			`    mutexes:
      - name: two
`)
		wf3 := templatedWorkflow("three",
			`    mutexes:
      - name: three
`)
		// Acquire 1
		status, wfUpdate, msg, failedLockName, err := syncManager.TryAcquire(ctx, wf1, "", wf1.Spec.Synchronization)
		require.NoError(t, err)
		assert.Empty(t, msg)
		assert.Empty(t, failedLockName)
		assert.True(t, status)
		assert.True(t, wfUpdate)

		// Acquire 2
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wf2, "", wf2.Spec.Synchronization)
		require.NoError(t, err)
		assert.Empty(t, msg)
		assert.Empty(t, failedLockName)
		assert.True(t, status)
		assert.True(t, wfUpdate)

		// Acquire 3
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wf3, "", wf3.Spec.Synchronization)
		require.NoError(t, err)
		assert.Empty(t, msg)
		assert.Empty(t, failedLockName)
		assert.True(t, status)
		assert.True(t, wfUpdate)

		// Fail to acquire because one locked
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wfall, "", wfall.Spec.Synchronization)
		require.NoError(t, err)
		assert.NotEmpty(t, msg)
		assert.Equal(t, "default/Mutex/one", failedLockName)
		assert.False(t, status)
		assert.True(t, wfUpdate)

		syncManager.ReleaseAll(ctx, wf1)
		// Fail to acquire because two locked
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wfall, "", wfall.Spec.Synchronization)
		require.NoError(t, err)
		assert.NotEmpty(t, msg)
		assert.Equal(t, "default/Mutex/two", failedLockName)
		assert.False(t, status)
		assert.False(t, wfUpdate)

		syncManager.ReleaseAll(ctx, wf2)
		// Fail to acquire because three locked
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wfall, "", wfall.Spec.Synchronization)
		require.NoError(t, err)
		assert.NotEmpty(t, msg)
		assert.Equal(t, "default/Mutex/three", failedLockName)
		assert.False(t, status)
		assert.False(t, wfUpdate)

		syncManager.ReleaseAll(ctx, wf3)
		// Now lock
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wfall, "", wfall.Spec.Synchronization)
		require.NoError(t, err)
		assert.Empty(t, msg)
		assert.Empty(t, failedLockName)
		assert.True(t, status)
		assert.True(t, wfUpdate)
	})
	t.Run("MultipleMutexOrdering", func(t *testing.T) {
		syncManager, err := NewLockManager(ctx, kube, "", nil, syncLimitFunc, func(key string) {},
			WorkflowExistenceFunc, false)
		require.NoError(t, err)

		wfall := templatedWorkflow("all",
			`    mutexes:
      - name: one
      - name: two
      - name: three
`)
		wf1 := templatedWorkflow("one",
			`    mutexes:
      - name: one
`)
		wf2 := templatedWorkflow("two",
			`    mutexes:
      - name: two
`)
		// Acquire 1
		status, wfUpdate, msg, failedLockName, err := syncManager.TryAcquire(ctx, wf1, "", wf1.Spec.Synchronization)
		require.NoError(t, err)
		assert.Empty(t, msg)
		assert.Empty(t, failedLockName)
		assert.True(t, status)
		assert.True(t, wfUpdate)

		// Fail to acquire because one locked
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wfall, "", wfall.Spec.Synchronization)
		require.NoError(t, err)
		assert.NotEmpty(t, msg)
		assert.Equal(t, "default/Mutex/one", failedLockName)
		assert.False(t, status)
		assert.True(t, wfUpdate)

		// Attempt 2, but blocked by all
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wf2, "", wf2.Spec.Synchronization)
		require.NoError(t, err)
		assert.NotEmpty(t, msg)
		assert.Equal(t, "default/Mutex/two", failedLockName)
		assert.False(t, status)
		assert.False(t, wfUpdate)

		// Fail to acquire because one locked
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wfall, "", wfall.Spec.Synchronization)
		require.NoError(t, err)
		assert.NotEmpty(t, msg)
		assert.Equal(t, "default/Mutex/one", failedLockName)
		assert.False(t, status)
		assert.False(t, wfUpdate)

		syncManager.ReleaseAll(ctx, wf1)
		syncManager.ReleaseAll(ctx, wf2)

		// Now lock
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wfall, "", wfall.Spec.Synchronization)
		require.NoError(t, err)
		assert.Empty(t, msg)
		assert.Empty(t, failedLockName)
		assert.True(t, status)
		assert.True(t, wfUpdate)
	})
}

const tripleSemaphoreConfigMap = `
apiVersion: v1
kind: ConfigMap
metadata:
 name: my-config
data:
 workflow: "3"
`

func TestMultipleSemaphoreWaitingUpdate(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	kube := fake.NewClientset()
	var cm v1.ConfigMap
	wfv1.MustUnmarshal([]byte(tripleSemaphoreConfigMap), &cm)

	_, err := kube.CoreV1().ConfigMaps("default").Create(ctx, &cm, metav1.CreateOptions{})
	require.NoError(t, err)

	syncLimitFunc := GetSyncLimitFunc(kube)
	syncManager, err := NewLockManager(ctx, kube, "", nil, syncLimitFunc, func(key string) {},
		WorkflowExistenceFunc, false)
	require.NoError(t, err)

	const semaphoreSync = `    semaphores:
      - configMapKeyRef:
          key: workflow
          name: my-config
`

	wfHold1 := templatedWorkflow("hold-one", semaphoreSync)
	wfHold2 := templatedWorkflow("hold-two", semaphoreSync)
	wfHold3 := templatedWorkflow("hold-three", semaphoreSync)
	wfWaiter := templatedWorkflow("waiter", semaphoreSync)

	var status bool
	var wfUpdate bool
	var msg, failedLockName string

	for _, wf := range []*wfv1.Workflow{wfHold1, wfHold2, wfHold3} {
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wf, "", wf.Spec.Synchronization)
		require.NoError(t, err)
		assert.Empty(t, msg)
		assert.Empty(t, failedLockName)
		assert.True(t, status)
		assert.True(t, wfUpdate)
	}

	status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wfWaiter, "", wfWaiter.Spec.Synchronization)
	require.NoError(t, err)
	assert.NotEmpty(t, msg)
	assert.Equal(t, "default/ConfigMap/my-config/workflow", failedLockName)
	assert.False(t, status)
	assert.True(t, wfUpdate)

	status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wfWaiter, "", wfWaiter.Spec.Synchronization)
	require.NoError(t, err)
	assert.NotEmpty(t, msg)
	assert.Equal(t, "default/ConfigMap/my-config/workflow", failedLockName)
	assert.False(t, status)
	assert.False(t, wfUpdate)

	syncManager.ReleaseAll(ctx, wfHold1)

	status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wfWaiter, "", wfWaiter.Spec.Synchronization)
	require.NoError(t, err)
	assert.Empty(t, msg)
	assert.Empty(t, failedLockName)
	assert.True(t, status)
	assert.True(t, wfUpdate)
}

const multipleConfigMap = `
apiVersion: v1
kind: ConfigMap
metadata:
 name: my-config
data:
 double: "2"
`

func TestMutexAndSemaphore(t *testing.T) {
	kube := fake.NewClientset()
	var cm v1.ConfigMap
	wfv1.MustUnmarshal([]byte(multipleConfigMap), &cm)

	ctx := logging.TestContext(t.Context())
	_, err := kube.CoreV1().ConfigMaps("default").Create(ctx, &cm, metav1.CreateOptions{})
	require.NoError(t, err)

	syncLimitFunc := GetSyncLimitFunc(kube)
	t.Run("MutexSemaphore", func(t *testing.T) {
		syncManager, err := NewLockManager(ctx, kube, "", nil, syncLimitFunc, func(key string) {},
			WorkflowExistenceFunc, false)
		require.NoError(t, err)

		wfmands1 := templatedWorkflow("mands1",
			`    mutexes:
       - name: one
    semaphores:
       - configMapKeyRef:
           key: double
           name: my-config
`)
		wfmands1copy := wfmands1.DeepCopy()
		wfmands2 := templatedWorkflow("mands2",
			`    mutexes:
       - name: two
    semaphores:
       - configMapKeyRef:
           key: double
           name: my-config
`)
		wf1 := templatedWorkflow("one",
			`    mutexes:
       - name: one
`)
		wf2 := templatedWorkflow("two",
			`    mutexes:
       - name: two
`)
		wfsem := templatedWorkflow("three",
			`    semaphores:
       - configMapKeyRef:
           key: double
           name: my-config
`)
		// Acquire sem + 1
		status, wfUpdate, msg, failedLockName, err := syncManager.TryAcquire(ctx, wfmands1, "", wfmands1.Spec.Synchronization)
		require.NoError(t, err)
		assert.Empty(t, msg)
		assert.Empty(t, failedLockName)
		assert.True(t, status)
		assert.True(t, wfUpdate)

		// Acquire sem + 2
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wfmands2, "", wfmands2.Spec.Synchronization)
		require.NoError(t, err)
		assert.Empty(t, msg)
		assert.Empty(t, failedLockName)
		assert.True(t, status)
		assert.True(t, wfUpdate)

		// Fail 1
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wf1, "", wf1.Spec.Synchronization)
		require.NoError(t, err)
		assert.NotEmpty(t, msg)
		assert.Equal(t, "default/Mutex/one", failedLockName)
		assert.False(t, status)
		assert.True(t, wfUpdate)

		// Fail 2
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wf2, "", wf2.Spec.Synchronization)
		require.NoError(t, err)
		assert.NotEmpty(t, msg)
		assert.Equal(t, "default/Mutex/two", failedLockName)
		assert.False(t, status)
		assert.True(t, wfUpdate)

		// Fail sem
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wfsem, "", wfsem.Spec.Synchronization)
		require.NoError(t, err)
		assert.NotEmpty(t, msg)
		assert.Equal(t, "default/ConfigMap/my-config/double", failedLockName)
		assert.False(t, status)
		assert.True(t, wfUpdate)

		// Release 1 and sem
		syncManager.ReleaseAll(ctx, wfmands1)

		// Succeed 1
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wf1, "", wf1.Spec.Synchronization)
		require.NoError(t, err)
		assert.Empty(t, msg)
		assert.Empty(t, failedLockName)
		assert.True(t, status)
		assert.True(t, wfUpdate)

		// Fail 2
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wf2, "", wf2.Spec.Synchronization)
		require.NoError(t, err)
		assert.NotEmpty(t, msg)
		assert.Equal(t, "default/Mutex/two", failedLockName)
		assert.False(t, status)
		assert.False(t, wfUpdate)

		// Succeed sem
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wfsem, "", wfsem.Spec.Synchronization)
		require.NoError(t, err)
		assert.Empty(t, msg)
		assert.Empty(t, failedLockName)
		assert.True(t, status)
		assert.True(t, wfUpdate)

		syncManager.ReleaseAll(ctx, wf1)
		syncManager.ReleaseAll(ctx, wfsem)

		// And reacquire in a sem+mutex wf
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wfmands1copy, "", wfmands1copy.Spec.Synchronization)
		require.NoError(t, err)
		assert.Empty(t, msg)
		assert.Empty(t, failedLockName)
		assert.True(t, status)
		assert.True(t, wfUpdate)
	})
}
func TestPriority(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	kube := fake.NewClientset()
	syncLimitFunc := GetSyncLimitFunc(kube)
	t.Run("Priority", func(t *testing.T) {
		syncManager, err := NewLockManager(ctx, kube, "", nil, syncLimitFunc, func(key string) {},
			WorkflowExistenceFunc, false)
		require.NoError(t, err)

		wflow := templatedWorkflow("prioritylow",
			`    mutexes:
       - name: one
       - name: two
`)
		wfhigh := wflow.DeepCopy()
		wfhigh.Name = "priorityhigh"
		wfhigh.Spec.Priority = new(int32(5))
		wf1 := templatedWorkflow("one",
			`    mutexes:
       - name: two
`)
		// wf2 takes mutex two
		wf2 := templatedWorkflow("two",
			`    mutexes:
       - name: two
`)
		// Acquire 1 + 2 as low
		status, wfUpdate, msg, failedLockName, err := syncManager.TryAcquire(ctx, wflow, "", wflow.Spec.Synchronization)
		require.NoError(t, err)
		assert.Empty(t, msg)
		assert.Empty(t, failedLockName)
		assert.True(t, status)
		assert.True(t, wfUpdate)

		// Attempt to acquire 2, fail
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wf1, "", wf1.Spec.Synchronization)
		require.NoError(t, err)
		assert.NotEmpty(t, msg)
		assert.Equal(t, "default/Mutex/two", failedLockName)
		assert.False(t, status)
		assert.True(t, wfUpdate)

		// Attempt get 1 + 2 as high but fail
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wfhigh, "", wfhigh.Spec.Synchronization)
		require.NoError(t, err)
		assert.NotEmpty(t, msg)
		assert.Equal(t, "default/Mutex/one", failedLockName)
		assert.False(t, status)
		assert.True(t, wfUpdate)

		// Attempt to acquire 2 again as two, fail
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wf2, "", wf2.Spec.Synchronization)
		require.NoError(t, err)
		assert.NotEmpty(t, msg)
		assert.Equal(t, "default/Mutex/two", failedLockName)
		assert.False(t, status)
		assert.True(t, wfUpdate)

		// Release locks
		syncManager.ReleaseAll(ctx, wflow)

		// Attempt to acquire 2 again, but priority blocks
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wf1, "", wf1.Spec.Synchronization)
		require.NoError(t, err)
		assert.NotEmpty(t, msg)
		assert.Equal(t, "default/Mutex/two", failedLockName)
		assert.False(t, status)
		assert.False(t, wfUpdate)

		// Attempt get 1 + 2 as high and priority succeeds
		status, wfUpdate, msg, failedLockName, err = syncManager.TryAcquire(ctx, wfhigh, "", wfhigh.Spec.Synchronization)
		require.NoError(t, err)
		assert.Empty(t, msg)
		assert.Empty(t, failedLockName)
		assert.True(t, status)
		assert.True(t, wfUpdate)
	})
}

func TestDuplicates(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	kube := fake.NewClientset()
	syncLimitFunc := GetSyncLimitFunc(kube)
	t.Run("Mutex", func(t *testing.T) {
		syncManager, err := NewLockManager(ctx, kube, "", nil, syncLimitFunc, func(key string) {},
			WorkflowExistenceFunc, false)
		require.NoError(t, err)

		wfdupmutex := templatedWorkflow("mutex",
			`    mutexes:
       - name: one
       - name: one
`)
		_, _, _, _, err = syncManager.TryAcquire(ctx, wfdupmutex, "", wfdupmutex.Spec.Synchronization)
		assert.Error(t, err)
	})
	t.Run("Semaphore", func(t *testing.T) {
		syncManager, err := NewLockManager(ctx, kube, "", nil, syncLimitFunc, func(key string) {},
			WorkflowExistenceFunc, false)
		require.NoError(t, err)

		wfdupsemaphore := templatedWorkflow("semaphore",
			`    semaphores:
       - configMapKeyRef:
           key: double
           name: my-config
       - configMapKeyRef:
           key: double
           name: my-config
`)
		_, _, _, _, err = syncManager.TryAcquire(ctx, wfdupsemaphore, "", wfdupsemaphore.Spec.Synchronization)
		assert.Error(t, err)
	})
}

// TestReleaseAllRemovesNodeFromEveryLockQueue covers a node whose template
// declares more than one lock (a mutex and a semaphore): if it fails to
// acquire one lock, NodeSynchronizationStatus.Waiting only ever records that
// first one, even though prepAcquire enqueues the node on every lock in the
// template. Before this fix, ReleaseAll only removed the node's wait-queue
// entry from the recorded lock, leaking its entry in the others forever.
func TestReleaseAllRemovesNodeFromEveryLockQueue(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	kube := fake.NewClientset()
	var cm v1.ConfigMap
	wfv1.MustUnmarshal([]byte(multipleConfigMap), &cm)
	_, err := kube.CoreV1().ConfigMaps("default").Create(ctx, &cm, metav1.CreateOptions{})
	require.NoError(t, err)

	syncLimitFunc := GetSyncLimitFunc(kube)
	syncManager, err := NewLockManager(ctx, kube, "", nil, syncLimitFunc, func(key string) {},
		WorkflowExistenceFunc, false)
	require.NoError(t, err)

	// Take both semaphore slots so the victim's template-level acquire fails.
	holder1 := templatedWorkflow("holder1", `    semaphores:
       - configMapKeyRef:
           key: double
           name: my-config
`)
	holder2 := templatedWorkflow("holder2", `    semaphores:
       - configMapKeyRef:
           key: double
           name: my-config
`)
	for _, holder := range []*wfv1.Workflow{holder1, holder2} {
		var status bool
		status, _, _, _, err = syncManager.TryAcquire(ctx, holder, "", holder.Spec.Synchronization)
		require.NoError(t, err)
		require.True(t, status)
	}

	// The victim's template requires the (now full) semaphore and a free mutex.
	victim := templatedWorkflow("victim", "")
	victimSync := &wfv1.Synchronization{
		Semaphores: []*wfv1.SemaphoreRef{
			{ConfigMapKeyRef: &v1.ConfigMapKeySelector{
				LocalObjectReference: v1.LocalObjectReference{Name: "my-config"},
				Key:                  "double",
			}},
		},
		Mutexes: []*wfv1.Mutex{{Name: "free"}},
	}
	nodeID := "victim-node"
	status, wfUpdate, msg, failedLockName, err := syncManager.TryAcquire(ctx, victim, nodeID, victimSync)
	require.NoError(t, err)
	assert.False(t, status)
	assert.True(t, wfUpdate)
	assert.NotEmpty(t, msg)
	assert.Equal(t, "default/ConfigMap/my-config/double", failedLockName)

	holderKey := getHolderKey(victim, nodeID)
	freeLock, ok := syncManager.syncLockMap["default/Mutex/free"]
	require.True(t, ok)
	pending, err := freeLock.getCurrentPending(ctx)
	require.NoError(t, err)
	assert.Contains(t, pending, holderKey, "victim should be queued on the mutex it never acquired")

	// Mirror markNodeWaitingForLock: only the first failed lock is recorded on the node.
	victim.Status.Nodes = wfv1.Nodes{
		nodeID: wfv1.NodeStatus{
			ID:   nodeID,
			Name: nodeID,
			SynchronizationStatus: &wfv1.NodeSynchronizationStatus{
				Waiting: failedLockName,
			},
		},
	}

	syncManager.ReleaseAll(ctx, victim)

	pending, err = freeLock.getCurrentPending(ctx)
	require.NoError(t, err)
	assert.NotContains(t, pending, holderKey, "ReleaseAll must remove the node from every lock it was queued on, not only the recorded one")
}
