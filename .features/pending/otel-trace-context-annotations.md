Description: Start a workflow from a traced application, linked to or continuing its OpenTelemetry trace
Authors: [Vilmos Szabó-Nagy](https://github.com/vilmosnagy)
Component: Telemetry
Issues: 17117

Set the `otel.workflows.argoproj.io/traceparent` annotation on a workflow, for example `otel.workflows.argoproj.io/traceparent: 00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01`, to connect the workflow's trace to the span that submitted it.
Use this when a traced application submits workflows, so you can get from its request to the workflow's trace.
The application can produce the annotation, and the optional `otel.workflows.argoproj.io/tracestate`, with its OpenTelemetry SDK's trace context propagator, prefixing each key with `otel.workflows.argoproj.io/`.
By default the workflow keeps its own trace, and its `workflow` span links to the caller's span.
Set `tracing.traceContext` to `parent` in the `workflow-controller-configmap` to make the workflow part of the caller's trace instead, or to `off` to ignore the annotations.
The code in each container of a workflow pod can join the workflow's trace, and pass it on to the services it calls, through the `TRACEPARENT` environment variable that the containers get, except in the agent pod that runs HTTP and plugin templates.
If the annotation is missing or malformed, the workflow starts a new trace.
See [Tracing](https://argo-workflows.readthedocs.io/en/latest/tracing/#starting-a-workflow-from-a-traced-application) for details.
