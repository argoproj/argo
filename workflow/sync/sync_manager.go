package sync

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/upper/db/v4"
	runtimeutil "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/sqldb"
	syncdb "github.com/argoproj/argo-workflows/v4/util/sync/db"
	wfmetrics "github.com/argoproj/argo-workflows/v4/workflow/metrics"
)

type (
	NextWorkflow   func(string)
	GetSyncLimit   func(context.Context, string) (int, error)
	WorkflowExists func(string) bool
)

type Manager struct {
	syncLockMap       map[string]semaphore
	lock              *sync.RWMutex
	nextWorkflow      NextWorkflow
	getSyncLimit      GetSyncLimit
	syncLimitCacheTTL time.Duration
	workflowExists    WorkflowExists
	dbInfo            syncdb.Info
	queries           syncdb.SyncQueries
	log               logging.Logger
	metrics           syncMetrics
	// queued records, by workflow key, the locks each holder key of that
	// workflow joined the queue of in prepAcquire and has not since acquired
	// or left. A holder waits in the queue of every lock it asks for, but its
	// status records at most one of them, so this is how a holder that will
	// never acquire its locks finds all of those queues again.
	queued map[string]map[string][]string
}

func (sm *Manager) WithMetrics(ctx context.Context, m *wfmetrics.Metrics) *Manager {
	sm.metrics = m
	if m != nil {
		if err := m.RegisterLockGauges(sm.LockMetrics); err != nil {
			sm.log.WithError(err).Error(ctx, "failed to register lock gauge callbacks")
			os.Exit(1)
		}
	}
	return sm
}

type lockTypeName string

const (
	lockTypeSemaphore lockTypeName = "semaphore"
	lockTypeMutex     lockTypeName = "mutex"
)

// NewLockManager creates a new lock manager
func NewLockManager(ctx context.Context, kubectlConfig kubernetes.Interface, namespace string, config *config.SyncConfig, getSyncLimit GetSyncLimit, nextWorkflow NextWorkflow, workflowExists WorkflowExists, ensureDBConnection bool) (*Manager, error) {
	var sessionProxy *sqldb.SessionProxy
	var err error
	if config != nil && ensureDBConnection {
		sessionProxy, err = sqldb.NewSessionProxy(ctx, sqldb.SessionProxyConfig{KubectlConfig: kubectlConfig, Namespace: namespace, DBConfig: config.DBConfig})
		if err != nil {
			return nil, err
		}
	}
	return createLockManager(ctx, sessionProxy, config, getSyncLimit, nextWorkflow, workflowExists), nil
}

func createLockManager(ctx context.Context, sessionProxy *sqldb.SessionProxy, config *config.SyncConfig, getSyncLimit GetSyncLimit, nextWorkflow NextWorkflow, workflowExists WorkflowExists) *Manager {
	syncLimitCacheTTL := time.Duration(0)
	if config != nil && config.SemaphoreLimitCacheSeconds != nil {
		syncLimitCacheTTL = time.Duration(*config.SemaphoreLimitCacheSeconds) * time.Second
	}
	ctx, log := logging.RequireLoggerFromContext(ctx).WithField("component", "lock_manager").InContext(ctx)

	log.WithField("syncLimitCacheTTL", syncLimitCacheTTL).Info(ctx, "Sync manager ttl")
	dbInfo := syncdb.Info{
		SessionProxy: sessionProxy,
		Config:       syncdb.ConfigFromConfig(config),
	}
	sm := &Manager{
		syncLockMap:       make(map[string]semaphore),
		queued:            make(map[string]map[string][]string),
		lock:              &sync.RWMutex{},
		nextWorkflow:      nextWorkflow,
		getSyncLimit:      getSyncLimit,
		syncLimitCacheTTL: syncLimitCacheTTL,
		workflowExists:    workflowExists,
		dbInfo:            dbInfo,
		queries:           syncdb.NewSyncQueries(sessionProxy, dbInfo.Config),
		log:               log,
	}
	log.WithField("dbConfigured", sm.dbInfo.SessionProxy != nil).Info(ctx, "Sync manager initialized")
	sm.dbInfo.Migrate(ctx)

	if sm.dbInfo.SessionProxy != nil {
		sm.backgroundNotifier(ctx, config.PollSeconds)
		sm.dbControllerHeartbeat(ctx, config.HeartbeatSeconds)
	}
	return sm
}

func (sm *Manager) getWorkflowKey(key string) (string, error) {
	if key == "" {
		return "", fmt.Errorf("holderkey is empty")
	}
	items := strings.Split(key, "/")
	if len(items) < 2 {
		return "", fmt.Errorf("invalid holderkey format")
	}
	return fmt.Sprintf("%s/%s", items[0], items[1]), nil
}

func (sm *Manager) CheckWorkflowExistence(ctx context.Context) {
	defer runtimeutil.HandleCrashWithContext(ctx, runtimeutil.PanicHandlers...)

	sm.lock.Lock()
	defer sm.lock.Unlock()

	sm.log.Debug(ctx, "Check the workflow existence")
	for lockName, lock := range sm.syncLockMap {
		// Poisoned locks are kept until restart.
		if _, poisoned := lock.(*poisonedLock); poisoned {
			continue
		}
		holders, pending, err := lockState(ctx, lock)
		if err != nil {
			sm.log.WithField("lockName", lockName).WithError(err).Error(ctx, "failed to read lock state")
			continue
		}
		changed := false
		keys := slices.Concat(holders, pending)
		for _, holderKeys := range keys {
			wfKey, err := sm.getWorkflowKey(holderKeys)
			if err != nil {
				continue
			}
			if !sm.workflowExists(wfKey) {
				lock.release(ctx, holderKeys)
				if err := lock.removeFromQueue(ctx, holderKeys); err != nil {
					sm.log.WithField("holderKeys", holderKeys).WithError(err).Warn(ctx, "failed to remove from queue")
				}
				changed = true
			}
		}
		if changed {
			var readErr error
			if holders, pending, readErr = lockState(ctx, lock); readErr != nil {
				sm.log.WithField("lockName", lockName).WithError(readErr).Error(ctx, "failed to read lock state")
				continue
			}
		}
		// Drop a lock that nothing holds or waits for, so the map does not keep
		// an entry for every lock name ever used. The next TryAcquire for the
		// name builds the lock again.
		if len(holders) == 0 && len(pending) == 0 {
			delete(sm.syncLockMap, lockName)
		}
	}
	for wfKey := range sm.queued {
		if !sm.workflowExists(wfKey) {
			delete(sm.queued, wfKey)
		}
	}
}

// lockState reads the keys holding lock and the keys waiting for it.
func lockState(ctx context.Context, lock semaphore) (holders, pending []string, err error) {
	if holders, err = lock.getCurrentHolders(ctx); err != nil {
		return nil, nil, fmt.Errorf("failed to get current lock holders: %w", err)
	}
	if pending, err = lock.getCurrentPending(ctx); err != nil {
		return nil, nil, fmt.Errorf("failed to get current lock pending: %w", err)
	}
	return holders, pending, nil
}

func getUpgradedKey(wf *wfv1.Workflow, key string, level LevelType) string {
	if wfv1.CheckHolderKeyVersion(key) == wfv1.HoldingNameV1 {
		if level == WorkflowLevel {
			return getHolderKey(wf, "")
		}
		return getHolderKey(wf, key)
	}
	return key
}

// upgradeHolderKey resolves a holder key recorded in a Workflow's
// synchronization status into the key form the in-memory lock expects.
//
// V2 keys are self-describing - they already encode whether the hold is at the
// workflow level (ns/wfname) or the template level (ns/wfname/nodeID) - so they
// are returned verbatim and no spec lookup is needed. Only legacy V1 keys are
// ambiguous and require getWorkflowSyncLevelByName to determine the level. This
// matters for workflowTemplateRef workflows, whose wf.Spec is empty: a V2 key
// can be re-established without ever resolving a level from the spec.
func upgradeHolderKey(ctx context.Context, wf *wfv1.Workflow, holderKey, lockName string) (string, error) {
	if wfv1.CheckHolderKeyVersion(holderKey) != wfv1.HoldingNameV1 {
		return holderKey, nil
	}
	level, err := getWorkflowSyncLevelByName(ctx, wf, lockName)
	if err != nil {
		return "", err
	}
	return getUpgradedKey(wf, holderKey, level), nil
}

type LevelType int

const (
	WorkflowLevel LevelType = 1
	TemplateLevel LevelType = 2
	ErrorLevel    LevelType = 3
)

// HoldingNameV1 keys can be of the form
// x where x is a workflow name
// unfortunately this doesn't differentiate between workflow level keys
// and template level keys. So upgrading is a bit tricky here.

// given a legacy holding name x, namespace y and workflow name z.
// in the case of a workflow level
// if x != z
// upgradedKey := y/z
// elseif x == z
// upgradedKey := y/z
// in the case of a template level
// if x != z
// upgradedKey := y/z/x
// elif x == z
// upgradedKey := y/z/x

// there is a possibility that
// a synchronization exists both at the template level
// and at the workflow level -> impossible to upgrade correctly
// due to ambiguity. Currently we just assume workflow level.
func getWorkflowSyncLevelByName(ctx context.Context, wf *wfv1.Workflow, lockName string) (LevelType, error) {
	// For workflowTemplateRef workflows wf.Spec.Synchronization and
	// wf.Spec.Templates are empty; the rendered spec lives in
	// wf.Status.StoredWorkflowSpec. Inspect both so the level can be resolved
	// regardless of where the synchronization block was declared.
	syncBlocks := []*wfv1.Synchronization{wf.Spec.Synchronization}
	templates := wf.Spec.Templates
	if wf.Status.StoredWorkflowSpec != nil {
		syncBlocks = append(syncBlocks, wf.Status.StoredWorkflowSpec.Synchronization)
		// slices.Concat allocates a fresh backing array; a plain append could
		// write into wf.Spec.Templates' spare capacity and corrupt the caller's
		// slice (which aliases the workflow in wfs).
		templates = slices.Concat(wf.Spec.Templates, wf.Status.StoredWorkflowSpec.Templates)
	}

	for _, sync := range syncBlocks {
		if sync == nil {
			continue
		}
		syncItems, err := allSyncItems(sync)
		if err != nil {
			return ErrorLevel, err
		}
		for _, syncItem := range syncItems {
			syncLockName, err := syncItem.lockName(wf.Namespace)
			if err != nil {
				return ErrorLevel, err
			}
			if lockName == syncLockName.String(ctx) {
				return WorkflowLevel, nil
			}
		}
	}

	var lastErr error
	for _, template := range templates {
		if template.Synchronization != nil {
			syncItems, err := allSyncItems(template.Synchronization)
			if err != nil {
				return ErrorLevel, err
			}
			for _, syncItem := range syncItems {
				syncLockName, err := syncItem.lockName(wf.Namespace)
				if err != nil {
					lastErr = err
					continue
				}
				if lockName == syncLockName.String(ctx) {
					return TemplateLevel, nil
				}
			}
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("was unable to determine level for %s", lockName)
	}
	return ErrorLevel, lastErr
}

// initFailureFatal reports whether a failure to (re)establish a lock at startup
// is unrecoverable and must fail closed (crashloop). Only two cases qualify:
//   - the lock name is undecodable, so there is no key to poison under and no way
//     to prove the workflow's spec re-acquires the same lock; and
//   - the lock is database-backed but no database session is configured, so
//     nothing can back the lock.
//
// Everything else - a transient ConfigMap/DB read failure, a limit fetch
// returning 0 - is recoverable: the name decodes, so the lock can be poisoned
// (the poison key matches what a racer would compute) without halting the whole
// controller.
func (sm *Manager) initFailureFatal(ctx context.Context, lockName string) bool {
	decoded, err := DecodeLockName(ctx, lockName)
	if err != nil {
		return true
	}
	return decoded.getKind() == lockKindDatabase && sm.dbInfo.SessionProxy == nil
}

// poison installs a poisoned lock, refusing all acquires until the next restart.
func (sm *Manager) poison(ctx context.Context, lockName, reason string) {
	sm.log.WithField("lock", lockName).WithField("reason", reason).Warn(ctx, "poisoning lock")
	sm.syncLockMap[lockName] = newPoisonedLock(lockName, reason)
}

// reestablishHolder re-establishes a single recorded holder of lockName in the
// in-memory lock map. lockType is "semaphore" or "mutex" (for logging) and
// initLock builds the backing lock when it is not yet present.
//
// It always reads the current lock from the map (never a stale local), so a lock
// poisoned by a previous holder stays poisoned and is not acquired on an orphaned
// object. A returned error is fatal (see initFailureFatal). An init failure or an
// unresolvable holder key poisons the lock. A non-empty staleReason means the
// hold could not be verified against its backing store (database-backed locks
// only); the caller fails the workflow, whose teardown releases its locks.
//
// Poisoning, not leaving absent, is required for the init-failure case: a
// ConfigMap-backed semaphore keeps its holders only in memory, so if we left the
// lock absent, prepAcquire would later rebuild it with zero holders once the
// backend recovered and let a racer acquire the slot this holder still owns. The
// poison is lock-scoped and clears on the next controller restart.
func (sm *Manager) reestablishHolder(ctx context.Context, wf *wfv1.Workflow, lockType, lockName, holder string, initLock func(context.Context, string) (semaphore, error)) (staleReason string, fatalErr error) {
	if sm.syncLockMap[lockName] == nil {
		lock, err := initLock(ctx, lockName)
		if err != nil {
			if sm.initFailureFatal(ctx, lockName) {
				// Undecodable name or a database hold with no session: we cannot
				// poison to protect the recorded hold, so halt for an operator
				// rather than risk a silent double-acquire.
				sm.log.WithField(lockType, lockName).WithError(err).Error(ctx, "cannot initialize lock, failing closed")
				return "", fmt.Errorf("cannot re-establish %s %q held by workflow %s/%s at startup: %w", lockType, lockName, wf.Namespace, wf.Name, err)
			}
			// Recoverable (e.g. transient ConfigMap unavailability) but the name
			// decodes, so poison protects the recorded hold without crashlooping.
			// Leaving the lock absent would be unsound: an in-memory semaphore
			// rebuilt later would have zero holders and let a racer double-acquire.
			sm.poison(ctx, lockName, fmt.Sprintf("controller could not initialize lock at startup: %v", err))
			return "", nil
		}
		sm.syncLockMap[lockName] = lock
	}

	if holder == "" {
		return "", nil
	}

	key, err := upgradeHolderKey(ctx, wf, holder, lockName)
	if err != nil {
		sm.poison(ctx, lockName, fmt.Sprintf("controller could not re-establish recorded holder %q at startup: %v", holder, err))
		return "", nil
	}

	// Re-read from the map: a previous holder of this same lock may have poisoned
	// it, in which case reacquire is a no-op and we must not resurrect it.
	lock := sm.syncLockMap[lockName]
	// For in-memory locks reacquire force-registers the hold ignoring the limit,
	// so the recorded hold is always represented: dropping it would let a racer
	// double-acquire a semaphore whose holders exceed a lowered limit, and
	// poisoning would block the whole shared lock over a routine limit change.
	// For database-backed locks the database is the single source of truth and
	// reacquire only asserts the hold is still recorded there; if it is not, the
	// workflow's recorded hold is stale and the workflow is failed rather than
	// left to run on a hold the database no longer backs.
	if err := lock.reacquire(ctx, key, sm.dbInfo.SessionProxy); err != nil {
		sm.log.WithFields(logging.Fields{"key": key, lockType: lockName}).WithError(err).Warn(ctx, "could not re-establish recorded holder, failing the workflow")
		return fmt.Sprintf("could not re-establish %s %q at controller startup: %v", lockType, lockName, err), nil
	}
	sm.log.WithFields(logging.Fields{"key": key, lockType: lockName}).Info(ctx, "re-established recorded holder")
	return "", nil
}

// StaleHold records a workflow whose recorded hold on a database-backed lock
// could not be verified against the database during Initialize. The database
// is the single source of truth for such locks, so the workflow is running on
// a hold the database no longer backs (e.g. it was expired while the
// controller was down and may since have been acquired by another holder).
// The controller fails these workflows; their teardown releases any locks
// they still hold.
type StaleHold struct {
	WF     *wfv1.Workflow
	Reason string
}

// Initialize re-establishes, in the in-memory lock map, the holds that Running
// workflows record in their status.
//
// It fails closed only when a holder is genuinely unrecoverable (see
// initFailureFatal): an undecodable lock name, or a database-backed hold with no
// database session. Those return an error the controller treats as fatal,
// because we can neither poison the lock nor prove the spec re-acquires it, so
// continuing risks a silent double-acquire.
//
// Recoverable failures never crashloop: a lock that cannot be built (transient
// ConfigMap/DB read) or whose holder key is unresolvable is poisoned (lock-scoped,
// clears on restart). A database-backed hold that the database no longer records
// is returned as a StaleHold (at most one per workflow) for the controller to
// fail the workflow.
func (sm *Manager) Initialize(ctx context.Context, wfs []wfv1.Workflow) ([]StaleHold, error) {
	// Hold the lock for the whole pass: a DB-backed Manager starts its
	// backgroundNotifier goroutine in createLockManager (before initManagers
	// calls Initialize), and that goroutine iterates syncLockMap under sm.lock.
	sm.lock.Lock()
	defer sm.lock.Unlock()

	var staleHolds []StaleHold
	for i := range wfs {
		wf := &wfs[i]
		if wf.Status.Synchronization == nil {
			continue
		}

		// Record only the first stale hold per workflow (failing it once is
		// enough), but keep re-establishing its remaining holds: they are real
		// until the failed workflow's teardown releases them, and dropping one
		// from the in-memory map would let a racer double-acquire it.
		stale := func(reason string) {
			// neat way to prevent double counting workflows, this works because we iterate workflow by workflow
			// we only need to ask was the last stale workflow the same as this one as a result.
			if len(staleHolds) == 0 || staleHolds[len(staleHolds)-1].WF != wf {
				staleHolds = append(staleHolds, StaleHold{WF: wf, Reason: reason})
			}
		}

		if wf.Status.Synchronization.Semaphore != nil {
			for _, holding := range wf.Status.Synchronization.Semaphore.Holding {
				for _, holder := range holding.Holders {
					reason, err := sm.reestablishHolder(ctx, wf, "semaphore", holding.Semaphore, holder, func(ctx context.Context, name string) (semaphore, error) {
						return sm.initializeSemaphore(ctx, name)
					})
					if err != nil {
						return nil, err
					}
					if reason != "" {
						stale(reason)
					}
				}
			}
		}

		if wf.Status.Synchronization.Mutex != nil {
			for _, holding := range wf.Status.Synchronization.Mutex.Holding {
				reason, err := sm.reestablishHolder(ctx, wf, "mutex", holding.Mutex, holding.Holder, func(ctx context.Context, name string) (semaphore, error) {
					return sm.initializeMutex(ctx, name)
				})
				if err != nil {
					return nil, err
				}
				if reason != "" {
					stale(reason)
				}
			}
		}
	}
	sm.log.Info(ctx, "Sync manager initialized successfully")
	return staleHolds, nil
}

// TryAcquire tries to acquire the lock from semaphore.
// It returns status of acquiring a lock , status of Workflow status updated, waiting message if lock is not available, the failed lock, and any error encountered
func (sm *Manager) TryAcquire(ctx context.Context, wf *wfv1.Workflow, nodeName string, syncLockRef *wfv1.Synchronization) (bool, bool, string, string, error) {
	sm.lock.Lock()
	defer sm.lock.Unlock()

	if syncLockRef == nil {
		return false, false, "", "", fmt.Errorf("cannot acquire lock from nil Synchronization")
	}

	failedLockName := ""
	syncItems, err := allSyncItems(syncLockRef)
	if err != nil {
		return false, false, "", failedLockName, fmt.Errorf("requested configuration is invalid: %w", err)
	}
	holderKey := getHolderKey(wf, nodeName)

	lockKeys := make([]string, len(syncItems))
	for i, syncItem := range syncItems {
		syncLockName, lockNameErr := syncItem.lockName(wf.Namespace)
		if lockNameErr != nil {
			return false, false, "", failedLockName, fmt.Errorf("requested configuration is invalid: %w", lockNameErr)
		}
		sm.log.WithField("syncLockName", syncLockName).Info(ctx, "TryAcquire")
		lockKeys[i] = syncLockName.String(ctx)
	}

	if ok, msg, prepLockName, prepErr := sm.prepAcquire(ctx, wf, holderKey, syncItems, lockKeys); !ok {
		return false, false, msg, prepLockName, prepErr
	}

	needDB, err := needDBSession(ctx, lockKeys)
	if err != nil {
		return false, false, "", failedLockName, fmt.Errorf("couldn't decode locks for session: %w", err)
	}
	if needDB && sm.dbInfo.SessionProxy == nil {
		return false, false, "", failedLockName, fmt.Errorf("synchronization database session is not available")
	}
	if needDB {
		var updated bool
		var already bool
		var msg string
		var newly []*acquiredLock
		backoff := dbRetryBackoff
		// tryAcquireImpl mutates wf.Status.Synchronization in memory before the
		// transaction commits. Snapshot it and roll each failed attempt back, so
		// that attempts are independent and an error return leaves the caller's
		// status exactly as it was - otherwise an abort leaves a Holding entry
		// for a row the database rolled back, which would be persisted and then
		// failed as a stale hold on the next controller restart.
		syncStatus := wf.Status.Synchronization.DeepCopy()
		attempt := 0
		err = retry.OnError(backoff, IsRetryableSyncError, func() error {
			attempt++
			sm.log.WithFields(logging.Fields{
				"holderKey": holderKey,
				"attempt":   attempt,
			}).Info(ctx, "TryAcquire - starting transaction")
			txErr := sm.dbInfo.SessionProxy.TxWith(ctx, func(sp *sqldb.SessionProxy) error {
				var implErr error
				already, updated, msg, failedLockName, newly, implErr = sm.tryAcquireImpl(ctx, wf, sp, holderKey, failedLockName, syncItems, lockKeys)
				return implErr
			}, &sql.TxOptions{Isolation: sql.LevelSerializable, ReadOnly: false})
			if txErr != nil {
				wf.Status.Synchronization = syncStatus.DeepCopy()
				sm.log.WithFields(logging.Fields{
					"holderKey": holderKey,
					"attempt":   attempt,
					"error":     txErr,
					"retryable": IsRetryableSyncError(txErr),
				}).Info(ctx, "TryAcquire - transaction failed")
			}
			return txErr
		})
		if err != nil {
			return false, false, "", failedLockName, err
		}
		sm.recordAcquisitions(ctx, wf, newly)
		if already {
			// Acquiring took the holder out of every queue.
			sm.forgetQueued(holderKey)
		}
		return already, updated, msg, failedLockName, nil
	}
	already, updated, msg, failedLockName, newly, err := sm.tryAcquireImpl(ctx, wf, nil, holderKey, failedLockName, syncItems, lockKeys)
	if err == nil {
		sm.recordAcquisitions(ctx, wf, newly)
		if already {
			sm.forgetQueued(holderKey)
		}
	}
	return already, updated, msg, failedLockName, err
}

// dbRetryBackoff bounds the in-place retries of the TryAcquire transaction.
// sm.lock is held for the whole loop, so each sleep is capped modestly. Jitter
// prevents a fleet of replicas from retrying in lockstep after a shared
// conflict burst. An error that survives these retries is surfaced to the
// caller, which classifies it (sqldb.IsSerializationConflict, IsTransientErr)
// and requeues the workflow rather than failing it.
var dbRetryBackoff = wait.Backoff{
	Steps:    5,
	Duration: 10 * time.Millisecond,
	Factor:   2.0,
	Jitter:   0.5,
	Cap:      600 * time.Millisecond,
}

// IsRetryableSyncError reports whether a TryAcquire transaction failure should
// be retried. A conflict reported by the database driver itself is always
// retryable; the substring match against the driver's text (serialization
// conflicts, deadlocks, explicit rollbacks) remains as a fallback for errors
// that arrive with the driver type stringified away by an intermediate layer.
func IsRetryableSyncError(err error) bool {
	if err == nil {
		return false
	}
	if sqldb.IsSerializationConflict(err) {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "serialization") ||
		strings.Contains(s, "dependencies") ||
		strings.Contains(s, "deadlock") ||
		strings.Contains(s, "rollback")
}

func (sm *Manager) prepAcquire(ctx context.Context, wf *wfv1.Workflow, holderKey string, syncItems []*syncItem, lockKeys []string) (bool, string, string, error) {
	for i, lockKey := range lockKeys {
		lock, found := sm.syncLockMap[lockKey]
		if !found {
			var err error
			switch syncItems[i].getType() {
			case wfv1.SynchronizationTypeSemaphore:
				lock, err = sm.initializeSemaphore(ctx, lockKey)
			case wfv1.SynchronizationTypeMutex:
				lock, err = sm.initializeMutex(ctx, lockKey)
			default:
				return false, "bug: unknown synchronization type in prepAcquire", lockKey, fmt.Errorf("unknown Synchronization Type")
			}
			if err != nil {
				return false, "failed to initialize lock", lockKey, err
			}
			sm.syncLockMap[lockKey] = lock
		}

		var priority int32
		if wf.Spec.Priority != nil {
			priority = *wf.Spec.Priority
		} else {
			priority = 0
		}
		creationTime := wf.CreationTimestamp
		ensureInit(wf, syncItems[i].getType())
		if err := lock.addToQueue(ctx, holderKey, priority, creationTime.Time); err != nil {
			return false, fmt.Sprintf("Failed to add to queue: %v", err), lockKey, err
		}
		sm.recordQueued(holderKey, lockKey)
	}
	return true, "", "", nil
}

// recordQueued records that holderKey has joined the queue of lockKey.
func (sm *Manager) recordQueued(holderKey, lockKey string) {
	wfKey, err := sm.getWorkflowKey(holderKey)
	if err != nil {
		return
	}
	holders, ok := sm.queued[wfKey]
	if !ok {
		holders = make(map[string][]string)
		sm.queued[wfKey] = holders
	}
	if !slices.Contains(holders[holderKey], lockKey) {
		holders[holderKey] = append(holders[holderKey], lockKey)
	}
}

// forgetQueued forgets the queues holderKey has joined.
func (sm *Manager) forgetQueued(holderKey string) {
	wfKey, err := sm.getWorkflowKey(holderKey)
	if err != nil {
		return
	}
	delete(sm.queued[wfKey], holderKey)
	if len(sm.queued[wfKey]) == 0 {
		delete(sm.queued, wfKey)
	}
}

// dequeue removes holderKey from the queue of every lock it has joined, and
// notifies the waiters of those locks, which it may have been keeping from
// the front. It releases no lock holderKey holds. The queues it could not be
// removed from are kept, so that a later dequeue tries them again.
func (sm *Manager) dequeue(ctx context.Context, holderKey string) {
	wfKey, err := sm.getWorkflowKey(holderKey)
	if err != nil {
		return
	}
	var failed, leftDB []string
	for _, lockKey := range sm.queued[wfKey][holderKey] {
		lock, ok := sm.syncLockMap[lockKey]
		if !ok {
			continue
		}
		if _, ok := lock.(*databaseSemaphore); ok {
			leftDB = append(leftDB, lockKey)
			continue
		}
		if err := lock.removeFromQueue(ctx, holderKey); err != nil {
			sm.log.WithFields(logging.Fields{"holderKey": holderKey, "lock": lockKey}).WithError(err).Warn(ctx, "Error removing from queue")
			failed = append(failed, lockKey)
			continue
		}
		lock.notifyWaiters(ctx)
	}
	// The database queues outlive the controller, and one that has restarted
	// does not know which of them holderKey joined: leave all of them with one
	// query. The waiters of those it does not know are notified when the
	// background notifier next probes their locks.
	if sm.removeHolderFromDatabaseQueues(ctx, holderKey) {
		for _, lockKey := range leftDB {
			sm.syncLockMap[lockKey].notifyWaiters(ctx)
		}
	} else {
		failed = append(failed, leftDB...)
	}
	if len(failed) > 0 {
		sm.queued[wfKey][holderKey] = failed
		return
	}
	sm.forgetQueued(holderKey)
}

type acquiredLock struct {
	name string
	kind wfv1.SynchronizationType
}

func (sm *Manager) tryAcquireImpl(ctx context.Context, wf *wfv1.Workflow, tx *sqldb.SessionProxy, holderKey string, failedLockName string, syncItems []*syncItem, lockKeys []string) (bool, bool, string, string, []*acquiredLock, error) {
	defer sm.unlockAll(ctx, lockKeys)
	allAcquirable := true
	msg := ""
	for _, lockKey := range lockKeys {
		lock, found := sm.syncLockMap[lockKey]
		if !found {
			return false, false, "", failedLockName, nil, fmt.Errorf("bug: lock not found: %s", lockKey)
		}
		if lock.lock(ctx) {
			acquired, already, newMsg := lock.checkAcquire(ctx, holderKey, tx)
			if !acquired && !already {
				allAcquirable = false
				if msg == "" {
					msg = newMsg
				}
				if failedLockName == "" {
					failedLockName = lockKey
				}
			}
		} else {
			allAcquirable = false
			msg = "failed to lock()"
			if failedLockName == "" {
				failedLockName = lockKey
			}
		}
	}

	switch {
	case allAcquirable:
		updated := false
		var newly []*acquiredLock
		for i, lockKey := range lockKeys {
			lock := sm.syncLockMap[lockKey]
			var acquired bool
			var acquireErr error
			acquired, msg, acquireErr = lock.tryAcquire(ctx, holderKey, tx)
			if acquireErr != nil {
				// Surface the underlying error so callers (e.g. TryAcquire's
				// retry loop) can decide whether it is retryable. Transient
				// database errors like PostgreSQL SQLSTATE 40001 must reach
				// the retry detector untouched.
				return false, false, "", failedLockName, nil, acquireErr
			}
			if !acquired {
				return false, false, "", failedLockName, nil, fmt.Errorf("bug: failed to acquire something that should have been checked: %s", msg)
			}
			currentHolders, err := sm.getCurrentLockHolders(ctx, lockKey)
			if err != nil {
				return false, false, "", failedLockName, nil, fmt.Errorf("failed to get current lock holders: %w", err)
			}
			if wf.Status.Synchronization.GetStatus(syncItems[i].getType()).LockAcquired(holderKey, lockKey, currentHolders) {
				updated = true
				newly = append(newly, &acquiredLock{name: lockKey, kind: syncItems[i].getType()})
			}
		}
		return true, updated, msg, failedLockName, newly, nil
	default: // Not all acquirable
		updated := false
		for i, lockKey := range lockKeys {
			currentHolders, err := sm.getCurrentLockHolders(ctx, lockKey)
			if err != nil {
				return false, false, "", failedLockName, nil, fmt.Errorf("failed to get current lock holders: %w", err)
			}
			if wf.Status.Synchronization.GetStatus(syncItems[i].getType()).LockWaiting(holderKey, lockKey, currentHolders) {
				updated = true
			}
		}
		return false, updated, msg, failedLockName, nil, nil
	}
}

func (sm *Manager) recordAcquisitions(ctx context.Context, wf *wfv1.Workflow, newly []*acquiredLock) {
	if sm.metrics == nil || wf == nil || len(newly) == 0 {
		return
	}
	for _, l := range newly {
		namespace, name, storage, ok := parseLockKey(l.name)
		if !ok {
			continue
		}
		sm.metrics.RecordLockTaken(ctx, syncTypeLabel(l.kind), storage, name, namespace)
	}
}

func (sm *Manager) unlockAll(ctx context.Context, lockKeys []string) {
	for _, lockKey := range lockKeys {
		lock := sm.syncLockMap[lockKey]
		lock.unlock(ctx)
	}
}

func (sm *Manager) Release(ctx context.Context, wf *wfv1.Workflow, nodeName string, syncRef *wfv1.Synchronization) {
	if syncRef == nil {
		return
	}

	sm.lock.Lock()
	defer sm.lock.Unlock()

	holderKey := getHolderKey(wf, nodeName)
	sm.log.WithField("holderKey", holderKey).Info(ctx, "Release")
	// Ignoring error here is as good as it's going to be, we shouldn't get here as we should
	// should never have acquired anything if this errored
	syncItems, _ := allSyncItems(syncRef)

	for _, syncItem := range syncItems {
		lockName, err := syncItem.lockName(wf.Namespace)
		if err != nil {
			return
		}
		key := lockName.String(ctx)
		if syncLockHolder, ok := sm.syncLockMap[key]; ok {
			syncLockHolder.release(ctx, holderKey)
			if err := syncLockHolder.removeFromQueue(ctx, holderKey); err != nil {
				sm.log.WithField("holderKey", holderKey).WithError(err).Warn(ctx, "Error removing from queue")
			}
		}
		// Clear the status even when the lock is not in the map: the sweep in
		// CheckWorkflowExistence drops idle locks, and a retried Release can come
		// from a stale copy of the workflow that still lists the hold.
		if wf.Status.Synchronization != nil {
			s := wf.Status.Synchronization.GetStatus(syncItem.getType())
			if s != nil {
				s.LockReleased(holderKey, key)
			}
		}
	}
	sm.forgetQueued(holderKey)
}

// Dequeue removes the node nodeName of wf (or wf itself, for "") from the
// queue of every lock it has joined, without releasing any lock it holds. It
// is for a node that errored while it may still be waiting for its locks and
// so will never acquire them: left in a queue, it would keep every later
// waiter from the front of that queue, even of a free lock.
func (sm *Manager) Dequeue(ctx context.Context, wf *wfv1.Workflow, nodeName string) {
	sm.lock.Lock()
	defer sm.lock.Unlock()

	sm.dequeue(ctx, getHolderKey(wf, nodeName))
}

// removeFromDatabaseQueues removes wf and its nodes from the queues of every
// database-backed lock, with one query. Those queues outlive the controller,
// and one that has restarted no longer knows which of them wf or its nodes
// joined. It reports whether the queues were left.
func (sm *Manager) removeFromDatabaseQueues(ctx context.Context, wf *wfv1.Workflow) bool {
	if sm.dbInfo.SessionProxy == nil {
		return true
	}
	wfKey := getHolderKey(wf, "")
	if err := sm.queries.RemoveWorkflowFromQueues(ctx, wfKey, sm.dbInfo.Config.ControllerName); err != nil {
		sm.log.WithField("key", wfKey).WithError(err).Warn(ctx, "Error removing from database queues")
		return false
	}
	return true
}

// removeHolderFromDatabaseQueues removes holderKey alone from the queues of
// every database-backed lock, with one query. It reports whether the queues
// were left.
func (sm *Manager) removeHolderFromDatabaseQueues(ctx context.Context, holderKey string) bool {
	if sm.dbInfo.SessionProxy == nil {
		return true
	}
	if err := sm.queries.RemoveHolderFromQueues(ctx, holderKey, sm.dbInfo.Config.ControllerName); err != nil {
		sm.log.WithField("holderKey", holderKey).WithError(err).Warn(ctx, "Error removing from database queues")
		return false
	}
	return true
}

// leaveQueue removes holderKey from the queue of the in-memory lock lockKey
// for ReleaseAll, and adds the lock to left, whose waiters ReleaseAll notifies
// once the workflow has left all its queues. A database-backed lock is only
// added to leftDB: ReleaseAll leaves all of those queues with one query.
func (sm *Manager) leaveQueue(ctx context.Context, lockKey, holderKey string, left, leftDB map[string]semaphore) {
	lock, ok := sm.syncLockMap[lockKey]
	if !ok {
		return
	}
	if _, ok := lock.(*databaseSemaphore); ok {
		leftDB[lockKey] = lock
		return
	}
	if err := lock.removeFromQueue(ctx, holderKey); err != nil {
		sm.log.WithFields(logging.Fields{"holderKey": holderKey, "lock": lockKey}).WithError(err).Warn(ctx, "Error removing from queue")
		return
	}
	left[lockKey] = lock
}

func (sm *Manager) ReleaseAll(ctx context.Context, wf *wfv1.Workflow) bool {
	sm.lock.Lock()
	defer sm.lock.Unlock()

	if wf.Status.Synchronization == nil {
		return true
	}

	// The locks whose queues the workflow leaves, in memory and in the database.
	left := make(map[string]semaphore)
	leftDB := make(map[string]semaphore)

	if wf.Status.Synchronization.Semaphore != nil {
		for _, holding := range wf.Status.Synchronization.Semaphore.Holding {
			syncLockHolder := sm.syncLockMap[holding.Semaphore]
			if syncLockHolder == nil {
				continue
			}

			// LockReleased rewrites holding.Holders in place (slices.DeleteFunc
			// compacts the shared backing array), so iterate over a copy:
			// ranging over the live slice skips holders as it shrinks, leaking
			// their semaphore slots. The mutex branch below copies for the
			// same reason.
			holders := make([]string, len(holding.Holders))
			copy(holders, holding.Holders)
			for _, holderKey := range holders {
				syncLockHolder.release(ctx, holderKey)
				wf.Status.Synchronization.Semaphore.LockReleased(holderKey, holding.Semaphore)
				sm.log.WithFields(logging.Fields{"holderKey": holderKey, "semaphore": holding.Semaphore}).Info(ctx, "Lock released")
			}
		}

		// Remove the pending Workflow level semaphore keys
		for _, waiting := range wf.Status.Synchronization.Semaphore.Waiting {
			sm.leaveQueue(ctx, waiting.Semaphore, getHolderKey(wf, ""), left, leftDB)
		}
		wf.Status.Synchronization.Semaphore = nil
	}

	if wf.Status.Synchronization.Mutex != nil {
		h := make([]wfv1.MutexHolding, len(wf.Status.Synchronization.Mutex.Holding))
		copy(h, wf.Status.Synchronization.Mutex.Holding)
		for _, holding := range h {
			syncLockHolder := sm.syncLockMap[holding.Mutex]
			if syncLockHolder == nil {
				continue
			}

			syncLockHolder.release(ctx, holding.Holder)
			wf.Status.Synchronization.Mutex.LockReleased(holding.Holder, holding.Mutex)
			sm.log.WithFields(logging.Fields{"holderKey": holding.Holder, "mutex": holding.Mutex}).Info(ctx, "Lock released")
		}

		// Remove the pending Workflow level mutex keys
		for _, waiting := range wf.Status.Synchronization.Mutex.Waiting {
			sm.leaveQueue(ctx, waiting.Mutex, getHolderKey(wf, ""), left, leftDB)
		}
		wf.Status.Synchronization.Mutex = nil
	}

	for _, node := range wf.Status.Nodes {
		if node.SynchronizationStatus != nil && node.SynchronizationStatus.Waiting != "" {
			sm.leaveQueue(ctx, node.SynchronizationStatus.Waiting, getHolderKey(wf, node.ID), left, leftDB)
			node.SynchronizationStatus = nil
			wf.Status.Nodes.Set(ctx, node.ID, node)
		}
	}

	// The Waiting entries above name at most one lock per waiter (and none
	// for a free mutex), while a waiter is in the queue of every lock it asked
	// for: leave all of them.
	wfKey := getHolderKey(wf, "")
	for holderKey, lockKeys := range sm.queued[wfKey] {
		for _, lockKey := range lockKeys {
			sm.leaveQueue(ctx, lockKey, holderKey, left, leftDB)
		}
	}
	delete(sm.queued, wfKey)
	// Nothing retries a failed removal: the workflow's database queue entries
	// then stay until the workflow is deleted, when CheckWorkflowExistence
	// removes them from the locks this controller has loaded.
	if !sm.removeFromDatabaseQueues(ctx, wf) {
		// Nothing changed for the waiters of those locks.
		clear(leftDB)
	}
	// Notify each lock's waiters once, now that the workflow has left its
	// queue: before that, the front waiters may still be its own.
	for _, lock := range left {
		lock.notifyWaiters(ctx)
	}
	for _, lock := range leftDB {
		lock.notifyWaiters(ctx)
	}

	wf.Status.Synchronization = nil
	return true
}

func ensureInit(wf *wfv1.Workflow, lockType wfv1.SynchronizationType) {
	if wf.Status.Synchronization == nil {
		wf.Status.Synchronization = &wfv1.SynchronizationStatus{}
	}
	if lockType == wfv1.SynchronizationTypeSemaphore && wf.Status.Synchronization.Semaphore == nil {
		wf.Status.Synchronization.Semaphore = &wfv1.SemaphoreStatus{}
	}
	if lockType == wfv1.SynchronizationTypeMutex && wf.Status.Synchronization.Mutex == nil {
		wf.Status.Synchronization.Mutex = &wfv1.MutexStatus{}
	}
}

func getHolderKey(wf *wfv1.Workflow, nodeName string) string {
	if wf == nil {
		return ""
	}
	key := fmt.Sprintf("%s/%s", wf.Namespace, wf.Name)
	if nodeName != "" {
		key = fmt.Sprintf("%s/%s", key, nodeName)
	}
	return key
}

func (sm *Manager) getCurrentLockHolders(ctx context.Context, lock string) ([]string, error) {
	if concurrency, ok := sm.syncLockMap[lock]; ok {
		return concurrency.getCurrentHolders(ctx)
	}
	return nil, nil
}

func (sm *Manager) initializeSemaphore(ctx context.Context, semaphoreName string) (semaphore, error) {
	lock, err := DecodeLockName(ctx, semaphoreName)
	if err != nil {
		return nil, err
	}
	switch lock.getKind() {
	case lockKindConfigMap:
		return newInternalSemaphore(ctx, semaphoreName, sm.nextWorkflow, sm.getSyncLimit, sm.syncLimitCacheTTL)
	case lockKindDatabase:
		if sm.dbInfo.SessionProxy == nil {
			return nil, fmt.Errorf("database session is not available for semaphore %s", semaphoreName)
		}
		return newDatabaseSemaphore(ctx, semaphoreName, lock.getDBKey(), sm.nextWorkflow, sm.dbInfo, sm.syncLimitCacheTTL)
	default:
		return nil, fmt.Errorf("invalid lock kind %s when initializing semaphore", lock.getKind())
	}
}

func (sm *Manager) initializeMutex(ctx context.Context, mutexName string) (semaphore, error) {
	lock, err := DecodeLockName(ctx, mutexName)
	if err != nil {
		return nil, err
	}
	switch lock.getKind() {
	case lockKindMutex:
		return newInternalMutex(mutexName, sm.nextWorkflow), nil
	case lockKindDatabase:
		if sm.dbInfo.SessionProxy == nil {
			return nil, fmt.Errorf("database session is not available for mutex %s", mutexName)
		}
		return newDatabaseMutex(mutexName, lock.getDBKey(), sm.nextWorkflow, sm.dbInfo), nil
	default:
		return nil, fmt.Errorf("invalid lock kind %s when initializing mutex", lock.getKind())
	}
}

func (sm *Manager) backgroundNotifier(ctx context.Context, period *int) {
	sm.log.WithField("pollInterval", syncdb.SecondsToDurationWithDefault(period, syncdb.DefaultDBHeartbeatSeconds)).
		Info(ctx, "Starting background notification for sync locks")
	go wait.UntilWithContext(ctx, func(_ context.Context) {
		sm.lock.Lock()
		for _, lock := range sm.syncLockMap {
			lock.probeWaiting(ctx)
		}
		sm.lock.Unlock()
	},
		syncdb.SecondsToDurationWithDefault(period, syncdb.DefaultDBPollSeconds),
	)
}

// dbControllerHeartbeat does periodic deadmans switch updates to the controller state
func (sm *Manager) dbControllerHeartbeat(ctx context.Context, period *int) {
	// This doesn't need be be transactional, if someone else has the same controller name as us
	// you've got much worse problems
	// Failure here is not critical, so we don't check errors, we may already be in the table
	ll := db.LC().Level()
	db.LC().SetLevel(db.LogLevelError)
	_ = sm.queries.InsertControllerHealth(ctx, &syncdb.ControllerHealthRecord{
		Controller: sm.dbInfo.Config.ControllerName,
		Time:       time.Now(),
	})
	db.LC().SetLevel(ll)

	sm.dbControllerUpdate(ctx)
	go wait.UntilWithContext(ctx, func(_ context.Context) { sm.dbControllerUpdate(ctx) },
		syncdb.SecondsToDurationWithDefault(period, syncdb.DefaultDBHeartbeatSeconds))
}

func (sm *Manager) dbControllerUpdate(ctx context.Context) {
	err := sm.queries.UpdateControllerTimestamp(ctx, sm.dbInfo.Config.ControllerName, time.Now())
	if err != nil {
		sm.log.WithError(err).Error(ctx, "Failed to update sync controller timestamp")
	}
}
