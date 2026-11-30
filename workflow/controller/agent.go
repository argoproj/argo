package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"

	argoerrors "github.com/argoproj/argo-workflows/v4/errors"
	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/pkg/plugins/spec"
	"github.com/argoproj/argo-workflows/v4/util/env"
	errorsutil "github.com/argoproj/argo-workflows/v4/util/errors"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
)

// agentPodRecreationDelay is how long after a Failed agent pod was created the
// controller replaces it, so an agent pod that keeps failing is replaced at
// most this often.
const agentPodRecreationDelay = time.Minute

var (
	// volumeAgentWorkspace is shared by the agent and its executor plugins,
	// which plugin tasks with artifacts run in.
	volumeAgentWorkspace = apiv1.Volume{
		Name: common.AgentWorkspaceVolumeName,
		VolumeSource: apiv1.VolumeSource{
			EmptyDir: &apiv1.EmptyDirVolumeSource{},
		},
	}
	volumeMountAgentWorkspace = apiv1.VolumeMount{
		Name:      common.AgentWorkspaceVolumeName,
		MountPath: common.AgentWorkspacePath,
	}
)

func (woc *wfOperationCtx) getAgentPodName() string {
	return woc.wf.NodeID("agent") + "-agent"
}

func (woc *wfOperationCtx) isAgentPod(pod *apiv1.Pod) bool {
	return pod.Name == woc.getAgentPodName()
}

func (woc *wfOperationCtx) reconcileAgentPod(ctx context.Context) error {
	woc.log.Info(ctx, "reconcileAgentPod")
	if len(woc.taskSet) == 0 {
		return nil
	}
	pod, err := woc.createAgentPod(ctx)
	if err != nil {
		return err
	}
	// Check Pod is just created
	if pod != nil && pod.Status.Phase != "" {
		woc.updateAgentPodStatus(ctx, pod)
	}
	return nil
}

func (woc *wfOperationCtx) updateAgentPodStatus(ctx context.Context, pod *apiv1.Pod) {
	woc.log.Info(ctx, "updateAgentPodStatus")
	newPhase, message := assessAgentPodStatus(ctx, pod)
	if newPhase != wfv1.NodeFailed && newPhase != wfv1.NodeError {
		return
	}
	err := fmt.Errorf(`agent pod failed with reason:"%s"`, message)
	if newPhase == wfv1.NodeFailed && woc.canRecreateAgentPod() {
		woc.recreateAgentPod(ctx, pod, err)
		return
	}
	woc.markTaskSetNodesError(ctx, err)
}

// canRecreateAgentPod reports whether a Failed agent pod may be replaced: the
// controller creates the agent pods, and the workflow is not ending, so the
// replacement would still have work to do.
func (woc *wfOperationCtx) canRecreateAgentPod() bool {
	return !woc.controller.Config.DisableAgentPodCreation &&
		!woc.wf.Status.Fulfilled() &&
		!woc.GetShutdownStrategy().Enabled() &&
		(woc.workflowDeadline == nil || time.Now().UTC().Before(*woc.workflowDeadline))
}

// recreateAgentPod deletes a Failed agent pod, once agentPodRecreationDelay
// has passed since it was created, so that reconcileAgentPod creates a
// replacement. Like an agent container the kubelet restarts, the replacement
// runs every task that has no result yet. There is no limit: as with a
// crash-looping container, a task that never gets a result fails by its own
// deadline or timeout. Each replacement is recorded as a Warning event on the
// workflow, with the reason the pod failed.
func (woc *wfOperationCtx) recreateAgentPod(ctx context.Context, pod *apiv1.Pod, cause error) {
	log := woc.log.WithField("podName", pod.Name)
	if wait := time.Until(woc.agentPodRecheckTime(pod)); wait > 0 {
		log.WithField("wait", wait).Info(ctx, "Agent pod failed, waiting before recreating it")
		woc.requeueAfter(wait)
		return
	}
	log.Info(ctx, "Agent pod failed, recreating it")
	woc.eventRecorder.Event(woc.wf, apiv1.EventTypeWarning, "AgentPodFailed", fmt.Sprintf("%v; recreating it", cause))
	// By UID, so that a replacement that already exists is never deleted.
	woc.controller.PodController.DeletePodByUID(ctx, pod.Namespace, pod.Name, string(pod.UID))
	woc.requeue()
}

// agentPodRecheckTime is when to look at a Failed agent pod again:
// agentPodRecreationDelay after it was created, or the workflow deadline if that
// is sooner, so the deadline errors its tasks on time.
func (woc *wfOperationCtx) agentPodRecheckTime(pod *apiv1.Pod) time.Time {
	recheckAt := pod.CreationTimestamp.Add(agentPodRecreationDelay)
	if woc.workflowDeadline != nil && woc.workflowDeadline.Before(recheckAt) {
		return *woc.workflowDeadline
	}
	return recheckAt
}

func assessAgentPodStatus(ctx context.Context, pod *apiv1.Pod) (wfv1.NodePhase, string) {
	var newPhase wfv1.NodePhase
	var message string
	logger := logging.RequireLoggerFromContext(ctx)
	logger.WithField("namespace", pod.Namespace).
		WithField("podName", pod.Name).
		Info(ctx, "assessAgentPodStatus")
	switch pod.Status.Phase {
	case apiv1.PodSucceeded, apiv1.PodRunning, apiv1.PodPending:
		return "", ""
	case apiv1.PodFailed:
		newPhase = wfv1.NodeFailed
		message = pod.Status.Message
	default:
		newPhase = wfv1.NodeError
		message = fmt.Sprintf("Unexpected pod phase for %s: %s", pod.Name, pod.Status.Phase)
	}
	return newPhase, message
}

func (woc *wfOperationCtx) secretExists(ctx context.Context, name string) (bool, error) {
	_, err := woc.controller.kubeclientset.CoreV1().Secrets(woc.wf.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierr.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (woc *wfOperationCtx) getCertVolumeMount(ctx context.Context, name string) (*apiv1.Volume, *apiv1.VolumeMount, error) {
	exists, err := woc.secretExists(ctx, name)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to check if secret %s exists: %w", name, err)
	}
	if exists {
		certVolume := &apiv1.Volume{
			Name: name,
			VolumeSource: apiv1.VolumeSource{
				Secret: &apiv1.SecretVolumeSource{
					SecretName: name,
				},
			}}

		certVolumeMount := &apiv1.VolumeMount{
			Name:      name,
			MountPath: "/etc/ssl/certs/ca-certificates/",
			ReadOnly:  true,
		}

		return certVolume, certVolumeMount, nil
	}
	return nil, nil, nil
}

func (woc *wfOperationCtx) createAgentPod(ctx context.Context) (*apiv1.Pod, error) {
	if woc.controller.Config.DisableAgentPodCreation {
		return nil, nil
	}
	podName := woc.getAgentPodName()
	ctx, log := woc.log.WithField("podName", podName).InContext(ctx)

	pod, err := woc.controller.PodController.GetPod(woc.wf.Namespace, podName)
	if err != nil {
		return nil, fmt.Errorf("failed to get pod from informer store: %w", err)
	}
	if pod != nil {
		return pod, nil
	}

	certVolume, certVolumeMount, err := woc.getCertVolumeMount(ctx, common.CACertificatesVolumeMountName)
	if err != nil {
		return nil, err
	}

	pluginSidecars, pluginVolumes, err := woc.getExecutorPlugins(ctx)
	if err != nil {
		return nil, err
	}

	envVars := []apiv1.EnvVar{
		{Name: common.EnvVarWorkflowName, Value: woc.wf.Name},
		{Name: common.EnvVarWorkflowUID, Value: string(woc.wf.UID)},
		{Name: common.EnvAgentPatchRate, Value: env.LookupEnvStringOr(common.EnvAgentPatchRate, woc.controller.requeueTime.String())},
		{Name: common.EnvVarPluginAddresses, Value: wfv1.MustMarshallJSON(addresses(pluginSidecars))},
		{Name: common.EnvVarPluginNames, Value: wfv1.MustMarshallJSON(names(pluginSidecars))},
	}

	// If the default number of task workers is overridden, then pass it to the agent pod.
	if taskWorkers, exists := os.LookupEnv(common.EnvAgentTaskWorkers); exists {
		envVars = append(envVars, apiv1.EnvVar{
			Name:  common.EnvAgentTaskWorkers,
			Value: taskWorkers,
		})
	}

	serviceAccountName := woc.execWf.Spec.ServiceAccountName
	tokenVolume, tokenVolumeMount, err := woc.getServiceAccountTokenVolume(ctx, serviceAccountName)
	if err != nil {
		return nil, fmt.Errorf("failed to get token volumes: %w", err)
	}

	podVolumes := slices.Concat(
		pluginVolumes,
		[]apiv1.Volume{volumeVarArgo, *tokenVolume},
	)
	podVolumeMounts := []apiv1.VolumeMount{
		volumeMountVarArgo,
		*tokenVolumeMount,
	}
	if len(pluginSidecars) > 0 {
		// The pod outlives the tasks it was created for, so it is ready for
		// plugin templates with artifacts whether or not these have any. As
		// in a pod's executor container, artifact drivers and archiving get
		// a writable /tmp.
		secretVolumes, secretVolumeMounts := woc.agentArtifactSecretVolumes()
		podVolumes = slices.Concat(podVolumes, []apiv1.Volume{volumeAgentWorkspace, volumeTmpDir}, secretVolumes)
		podVolumeMounts = slices.Concat(podVolumeMounts, []apiv1.VolumeMount{
			volumeMountAgentWorkspace,
			{Name: volumeTmpDir.Name, MountPath: "/tmp"},
		}, secretVolumeMounts)
	}
	if certVolume != nil && certVolumeMount != nil {
		podVolumes = append(podVolumes, *certVolume)
		podVolumeMounts = append(podVolumeMounts, *certVolumeMount)
	}
	agentCtrTemplate := apiv1.Container{
		Command:         []string{"argoexec"},
		Image:           woc.controller.executorImage(),
		ImagePullPolicy: woc.controller.executorImagePullPolicy(),
		Env:             envVars,
		SecurityContext: common.MinimalCtrSC(),
		Resources: apiv1.ResourceRequirements{
			Requests: map[apiv1.ResourceName]resource.Quantity{
				"cpu":    resource.MustParse("10m"),
				"memory": resource.MustParse("64M"),
			},
			Limits: map[apiv1.ResourceName]resource.Quantity{
				"cpu":    resource.MustParse(env.LookupEnvStringOr("ARGO_AGENT_CPU_LIMIT", "100m")),
				"memory": resource.MustParse(env.LookupEnvStringOr("ARGO_AGENT_MEMORY_LIMIT", "256M")),
			},
		},
		VolumeMounts: podVolumeMounts,
	}
	// the `init` container populates the shared empty-dir volume with tokens
	agentInitCtr := agentCtrTemplate.DeepCopy()
	agentInitCtr.Name = common.InitContainerName
	agentInitCtr.Args = append([]string{"agent", "init"}, woc.getExecutorLogOpts(ctx)...)
	// the `main` container runs the actual work
	agentMainCtr := agentCtrTemplate.DeepCopy()
	agentMainCtr.Name = common.MainContainerName
	agentMainCtr.Args = append([]string{"agent", "main"}, woc.getExecutorLogOpts(ctx)...)

	pod = &apiv1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: woc.wf.Namespace,
			Labels: map[string]string{
				common.LabelKeyWorkflow:  woc.wf.Name, // Allows filtering by pods related to specific workflow
				common.LabelKeyCompleted: "false",     // Allows filtering by incomplete workflow pods
				common.LabelKeyComponent: "agent",     // Allows you to identify agent pods and use a different NetworkPolicy on them
			},
			Annotations: map[string]string{
				common.AnnotationKeyDefaultContainer: common.MainContainerName,
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(woc.wf, wfv1.SchemeGroupVersion.WithKind(workflow.WorkflowKind)),
			},
		},
		Spec: apiv1.PodSpec{
			RestartPolicy:                apiv1.RestartPolicyOnFailure,
			ImagePullSecrets:             woc.execWf.Spec.ImagePullSecrets,
			SecurityContext:              common.MinimalPodSC(),
			ServiceAccountName:           serviceAccountName,
			AutomountServiceAccountToken: new(false),
			Volumes:                      podVolumes,
			InitContainers: []apiv1.Container{
				*agentInitCtr,
			},
			Containers: append(
				pluginSidecars,
				*agentMainCtr,
			),
		},
	}

	tmpl := &wfv1.Template{}
	// Agent pods have no boundary node, so there is no boundary template to apply.
	applySchedulingConstraints(&pod.Spec, woc.execWf.Spec.DeepCopy(), tmpl, nil)
	applyPodMetadata(&pod.ObjectMeta, &woc.execWf.Spec, tmpl)
	applyDNSConfig(&pod.Spec, &woc.execWf.Spec)

	if woc.execWf.Spec.HasPodSpecPatch() {
		patchedPodSpec, patchErr := util.ApplyPodSpecPatch(pod.Spec, woc.execWf.Spec.PodSpecPatch)
		if patchErr != nil {
			return nil, argoerrors.Wrap(patchErr, "", "Error applying PodSpecPatch")
		}
		pod.Spec = *patchedPodSpec
	}

	if woc.controller.Config.InstanceID != "" {
		pod.Labels[common.LabelKeyControllerInstanceID] = woc.controller.Config.InstanceID
	}

	log.Debug(ctx, "Creating Agent pod")

	// Submission goes through the SHARED createPodFromBuild primitive
	// (workflowpod_submit.go), the same impure half the workload path uses. The
	// agent pod carries none of the workload-only machinery (no podLayout, no
	// init-less/legacy split, no node-status side effects), so it wraps the bare
	// pod in a podBuildResult and submits it directly.
	// The fresh flag (genuine create vs AlreadyExists recovery) is irrelevant
	// here: agent pods are not subject to workflow parallelism limits and do
	// not count toward activePods, so it is deliberately discarded.
	created, _, err := woc.createPodFromBuild(ctx, &podBuildResult{Pod: pod}, log)
	if err != nil {
		log.WithError(err).Info(ctx, "Failed to create Agent pod")
		// The agent's transient-error contract: requeue and report no pod,
		// rather than propagating the error up through reconcileAgentPod.
		// createPodFromBuild routes the agent through the shared rate limiter,
		// which returns ErrResourceRateLimitReached when throttled; treat it
		// like the workload path's requeueIfTransientErr condition so a
		// rate-limited agent pod creation requeues gracefully instead of
		// surfacing a hard error.
		if errorsutil.IsTransientErr(ctx, err) || errors.Is(err, ErrResourceRateLimitReached) {
			// The rate limiter runs before Create, so on the rate-limited path
			// the AlreadyExists→Get recovery inside createPodFromBuild never
			// runs. A pod created by a prior reconcile that has not yet reached
			// the informer (checked at the top of this function) must be
			// recovered with a direct Get rather than requeued as though no pod
			// existed.
			if errors.Is(err, ErrResourceRateLimitReached) {
				if existing, getErr := woc.getPod(ctx, podName); getErr == nil {
					log.Info(ctx, "Recovered existing Agent pod on rate-limited create")
					return existing, nil
				}
			}
			woc.requeue()
			return nil, nil
		}
		// createPodFromBuild wraps non-transient failures generically; add the
		// agent-pod context so an agent-pod creation failure is distinguishable
		// from a workload-pod one in logs/status.
		return nil, fmt.Errorf("failed to create Agent pod: %w", err)
	}
	log.Info(ctx, "Created Agent pod")
	return created, nil
}

func (woc *wfOperationCtx) getExecutorPlugins(ctx context.Context) ([]apiv1.Container, []apiv1.Volume, error) {
	var sidecars []apiv1.Container
	var volumes []apiv1.Volume
	namespaces := map[string]bool{} // de-dupes executorPlugins when their namespaces are the same
	namespaces[woc.controller.namespace] = true
	namespaces[woc.wf.Namespace] = true
	wFPlugins, err := woc.execWf.Spec.AsExecutorPluginSpec()
	if err != nil {
		return nil, nil, err
	}
	isGetPluginsFromWorkflow := len(wFPlugins) > 0
	if isGetPluginsFromWorkflow && !woc.controller.enableWorkflowLevelExecutorPlugins {
		return nil, nil, fmt.Errorf(
			"workflow-level executor plugins are disabled in the controller. To enable them, set the environment variable ARGO_WORKFLOW_LEVEL_EXECUTOR_PLUGINS=true",
		)
	}
	if isGetPluginsFromWorkflow {
		for _, plugin := range wFPlugins {
			sidecar, pluginVolume, err := woc.getExecutorPluginComponents(ctx, plugin)
			if err != nil {
				return nil, nil, err
			}
			sidecars = append(sidecars, *sidecar)
			if pluginVolume != nil {
				volumes = append(volumes, *pluginVolume)
			}
		}
	} else {
		for namespace := range namespaces {
			for _, plug := range woc.controller.executorPlugins[namespace] {
				sidecar, pluginVolume, err := woc.getExecutorPluginComponents(ctx, *plug)
				if err != nil {
					return nil, nil, err
				}
				sidecars = append(sidecars, *sidecar)
				if pluginVolume != nil {
					volumes = append(volumes, *pluginVolume)
				}
			}
		}
	}
	return sidecars, volumes, nil
}

func (woc *wfOperationCtx) getExecutorPluginComponents(ctx context.Context, plug spec.Plugin) (*apiv1.Container, *apiv1.Volume, error) {
	s := plug.Spec.Sidecar
	c := s.Container.DeepCopy()
	c.VolumeMounts = append(c.VolumeMounts, apiv1.VolumeMount{
		Name:      volumeMountVarArgo.Name,
		MountPath: volumeMountVarArgo.MountPath,
		ReadOnly:  true,
		// only mount the token for this plugin, not others
		SubPath: c.Name,
	}, volumeMountAgentWorkspace)
	if !s.AutomountServiceAccountToken {
		return c, nil, nil
	}
	volume, volumeMount, err := woc.getServiceAccountTokenVolume(ctx, plug.Name+"-executor-plugin")
	if err != nil {
		return nil, nil, err
	}
	c.VolumeMounts = append(c.VolumeMounts, *volumeMount)
	return c, volume, nil
}

// agentArtifactSecretVolumes returns volumes for the agent to read the secrets
// of the workflow's artifact repository from, and those of the artifacts of
// the tasks the pod is created for, mounted where argoexec reads artifact
// secrets. A secret the agent needs that is not among them it reads from the
// Kubernetes API. The volumes are optional, so the agent starts when a
// secret it never uses is missing, and named at random, as the service
// account token's volume is, so plugins cannot mount them.
func (woc *wfOperationCtx) agentArtifactSecretVolumes() ([]apiv1.Volume, []apiv1.VolumeMount) {
	locations := []*wfv1.ArtifactLocation{woc.artifactRepository.ToArtifactLocation()}
	for _, tmpl := range woc.taskSet {
		locations = append(locations, tmpl.ArchiveLocation)
		for _, art := range slices.Concat(tmpl.Inputs.Artifacts, tmpl.Outputs.Artifacts) {
			locations = append(locations, &art.ArtifactLocation)
		}
	}
	volumesBySecret := make(map[string]apiv1.Volume)
	createSecretVolumesFromArtifactLocations(volumesBySecret, locations, make(map[string]bool))

	var volumes []apiv1.Volume
	var volumeMounts []apiv1.VolumeMount
	for i, secretName := range slices.Sorted(maps.Keys(volumesBySecret)) {
		volume := volumesBySecret[secretName]
		volume.Name = fmt.Sprintf("artifact-secret-%d-%s", i, rand.String(5))
		volume.Secret.Optional = new(true)
		volumes = append(volumes, volume)
		volumeMounts = append(volumeMounts, apiv1.VolumeMount{
			Name:      volume.Name,
			MountPath: common.SecretVolMountPath + "/" + secretName,
			ReadOnly:  true,
		})
	}
	return volumes, volumeMounts
}

func addresses(containers []apiv1.Container) []string {
	var pluginAddresses []string
	for _, c := range containers {
		pluginAddresses = append(pluginAddresses, fmt.Sprintf("http://localhost:%d", c.Ports[0].ContainerPort))
	}
	return pluginAddresses
}

func names(containers []apiv1.Container) []string {
	var pluginNames []string
	for _, c := range containers {
		pluginNames = append(pluginNames, c.Name)
	}
	return pluginNames
}
