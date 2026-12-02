# Tracing

## Introduction

Argo Workflows supports distributed tracing using the OpenTelemetry protocol.

## Beta

Tracing is not considered finished, it is likely to change in incompatible ways in future minor releases of workflows.
For example: we'd like to adopt OpenTelemetry Semantic Conventions.
Feedback is very welcome on how this is useful or how it could be made more useful.

Spans that start in one workflow controller and end in a different workflow controller (because the controller has restarted) will be incomplete.
There is ongoing work to define how to manage long-running spans like this.

## Configuration

Tracing is configured via OpenTelemetry environment variables.
See [Telemetry Configuration](telemetry-configuration.md#tracing) for setup details.

## Starting a workflow from a traced application

> v4.2 and after

By default each workflow is the root of its own trace.
An application that submits a workflow can pass the [W3C trace context](https://www.w3.org/TR/trace-context/) of its current span to the workflow, in two annotations:

- `otel.workflows.argoproj.io/traceparent`, required
- `otel.workflows.argoproj.io/tracestate`, optional

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  generateName: traced-
  annotations:
    otel.workflows.argoproj.io/traceparent: 00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: busybox
        command: [echo, hello]
```

The application can produce these annotations with its OpenTelemetry SDK's trace context propagator, by injecting the current context into a map and prefixing each key with `otel.workflows.argoproj.io/`.
The controller only reads `traceparent` and `tracestate`.
It ignores any other field, such as the `baggage` that an SDK's default propagator also writes.

When the controller starts a workflow's `workflow` span, the `tracing.traceContext` setting in the `workflow-controller-configmap` decides what it does with a valid `traceparent`:

| `traceContext` | `workflow` span | Trace of the workflow's spans and pods | Sampling decision |
|---|---|---|---|
| `link` (default) | The root of the workflow's own trace, with a span link to the caller's span | The workflow's own | The controller's sampler |
| `parent` | A child of the caller's span | The caller's | The caller's, from `traceparent` |
| `off` | The root of the workflow's own trace | The workflow's own | The controller's sampler |

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: workflow-controller-configmap
data:
  tracing: |
    traceContext: parent
```

If `traceparent` is missing or malformed, the `workflow` span is the root of the workflow's own trace in every mode.
A workflow queued by [controller-level parallelism](parallelism.md#controller-level) ignores the annotations.
The controller writes the trace ID of the workflow's spans to the `workflows.argoproj.io/trace-id` annotation on the workflow and its pods.

`argo resubmit` copies every annotation to the new workflow, the trace context annotations included.
In `link` mode the resubmitted workflow links to the same caller span, and in `parent` mode it becomes another child of that span, however long after the original it runs.

### `link` mode

In `link` mode the caller's trace doesn't contain the workflow.
The link is on the `workflow` span, and points at the caller's span.
To find the workflows a request started, search your tracing backend for spans linked to the request's trace, if it supports that.
The caller's `tracestate` and sampling decision don't apply to the workflow's spans.

### `parent` mode

In `parent` mode the workflow is part of the caller's trace: the `workflow` span is a child of the caller's span, and the spans of the workflow's nodes, pods and executor are below it.

Only use `parent` mode if you trust everyone who can create workflows.
Whoever creates a workflow chooses its trace ID and sampling decision through the annotations, and can add the workflow's spans to another workflow's trace by putting that workflow's `workflows.argoproj.io/trace-id` in `traceparent`.

Sampling follows the caller: if `traceparent` marks the trace as not sampled, the controller and the executor don't record the workflow's spans either.
This is the default, parent-based behavior.
If you set [`OTEL_TRACES_SAMPLER`](https://opentelemetry.io/docs/languages/sdk-configuration/general/#otel_traces_sampler) to a sampler that ignores the parent, such as `always_on`, that sampler decides instead.
The controller and each workflow pod have their own tracer provider, so set `OTEL_TRACES_SAMPLER` on the workflow controller and in the workflow pods alike, as for [the endpoint](telemetry-configuration.md#opentelemetry).

### Restarting the controller

The `workflow` span only exists in the controller's memory, see [Beta](#beta).
If the controller restarts while a workflow runs, the spans it records for that workflow afterwards, and the pods it creates afterwards, are in new traces, not in the workflow's trace or the caller's.

### Tracing the code in your containers

Every container in a workflow pod gets a `TRACEPARENT` environment variable for its part of the workflow's trace.
The agent pod that runs HTTP and plugin templates doesn't get one.
The code in each container can pass `TRACEPARENT` on as the `traceparent` HTTP header to the services it calls, or read it as the parent of its own spans, following the OpenTelemetry [environment variable carrier](https://opentelemetry.io/docs/specs/otel/context/env-carriers/) convention.

## Spans

<!-- Generated documentation BEGIN -->

### Trace: `RunAgentTask`

```mermaid
flowchart TD
    RunAgentTask[<a href='#run_agent_task'>run_agent_task</a>]
```

### Trace: `RunWorkerTask`

```mermaid
flowchart TD
    RunWorkerTask[<a href='#run_worker_task'>run_worker_task</a>]
    CaptureScriptResult[<a href='#capture_script_result'>capture_script_result</a>]
    CreateTaskResult[<a href='#create_task_result'>create_task_result</a>]
    LoadArtifacts[<a href='#load_artifacts'>load_artifacts</a>]
    PatchTaskResult[<a href='#patch_task_result'>patch_task_result</a>]
    SaveArtifacts[<a href='#save_artifacts'>save_artifacts</a>]
    SaveLogs[<a href='#save_logs'>save_logs</a>]
    StageFiles[<a href='#stage_files'>stage_files</a>]
    LoadArtifact[<a href='#load_artifact'>load_artifact</a>]
    SaveArtifact[<a href='#save_artifact'>save_artifact</a>]
    SaveContainerLogs[<a href='#save_container_logs'>save_container_logs</a>]
    UnarchiveArtifact[<a href='#unarchive_artifact'>unarchive_artifact</a>]
    ArchiveArtifact[<a href='#archive_artifact'>archive_artifact</a>]
    RunWorkerTask --> CaptureScriptResult
    RunWorkerTask --> CreateTaskResult
    RunWorkerTask --> LoadArtifacts
    RunWorkerTask --> PatchTaskResult
    RunWorkerTask --> SaveArtifacts
    RunWorkerTask --> SaveLogs
    RunWorkerTask --> StageFiles
    LoadArtifacts --> LoadArtifact
    SaveArtifacts --> SaveArtifact
    SaveLogs --> SaveContainerLogs
    LoadArtifact --> UnarchiveArtifact
    SaveArtifact --> ArchiveArtifact
```

### Trace: `StartupController`

```mermaid
flowchart TD
    StartupController[<a href='#startup_controller'>startup_controller</a>]
    StartupCacheSync[<a href='#startup_cache_sync'>startup_cache_sync</a>]
    StartupController --> StartupCacheSync
```

### Trace: `Workflow`

```mermaid
flowchart TD
    Workflow[<a href='#workflow'>workflow</a>]
    Node[<a href='#node'>node</a>]
    NodePhase[<a href='#node_phase'>node_phase</a>]
    PersistUpdates[<a href='#persist_updates'>persist_updates</a>]
    ReconcileWorkflow[<a href='#reconcile_workflow'>reconcile_workflow</a>]
    TryAcquireLock[<a href='#try_acquire_lock'>try_acquire_lock</a>]
    WorkflowPhase[<a href='#workflow_phase'>workflow_phase</a>]
    CreateWorkflowPod[<a href='#create_workflow_pod'>create_workflow_pod</a>]
    PodReconciliation[<a href='#pod_reconciliation'>pod_reconciliation</a>]
    ReconcileTaskResults[<a href='#reconcile_task_results'>reconcile_task_results</a>]
    RunInitContainer[<a href='#run_init_container'>run_init_container</a>]
    RunMainContainer[<a href='#run_main_container'>run_main_container</a>]
    RunSupervisorContainer[<a href='#run_supervisor_container'>run_supervisor_container</a>]
    RunWaitContainer[<a href='#run_wait_container'>run_wait_container</a>]
    RunWorkload[<a href='#run_workload'>run_workload</a>]
    SaveArtifacts[<a href='#save_artifacts'>save_artifacts</a>]
    SaveLogs[<a href='#save_logs'>save_logs</a>]
    StageFiles[<a href='#stage_files'>stage_files</a>]
    WaitWorkload[<a href='#wait_workload'>wait_workload</a>]
    CaptureScriptResult[<a href='#capture_script_result'>capture_script_result</a>]
    CreateTaskResult[<a href='#create_task_result'>create_task_result</a>]
    LoadArtifacts[<a href='#load_artifacts'>load_artifacts</a>]
    PatchTaskResult[<a href='#patch_task_result'>patch_task_result</a>]
    ProcessDataTemplate[<a href='#process_data_template'>process_data_template</a>]
    ReconcileTaskResult[<a href='#reconcile_task_result'>reconcile_task_result</a>]
    SaveArtifact[<a href='#save_artifact'>save_artifact</a>]
    SaveContainerLogs[<a href='#save_container_logs'>save_container_logs</a>]
    ArchiveArtifact[<a href='#archive_artifact'>archive_artifact</a>]
    LoadArtifact[<a href='#load_artifact'>load_artifact</a>]
    UnarchiveArtifact[<a href='#unarchive_artifact'>unarchive_artifact</a>]
    Workflow --> Node
    Node --> NodePhase
    Workflow --> PersistUpdates
    Workflow --> ReconcileWorkflow
    Workflow --> TryAcquireLock
    Workflow --> WorkflowPhase
    Node --> CreateWorkflowPod
    ReconcileWorkflow --> PodReconciliation
    ReconcileWorkflow --> ReconcileTaskResults
    CreateWorkflowPod --> RunInitContainer
    CreateWorkflowPod --> RunMainContainer
    CreateWorkflowPod --> RunSupervisorContainer
    CreateWorkflowPod --> RunWaitContainer
    RunMainContainer --> RunWorkload
    RunWaitContainer --> SaveArtifacts
    RunSupervisorContainer --> SaveArtifacts
    RunWaitContainer --> SaveLogs
    RunSupervisorContainer --> SaveLogs
    RunInitContainer --> StageFiles
    RunSupervisorContainer --> StageFiles
    RunWaitContainer --> WaitWorkload
    RunSupervisorContainer --> WaitWorkload
    RunWaitContainer --> CaptureScriptResult
    RunSupervisorContainer --> CaptureScriptResult
    RunWaitContainer --> CreateTaskResult
    RunMainContainer --> CreateTaskResult
    RunSupervisorContainer --> CreateTaskResult
    RunInitContainer --> LoadArtifacts
    RunSupervisorContainer --> LoadArtifacts
    RunWaitContainer --> PatchTaskResult
    RunMainContainer --> PatchTaskResult
    RunSupervisorContainer --> PatchTaskResult
    RunMainContainer --> ProcessDataTemplate
    ReconcileTaskResults --> ReconcileTaskResult
    SaveArtifacts --> SaveArtifact
    SaveLogs --> SaveContainerLogs
    SaveArtifact --> ArchiveArtifact
    LoadArtifacts --> LoadArtifact
    LoadArtifact --> UnarchiveArtifact
```

### Span Reference

#### `archive_artifact`

The compression stage of artifact saving.

This span has no attributes.

#### `capture_script_result`

Capturing script output as a result.

This span has no attributes.

#### `create_task_result`

Creating the WorkflowTaskResult.

|     attribute     |                    explanation                     |
|-------------------|----------------------------------------------------|
| `marks_completed` | True if this write marks the task result completed |

#### `create_workflow_pod`

Creating a workflow pod for a node.

| attribute |           explanation            |
|-----------|----------------------------------|
| `node_id` | The unique ID of a node in a DAG |

#### `load_artifact`

Load one artifact.

| attribute |                explanation                |
|-----------|-------------------------------------------|
| `path`    | Local path for artifact being transferred |

#### `load_artifacts`

Load the artifacts.

This span has no attributes.

#### `node`

One node in the DAG of a workflow.

|  attribute  |              explanation              |
|-------------|---------------------------------------|
| `node_id`   | The unique ID of a node in a DAG      |
| `name`      | The name of the workflow              |
| `namespace` | The namespace that the Workflow is in |
| `node_type` | The type of the node                  |

#### `node_phase`

The phase of one node as observed by the controller in the DAG of a workflow.

|      attribute       |                   explanation                   |
|----------------------|-------------------------------------------------|
| `node_id`            | The unique ID of a node in a DAG                |
| `node_phase`         | The phase that the pod's node was in            |
| `message` (optional) | The message associated with the node at the end |

#### `patch_task_result`

Patching the WorkflowTaskResult.

|     attribute     |                    explanation                     |
|-------------------|----------------------------------------------------|
| `marks_completed` | True if this write marks the task result completed |

#### `persist_updates`

Persisting workflow status updates to Kubernetes.

This span has no attributes.

#### `pod_reconciliation`

Reconciling pod statuses with workflow nodes.

This span has no attributes.

#### `process_data_template`

Processing a data template transformation.

This span has no attributes.

#### `reconcile_task_result`

Check a single task result.

|  attribute  |                 explanation                 |
|-------------|---------------------------------------------|
| `name`      | The name of the task result                 |
| `completed` | True if the task result is marked completed |

#### `reconcile_task_results`

Check the task results.

This span has no attributes.

#### `reconcile_workflow`

Reconciliation between actual and desired state for a single workflow.

This span has no attributes.

#### `run_agent_task`

Run one HTTP or plugin task in the agent.
The agent pod doesn't use the `executor` configuration, so set `OTEL_EXPORTER_OTLP_ENDPOINT` on its `main` container with `podSpecPatch` to get this span.

|  attribute  |              explanation              |
|-------------|---------------------------------------|
| `name`      | The name of the workflow              |
| `namespace` | The namespace that the Workflow is in |

#### `run_init_container`

Run the init container of a workload.

|  attribute  |              explanation              |
|-------------|---------------------------------------|
| `name`      | The name of the workflow              |
| `namespace` | The namespace that the Workflow is in |

#### `run_main_container`

Run the main container of a workload.

|  attribute  |              explanation              |
|-------------|---------------------------------------|
| `name`      | The name of the workflow              |
| `namespace` | The namespace that the Workflow is in |

#### `run_supervisor_container`

Run the supervisor container of a workload (init-less mode).

|  attribute  |              explanation              |
|-------------|---------------------------------------|
| `name`      | The name of the workflow              |
| `namespace` | The namespace that the Workflow is in |

#### `run_wait_container`

Run the wait container of a workload.

|  attribute  |              explanation              |
|-------------|---------------------------------------|
| `name`      | The name of the workflow              |
| `namespace` | The namespace that the Workflow is in |

#### `run_worker_task`

Run one task's whole flow in a worker process.
Workflows never emits this span, because no command runs a worker.

|  attribute  |              explanation              |
|-------------|---------------------------------------|
| `name`      | The name of the workflow              |
| `namespace` | The namespace that the Workflow is in |

#### `run_workload`

This is where your workload will appear if it emits traces.
Workflows never emits this span, it's a placeholder to show what happens if you enable open telemetry tracing in your workloads

This span has no attributes.

#### `save_artifact`

Save one artifact.

This span has no attributes.

#### `save_artifacts`

Save all the artifacts.

This span has no attributes.

#### `save_container_logs`

Saving logs for a specific container.

|    attribute     |        explanation        |
|------------------|---------------------------|
| `container_name` | The name of the container |

#### `save_logs`

Saving container logs as artifacts.

This span has no attributes.

#### `stage_files`

Staging script or manifest files for execution.

This span has no attributes.

#### `startup_cache_sync`

Controllers informer caches have been synchronized.

This span has no attributes.

#### `startup_controller`

Controller startup before it starts processing workflows.

This span has no attributes.

#### `try_acquire_lock`

Attempting to acquire a synchronization lock.

|  attribute  |                explanation                 |
|-------------|--------------------------------------------|
| `lock_name` | ⚠️ The name of the synchronization lock     |
| `acquired`  | Whether the lock was successfully acquired |

#### `unarchive_artifact`

The decompression stage of artifact loading.

| attribute |                    explanation                     |
|-----------|----------------------------------------------------|
| `archive` | Type of archived artifact, one of none, zip or tar |

#### `wait_client_rate_limiter`

Waiting for the kubernetes client's rate limiter.
This span can appear under any active span context (`node`, `reconcileWorkflow`, etc.)
since rate limiter waits can occur during various operations.
This is controlled by --qps and --burst on the workflow-controller

This span has no attributes.

#### `wait_workload`

Wait for the workload to finish.

This span has no attributes.

#### `workflow`

The trace of the lifetime of a workflow.

|  attribute  |              explanation              |
|-------------|---------------------------------------|
| `name`      | The name of the workflow              |
| `namespace` | The namespace that the Workflow is in |

In the default `link` mode, this span carries a link to the span in the workflow's trace context annotations, if they are valid.
See [Starting a workflow from a traced application](#starting-a-workflow-from-a-traced-application).

#### `workflow_phase`

One phase of the lifetime of a workflow.

| attribute |               explanation               |
|-----------|-----------------------------------------|
| `phase`   | The phase that the Workflow has entered |
<!-- Generated documentation END -->
