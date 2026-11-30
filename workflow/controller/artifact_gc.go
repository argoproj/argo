package controller

import (
	"context"
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/env"

	"github.com/argoproj/argo-workflows/v4/pkg/apis/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/controller/indexes"
	"github.com/argoproj/argo-workflows/v4/workflow/util"
)

const artifactGCComponent = "artifact-gc"

// how long to wait before retrying a strategy that could not be started
const artifactGCRetryDelay = 1 * time.Minute

// artifactGCEnabled is a feature flag to globally disabled artifact GC in case of emergency
var artifactGCEnabled, _ = env.GetBool("ARGO_ARTIFACT_GC_ENABLED", true)

func (woc *wfOperationCtx) addArtifactGCFinalizer(ctx context.Context) {
	if !artifactGCEnabled {
		return
	}

	if woc.wf.Status.ArtifactGCStatus == nil {
		woc.wf.Status.ArtifactGCStatus = &wfv1.ArtGCStatus{}
	}

	// only do Artifact GC if we have a Finalizer for it (i.e. Artifact GC is configured for this Workflow
	// and there's work left to do for it)
	if !slices.Contains(woc.wf.Finalizers, common.FinalizerArtifactGC) {
		if woc.wf.Status.ArtifactGCStatus.NotSpecified {
			return // we already verified it's not required for this workflow
		}
		if woc.HasArtifactGC() {
			woc.log.Info(ctx, "adding artifact GC finalizer")
			finalizers := append(woc.wf.GetFinalizers(), common.FinalizerArtifactGC)
			woc.wf.SetFinalizers(finalizers)
			woc.wf.Status.ArtifactGCStatus.NotSpecified = false
		} else {
			woc.wf.Status.ArtifactGCStatus.NotSpecified = true
		}
	}
}

func (woc *wfOperationCtx) garbageCollectArtifacts(ctx context.Context) error {
	if !artifactGCEnabled {
		return nil
	}

	// based on current state of Workflow, which Artifact GC Strategies can be processed now?
	strategies := woc.artifactGCStrategiesReady()
	for strategy := range strategies {
		woc.log.WithField("strategy", strategy).Debug(ctx, "processing Artifact GC Strategy")
		err := woc.processArtifactGCStrategy(ctx, strategy)
		if err != nil && !woc.artifactGCStrategyFailed(ctx, strategy, err) {
			return err
		}
	}

	err := woc.processArtifactGCCompletion(ctx)
	if err != nil {
		return err
	}
	return nil
}

func (woc *wfOperationCtx) HasArtifactGC() bool {
	// ArtifactGC can be defined on the Workflow level or on the Artifact level
	// It may be defined in the Workflow itself or in a WorkflowTemplate referenced by the Workflow

	// woc.execWf.Spec.Templates includes templates described directly in the Workflow as well as templates
	// in a WorkflowTemplate that the entire Workflow is based on
	for _, template := range woc.execWf.Spec.Templates {
		for _, artifact := range template.Outputs.Artifacts {
			strategy := woc.execWf.GetArtifactGCStrategy(&artifact)
			if strategy != wfv1.ArtifactGCStrategyUndefined && strategy != wfv1.ArtifactGCNever {
				return true
			}
		}
	}

	// need to go to woc.wf.Status.StoredTemplates in the case of a Step referencing a WorkflowTemplate
	for _, template := range woc.wf.Status.StoredTemplates {
		for _, artifact := range template.Outputs.Artifacts {
			strategy := woc.execWf.GetArtifactGCStrategy(&artifact)
			if strategy != wfv1.ArtifactGCStrategyUndefined && strategy != wfv1.ArtifactGCNever {
				return true
			}
		}
	}

	return false
}

// which ArtifactGC Strategies are ready to process?
func (woc *wfOperationCtx) artifactGCStrategiesReady() map[wfv1.ArtifactGCStrategy]struct{} {
	strategies := map[wfv1.ArtifactGCStrategy]struct{}{} // essentially a Set

	if woc.wf.Labels[common.LabelKeyCompleted] == "true" || woc.wf.DeletionTimestamp != nil {
		if !woc.wf.Status.ArtifactGCStatus.IsArtifactGCStrategyProcessed(wfv1.ArtifactGCOnWorkflowCompletion) {
			strategies[wfv1.ArtifactGCOnWorkflowCompletion] = struct{}{}
		}
	}
	if woc.wf.DeletionTimestamp != nil {
		if !woc.wf.Status.ArtifactGCStatus.IsArtifactGCStrategyProcessed(wfv1.ArtifactGCOnWorkflowDeletion) {
			strategies[wfv1.ArtifactGCOnWorkflowDeletion] = struct{}{}
		}
	}

	return strategies
}

type templatesToArtifacts map[string]wfv1.ArtifactSearchResults

// Artifact GC Strategy is ready: start up Pods to handle it
// The strategy is only marked processed once every Task and Pod it needs exists; an error leaves it unprocessed so
// that it is attempted again on a later reconcile (see artifactGCStrategyFailed).
func (woc *wfOperationCtx) processArtifactGCStrategy(ctx context.Context, strategy wfv1.ArtifactGCStrategy) error {
	var err error

	woc.log.WithField("strategy", strategy).Debug(ctx, "processing Artifact GC Strategy")

	// Search for artifacts
	artifactSearchResults := woc.findArtifactsToGC(strategy)
	if len(artifactSearchResults) == 0 {
		woc.log.WithField("strategy", strategy).Debug(ctx, "No Artifact Search Results returned from strategy")
		woc.markArtifactGCStrategyProcessed(strategy)
		return nil
	}

	// Cache templates by their complete identity so same-named templates stay separate.
	templatesByKey := make(map[string]*wfv1.Template)

	/////////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// We need to create a separate Pod for each set of Artifacts that require special permissions
	// (i.e. Service Account and Pod Metadata)
	// So first group artifacts that need to be deleted by permissions
	/////////////////////////////////////////////////////////////////////////////////////////////////////////////////

	groupedByPod := make(map[string]templatesToArtifacts)

	// a mapping from the name we'll use for the Pod to the actual metadata and Service Account that need to be applied for that Pod
	podNames := make(map[string]podInfo)

	var podName string
	var info podInfo

	for _, artifactSearchResult := range artifactSearchResults {
		// get the permissions required for this artifact and create a unique Pod name from them
		info = woc.getArtifactGCPodInfo(&artifactSearchResult.Artifact)
		podName, err = woc.artGCPodName(strategy, info)
		if err != nil {
			return err
		}
		if _, found := podNames[podName]; !found {
			podNames[podName] = info
		}
		if _, found := groupedByPod[podName]; !found {
			groupedByPod[podName] = make(templatesToArtifacts)
		}
		// get the Template for the Artifact
		node, nodeErr := woc.wf.Status.Nodes.Get(artifactSearchResult.NodeID)
		if nodeErr != nil {
			woc.log.WithField("nodeID", artifactSearchResult.NodeID).Error(ctx, "Was unable to obtain node")
			return fmt.Errorf("can't process Artifact GC Strategy %s: node ID %q not found in Status", strategy, artifactSearchResult.NodeID)
		}
		templateKey := woc.wf.GetNodeTemplateKey(node)
		if templateKey == "" {
			return fmt.Errorf("can't process Artifact GC Strategy %s: node %q has an unnamed template", strategy, node.ID)
		}
		if _, found := templatesByKey[templateKey]; !found {
			template := woc.wf.GetTemplateFromSnapshot(templateKey)
			if template == nil {
				return fmt.Errorf("can't process Artifact GC Strategy %s: template %q for node %q not found", strategy, templateKey, node.ID)
			}
			templatesByKey[templateKey] = template
		}

		groupedByPod[podName][templateKey] = append(groupedByPod[podName][templateKey], artifactSearchResult)
	}

	// start up a separate Pod with a separate set of ArtifactGCTasks for it to use for each unique Service Account/metadata
	for podName, templatesToArtList := range groupedByPod {
		tasks := make([]*wfv1.WorkflowArtifactGCTask, 0)

		for templateKey, artifacts := range templatesToArtList {
			template := templatesByKey[templateKey]
			woc.addTemplateArtifactsToTasks(ctx, podName, &tasks, template, artifacts)
		}

		if len(tasks) > 0 {
			// create the K8s WorkflowArtifactGCTask objects
			for i, task := range tasks {
				tasks[i], err = woc.createWorkflowArtifactGCTask(ctx, task)
				if err != nil {
					return err
				}
			}
			// create the pod
			podAccessInfo, found := podNames[podName]
			if !found {
				return fmt.Errorf("can't find podInfo for podName %q", podName)
			}

			_, err := woc.createArtifactGCPod(ctx, strategy, tasks, podAccessInfo, podName, templatesToArtList, templatesByKey)
			if err != nil {
				return err
			}
			woc.wf.Status.ArtifactGCStatus.RecordArtifactGCPod(podName)
			woc.updated = true
		}
	}

	woc.markArtifactGCStrategyProcessed(strategy)
	return nil
}

func (woc *wfOperationCtx) markArtifactGCStrategyProcessed(strategy wfv1.ArtifactGCStrategy) {
	woc.wf.Status.ArtifactGCStatus.SetArtifactGCStrategyProcessed(strategy, true)
	woc.clearArtifactGCStartFailure(strategy)
	woc.updated = true
}

// the message prefix that marks an ArtifactGCError condition as a failure to start this strategy, as opposed to a
// failure reported by a GC Pod
func artifactGCStartFailurePrefix(strategy wfv1.ArtifactGCStrategy) string {
	return fmt.Sprintf("%s: ", strategy)
}

// hasArtGCConditionMessage reports whether the ArtifactGCError condition already carries exactly this message
func (woc *wfOperationCtx) hasArtGCConditionMessage(msg string) bool {
	for _, condition := range woc.wf.Status.Conditions {
		if condition.Type == wfv1.ConditionTypeArtifactGCError && condition.Message == msg {
			return true
		}
	}
	return false
}

func (woc *wfOperationCtx) hasArtifactGCStartFailure(strategy wfv1.ArtifactGCStrategy) bool {
	for _, condition := range woc.wf.Status.Conditions {
		if condition.Type == wfv1.ConditionTypeArtifactGCError && strings.HasPrefix(condition.Message, artifactGCStartFailurePrefix(strategy)) {
			return true
		}
	}
	return false
}

func (woc *wfOperationCtx) clearArtifactGCStartFailure(strategy wfv1.ArtifactGCStrategy) {
	if woc.hasArtifactGCStartFailure(strategy) {
		woc.wf.Status.Conditions.RemoveCondition(wfv1.ConditionTypeArtifactGCError)
	}
}

// the time from which the retry window for a strategy is measured: when the strategy first became ready
func (woc *wfOperationCtx) artifactGCStrategyReadyTime(strategy wfv1.ArtifactGCStrategy) time.Time {
	if strategy == wfv1.ArtifactGCOnWorkflowDeletion && woc.wf.DeletionTimestamp != nil {
		return woc.wf.DeletionTimestamp.Time
	}
	return woc.wf.Status.FinishedAt.Time
}

// artifactGCStrategyFailed records that a strategy could not be started. The strategy is left unprocessed so that it
// is retried on later reconciles, until it has failed at least once and the retry window measured from the time it
// became ready has passed. It is then abandoned: marked processed, with the condition retained, so that
// forceFinalizerRemoval can release the workflow. Returns true when the strategy has been abandoned.
func (woc *wfOperationCtx) artifactGCStrategyFailed(ctx context.Context, strategy wfv1.ArtifactGCStrategy, err error) bool {
	readyTime := woc.artifactGCStrategyReadyTime(strategy)
	pastWindow := !readyTime.IsZero() && time.Since(readyTime) > woc.controller.artifactGCRetryWindow
	if woc.hasArtifactGCStartFailure(strategy) && pastWindow {
		msg := fmt.Sprintf("%sabandoned after retrying for %s: %v", artifactGCStartFailurePrefix(strategy), woc.controller.artifactGCRetryWindow, err)
		woc.log.WithField("strategy", strategy).WithError(err).Error(ctx, "abandoning Artifact GC Strategy after repeated failures to start it")
		woc.wf.Status.ArtifactGCStatus.SetArtifactGCStrategyProcessed(strategy, true)
		woc.addArtGCCondition(msg)
		woc.addArtGCEvent(msg)
		woc.updated = true
		return true
	}
	msg := fmt.Sprintf("%s%v", artifactGCStartFailurePrefix(strategy), err)
	woc.log.WithField("strategy", strategy).WithError(err).Warn(ctx, "failed to start Artifact GC Strategy, will retry")
	// A repeat of an identical failure writes nothing: leaving woc.updated unset keeps persistUpdates from
	// writing the Workflow and scheduling its own 5s requeue, so the requeue below sets the retry cadence.
	if !woc.hasArtGCConditionMessage(msg) {
		woc.addArtGCCondition(msg)
		woc.addArtGCEvent(msg)
		woc.updated = true
	}
	woc.requeueAfter(artifactGCRetryDelay)
	return false
}

type podInfo struct {
	serviceAccount string
	podMetadata    wfv1.Metadata
	podSpecPatch   string
}

// get Pod name
// (we have a unique Pod for each Artifact GC Strategy and Service Account/Metadata requirement)
func (woc *wfOperationCtx) artGCPodName(strategy wfv1.ArtifactGCStrategy, info podInfo) (string, error) {
	h := fnv.New32a()
	_, _ = h.Write([]byte(info.serviceAccount))
	// we should be able to always get the same result regardless of the order of our Labels or Annotations
	// so sort alphabetically
	sortedLabels := slices.Sorted(maps.Keys(info.podMetadata.Labels))
	for _, label := range sortedLabels {
		labelValue := info.podMetadata.Labels[label]
		_, _ = h.Write([]byte(label))
		_, _ = h.Write([]byte(labelValue))
	}

	sortedAnnotations := slices.Sorted(maps.Keys(info.podMetadata.Annotations))
	for _, annotation := range sortedAnnotations {
		annotationValue := info.podMetadata.Annotations[annotation]
		_, _ = h.Write([]byte(annotation))
		_, _ = h.Write([]byte(annotationValue))
	}

	var abbreviatedName string
	switch strategy {
	case wfv1.ArtifactGCOnWorkflowCompletion:
		abbreviatedName = "wfcomp"
	case wfv1.ArtifactGCOnWorkflowDeletion:
		abbreviatedName = "wfdel"
	default:
		return "", fmt.Errorf("ArtifactGCStrategy %q not valid", strategy)
	}

	return fmt.Sprintf("%s-artgc-%s-%v", woc.wf.Name, abbreviatedName, h.Sum32()), nil
}

func (woc *wfOperationCtx) artGCTaskName(podName string, taskIndex int) string {
	return fmt.Sprintf("%s-%d", podName, taskIndex)
}

func (woc *wfOperationCtx) artifactGCPodLabel(podName string) string {
	hashedPod := fnv.New32a()
	_, _ = hashedPod.Write([]byte(podName))
	return fmt.Sprintf("%d", hashedPod.Sum32())
}

func (woc *wfOperationCtx) addTemplateArtifactsToTasks(ctx context.Context, podName string, tasks *[]*wfv1.WorkflowArtifactGCTask, template *wfv1.Template, artifactSearchResults wfv1.ArtifactSearchResults) {
	if len(artifactSearchResults) == 0 {
		return
	}

	if tasks == nil {
		ts := make([]*wfv1.WorkflowArtifactGCTask, 0)
		tasks = &ts
	}

	// do we need to generate a new WorkflowArtifactGCTask or can we use current?
	// todo: currently we're only handling one but may require more in the future if we start to reach 1 MB in the CRD
	if len(*tasks) == 0 {
		currentTask := &wfv1.WorkflowArtifactGCTask{
			TypeMeta: metav1.TypeMeta{
				Kind:       workflow.WorkflowArtifactGCTaskKind,
				APIVersion: workflow.APIVersion,
			},
			ObjectMeta: metav1.ObjectMeta{
				Namespace: woc.wf.Namespace,
				Name:      woc.artGCTaskName(podName, 0),
				Labels:    map[string]string{common.LabelKeyArtifactGCPodHash: woc.artifactGCPodLabel(podName)},
				OwnerReferences: []metav1.OwnerReference{ // make sure we get deleted with the workflow
					*metav1.NewControllerRef(woc.wf, wfv1.SchemeGroupVersion.WithKind(workflow.WorkflowKind)),
				},
			},
			Spec: wfv1.ArtifactGCSpec{
				ArtifactsByNode: make(map[string]wfv1.ArtifactNodeSpec),
			},
		}
		*tasks = append(*tasks, currentTask)
	} /*else if hitting 1 MB on CRD { //todo: handle multiple WorkflowArtifactGCTasks
		// add a new WorkflowArtifactGCTask to *tasks
	}*/

	currentTask := (*tasks)[len(*tasks)-1]
	artifactsByNode := currentTask.Spec.ArtifactsByNode

	// if ArchiveLocation is specified for the Template use that, otherwise use default
	archiveLocation := template.ArchiveLocation
	if !archiveLocation.HasLocation() {
		archiveLocation = woc.artifactRepository.ToArtifactLocation()
	}

	// go through artifactSearchResults and create a map from nodeID to artifacts
	// for each node, create an ArtifactNodeSpec with our Template's ArchiveLocation (if any) and our list of Artifacts
	for _, artifactSearchResult := range artifactSearchResults {
		artifactNodeSpec, found := artifactsByNode[artifactSearchResult.NodeID]
		if !found {
			artifactsByNode[artifactSearchResult.NodeID] = wfv1.ArtifactNodeSpec{
				ArchiveLocation: archiveLocation,
				Artifacts:       make(map[string]wfv1.Artifact),
			}
			artifactNodeSpec = artifactsByNode[artifactSearchResult.NodeID]
		}

		artifactNodeSpec.Artifacts[artifactSearchResult.Name] = artifactSearchResult.Artifact
	}
	woc.log.WithFields(logging.Fields{"template": template.Name, "task": currentTask.Name, "artifacts": artifactsByNode}).Debug(ctx, "list of artifacts pertaining to template")
}

// find WorkflowArtifactGCTask CRD object by name
func (woc *wfOperationCtx) getArtifactTask(taskName string) (*wfv1.WorkflowArtifactGCTask, error) {
	key := woc.wf.Namespace + "/" + taskName
	task, exists, err := woc.controller.artGCTaskInformer.Informer().GetIndexer().GetByKey(key)
	if err != nil {
		return nil, fmt.Errorf("failed to get WorkflowArtifactGCTask by key %q: %w", key, err)
	}
	if !exists {
		return nil, nil
	}
	return task.(*wfv1.WorkflowArtifactGCTask), nil
}

// create WorkflowArtifactGCTask CRD object
func (woc *wfOperationCtx) createWorkflowArtifactGCTask(ctx context.Context, task *wfv1.WorkflowArtifactGCTask) (*wfv1.WorkflowArtifactGCTask, error) {
	// first make sure it doesn't already exist
	foundTask, err := woc.getArtifactTask(task.Name)
	if err != nil {
		return nil, err
	}
	if foundTask != nil {
		// return the stored object: the Pod's owner reference needs its UID
		woc.log.WithField("task", task.Name).Debug(ctx, "Artifact GC Task already exists")
		return foundTask, nil
	}

	woc.log.WithField("task", task.Name).Info(ctx, "Creating Artifact GC Task")
	tasks := woc.controller.wfclientset.ArgoprojV1alpha1().WorkflowArtifactGCTasks(woc.wf.Namespace)
	created, err := tasks.Create(ctx, task, metav1.CreateOptions{})
	if apierr.IsAlreadyExists(err) {
		// created by an earlier attempt that the informer has not caught up with yet
		woc.log.WithField("task", task.Name).Debug(ctx, "Artifact GC Task already exists, informer not yet synced")
		created, err = tasks.Get(ctx, task.Name, metav1.GetOptions{})
	}
	if err != nil {
		return nil, fmt.Errorf("failed to Create WorkflowArtifactGCTask %q for Garbage Collection: %w", task.Name, err)
	}
	return created, nil
}

// create the Pod which will do the deletions
func (woc *wfOperationCtx) createArtifactGCPod(ctx context.Context, strategy wfv1.ArtifactGCStrategy, tasks []*wfv1.WorkflowArtifactGCTask,
	info podInfo, podName string, templatesToArtList templatesToArtifacts, templatesByKey map[string]*wfv1.Template) (*corev1.Pod, error) {
	woc.log.WithFields(logging.Fields{"strategy": strategy, "podName": podName}).Info(ctx, "creating pod to delete artifacts")

	// Pod is owned by WorkflowArtifactGCTasks, so it will die automatically when all of them have died
	ownerReferences := make([]metav1.OwnerReference, len(tasks))
	for i, task := range tasks {
		// make sure pod gets deleted with the WorkflowArtifactGCTasks
		ownerReferences[i] = *metav1.NewControllerRef(task, wfv1.SchemeGroupVersion.WithKind(workflow.WorkflowArtifactGCTaskKind))
	}

	artifactLocations := make([]*wfv1.ArtifactLocation, 0)

	for templateKey, artifacts := range templatesToArtList {
		template, found := templatesByKey[templateKey]
		if !found {
			return nil, fmt.Errorf("can't find template %q", templateKey)
		}

		if template.ArchiveLocation.HasLocation() {
			artifactLocations = append(artifactLocations, template.ArchiveLocation)
		} else {
			artifactLocations = append(artifactLocations, woc.artifactRepository.ToArtifactLocation())
		}
		for i := range artifacts {
			artifactLocations = append(artifactLocations, &artifacts[i].ArtifactLocation)
		}
	}

	volumes, volumeMounts := createSecretVolumesAndMountsFromArtifactLocations(artifactLocations)

	pluginNames := make(map[wfv1.ArtifactPluginName]bool, 0)
	for _, artifactLocation := range artifactLocations {
		if artifactLocation != nil && artifactLocation.Plugin != nil && artifactLocation.Plugin.Name != "" {
			pluginNames[artifactLocation.Plugin.Name] = true
		}
	}
	woc.log.WithFields(logging.Fields{"pluginNames": pluginNames}).Info(ctx, "artifact GC plugin names")
	drivers, err := woc.controller.Config.GetArtifactDrivers(slices.Collect(maps.Keys(pluginNames)))
	if err != nil {
		return nil, err
	}
	initContainers := make([]corev1.Container, 0)
	artifactDriverTmpl := wfv1.Template{
		Name: "artifact-driver",
	}

	// If we want to run the sidecars, we need a copy of argoexec,
	// so we run the standard init container to copy it into the
	// /var/run/argo volume
	if len(drivers) > 0 {
		initCtr := standardInitContainer(&artifactDriverTmpl, woc.execContainerConfig(&artifactDriverTmpl), woc.getExecutorLogOpts(ctx))
		initCtr.VolumeMounts = []corev1.VolumeMount{volumeMountVarArgo}
		// Required for the init container to work
		initCtr.Env = append(initCtr.Env, corev1.EnvVar{Name: common.EnvVarTemplate, Value: "{}"})
		initCtr.Env = append(initCtr.Env, corev1.EnvVar{Name: common.EnvVarDeadline, Value: time.Now().Format(time.RFC3339)})

		initContainers = append(initContainers, *initCtr)
		volumes = append(volumes, volumeVarArgo, volumeTmpDir)
		volumeMounts = append(volumeMounts, volumeMountVarArgo)
	}
	artifactPluginSidecars := make([]corev1.Container, len(drivers))

	for i, driver := range drivers {
		woc.log.WithFields(logging.Fields{"driver": driver}).Info(ctx, "artifact GC driver")
		volumes = append(volumes, driver.Name.Volume())
		volumeMounts = append(volumeMounts, driver.Name.VolumeMount())
		ctr, ctrErr := woc.artifactSidecarGCContainer(ctx, &artifactDriverTmpl, driver)
		if ctrErr != nil {
			return nil, ctrErr
		}
		ctr.VolumeMounts = append(ctr.VolumeMounts, volumeMountVarArgo)
		artifactPluginSidecars[i] = *ctr
	}
	artifactPluginSidecarNames := make([]string, len(artifactPluginSidecars))
	for i, sidecar := range artifactPluginSidecars {
		artifactPluginSidecarNames[i] = sidecar.Name
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: podName,
			Labels: map[string]string{
				common.LabelKeyWorkflow:  woc.wf.Name,
				common.LabelKeyComponent: artifactGCComponent,
				common.LabelKeyCompleted: "false",
			},
			Annotations: map[string]string{
				common.AnnotationKeyArtifactGCStrategy: string(strategy),
			},

			OwnerReferences: ownerReferences,
		},
		Spec: corev1.PodSpec{
			Volumes: volumes,

			SecurityContext: common.MinimalPodSC(),
			InitContainers:  initContainers,
			Containers: append(artifactPluginSidecars, corev1.Container{
				Name:            common.MainContainerName,
				Image:           woc.controller.executorImage(),
				ImagePullPolicy: woc.controller.executorImagePullPolicy(),
				Args:            append([]string{"artifact", "delete"}, woc.getExecutorLogOpts(ctx)...),
				Env: []corev1.EnvVar{
					{
						Name: common.EnvVarPodName,
						ValueFrom: &corev1.EnvVarSource{
							FieldRef: &corev1.ObjectFieldSelector{
								APIVersion: "v1",
								FieldPath:  "metadata.name",
							},
						},
					},
					{Name: common.EnvVarTemplate, Value: "{}"},
					{Name: common.EnvVarDeadline, Value: time.Now().Format(time.RFC3339)},
					{Name: common.EnvVarArtifactGCPodHash, Value: woc.artifactGCPodLabel(podName)},
					{Name: common.EnvVarArtifactPluginNames, Value: common.JoinPluginNames(artifactPluginSidecarNames)},
				},
				// if this pod is breached by an attacker we:
				// * prevent installation of any new packages
				// * modification of the file-system
				SecurityContext: common.MinimalCtrSC(),
				// if this pod is breached by an attacker these limits prevent excessive CPU and memory usage
				Resources: corev1.ResourceRequirements{
					Limits: map[corev1.ResourceName]resource.Quantity{
						"cpu":    resource.MustParse("100m"),
						"memory": resource.MustParse("64Mi"),
					},
					Requests: map[corev1.ResourceName]resource.Quantity{
						"cpu":    resource.MustParse("50m"),
						"memory": resource.MustParse("32Mi"),
					},
				},
				VolumeMounts: volumeMounts,
			}),
			AutomountServiceAccountToken: new(true),
			RestartPolicy:                corev1.RestartPolicyNever,
		},
	}

	if info.podSpecPatch != "" {
		patchedPodSpec, patchErr := util.ApplyPodSpecPatch(pod.Spec, info.podSpecPatch)
		if patchErr != nil {
			return nil, patchErr
		}
		pod.Spec = *patchedPodSpec
	}

	// Use the Service Account and/or Labels and Annotations specified for our Pod, if they exist
	if info.serviceAccount != "" {
		pod.Spec.ServiceAccountName = info.serviceAccount
	}
	maps.Copy(pod.Labels, info.podMetadata.Labels)
	maps.Copy(pod.Annotations, info.podMetadata.Annotations)

	if v := woc.controller.Config.InstanceID; v != "" {
		pod.Labels[common.EnvVarInstanceID] = v
	}

	_, err = woc.controller.kubeclientset.CoreV1().Pods(woc.wf.Namespace).Create(ctx, pod, metav1.CreateOptions{})

	if err != nil {
		if !apierr.IsAlreadyExists(err) {
			return nil, fmt.Errorf("failed to create pod: %w", err)
		}
		woc.log.WithField("name", pod.Name).Warn(ctx, "Artifact GC Pod already exists")
	}
	return pod, nil
}

// go through any GC pods that are already running and may have completed
func (woc *wfOperationCtx) processArtifactGCCompletion(ctx context.Context) error {
	// check if any previous Artifact GC Pods completed
	pods, err := woc.controller.PodController.GetPodsByIndex(indexes.WorkflowIndex, woc.wf.GetNamespace()+"/"+woc.wf.GetName())
	if err != nil {
		return fmt.Errorf("failed to get pods from informer: %w", err)
	}

	for _, obj := range pods {
		pod := obj.(*corev1.Pod)
		if pod.Labels[common.LabelKeyComponent] != artifactGCComponent { // make sure it's an Artifact GC Pod
			continue
		}

		// make sure we didn't already process this one
		if woc.wf.Status.ArtifactGCStatus.IsArtifactGCPodRecouped(pod.Name) {
			// already processed
			continue
		}

		phase := pod.Status.Phase

		// if Pod is done processing the results
		if phase == corev1.PodSucceeded || phase == corev1.PodFailed {
			woc.log.WithField("pod", pod.Name).
				WithField("phase", phase).
				WithField("message", pod.Status.Message).
				Info(ctx, "reconciling artifact-gc pod")

			err = woc.processCompletedArtifactGCPod(ctx, pod)
			if err != nil {
				return err
			}

			woc.wf.Status.ArtifactGCStatus.SetArtifactGCPodRecouped(pod.Name, true)
			woc.updated = true
		}
	}

	var removeFinalizer bool
	forceFinalizerRemoval := woc.execWf.Spec.ArtifactGC != nil && woc.execWf.Spec.ArtifactGC.ForceFinalizerRemoval
	if forceFinalizerRemoval {
		// only once every strategy that is currently due has been started (otherwise there may still be Pods to
		// create) and no strategy is still to come: OnWorkflowDeletion artifacts must keep the finalizer until the
		// workflow is actually deleted, or deletion-time GC would never run
		removeFinalizer = len(woc.artifactGCStrategiesReady()) == 0 &&
			woc.wf.Status.ArtifactGCStatus.AllArtifactGCPodsRecouped() &&
			!woc.artifactGCAwaitingDeletion()
	} else {
		// check if all artifacts have been deleted and if so remove Finalizer
		removeFinalizer = woc.allArtifactsDeleted()
	}
	if removeFinalizer {
		woc.log.WithField("forceFinalizerRemoval", forceFinalizerRemoval).Info(ctx, "no remaining artifacts to GC, removing artifact GC finalizer")
		woc.wf.Finalizers = slices.DeleteFunc(woc.wf.Finalizers,
			func(x string) bool { return x == common.FinalizerArtifactGC })
		woc.updated = true
	}
	return nil
}

// artifactGCAwaitingDeletion is true while undeleted artifacts are waiting for the OnWorkflowDeletion strategy to
// become due: the workflow has not been deleted yet and the strategy has not been processed (or abandoned)
func (woc *wfOperationCtx) artifactGCAwaitingDeletion() bool {
	if woc.wf.DeletionTimestamp != nil || woc.wf.Status.ArtifactGCStatus.IsArtifactGCStrategyProcessed(wfv1.ArtifactGCOnWorkflowDeletion) {
		return false
	}
	return len(woc.findArtifactsToGC(wfv1.ArtifactGCOnWorkflowDeletion)) > 0
}

func (woc *wfOperationCtx) allArtifactsDeleted() bool {
	for _, n := range woc.wf.Status.Nodes {
		for _, a := range woc.artifactsToGC(&n) {
			if !a.Deleted && woc.execWf.GetArtifactGCStrategy(&a) != wfv1.ArtifactGCNever && woc.execWf.GetArtifactGCStrategy(&a) != wfv1.ArtifactGCStrategyUndefined {
				return false
			}
		}
	}
	return true
}

// storedNodeTemplate returns the template a node ran, as the workflow stores
// it, or nil if the workflow does not. Unlike GetNodeTemplate, it tells apart
// templates of the same name in different WorkflowTemplates, and never
// fetches a template or marks the node failed.
func (woc *wfOperationCtx) storedNodeTemplate(node *wfv1.NodeStatus) *wfv1.Template {
	scope, name := node.GetTemplateScope()
	if tmpl := woc.wf.GetStoredTemplate(scope, name, node); tmpl != nil {
		return tmpl
	}
	if node.TemplateRef != nil || scope != wfv1.ResourceScopeLocal {
		return nil
	}
	return woc.wf.GetTemplateByName(node.TemplateName)
}

// artifactsToGC returns the output artifacts of a node that are artifact GC's
// to delete: all of a pod's, and those a plugin's template declares. A plugin
// may also report artifacts it only refers to, which are not the workflow's
// to delete.
func (woc *wfOperationCtx) artifactsToGC(node *wfv1.NodeStatus) wfv1.Artifacts {
	switch node.Type {
	case wfv1.NodeTypePod:
		return node.GetOutputs().GetArtifacts()
	case wfv1.NodeTypePlugin:
		tmpl := woc.storedNodeTemplate(node)
		if tmpl == nil {
			return nil
		}
		var artifacts wfv1.Artifacts
		for _, a := range node.GetOutputs().GetArtifacts() {
			if tmpl.Outputs.Artifacts.GetArtifactByName(a.Name) != nil {
				artifacts = append(artifacts, a)
			}
		}
		return artifacts
	default:
		return nil
	}
}

func (woc *wfOperationCtx) findArtifactsToGC(strategy wfv1.ArtifactGCStrategy) wfv1.ArtifactSearchResults {
	var results wfv1.ArtifactSearchResults

	for _, n := range woc.wf.Status.Nodes {
		for _, a := range woc.artifactsToGC(&n) {
			// artifact strategy is either based on overall Workflow ArtifactGC Strategy, or
			// if it's specified on the individual artifact level that takes priority
			artifactStrategy := woc.execWf.GetArtifactGCStrategy(&a)
			if artifactStrategy == strategy && !a.Deleted {
				results = append(results, wfv1.ArtifactSearchResult{Artifact: a, NodeID: n.ID})
			}
		}
	}
	return results
}

func (woc *wfOperationCtx) processCompletedArtifactGCPod(ctx context.Context, pod *corev1.Pod) error {
	woc.log.WithField("podName", pod.Name).Info(ctx, "processing completed Artifact GC Pod")

	strategyStr, found := pod.Annotations[common.AnnotationKeyArtifactGCStrategy]
	if !found {
		return fmt.Errorf("artifact gc pod %q missing annotation %q", pod.Name, common.AnnotationKeyArtifactGCStrategy)
	}
	strategy := wfv1.ArtifactGCStrategy(strategyStr)

	if pod.Status.Phase == corev1.PodFailed {
		errMsg := fmt.Sprintf("Artifact Garbage Collection failed for strategy %s, pod %s exited with non-zero exit code: check pod logs for more information", strategy, pod.Name)
		woc.addArtGCCondition(errMsg)
		woc.addArtGCEvent(errMsg)
	}

	// get associated WorkflowArtifactGCTasks
	labelSelector := fmt.Sprintf("%s = %s", common.LabelKeyArtifactGCPodHash, woc.artifactGCPodLabel(pod.Name))
	taskList, err := woc.controller.wfclientset.ArgoprojV1alpha1().WorkflowArtifactGCTasks(woc.wf.Namespace).List(ctx, metav1.ListOptions{LabelSelector: labelSelector})
	if err != nil {
		return fmt.Errorf("failed to List WorkflowArtifactGCTasks: %w", err)
	}

	for _, task := range taskList.Items {
		allArtifactsSucceeded, err := woc.processCompletedWorkflowArtifactGCTask(ctx, &task, strategy)
		if err != nil {
			return err
		}
		if allArtifactsSucceeded && pod.Status.Phase == corev1.PodSucceeded {
			// now we can delete it, if it succeeded (otherwise we leave it up to be inspected)
			woc.log.WithField("name", task.Name).Debug(ctx, "deleting WorkflowArtifactGCTask")
			err := woc.controller.wfclientset.ArgoprojV1alpha1().WorkflowArtifactGCTasks(woc.wf.Namespace).Delete(ctx, task.Name, metav1.DeleteOptions{})
			if err != nil {
				woc.log.WithField("name", task.Name).WithError(err).Error(ctx, "error deleting WorkflowArtifactGCTask")
			}
		}
	}
	return nil
}

// process the Status in the WorkflowArtifactGCTask which was completed and reflect it in Workflow Status; then delete the Task CRD Object
// return true if all artifacts succeeded, else false
func (woc *wfOperationCtx) processCompletedWorkflowArtifactGCTask(ctx context.Context, artifactGCTask *wfv1.WorkflowArtifactGCTask, strategy wfv1.ArtifactGCStrategy) (bool, error) {
	woc.log.WithField("name", artifactGCTask.Name).Debug(ctx, "processing WorkflowArtifactGCTask")

	foundGCFailure := false
	for nodeName, nodeResult := range artifactGCTask.Status.ArtifactResultsByNode {
		// find this node result in the Workflow Status
		wfNode, err := woc.wf.Status.Nodes.Get(nodeName)
		if err != nil {
			woc.log.WithField("node", nodeName).WithError(err).Error(ctx, "Was unable to obtain node for")
			return false, fmt.Errorf("node named %q returned by WorkflowArtifactGCTask %q wasn't found in Workflow %q Status", nodeName, artifactGCTask.Name, woc.wf.Name)
		}
		if wfNode.Outputs == nil {
			return false, fmt.Errorf("node named %q returned by WorkflowArtifactGCTask %q doesn't seem to have Outputs in Workflow Status", nodeName, artifactGCTask.Name)
		}
		for i, wfArtifact := range wfNode.Outputs.Artifacts {
			// find artifact in the WorkflowArtifactGCTask Status
			artifactResult, foundArt := nodeResult.ArtifactResults[wfArtifact.Name]
			if !foundArt {
				// could be in a different WorkflowArtifactGCTask
				continue
			}

			wfNode.Outputs.Artifacts[i].Deleted = artifactResult.Success
			woc.wf.Status.Nodes.Set(ctx, nodeName, *wfNode)

			if artifactResult.Error != nil {
				woc.addArtGCCondition(fmt.Sprintf("%s (artifactGCTask: %s)", *artifactResult.Error, artifactGCTask.Name))
				// issue an Event if there was an error - just do this once to prevent flooding the system with Events
				if !foundGCFailure {
					foundGCFailure = true
					gcFailureMsg := *artifactResult.Error
					woc.addArtGCEvent(fmt.Sprintf("Artifact Garbage Collection failed for strategy %s, err:%s", strategy, gcFailureMsg))
				}
			}
		}
	}

	return !foundGCFailure, nil
}

func (woc *wfOperationCtx) addArtGCCondition(msg string) {
	woc.wf.Status.Conditions.UpsertCondition(wfv1.Condition{
		Type:    wfv1.ConditionTypeArtifactGCError,
		Status:  metav1.ConditionTrue,
		Message: msg,
	})
}

func (woc *wfOperationCtx) addArtGCEvent(msg string) {
	woc.eventRecorder.Event(woc.wf, corev1.EventTypeWarning, "ArtifactGCFailed", msg)
}

func (woc *wfOperationCtx) getArtifactGCPodInfo(artifact *wfv1.Artifact) podInfo {
	//  start with Workflow.ArtifactGC and override with Artifact.ArtifactGC
	info := podInfo{}
	if woc.execWf.Spec.ArtifactGC != nil {
		woc.updateArtifactGCPodInfo(&woc.execWf.Spec.ArtifactGC.ArtifactGC, &info)
		info.podSpecPatch = woc.execWf.Spec.ArtifactGC.PodSpecPatch
	}
	if artifact.ArtifactGC != nil {
		woc.updateArtifactGCPodInfo(artifact.ArtifactGC, &info)
	}
	return info
}

// propagate the information from artifactGC into the podInfo
func (woc *wfOperationCtx) updateArtifactGCPodInfo(artifactGC *wfv1.ArtifactGC, info *podInfo) {
	if artifactGC.ServiceAccountName != "" {
		info.serviceAccount = artifactGC.ServiceAccountName
	}
	if artifactGC.PodMetadata != nil {
		if len(artifactGC.PodMetadata.Labels) > 0 && info.podMetadata.Labels == nil {
			info.podMetadata.Labels = make(map[string]string)
		}
		maps.Copy(info.podMetadata.Labels, artifactGC.PodMetadata.Labels)
		if len(artifactGC.PodMetadata.Annotations) > 0 && info.podMetadata.Annotations == nil {
			info.podMetadata.Annotations = make(map[string]string)
		}
		maps.Copy(info.podMetadata.Annotations, artifactGC.PodMetadata.Annotations)
	}
}
