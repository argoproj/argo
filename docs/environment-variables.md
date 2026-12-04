# Environment Variables

This document outlines environment variables that can be used to customize behavior.

!!! Warning
    Environment variables are typically added to test out experimental features and should not be used by most users.
    Environment variables may be removed at any time.

## Controller

| Name                                     | Type                | Default                                                                                     | Description                                                                                                                                                                                                                                                              |
|------------------------------------------|---------------------|---------------------------------------------------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `ARGO_AGENT_TASK_WORKERS`                | `int`               | `16`                                                                                        | The number of task workers for the agent pod.                                                                                                                                                                                                                            |
| `ALL_POD_CHANGES_SIGNIFICANT`            | `bool`              | `false`                                                                                     | Whether to consider all pod changes as significant during pod reconciliation.                                                                                                                                                                                            |
| `ALWAYS_OFFLOAD_NODE_STATUS`             | `bool`              | `false`                                                                                     | Whether to always offload the node status.                                                                                                                                                                                                                               |
| `ARCHIVED_WORKFLOW_GC_PERIOD`            | `time.Duration`     | `24h`                                                                                       | The periodicity for GC of archived workflows.                                                                                                                                                                                                                            |
| `ARGO_PPROF`                             | `bool`              | `false`                                                                                     | Enable [`pprof`](https://go.dev/blog/pprof) endpoints                                                                                                                                                                                                                                                 |
| `ARGO_PROGRESS_PATCH_TICK_DURATION`      | `time.Duration`     | `1m`                                                                                        | How often self reported progress is patched into the pod annotations which means how long it takes until the controller picks up the progress change. Set to 0 to disable self reporting progress.                                                                       |
| `ARGO_PROGRESS_FILE_TICK_DURATION`       | `time.Duration`     | `3s`                                                                                        | How often the progress file is read by the executor. Set to 0 to disable self reporting progress.                                                                                                                                                                        |
| `ARGO_REMOVE_PVC_PROTECTION_FINALIZER`   | `bool`              | `true`                                                                                      | Remove the `kubernetes.io/pvc-protection` finalizer from persistent volume claims (PVC) after marking PVCs created for the workflow for deletion, so deleted is not blocked until the pods are deleted.  [#6629](https://github.com/argoproj/argo-workflows/issues/6629) |
| `ARGO_TRACE`                             | `string`            | ``                                                                                          | Whether to enable tracing statements in Argo components.                                                                                                                                                                                                                 |
| `ARGO_ARTIFACT_GC_ENABLED`               | `bool`              | `true`                                                                                      | Enable [Artifact Garbage Collection](walk-through/artifacts.md#artifact-garbage-collection). When `false`, the controller adds no artifact GC finalizer to new workflows and runs no artifact GC for completed ones. It also stops removing the finalizer from workflows that already have one, so deleting such a workflow blocks until GC is re-enabled or you [remove the finalizer](walk-through/artifacts.md#what-happens-if-garbage-collection-fails). |
| `ARGO_ARTIFACT_GC_RETRY_WINDOW`          | `time.Duration`     | `60m`                                                                                       | How long after a workflow completes (or is deleted) the controller keeps retrying a failed attempt to start artifact GC before abandoning it.                                                                                                                             |
| `ARGO_AGENT_PATCH_RATE`                  | `time.Duration`     | `DEFAULT_REQUEUE_TIME`                                                                      | Rate that the Argo Agent will patch the workflow task-set.                                                                                                                                                                                                               |
| `ARGO_AGENT_CPU_LIMIT`                   | `resource.Quantity` | `100m`                                                                                      | CPU resource limit for the agent.                                                                                                                                                                                                                                        |
| `ARGO_AGENT_MEMORY_LIMIT`                | `resource.Quantity` | `256m`                                                                                      | Memory resource limit for the agent.                                                                                                                                                                                                                                     |
| `ARGO_POD_STATUS_CAPTURE_FINALIZER`      | `bool`              | `false`                                                                                     | The finalizer blocks the deletion of pods until the controller captures their status.
| `BUBBLE_ENTRY_TEMPLATE_ERR`              | `bool`              | `true`                                                                                      | Whether to bubble up template errors to workflow.                                                                                                                                                                                                                        |
| `CACHE_GC_PERIOD`                        | `time.Duration`     | `0s`                                                                                        | How often to perform memoization cache GC, which is disabled by default and can be enabled by providing a non-zero duration.                                                                                                                                             |
| `CACHE_GC_AFTER_NOT_HIT_DURATION`        | `time.Duration`     | `30s`                                                                                       | When a memoization cache has not been hit after this duration, it will be deleted.                                                                                                                                                                                       |
| `COMPLETED_REQUEUE_DUTY_CYCLE_PERCENT`   | `int`               | `20`                                                                                        | Target percentage of one worker's time for each workflow when completion-triggered scheduling is enabled; an integer from 1 to 100 ([details](#completed_requeue_duty_cycle_percent)).                                                                                   |
| `COMPLETED_REQUEUE_TIME_MS`              | `int`               | `DEFAULT_REQUEUE_TIME`                                                                      | Prototype minimum delay in milliseconds before reconciling after a pod, HTTP or executor-plugin node completes ([details](#completed_requeue_time_ms)).                                                                                     |
| `CRON_SYNC_PERIOD`                       | `time.Duration`     | `10s`                                                                                       | How often to sync cron workflows.                                                                                                                                                                                                                                        |
| `DEFAULT_REQUEUE_TIME`                   | `time.Duration`     | `10s`                                                                                       | The re-queue time for the rate limiter of the workflow queue.                                                                                                                                                                                                            |
| `DISABLE_MAX_RECURSION`                  | `bool`              | `false`                                                                                     | Set to true to disable the recursion preventer, which will stop a workflow running which has called into a child template 100 times                                                                                                                                      |
| `EXPRESSION_TEMPLATES`                   | `bool`              | `true`                                                                                      | Escape hatch to disable expression templates.                                                                                                                                                                                                                            |
| `EVENT_AGGREGATION_WITH_ANNOTATIONS`     | `bool`              | `false`                                                                                     | Whether event annotations will be used when aggregating events.                                                                                                                                                                                                          |
| `GZIP_IMPLEMENTATION`                    | `string`            | `PGZip`                                                                                     | The implementation of compression/decompression. Currently only "`PGZip`" and "`GZip`" are supported.                                                                                                                                                                    |
| `HEALTHZ_AGE`                            | `time.Duration`     | `5m`                                                                                        | How old a un-reconciled workflow is to report unhealthy.                                                                                                                                                                                                                 |
| `INDEX_WORKFLOW_SEMAPHORE_KEYS`          | `bool`              | `true`                                                                                      | Whether or not to index semaphores.                                                                                                                                                                                                                                      |
| `LEADER_ELECTION_IDENTITY`               | `string`            | Controller's `metadata.name`                                                                | The ID used for workflow controllers to elect a leader.                                                                                                                                                                                                                  |
| `LEADER_ELECTION_DISABLE`                | `bool`              | `false`                                                                                     | Whether leader election should be disabled. When set to `true`, also set the Deployment's rollout strategy to `Recreate` to prevent two controllers running concurrently during rollouts — see [High Availability](high-availability.md#deployment-rollout-strategy).    |
| `LEADER_ELECTION_LEASE_DURATION`         | `time.Duration`     | `15s`                                                                                       | The duration that non-leader candidates will wait to force acquire leadership.                                                                                                                                                                                           |
| `LEADER_ELECTION_RENEW_DEADLINE`         | `time.Duration`     | `10s`                                                                                       | The duration that the acting master will retry refreshing leadership before giving up.                                                                                                                                                                                   |
| `LEADER_ELECTION_RETRY_PERIOD`           | `time.Duration`     | `5s`                                                                                        | The duration that the leader election clients should wait between tries of actions.                                                                                                                                                                                      |
| `MAX_OPERATION_TIME`                     | `time.Duration`     | `30s`                                                                                       | The maximum time a workflow operation is allowed to run for before re-queuing the workflow onto the work queue.                                                                                                                                                          |
| `OFFLOAD_NODE_STATUS_TTL`                | `time.Duration`     | `5m`                                                                                        | The TTL to delete the offloaded node status. Currently only used for testing.                                                                                                                                                                                            |
| `OPERATION_DURATION_METRIC_BUCKET_COUNT` | `int`               | `6`                                                                                         | The number of buckets to collect the metric for the operation duration.                                                                                                                                                                                                  |
| `POD_NAMES`                              | `string`            | `v2`                                                                                        | Whether to have pod names contain the template name (v2) or be the node id (v1) - should be set the same for Argo Server.                                                                                                                                                |
| `PROMETHEUS_LEGACY_NAME_VALIDATION_SCHEME`                              | `bool`            | `false`                                                                                        | Makes Prometheus emit metrics with only underscores as delimiters by setting `NameValidationScheme` to `LegacyValidation`.   |
| `RECENTLY_STARTED_POD_DURATION`          | `time.Duration`     | `10s`                                                                                       | The duration of a pod before the pod is considered to be recently started. It also bounds how long the controller waits for the objects of [hot workers](hot-workers.md) to reach its caches ([details](#recently_started_pod_duration)). |
| `RECENTLY_DELETED_POD_DURATION`          | `time.Duration`     | `2m`                                                                                       | The duration of a pod before the pod is considered to be recently deleted.                                                                                                                                                                                                |
| `TASK_RESULT_TIMEOUT_DURATION`           | `time.Duration`     | `10m`                                                                                       | The duration of time before a node is marked completed but the `taskresult` has not arrived yet, this is a more general and more conservative version of `RECENTLY_DELETED_POD_DURATION` that is used when a `taskresult` hasn't arrived but the pod is still around.    |
| `RETRY_BACKOFF_DURATION`                 | `time.Duration`     | `10ms`                                                                                      | The retry back-off duration when retrying API calls.                                                                                                                                                                                                                     |
| `TLS_MIN_VERSION`                        | `int`               | `771`                                                                                       | Minimum TLS version for the controller's metrics server, which serves TLS unless `metricsConfig.secure` is explicitly `false` (it defaults to `true`). Given as a Go [`crypto/tls` version constant](https://pkg.go.dev/crypto/tls#pkg-constants) (`771` is TLS 1.2, `772` is TLS 1.3). See [TLS](tls.md#tls-min-version). |
| `RETRY_BACKOFF_FACTOR`                   | `float`             | `2.0`                                                                                       | The retry back-off factor when retrying API calls.                                                                                                                                                                                                                       |
| `RETRY_BACKOFF_STEPS`                    | `int`               | `5`                                                                                         | The retry back-off steps when retrying API calls.                                                                                                                                                                                                                        |
| `RETRY_HOST_NAME_LABEL_KEY`              | `string`            | `kubernetes.io/hostname`                                                                    | The label key for host name used when retrying templates.                                                                                                                                                                                                                |
| `TRANSIENT_ERROR_PATTERN`                | `string`            | `""`                                                                                        | The regular expression that represents additional patterns for transient errors.                                                                                                                                                                                         |
| `WORKFLOW_COMPRESSION_ALGORITHM`         | `string`            | `gzip`                                                                                      | The algorithm used to compress node statuses of large workflows: "`gzip`", "`zstd`", or "`brotli`". Decompression auto-detects the algorithm, but workflows written with a non-`gzip` algorithm cannot be read by versions without support for it, so only change this after all components are upgraded. See [node status compression](offloading-large-workflows.md#node-status-compression). |
| `WORKFLOW_COMPRESSION_LEVEL`             | `int`               | per algorithm                                                                               | The compression level for `WORKFLOW_COMPRESSION_ALGORITHM`. Range and default depend on the algorithm: `gzip` 1-9 (default 6), `zstd` 1-4 (default 2), `brotli` 0-11 (default 6). See [node status compression](offloading-large-workflows.md#node-status-compression) for size/speed trade-offs.                                                          |
| `WF_DEL_PROPAGATION_POLICY`              | `string`            | `""`                                                                                        | The deletion propagation policy for workflows.                                                                                                                                                                                                                           |
| `WORKFLOW_GC_PERIOD`                     | `time.Duration`     | `5m`                                                                                        | The periodicity for GC of workflows.                                                                                                                                                                                                                                     |
| `SEMAPHORE_NOTIFY_DELAY`                 | `time.Duration`     | `1s`                                                                                        | Tuning Delay when notifying semaphore waiters about availability in the semaphore                                                                                                                                                                                        |
| `WATCH_CONTROLLER_SEMAPHORE_CONFIGMAPS` | `bool` | `true` | Whether to watch the Controller's ConfigMap and semaphore ConfigMaps for run-time changes. When disabled, the Controller will only read these ConfigMaps once and will have to be manually restarted to pick up new changes. |
| `SKIP_WORKFLOW_DURATION_ESTIMATION` | `bool` | `false` | Whether to lookup resource usage from prior workflows to estimate usage for new workflows. |
| `WORKFLOW_ESTIMATION_DB_QUERY_TIMEOUT_SECONDS` | `int` | `5` | Timeout in seconds for database queries when estimating workflow duration. Prevents workflow execution from being blocked when database is slow or locked. |
| `WORKFLOW_USER_OVERRIDE_ALLOWLIST` | `string` | `""` | Comma-separated `WorkflowSpec` field names (YAML/JSON names, e.g. `podSpecPatch,volumes`) to add to the allow-list of fields a `workflowTemplateRef` submitter may set under [`templateReferencing: Strict`/`Secure`](workflow-restrictions.md). Invalid names fail the Controller at startup. The nested `artifactGC` security fields are not relaxed. |

CLI parameters of the Controller can be specified as environment variables with the `ARGO_` prefix.
For example:

```bash
workflow-controller --managed-namespace=argo
```

Can be expressed as:

```bash
ARGO_MANAGED_NAMESPACE=argo workflow-controller
```

You can set environment variables for the Controller Deployment's container spec like the following:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: workflow-controller
spec:
  selector:
    matchLabels:
      app: workflow-controller
  template:
    metadata:
      labels:
        app: workflow-controller
    spec:
      containers:
        - env:
            - name: WORKFLOW_GC_PERIOD
              value: 30s
```

### COMPLETED_REQUEUE_TIME_MS

This opt-in prototype sets the minimum delay before reconciling a workflow after a node completes.
It applies to pod nodes, and to HTTP and executor-plugin nodes whose results arrive through a [WorkflowTaskSet](http-template.md#argo-agent-rbac).
A pod node completes when its pod reaches `Failed`, or when its pod reaches `Succeeded` and its WorkflowTaskResult reports its outputs as complete.
For a `Succeeded` pod these arrive as separate events, so usually only the second one uses the completion delay.
The controller only uses the completion delay for a change it sees happen.
If it first sees the pod and its WorkflowTaskResult already finished, for example after the controller restarts, both events keep the normal delay.
If the WorkflowTaskResult has not reached the controller yet, the `Succeeded` event keeps the normal delay, so the controller doesn't complete the node without its outputs.
If the pod disappears before finishing, for example because someone deleted it, the event keeps the normal delay.
Use it for short nodes that spend longer waiting for reconciliation than running.
Specify a positive integer number of milliseconds: for example, `250` for 250 milliseconds or `1000` for one second.
`DEFAULT_REQUEUE_TIME` caps the completion delay and remains the delay for all other updates, such as pods starting or progress reported before outputs are complete.
Leave the setting unset or empty to keep normal rate limiting.
The controller fails to start if the value is zero, negative, not an integer, or too large to represent as an internal duration.

For HTTP and executor-plugin nodes, the agent batches results on its own ticker at `ARGO_AGENT_PATCH_RATE`, which defaults to `DEFAULT_REQUEUE_TIME`.
Results can wait up to that patch interval before reaching the controller; this setting does not change agent batching.
To see much benefit, lower `ARGO_AGENT_PATCH_RATE` alongside this setting, for example:

```yaml
env:
  - name: COMPLETED_REQUEUE_TIME_MS
    value: "250"
  - name: ARGO_AGENT_PATCH_RATE
    value: "1s"
```

This is a completion scheduling delay, not a minimum interval between all reconciliations: other events may enqueue a workflow sooner.
The [per-workflow duty cycle](#completed_requeue_duty_cycle_percent) increases the delay for workflows with expensive reconciliations.
Gains may vary under load: if the workflow informer is behind the controller's last write, the controller rejects the reconcile as outdated and waits the full `DEFAULT_REQUEUE_TIME` before retrying.

### COMPLETED_REQUEUE_DUTY_CYCLE_PERCENT

When you enable `COMPLETED_REQUEUE_TIME_MS`, this setting targets the fraction of one worker's time that each workflow spends reconciling.
Lower it if a few large workflows are taking up too much controller time, or raise it towards `100` if you have spare workers and want completions to move faster.
Set an integer from `1` to `100`; unset or empty uses `20`, and invalid values fail controller startup.
At `100`, completion events use `COMPLETED_REQUEUE_TIME_MS`, capped at `DEFAULT_REQUEUE_TIME`, without an additional duty-cycle gap.
This setting alone does not enable completion-triggered scheduling.
The controller collects duty-cycle timing and utilization samples only when `COMPLETED_REQUEUE_TIME_MS` is enabled.

The controller measures reconciliation from just after acquiring the workflow lock and reading the cached workflow until it has finished processing the workflow.
This includes conversion from the cached object, the workflow deep copy, and hydration (including decompression and fetching offloaded nodes), but excludes time waiting for the workflow lock.
The existing `operation_duration_seconds` metric still measures only `operate()`.
It smooths the duration with an exponentially weighted moving average, using 20% of the latest measurement and 80% of the previous average.
For a duty cycle expressed as a fraction, it computes:

```text
gap   = smoothedDuration × (1 − dutyCycle) / dutyCycle
delay = clamp(lastReconcileEnd + gap − now, COMPLETED_REQUEUE_TIME_MS, DEFAULT_REQUEUE_TIME)
```

For example, a one-second reconciliation at `20` percent needs a four-second gap after it ends.
If the completion event arrives one second into that gap, the requested delay is three seconds, bounded by `COMPLETED_REQUEUE_TIME_MS` and `DEFAULT_REQUEUE_TIME`.
A workflow without a timing measurement uses `COMPLETED_REQUEUE_TIME_MS`, capped at `DEFAULT_REQUEUE_TIME`.
If `COMPLETED_REQUEUE_TIME_MS` exceeds `DEFAULT_REQUEUE_TIME`, `DEFAULT_REQUEUE_TIME` takes precedence and the controller logs a warning at startup.
The controller tracks timing by workflow UID, clears it on completion or deletion, and sweeps timing records idle for more than 40 minutes at most once per minute during reconciliation or workflow-version bookkeeping.

This is a per-workflow scheduling target, not a strict worker quota or a cluster-wide rate limit.
An earlier queued event can reconcile sooner, and `DEFAULT_REQUEUE_TIME` limits how far an expensive workflow can back off.
Timing includes only finished reconciliations.
If a completion arrives during a reconciliation, the controller counts the running time since the previous reconciliation ended toward the idle gap, so the requested wait can be shorter than the target requires.
The number of workflow workers and the client `--qps` and `--burst` settings still bound overall throughput.
Use the `workflow_completion_requeue_delay` and `workflow_reconcile_utilization` [metrics](metrics.md#default-controller-metrics) alongside `queue_latency`, `client_rate_limiter_latency` and `resource_rate_limiter_latency` to assess the effect.
The utilization histogram aggregates per-workflow samples without workflow-name or UID labels.

### RECENTLY_STARTED_POD_DURATION

The controller also uses this duration for an attempt of a node that runs on hot workers, as its caches can lag behind the API server.
Once this long has passed since the controller enqueued the attempt, it takes a WorkflowTaskSet still missing from its cache as deleted, and ends the node as `Error`.
Once this long has passed since a worker claimed the attempt, the controller reads a claimant pod still missing from its cache from the API server, and ends the node as `Error` only if that pod was deleted or replaced.

## Executor

| Name                                   | Type            | Default | Description                                                                                            |
|----------------------------------------|-----------------|---------|--------------------------------------------------------------------------------------------------------|
| `ARGO_DEBUG_PAUSE_AFTER`               | `bool`          | `false` | Enable [Debug Pause](debug-pause.md) after step execution
| `ARGO_DEBUG_PAUSE_BEFORE`              | `bool`          | `false` | Enable [Debug Pause](debug-pause.md) before step execution
| `ARGO_POOL_HASH`                       | `string`        |         | The controller sets it on the `worker` container of a hot worker pool pod from the pod's `workflows.argoproj.io/pool-hash` label, and the worker claims only the tasks of the pool with this hash; don't set it yourself. |
| `ARGO_RELEASE_RESERVE_SECONDS`         | `int`           |         | How much time a terminating hot worker pod keeps at the end of its grace period to stop its running task and hand it back for another worker to run. Whenever the worker stops a task, `main` sends the task's processes SIGTERM, then SIGKILL to any still running half of this time later; once the task's command has exited, `main` sends SIGKILL at once to any process it left. The controller sets it on the pool pod's `main` and `worker` containers from [`hotWorkers.releaseReserveSeconds`](workflow-controller-configmap.md#hotworkersconfig), so don't set it yourself. See [hot workers](hot-workers.md#failures-releases-and-retries). |
| `ARTIFACT_S3_UPLOAD_THREADS`           | `int`               | `4`                                                                                         | Number of threads for artifact upload through S3. Default: 4.                                                                                                                                                                                                            |
| `ARTIFACT_S3_UPLOAD_PART_SIZE_MIB`     | `int`               | ``                                                                                          | Size in MiB of the part of a Multipart upload. Default: let MinIO calculate automatically (16 MiB for file <= 156 GiB).                                                                                                                                                     |
| `EXECUTOR_RETRY_BACKOFF_DURATION`      | `time.Duration` | `1s`    | The retry back-off duration when the workflow executor performs retries.                               |
| `EXECUTOR_RETRY_BACKOFF_FACTOR`        | `float`         | `1.6`   | The retry back-off factor when the workflow executor performs retries.                                 |
| `EXECUTOR_RETRY_BACKOFF_JITTER`        | `float`         | `0.5`   | The retry back-off jitter when the workflow executor performs retries.                                 |
| `EXECUTOR_RETRY_BACKOFF_STEPS`         | `int`           | `5`     | The retry back-off steps when the workflow executor performs retries.                                  |
| `EXECUTOR_TASK_RESULT_RETRY_TIMEOUT_SECONDS` | `int` | `600` | How long, in seconds, the workflow executor retries each final task result write (outputs, completion) through transient errors before giving up; the placeholder write when the pod starts gives up after 30 seconds whatever this is set to, and progress writes give up after 30 seconds and the executor tries again on the next update; the backoff schedule is fixed and not affected by `EXECUTOR_RETRY_BACKOFF_*`; the value must be positive, and non-positive values use the default. |
| `REMOVE_LOCAL_ART_PATH`                | `bool`          | `false` | Whether to remove local artifacts.                                                                     |
| `RESOURCE_STATE_CHECK_INTERVAL`        | `time.Duration` | `5s`    | The time interval between resource status checks against the specified success and failure conditions. |

The `EXECUTOR_RETRY_BACKOFF_*` variables also control how the executor retries transient failures when saving S3, HTTP and Artifactory artifacts, including archived logs.
For HTTP and Artifactory, the executor retries network errors, `408`, `429` and `5xx` responses, and errors matching `TRANSIENT_ERROR_PATTERN` set in the executor `env`.

You can set environment variables for the Executor in your [`workflow-controller-configmap`](workflow-controller-configmap.md) like the following:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: workflow-controller-configmap
data:
  config: |
    executor:
      env:
      - name: RESOURCE_STATE_CHECK_INTERVAL
        value: 3s
```

## Argo Server

| Name                                       | Type     | Default | Description                                                                                                             |
|--------------------------------------------|----------|---------|-------------------------------------------------------------------------------------------------------------------------|
| `ARGO_ARTIFACT_CONTENT_SECURITY_POLICY`    | `string` | `sandbox allow-same-origin; base-uri 'none'; default-src 'none'; img-src 'self'; style-src 'self' 'unsafe-inline'` | `Content-Security-Policy` header set on responses from the artifact download endpoints. |
| `ARGO_ARTIFACT_SERVER`                     | `bool`   | `true`  | Enable [Workflow Archive](workflow-archive.md) endpoints
| `ARGO_ARTIFACT_X_FRAME_OPTIONS`            | `string` | `SAMEORIGIN` | `X-Frame-Options` header set on responses from the artifact download endpoints.                                     |
| `ARGO_PPROF`                               | `bool`   | `false` | Serve [pprof profiles](#profiling-argo-server) on `127.0.0.1:6060` inside the Argo Server pod. |
| `ARGO_SERVER_MAX_ARTIFACT_UPLOAD_BYTES`    | `int`    | `1073741824` | Maximum total request body size accepted by the input artifact upload endpoint, in bytes. Requests over this size receive `413 Request Entity Too Large`.  |
| `ARGO_SERVER_METRICS_AUTH`                 | `bool`   | `true`  | Enable auth on the `/metrics` endpoint
| `ARGO_SERVER_TOKEN_REVIEW_CACHE_TTL`       | `time.Duration` | `1m` | How long a successful `SelfSubjectReview` of a `client` auth mode token is remembered before the API server is consulted again. `0` disables the cache. |
| `CI_ONLY_DISABLE_ARTIFACT_SERVER_CHECKS`   | `bool`   | `false` | Disable validation checks for artifact plugin sidecars. For CI/testing use only.                                        |
| `DISABLE_VALUE_LIST_RETRIEVAL_KEY_PATTERN` | `string` | `""`    | Disable the retrieval of the list of label values for keys based on this regular expression.                            |
| `FIRST_TIME_USER_MODAL`                    | `bool`   | `true`  | Show this modal.                                                                                                        |
| `FEEDBACK_MODAL`                           | `bool`   | `true`  | Show this modal.                                                                                                        |
| `GRPC_MESSAGE_SIZE`                        | `string` | `104857600` | Use different GRPC Max message size for Server (supporting huge workflows).                                         |
| `HEADER_DELEGATE_RBAC_TO_NAMESPACE`        | `bool`   | `false` | Enable [header RBAC namespace delegation](argo-server-header-auth.md#namespace-delegation). |
| `IP_KEY_FUNC_HEADERS`                      | `string` | `""`    | List of comma separated request headers containing IPs to use for rate limiting. For example, "X-Forwarded-For,X-Real-IP". By default, uses the request's remote IP address.          |
| `NEW_VERSION_MODAL`                        | `bool`   | `true`  | Show this modal.                                                                                                        |
| `POD_NAMES`                                | `string` | `v2`    | Whether to have pod names contain the template name (v2) or be the node id (v1) - should be set the same for Controller |
| `SSO_DELEGATE_RBAC_TO_NAMESPACE`           | `bool`   | `false` | Enable [SSO RBAC Namespace Delegation](argo-server-sso.md#sso-rbac-namespace-delegation)
| `TLS_MIN_VERSION`                          | `int`    | `771`   | Minimum TLS version when the server listens on TLS (`--secure`), as a Go [`crypto/tls` version constant](https://pkg.go.dev/crypto/tls#pkg-constants) (`771` is TLS 1.2, `772` is TLS 1.3). See [TLS](tls.md#tls-min-version). |

CLI parameters of the Server can be specified as environment variables with the `ARGO_` prefix.
For example:

```bash
argo server --managed-namespace=argo
```

Can be expressed as:

```bash
ARGO_MANAGED_NAMESPACE=argo argo server
```

You can set environment variables for the Server Deployment's container spec like the following:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: argo-server
spec:
  selector:
    matchLabels:
      app: argo-server
  template:
    metadata:
      labels:
        app: argo-server
    spec:
      containers:
        - args:
            - server
          image: quay.io/argoproj/argocli:latest
          name: argo-server
          env:
            - name: GRPC_MESSAGE_SIZE
              value: "209715200"
          ports:
          # ...
```

### Profiling Argo Server

With `ARGO_PPROF=true`, forward the profiling port to your machine:

```sh
kubectl -n argo port-forward deployment/argo-server 16060:6060
```

While the port-forward is running, collect a heap profile from another terminal:

```sh
go tool pprof http://127.0.0.1:16060/debug/pprof/heap
```

If the API or another listener in the pod already occupies `127.0.0.1:6060`, Argo Server logs a warning and keeps serving the API without profiling.
