Description: Add `steps.<name>.podName` and `tasks.<name>.podName` variables
Authors: [Abhishek Sharma](https://github.com/abhisheksharma2411)
Component: General
Issues: 14980

A step or task can now refer to the name of the pod that ran an earlier step or task, with `{{steps.<name>.podName}}` in a steps template or `{{tasks.<name>.podName}}` in a DAG template.
This is useful to build the artifact key or log location of an earlier pod, or to pass its name to a later step.

The variable is available when the referenced step or task runs a container, script, resource, data or container set template.
For a retried step or task it is the pod of the last attempt.
For a memoized step or task served from the cache it is empty, because no pod ran.
It is not available for a step or task that uses `withItems`, `withParam` or `withSequence`, because each item runs its own pod, and a reference to one is rejected when the workflow is validated.
