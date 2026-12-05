//go:build !windows

package sync

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/argoproj/argo-workflows/v4/util/logging"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"

	"github.com/argoproj/argo-workflows/v4/util/sqldb"
)

const wfWithDatabaseSemaphore = `
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: test-db-semaphore
  namespace: default
spec:
  entrypoint: whalesay
  synchronization:
    semaphores:
      - database:
          key: my-db-semaphore
  templates:
  - name: whalesay
    container:
      image: docker/whalesay:latest
      command: [cowsay]
      args: ["hello world"]
`

func checkCanAcquire(ctx context.Context, t *testing.T, syncMgr *Manager, wf *wfv1.Workflow) {
	status, _, _, _, err := syncMgr.TryAcquire(ctx, wf, wf.Name, wf.Spec.Synchronization)
	require.NoError(t, err)
	assert.True(t, status, "wf should acquire lock")
}

func checkCannotAcquire(ctx context.Context, t *testing.T, syncMgr *Manager, wf *wfv1.Workflow) {
	status, _, msg, _, err := syncMgr.TryAcquire(ctx, wf, wf.Name, wf.Spec.Synchronization)
	require.NoError(t, err)
	assert.False(t, status, "wf should not acquire lock")
	assert.Contains(t, msg, "Waiting for", "wf should be waiting")
}

// dbSemaphoreWorkflow returns a workflow using the database semaphore, created age ago.
func dbSemaphoreWorkflow(name string, age time.Duration) *wfv1.Workflow {
	wf := wfv1.MustUnmarshalWorkflow(wfWithDatabaseSemaphore)
	wf.CreationTimestamp = metav1.Time{Time: time.Now().Add(-age)}
	wf.Name = name
	return wf
}

func setupMultipleLockManagers(t *testing.T, dbType sqldb.DBType, semaphoreSize int) (context.Context, func(), *Manager, *Manager) {
	return setupMultipleLockManagersWithExistence(t, dbType, semaphoreSize, WorkflowExistenceFunc, WorkflowExistenceFunc)
}

// setupMultipleLockManagersWithExistence is setupMultipleLockManagers with control over what each
// controller's informer reports, which garbage collection depends on.
func setupMultipleLockManagersWithExistence(t *testing.T, dbType sqldb.DBType, semaphoreSize int, workflowExists1, workflowExists2 WorkflowExists) (context.Context, func(), *Manager, *Manager) {
	ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
	// Create a database session for the semaphore
	info, deferfn, cfg, err := createTestDBSession(ctx, t, dbType)
	deferfn2 := func() {
		deferfn()
		cancel()
	}
	require.NoError(t, err)

	// Set up the semaphore limit in the database
	dbKey := "default/my-db-semaphore"
	_, err = info.SessionProxy.Session(ctx).SQL().Exec("INSERT INTO sync_limit (name, sizelimit) VALUES (?, ?)", dbKey, semaphoreSize)
	require.NoError(t, err)

	// Create two sync managers with the same database session
	syncMgr1 := createLockManager(ctx, info.SessionProxy, &cfg, func(_ context.Context, _ string) (int, error) { return 2, nil }, func(key string) {}, workflowExists1)
	require.NotNil(t, syncMgr1)
	require.NotNil(t, syncMgr1.dbInfo.SessionProxy.Session(ctx))
	// Second controller
	cfg.ControllerName = "test2"
	syncMgr2 := createLockManager(ctx, info.SessionProxy, &cfg, func(_ context.Context, _ string) (int, error) { return 2, nil }, func(key string) {}, workflowExists2)
	require.NotNil(t, syncMgr2)
	require.NotNil(t, syncMgr2.dbInfo.SessionProxy.Session(ctx))
	return ctx, deferfn2, syncMgr1, syncMgr2
}

func testSyncManagersSemaphoreAcquisitionForDB(t *testing.T, dbType sqldb.DBType) {
	ctx, deferfn, syncMgr1, syncMgr2 := setupMultipleLockManagers(t, dbType, 2)
	defer deferfn()

	// Create 4 workflows
	wf01 := dbSemaphoreWorkflow("wf-01", 4*time.Second)
	wf02 := dbSemaphoreWorkflow("wf-02", 3*time.Second)
	wf03 := dbSemaphoreWorkflow("wf-03", 2*time.Second)
	wf04 := dbSemaphoreWorkflow("wf-04", 1*time.Second)

	checkCanAcquire(ctx, t, syncMgr1, wf01)
	checkCanAcquire(ctx, t, syncMgr2, wf02)
	checkCannotAcquire(ctx, t, syncMgr1, wf03)
	checkCannotAcquire(ctx, t, syncMgr2, wf04)

	// wf-01 releases lock
	syncMgr1.Release(ctx, wf01, wf01.Name, wf01.Spec.Synchronization)
	checkCannotAcquire(ctx, t, syncMgr2, wf04)
	checkCanAcquire(ctx, t, syncMgr1, wf03)
	// wf-03 releases lock
	syncMgr1.Release(ctx, wf03, wf03.Name, wf03.Spec.Synchronization)
	checkCanAcquire(ctx, t, syncMgr2, wf04)
}

func TestSyncManagersSemaphoreAcquisition(t *testing.T) {
	for _, dbType := range testDBTypes {
		t.Run(string(dbType), func(t *testing.T) {
			testSyncManagersSemaphoreAcquisitionForDB(t, dbType)
		})
	}
}

func testSyncManagersSemaphoreAcquisitionWithPriorityForDB(t *testing.T, dbType sqldb.DBType) {
	ctx, deferfn, syncMgr1, syncMgr2 := setupMultipleLockManagers(t, dbType, 1)
	defer deferfn()

	// Create 4 workflows
	wf01 := dbSemaphoreWorkflow("wf-01", 4*time.Second)
	wf01.Spec.Priority = new(int32(1))
	wf02 := dbSemaphoreWorkflow("wf-02", 3*time.Second)
	wf02.Spec.Priority = new(int32(2))
	wf03 := dbSemaphoreWorkflow("wf-03", 2*time.Second)
	wf03.Spec.Priority = new(int32(3))
	wf04 := dbSemaphoreWorkflow("wf-04", 1*time.Second)
	wf04.Spec.Priority = new(int32(4))

	// wf-01 acquires lock as first to appear
	checkCanAcquire(ctx, t, syncMgr1, wf01)
	checkCannotAcquire(ctx, t, syncMgr2, wf02)
	checkCannotAcquire(ctx, t, syncMgr1, wf03)
	checkCannotAcquire(ctx, t, syncMgr2, wf04)
	// wf-01 releases lock
	syncMgr1.Release(ctx, wf01, wf01.Name, wf01.Spec.Synchronization)
	// wf-04 has highest priority, so should be next
	checkCannotAcquire(ctx, t, syncMgr1, wf03)
	checkCannotAcquire(ctx, t, syncMgr2, wf02)
	checkCanAcquire(ctx, t, syncMgr2, wf04)
	// recheck the others
	checkCannotAcquire(ctx, t, syncMgr1, wf03)
	checkCannotAcquire(ctx, t, syncMgr2, wf02)
	// wf-04 releases lock
	syncMgr2.Release(ctx, wf04, wf04.Name, wf04.Spec.Synchronization)
	checkCannotAcquire(ctx, t, syncMgr2, wf02)
	checkCanAcquire(ctx, t, syncMgr1, wf03)
	// wf-03 releases lock
	syncMgr1.Release(ctx, wf03, wf03.Name, wf03.Spec.Synchronization)
	checkCanAcquire(ctx, t, syncMgr2, wf02)
}

func TestSyncManagersSemaphoreAcquisitionWithPriority(t *testing.T) {
	for _, dbType := range testDBTypes {
		t.Run(string(dbType), func(t *testing.T) {
			testSyncManagersSemaphoreAcquisitionWithPriorityForDB(t, dbType)
		})
	}
}

func testSyncManagersContendingForSemaphore(t *testing.T, dbType sqldb.DBType) {
	ctx, deferfn, syncMgr1, syncMgr2 := setupMultipleLockManagers(t, dbType, 1)
	defer deferfn()

	// Create 4 workflows
	wfbase := wfv1.MustUnmarshalWorkflow(wfWithDatabaseSemaphore)
	var wg sync.WaitGroup
	lockCount := 0
	maxLockCount := 0
	testMtx := sync.Mutex{}

	// Function to run workflows for a sync manager
	runWorkflows := func(sm *Manager, name string, count int) {
		for testCounter := range count {
			wfCopy := wfbase.DeepCopy()
			wfName := fmt.Sprintf("%s-%d", name, testCounter)
			t.Log(wfName)
			wfCopy.Name = wfName
			wfCopy.CreationTimestamp = metav1.Time{Time: time.Now()}
			// Try to acquire lock
			var acquired bool
			for !acquired {
				var err error
				acquired, _, _, _, err = sm.TryAcquire(ctx, wfCopy, wfCopy.Name, wfCopy.Spec.Synchronization)
				if err != nil {
					t.Errorf("Error acquiring lock: %v", err)
					return
				}

				if acquired {
					testMtx.Lock()
					lockCount++
					t.Log(lockCount)
					if lockCount >= maxLockCount {
						maxLockCount = lockCount
					}
					testMtx.Unlock()

					// Simulate work
					time.Sleep(time.Millisecond * 10)

					// Release lock with a mutex to ensure we won't have lockCount at +1 after release
					testMtx.Lock()
					sm.Release(ctx, wfCopy, wfCopy.Name, wfCopy.Spec.Synchronization)
					lockCount--
					testMtx.Unlock()
				}
			}
		}
	}

	const iterationCount = 5
	// Start two goroutines
	wg.Go(func() { runWorkflows(syncMgr1, "wf1", iterationCount) })
	wg.Go(func() { runWorkflows(syncMgr2, "wf2", iterationCount) })
	wg.Wait()

	// Verify that at no point were multiple locks held
	if maxLockCount > 1 {
		t.Errorf("Multiple locks were held simultaneously: %d", maxLockCount)
	}
}

// hasKeyFor reports whether any state key belongs to the named workflow.
func hasKeyFor(keys []string, wfName string) bool {
	for _, k := range keys {
		if strings.Contains(k, wfName) {
			return true
		}
	}
	return false
}

// testGCKeepsOtherControllersPendingRowsForDB checks that one controller's queue garbage
// collection leaves the pending rows of other controllers alone, while still collecting its
// own. The GC lists the shared state table but validates each key against its own informer,
// where another controller's workflows never appear, so without a controller condition on the
// delete it evicts their queue entries every time it runs. The condition has to be narrow
// rather than merely present: scoping the delete to the wrong controller, or to none, would
// stop the GC collecting the stale rows it exists to collect, so both directions are asserted.
func testGCKeepsOtherControllersPendingRowsForDB(t *testing.T, dbType sqldb.DBType) {
	// Each controller's informer only knows about its own workflow.
	onlyKnows := func(name string) WorkflowExists {
		return func(key string) bool { return strings.Contains(key, name) }
	}
	ctx, deferfn, syncMgr1, syncMgr2 := setupMultipleLockManagersWithExistence(t, dbType, 1, onlyKnows("wf-01"), onlyKnows("wf-02"))
	defer deferfn()

	wf01 := dbSemaphoreWorkflow("wf-01", 3*time.Second)
	wf02 := dbSemaphoreWorkflow("wf-02", 2*time.Second)
	// wf-03 runs on test1, whose informer does not know it, so it is the stale row the
	// garbage collection is supposed to remove.
	wf03 := dbSemaphoreWorkflow("wf-03", 1*time.Second)

	// wf-01 holds the lock on controller test1. wf-02 waits on test2, wf-03 waits on test1.
	checkCanAcquire(ctx, t, syncMgr1, wf01)
	checkCannotAcquire(ctx, t, syncMgr2, wf02)
	checkCannotAcquire(ctx, t, syncMgr1, wf03)

	require.Len(t, syncMgr1.syncLockMap, 1)
	var lock semaphore
	for _, l := range syncMgr1.syncLockMap {
		lock = l
	}

	pending, err := lock.getCurrentPending(ctx)
	require.NoError(t, err)
	require.Len(t, pending, 2)
	require.True(t, hasKeyFor(pending, "wf-02"))
	require.True(t, hasKeyFor(pending, "wf-03"))

	// test1's garbage collection sees both pending keys in the shared state table and neither
	// in its informer, so it attempts to delete both.
	syncMgr1.CheckWorkflowExistence(ctx)

	holders, err := lock.getCurrentHolders(ctx)
	require.NoError(t, err)
	assert.Len(t, holders, 1, "own held row should survive garbage collection")
	pending, err = lock.getCurrentPending(ctx)
	require.NoError(t, err)
	assert.True(t, hasKeyFor(pending, "wf-02"), "another controller's pending row should not be garbage collected")
	assert.False(t, hasKeyFor(pending, "wf-03"), "own stale pending row should still be garbage collected")
	assert.Len(t, pending, 1)
}

func TestGCKeepsOtherControllersPendingRows(t *testing.T) {
	for _, dbType := range testDBTypes {
		t.Run(string(dbType), func(t *testing.T) {
			testGCKeepsOtherControllersPendingRowsForDB(t, dbType)
		})
	}
}

func TestSyncManagersContendingForSemaphore(t *testing.T) {
	for _, dbType := range testDBTypes {
		t.Run(string(dbType), func(t *testing.T) {
			testSyncManagersContendingForSemaphore(t, dbType)
		})
	}
}

func TestDatabaseLockDroppedWhenUnused(t *testing.T) {
	for _, dbType := range testDBTypes {
		t.Run(string(dbType), func(t *testing.T) {
			exists := func(string) bool { return true }
			ctx, deferfn, syncMgr1, syncMgr2 := setupMultipleLockManagersWithExistence(t, dbType, 1, exists, exists)
			defer deferfn()
			const lockName = "default/Database/my-db-semaphore"

			wf01 := dbSemaphoreWorkflow("wf-01", 2*time.Second)
			wf02 := dbSemaphoreWorkflow("wf-02", 1*time.Second)

			checkCanAcquire(ctx, t, syncMgr1, wf01)
			checkCannotAcquire(ctx, t, syncMgr2, wf02)

			// wf-02 still waits on the other controller, so neither drops the lock.
			syncMgr1.Release(ctx, wf01, wf01.Name, wf01.Spec.Synchronization)
			syncMgr1.CheckWorkflowExistence(ctx)
			syncMgr2.CheckWorkflowExistence(ctx)
			assert.Contains(t, syncMgr1.syncLockMap, lockName)
			assert.Contains(t, syncMgr2.syncLockMap, lockName)

			// wf-02 holds the lock now, then releases it.
			checkCanAcquire(ctx, t, syncMgr2, wf02)
			syncMgr1.CheckWorkflowExistence(ctx)
			assert.Contains(t, syncMgr1.syncLockMap, lockName)
			syncMgr2.Release(ctx, wf02, wf02.Name, wf02.Spec.Synchronization)
			assert.Contains(t, syncMgr2.syncLockMap, lockName)

			syncMgr1.CheckWorkflowExistence(ctx)
			syncMgr2.CheckWorkflowExistence(ctx)
			assert.NotContains(t, syncMgr1.syncLockMap, lockName)
			assert.NotContains(t, syncMgr2.syncLockMap, lockName)
		})
	}
}
