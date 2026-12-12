/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/imagebuild"
	"github.com/scclabs/imgbuild/pkg/naming"
)

const (
	// waitInterval is the initial retry interval while a build waits for its registry credentials.
	waitInterval = 10 * time.Second
	// maxWaitInterval caps the exponential backoff for missing registry credentials.
	maxWaitInterval = 5 * time.Minute
	// digestWait is how long a completed build waits for the push container
	// status to reach the cache before the build is finished without a digest.
	digestWait = 2 * time.Second
	// podSecurityEnforce is the label that sets the Pod Security level of a namespace.
	podSecurityEnforce = "pod-security.kubernetes.io/enforce"
	// labelTrue is the string value used for boolean Kubernetes labels and annotations.
	labelTrue = "true"
	// maxMessageBytes bounds the failure message copied into the status.
	maxMessageBytes = 2048
	// DefaultMaxConcurrentReconciles is the default worker concurrency for ImageBuildReconciler.
	DefaultMaxConcurrentReconciles = 32
)

// ImageBuildReconciler builds the images of ImageBuilds with a Job in the
// build namespace of their namespace and pushes them to the registry.
type ImageBuildReconciler struct {
	client.Client
	// APIReader reads the registry Secrets once when a build starts. Secrets
	// are not cached, so the operator never holds credentials in memory.
	APIReader client.Reader
	// Recorder emits Kubernetes events for the ImageBuild lifecycle.
	Recorder events.EventRecorder
	// Config is the registry and builder configuration the operator runs with.
	Config imagebuild.Config
	// NetworkPolicy, when set, is applied in every build namespace.
	NetworkPolicy *NetworkPolicyConfig
	// MaxConcurrentReconciles configures controller worker concurrency.
	MaxConcurrentReconciles int
	// ShardIndex and ShardTotal optionally partition reconciliation across
	// multiple operator replicas by source namespace hash. ShardTotal <= 1 disables sharding.
	ShardIndex int
	ShardTotal int
}

// +kubebuilder:rbac:groups=imgbuild.scclabs.dev,resources=imagebuilds,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=imgbuild.scclabs.dev,resources=imagebuilds/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=imgbuild.scclabs.dev,resources=imagebuilds/finalizers,verbs=update
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

func (r *ImageBuildReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	b := &v1.ImageBuild{}
	if err := r.Get(ctx, req.NamespacedName, b); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	bns := naming.BuildNamespace(b.Namespace)

	if !b.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(b, naming.FinalizerImageBuild) {
			return ctrl.Result{}, nil
		}
		// The Job lives in another namespace, so the finalizer deletes it.
		if err := r.deleteJob(ctx, b.Name, bns); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.patchFinalizer(ctx, b, false)
	}
	if isTerminalPhase(b.Status.Phase) {
		return ctrl.Result{}, r.collectJob(ctx, b, bns)
	}
	if !controllerutil.ContainsFinalizer(b, naming.FinalizerImageBuild) {
		if err := r.patchFinalizer(ctx, b, true); err != nil {
			return ctrl.Result{}, err
		}
	}

	origStatus := b.Status.DeepCopy()
	res, err := r.reconcileBuild(ctx, b, bns)
	if err != nil {
		return res, err
	}
	if !equality.Semantic.DeepEqual(*origStatus, b.Status) {
		patchBase := b.DeepCopy()
		patchBase.Status = *origStatus
		if err := r.Status().Patch(ctx, b, client.MergeFromWithOptions(patchBase, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, err
		}
		if b.Status.Phase != origStatus.Phase {
			log.Info("Image build changed phase", "imagebuild", b.Name, "phase", b.Status.Phase)
			r.recordPhase(b)
		}
	}
	if isTerminalPhase(b.Status.Phase) {
		return res, r.collectJob(ctx, b, bns)
	}
	return res, nil
}

func isTerminalPhase(p v1.ImageBuildPhase) bool {
	return p == v1.ImageBuildSucceeded || p == v1.ImageBuildFailed
}

// patchFinalizer adds or removes the finalizer with a merge patch, so a cached
// ImageBuild whose terminal spec was trimmed is never written back.
func (r *ImageBuildReconciler) patchFinalizer(ctx context.Context, b *v1.ImageBuild, add bool) error {
	base := b.DeepCopy()
	if add {
		controllerutil.AddFinalizer(b, naming.FinalizerImageBuild)
	} else {
		controllerutil.RemoveFinalizer(b, naming.FinalizerImageBuild)
	}
	return client.IgnoreNotFound(r.Patch(ctx, b, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})))
}

// collectJob deletes the Job, and with it the pod, of a successful build once
// its result is in the status, and then removes the finalizer so finished
// builds can be deleted without operator intervention. Failed Jobs stay until
// their TTL so their logs can be read, and so does any Job of a build annotated
// to retain it.
func (r *ImageBuildReconciler) collectJob(ctx context.Context, b *v1.ImageBuild, bns string) error {
	if b.Status.Phase != v1.ImageBuildSucceeded || b.Annotations[naming.AnnotationRetainJob] == labelTrue {
		return nil
	}
	job := &batchv1.Job{}
	err := r.Get(ctx, types.NamespacedName{Namespace: bns, Name: b.Name}, job)
	switch {
	case err == nil:
		if job.DeletionTimestamp.IsZero() {
			if err := r.deleteJob(ctx, b.Name, bns); err != nil {
				return err
			}
		}
	case !apierrors.IsNotFound(err):
		return err
	}
	if controllerutil.ContainsFinalizer(b, naming.FinalizerImageBuild) {
		return r.patchFinalizer(ctx, b, false)
	}
	return nil
}

// reconcileBuild starts the Job of the build once and then maps its state to the status.
func (r *ImageBuildReconciler) reconcileBuild(ctx context.Context, b *v1.ImageBuild, bns string) (ctrl.Result, error) {
	if naming.IsBuildNamespace(b.Namespace) {
		failBuild(b, "ImageBuild cannot run inside a build namespace")
		return ctrl.Result{}, nil
	}
	if r.Config.EffectiveRegistry(b.Spec.Destination) == "" {
		failBuild(b, "the operator has no image registry configured")
		return ctrl.Result{}, nil
	}
	if err := r.Config.Validate(); err != nil {
		failBuild(b, err.Error())
		return ctrl.Result{}, nil
	}
	if err := imagebuild.Validate(b.Name, b.Spec); err != nil {
		failBuild(b, err.Error())
		return ctrl.Result{}, nil
	}
	opts := imagebuild.Options{
		Name:            b.Name,
		SourceNamespace: b.Namespace,
		Spec:            b.Spec,
		Config:          r.Config,
	}

	job := &batchv1.Job{}
	err := r.Get(ctx, types.NamespacedName{Namespace: bns, Name: b.Name}, job)
	switch {
	case apierrors.IsNotFound(err) && b.Status.Phase == v1.ImageBuildRunning:
		// The build namespace or its Job was removed under a running build.
		failBuild(b, "the build objects were removed")
		return ctrl.Result{}, nil
	case apierrors.IsNotFound(err):
		return r.startBuild(ctx, b, opts)
	case err != nil:
		return ctrl.Result{}, err
	}
	return r.observeBuild(ctx, b, job, opts), nil
}

// startBuild prepares the build namespace and creates the Job. It waits while
// the push credentials are not in the build namespace.
func (r *ImageBuildReconciler) startBuild(ctx context.Context, b *v1.ImageBuild, opts imagebuild.Options) (ctrl.Result, error) {
	bns := opts.Namespace()
	if err := r.ensureBuildNamespace(ctx, b.Namespace, bns); err != nil {
		return ctrl.Result{}, err
	}
	pushName := strings.TrimSpace(b.Spec.Destination.CredentialsSecretRef)
	if pushName == "" {
		pushName = naming.DefaultPushSecretName
	}
	found, err := r.pushSecretReady(ctx, bns, pushName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !found {
		return waitBuild(b, "waiting for the push Secret "+pushName+" of type "+
			string(corev1.SecretTypeDockerConfigJson)+" in namespace "+bns)
	}
	pulls, err := r.pullSecretNames(ctx, bns, pushName)
	if err != nil {
		return ctrl.Result{}, err
	}
	opts.PushSecretName = pushName
	opts.PullSecretNames = pulls
	job, err := imagebuild.Job(opts)
	if err != nil {
		failBuild(b, err.Error())
		return ctrl.Result{}, nil
	}
	if err := r.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		return ctrl.Result{}, err
	}
	b.Status.Phase = v1.ImageBuildPending
	b.Status.Message = ""
	b.Status.Images = nil
	return ctrl.Result{}, nil
}

// pushSecretReady reports whether the named dockerconfigjson Secret is in the build namespace.
func (r *ImageBuildReconciler) pushSecretReady(ctx context.Context, bns, name string) (bool, error) {
	s := &corev1.Secret{}
	err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: bns, Name: name}, s)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return s.Type == corev1.SecretTypeDockerConfigJson && len(s.Data[corev1.DockerConfigJsonKey]) > 0, nil
}

// pullSecretNames lists, by metadata only, the pull Secrets of the build namespace.
func (r *ImageBuildReconciler) pullSecretNames(ctx context.Context, bns, pushName string) ([]string, error) {
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("SecretList"))
	if err := r.APIReader.List(ctx, list,
		client.InNamespace(bns),
		client.MatchingLabels{naming.LabelPullSecret: labelTrue},
	); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(list.Items))
	for i := range list.Items {
		if n := list.Items[i].Name; n != pushName {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	return names, nil
}

// ensureBuildNamespace creates the build namespace of a namespace, or fixes its
// labels. It reads the namespace from the metadata cache, so a build namespace
// that is already set up costs no API request. Pre-existing namespaces that were
// not created by imgbuild are never tagged as managed-by imgbuild so GC will
// never delete them when the source namespace is removed.
func (r *ImageBuildReconciler) ensureBuildNamespace(ctx context.Context, source, bns string) error {
	return ensureManagedBuildNamespace(ctx, r.Client, r.NetworkPolicy, source, bns)
}

func ensureManagedBuildNamespace(ctx context.Context, c client.Client, netpol *NetworkPolicyConfig, source, bns string) error {
	managedLabels := map[string]string{
		naming.LabelManagedBy:       naming.ManagedBy,
		naming.LabelSourceNamespace: source,
		podSecurityEnforce:          imagebuild.PodSecurityLevel,
	}
	existing := namespaceMeta()
	err := c.Get(ctx, types.NamespacedName{Name: bns}, existing)
	switch {
	case apierrors.IsNotFound(err):
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: bns, Labels: managedLabels}}
		if err := c.Create(ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
	case err != nil:
		return err
	default:
		if !existing.DeletionTimestamp.IsZero() {
			return errBuildNamespaceTerminating
		}
		var want map[string]string
		if existing.Labels[naming.LabelManagedBy] == naming.ManagedBy {
			want = managedLabels
		} else {
			// User-created build namespace: enforce restricted PSS only; never adopt into GC.
			want = map[string]string{podSecurityEnforce: imagebuild.PodSecurityLevel}
		}
		missing := false
		for k, v := range want {
			if existing.Labels[k] != v {
				missing = true
				break
			}
		}
		if missing {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: bns}}
			patch := client.RawPatch(types.MergePatchType, labelsPatch(want))
			if err := c.Patch(ctx, ns, patch); err != nil {
				return err
			}
		}
	}
	if netpol != nil {
		return ensureBuildNetworkPolicy(ctx, c, netpol, source, bns)
	}
	return nil
}

// observeBuild maps the Job, and the pod it ran, to the phase of the build.
func (r *ImageBuildReconciler) observeBuild(ctx context.Context, b *v1.ImageBuild, job *batchv1.Job, opts imagebuild.Options) ctrl.Result {
	if job.Status.StartTime != nil {
		b.Status.StartTime = job.Status.StartTime
	}
	pod, _ := r.buildPod(ctx, opts.Namespace(), b.Name)
	if c := jobCondition(job, batchv1.JobComplete); c != nil || job.Status.Succeeded > 0 {
		digest := ""
		if pod != nil {
			t := containerTerminated(pod, imagebuild.ContainerPush)
			if t == nil && time.Since(completionRefTime(c, job, b)) < 10*digestWait {
				// The pod status lags the Job status; wait briefly for the digest.
				return ctrl.Result{RequeueAfter: digestWait}
			}
			if t != nil && t.ExitCode == 0 {
				digest = imagebuild.ParseDigest(t.Message)
			}
		}
		b.Status.Phase = v1.ImageBuildSucceeded
		b.Status.Message = ""
		b.Status.Images = opts.Config.ImageRefsFor(b.Namespace, b.Spec.Destination)
		b.Status.Digest = digest
		b.Status.CompletionTime = job.Status.CompletionTime
		return ctrl.Result{}
	}
	if c := jobCondition(job, batchv1.JobFailed); c != nil {
		msg := c.Message
		if msg == "" {
			msg = c.Reason
		}
		if pod != nil {
			if detail := failureDetail(pod); detail != "" {
				msg += ", " + detail
			}
		}
		failBuild(b, truncate(msg, maxMessageBytes))
		b.Status.CompletionTime = job.Status.CompletionTime
		return ctrl.Result{}
	}
	if job.Status.Active > 0 {
		b.Status.Phase = v1.ImageBuildRunning
	} else if b.Status.Phase != v1.ImageBuildRunning {
		b.Status.Phase = v1.ImageBuildPending
	}
	b.Status.Message = ""
	// A pod that cannot start stays pending until the Job times out. Say why meanwhile.
	if pod != nil {
		if msg := startProblem(pod); msg != "" {
			b.Status.Message = msg
		}
	}
	return ctrl.Result{}
}

// completionRefTime picks the most accurate timestamp for when a Job finished
// so the digest wait window always converges even when the JobComplete
// condition has not been recorded yet.
func completionRefTime(c *batchv1.JobCondition, job *batchv1.Job, b *v1.ImageBuild) time.Time {
	if c != nil && !c.LastTransitionTime.IsZero() {
		return c.LastTransitionTime.Time
	}
	if job != nil && job.Status.CompletionTime != nil && !job.Status.CompletionTime.IsZero() {
		return job.Status.CompletionTime.Time
	}
	if b != nil && b.Status.StartTime != nil && !b.Status.StartTime.IsZero() {
		return b.Status.StartTime.Time
	}
	if b != nil && !b.CreationTimestamp.IsZero() {
		return b.CreationTimestamp.Time
	}
	return time.Time{}
}

// failureDetail names the first container of the pod that failed and quotes
// the end of its termination message, which falls back to its log.
func failureDetail(pod *corev1.Pod) string {
	for _, s := range allStatuses(pod) {
		t := s.State.Terminated
		if t == nil || t.ExitCode == 0 {
			continue
		}
		msg := imagebuild.ExitMessage(s.Name, t.ExitCode)
		if m := strings.TrimSpace(t.Message); m != "" {
			msg += ": " + tail(m, maxMessageBytes/2)
		}
		return msg
	}
	return ""
}

func allStatuses(pod *corev1.Pod) []corev1.ContainerStatus {
	out := make([]corev1.ContainerStatus, 0, len(pod.Status.InitContainerStatuses)+len(pod.Status.ContainerStatuses))
	out = append(out, pod.Status.InitContainerStatuses...)
	return append(out, pod.Status.ContainerStatuses...)
}

// startProblem describes why a container of the pod cannot start, or returns "".
func startProblem(pod *corev1.Pod) string {
	for _, s := range allStatuses(pod) {
		w := s.State.Waiting
		if w == nil {
			continue
		}
		switch w.Reason {
		case "CreateContainerConfigError", "CreateContainerError", "RunContainerError",
			"ErrImagePull", "ImagePullBackOff", "InvalidImageName":
			msg := "the " + s.Name + " container cannot start on node " + pod.Spec.NodeName + ": " + w.Reason
			if w.Message != "" {
				msg += ": " + w.Message
			}
			return truncate(msg, maxMessageBytes)
		}
	}
	return ""
}

// buildPod returns the newest pod of the build, or nil when there is none.
func (r *ImageBuildReconciler) buildPod(ctx context.Context, bns, name string) (*corev1.Pod, error) {
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.MatchingFields{indexPodBuildKey: podBuildKey(bns, name)}); err != nil {
		return nil, err
	}
	var newest *corev1.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		if newest == nil || p.CreationTimestamp.After(newest.CreationTimestamp.Time) {
			newest = p
		}
	}
	return newest, nil
}

// containerTerminated is the terminated state of the named container, or nil.
func containerTerminated(pod *corev1.Pod, name string) *corev1.ContainerStateTerminated {
	for _, s := range allStatuses(pod) {
		if s.Name == name && s.State.Terminated != nil {
			return s.State.Terminated
		}
	}
	return nil
}

// deleteJob deletes the Job of a build together with its pods.
func (r *ImageBuildReconciler) deleteJob(ctx context.Context, name, bns string) error {
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: bns}}
	return client.IgnoreNotFound(r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)))
}

func (r *ImageBuildReconciler) recordPhase(b *v1.ImageBuild) {
	if r.Recorder == nil {
		return
	}
	switch b.Status.Phase {
	case v1.ImageBuildSucceeded:
		r.Recorder.Eventf(b, nil, corev1.EventTypeNormal, "BuildSucceeded", "Build", "Pushed %s", b.Status.Digest)
	case v1.ImageBuildFailed:
		r.Recorder.Eventf(b, nil, corev1.EventTypeWarning, "BuildFailed", "Build", "%s", b.Status.Message)
	case v1.ImageBuildRunning:
		r.Recorder.Eventf(b, nil, corev1.EventTypeNormal, "BuildRunning", "Build", "The build pod is running")
	}
}

func jobCondition(job *batchv1.Job, t batchv1.JobConditionType) *batchv1.JobCondition {
	for i := range job.Status.Conditions {
		if c := &job.Status.Conditions[i]; c.Type == t && c.Status == corev1.ConditionTrue {
			return c
		}
	}
	return nil
}

func failBuild(b *v1.ImageBuild, msg string) {
	b.Status.Phase = v1.ImageBuildFailed
	b.Status.Message = msg
}

// waitBuild keeps the build pending and checks again with exponential backoff
// based on the build's age so missing Secrets across thousands of namespaces
// do not hammer the API server.
func waitBuild(b *v1.ImageBuild, msg string) (ctrl.Result, error) {
	b.Status.Phase = v1.ImageBuildPending
	b.Status.Message = msg
	return ctrl.Result{RequeueAfter: waitBackoff(b.CreationTimestamp.Time)}, nil
}

func waitBackoff(created time.Time) time.Duration {
	if created.IsZero() {
		return waitInterval
	}
	age := time.Since(created)
	switch {
	case age < time.Minute:
		return waitInterval
	case age < 5*time.Minute:
		return 30 * time.Second
	case age < 15*time.Minute:
		return time.Minute
	default:
		return maxWaitInterval
	}
}

// truncate trims s to at most n bytes on a valid UTF-8 rune boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// tail keeps at most the last n bytes of s on a valid UTF-8 rune boundary.
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	start := len(s) - n
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return "..." + s[start:]
}

// SetupWithManager sets up the controller with the Manager.
func (r *ImageBuildReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := RegisterFieldIndexes(context.Background(), mgr.GetFieldIndexer()); err != nil {
		return err
	}
	concurrency := r.MaxConcurrentReconciles
	if concurrency <= 0 {
		concurrency = DefaultMaxConcurrentReconciles
	}
	// Jobs and pods of a build carry its name; they live in the build namespace.
	byBuild := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		name := o.GetLabels()[naming.LabelImageBuild]
		if name == "" || !naming.IsBuildNamespace(o.GetNamespace()) {
			return nil
		}
		srcNS := naming.SourceOfBuildNamespace(o.GetNamespace())
		if !inShard(srcNS, r.ShardIndex, r.ShardTotal) {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{
			Namespace: srcNS, Name: name,
		}}}
	})
	ibPreds := []predicate.Predicate{imageBuildPredicate()}
	if r.ShardTotal > 1 {
		ibPreds = append(ibPreds, shardPredicate(r.ShardIndex, r.ShardTotal))
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1.ImageBuild{}, builder.WithPredicates(ibPreds...)).
		Watches(&batchv1.Job{}, byBuild, builder.WithPredicates(jobPredicate())).
		Watches(&corev1.Pod{}, byBuild, builder.WithPredicates(podPredicate())).
		WithOptions(ctrlcontroller.Options{MaxConcurrentReconciles: concurrency}).
		Named("imgbuild").
		Complete(r)
}
