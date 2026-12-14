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
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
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
	"github.com/scclabs/imgbuild/pkg/metrics"
	"github.com/scclabs/imgbuild/pkg/naming"
)

const (
	// waitInterval is the initial retry interval while a build waits for credentials or a concurrency slot.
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
	reasonBuildFailed              = "BuildFailed"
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
	// TokenExchanger, when Config.PushAuthMode is token-exchange, mints
	// short-lived per-Job OCI Bearer tokens using the controller-local System Robot.
	TokenExchanger TokenExchanger
	// NetworkPolicy, when set, is applied in every build namespace.
	NetworkPolicy *NetworkPolicyConfig
	// MaxConcurrentReconciles configures controller worker concurrency.
	MaxConcurrentReconciles int
	// ShardIndex and ShardTotal optionally partition reconciliation across
	// multiple operator replicas by source namespace hash. ShardTotal <= 1 disables sharding.
	ShardIndex int
	ShardTotal int

	// concurrencyMu guards activeBuilds for O(1), race-free concurrency accounting.
	concurrencyMu sync.Mutex
	activeBuilds  map[string]string
	activeSeeded  bool
}

// +kubebuilder:rbac:groups=imgbuild.scclabs.dev,resources=imagebuilds,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=imgbuild.scclabs.dev,resources=imagebuilds/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=imgbuild.scclabs.dev,resources=imagebuilds/finalizers,verbs=update
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get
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
		r.releaseConcurrencySlot(bns, b.Name)
		if !controllerutil.ContainsFinalizer(b, naming.FinalizerImageBuild) {
			return ctrl.Result{}, nil
		}
		// Jobs live in another namespace, so the finalizer deletes them.
		if err := r.deleteAllBuildJobs(ctx, b.Name, bns); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.deleteBuildJobAuthSecrets(ctx, b.Name, bns); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.patchFinalizer(ctx, b, false)
	}
	if isTerminalPhase(b.Status.Phase) {
		return r.reconcileTerminal(ctx, b, bns)
	}
	if !controllerutil.ContainsFinalizer(b, naming.FinalizerImageBuild) {
		if err := r.patchFinalizer(ctx, b, true); err != nil {
			return ctrl.Result{}, err
		}
	}

	origStatus := b.Status.DeepCopy()
	b.Status.ObservedGeneration = b.Generation

	var (
		res ctrl.Result
		err error
	)
	if b.Annotations[naming.AnnotationCancel] == labelTrue {
		err = r.cancelBuild(ctx, b, bns)
	} else {
		res, err = r.reconcileBuild(ctx, b, bns)
	}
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
			if isTerminalPhase(b.Status.Phase) {
				r.recordTerminalMetrics(b)
			}
		}
	}
	if isTerminalPhase(b.Status.Phase) {
		termRes, termErr := r.reconcileTerminal(ctx, b, bns)
		if termErr != nil {
			return termRes, termErr
		}
		return mergeRequeue(res, termRes), nil
	}
	return res, nil
}

func (r *ImageBuildReconciler) cancelBuild(ctx context.Context, b *v1.ImageBuild, bns string) error {
	if err := r.deleteAllBuildJobs(ctx, b.Name, bns); err != nil {
		return err
	}
	if err := r.deleteBuildJobAuthSecrets(ctx, b.Name, bns); err != nil {
		return err
	}
	now := metav1.Now()
	b.Status.CompletionTime = &now
	failBuildWithReason(b, "Cancelled", "build cancelled via annotation")
	return nil
}

func (r *ImageBuildReconciler) reconcileTerminal(ctx context.Context, b *v1.ImageBuild, bns string) (ctrl.Result, error) {
	r.releaseConcurrencySlot(bns, b.Name)
	// Always remove ephemeral per-Job Bearer token Secrets immediately upon terminal
	// phase, even when the build failed or carries retain-job=true.
	if err := r.deleteBuildJobAuthSecrets(ctx, b.Name, bns); err != nil {
		return ctrl.Result{}, err
	}
	jobRes, err := r.collectJob(ctx, b, bns)
	if err != nil {
		return ctrl.Result{}, err
	}
	ttlRes, err := r.collectCompletedCR(ctx, b)
	if err != nil {
		return ctrl.Result{}, err
	}
	return mergeRequeue(jobRes, ttlRes), nil
}

func (r *ImageBuildReconciler) collectCompletedCR(ctx context.Context, b *v1.ImageBuild) (ctrl.Result, error) {
	var ttl time.Duration
	if b.Spec.TTLSecondsAfterFinished != nil {
		ttl = time.Duration(*b.Spec.TTLSecondsAfterFinished) * time.Second
	} else {
		ttl = r.Config.CompletedBuildTTL
	}
	if ttl <= 0 {
		return ctrl.Result{}, nil
	}
	ref := b.CreationTimestamp.Time
	if b.Status.CompletionTime != nil && !b.Status.CompletionTime.IsZero() {
		ref = b.Status.CompletionTime.Time
	}
	if ref.IsZero() {
		return ctrl.Result{}, nil
	}
	remain := time.Until(ref.Add(ttl))
	if remain > 0 {
		return ctrl.Result{RequeueAfter: remain}, nil
	}
	return ctrl.Result{}, client.IgnoreNotFound(r.Delete(ctx, b))
}

func mergeRequeue(a, b ctrl.Result) ctrl.Result {
	switch {
	case a.RequeueAfter <= 0:
		return b
	case b.RequeueAfter <= 0:
		return a
	case a.RequeueAfter < b.RequeueAfter:
		return a
	default:
		return b
	}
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

// collectJob deletes the Job(s), and with them the pods, of a successful build
// once its result is in the status (or after SucceededJobTTL when configured),
// and then removes the finalizer so finished builds can be deleted without
// operator intervention. Failed Jobs stay until their TTL so logs can be read.
func (r *ImageBuildReconciler) collectJob(ctx context.Context, b *v1.ImageBuild, bns string) (ctrl.Result, error) {
	if b.Status.Phase != v1.ImageBuildSucceeded || b.Annotations[naming.AnnotationRetainJob] == labelTrue {
		return ctrl.Result{}, nil
	}
	if r.Config.SucceededJobTTL > 0 && b.Status.CompletionTime != nil && !b.Status.CompletionTime.IsZero() {
		if remain := time.Until(b.Status.CompletionTime.Add(r.Config.SucceededJobTTL)); remain > 0 {
			return ctrl.Result{RequeueAfter: remain}, nil
		}
	}
	if err := r.deleteAllBuildJobs(ctx, b.Name, bns); err != nil {
		return ctrl.Result{}, err
	}
	if controllerutil.ContainsFinalizer(b, naming.FinalizerImageBuild) {
		return ctrl.Result{}, r.patchFinalizer(ctx, b, false)
	}
	return ctrl.Result{}, nil
}

// reconcileBuild starts the Job of the build once and then maps its state to the status.
func (r *ImageBuildReconciler) reconcileBuild(ctx context.Context, b *v1.ImageBuild, bns string) (ctrl.Result, error) {
	if naming.IsBuildNamespace(b.Namespace) {
		failBuildWithReason(b, "InvalidNamespace", "ImageBuild cannot run inside a build namespace")
		return ctrl.Result{}, nil
	}
	if r.Config.EffectiveRegistry(b.Spec.Destination) == "" {
		failBuildWithReason(b, "RegistryUnconfigured", "the operator has no image registry configured")
		return ctrl.Result{}, nil
	}
	if err := r.Config.Validate(); err != nil {
		failBuildWithReason(b, "InvalidConfig", err.Error())
		return ctrl.Result{}, nil
	}
	if err := imagebuild.ValidateWithConfig(b.Name, b.Spec, r.Config); err != nil {
		failBuildWithReason(b, "ValidationFailed", err.Error())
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
		failBuildWithReason(b, "JobRemoved", "the build objects were removed")
		return ctrl.Result{}, nil
	case apierrors.IsNotFound(err):
		return r.startBuild(ctx, b, opts)
	case err != nil:
		return ctrl.Result{}, err
	}
	return r.observeBuild(ctx, b, job, opts), nil
}

// prepareBuildPrerequisites ensures the build namespace, validates required Secrets,
// checks concurrency caps, and returns resolved push/pull Secret names.
func (r *ImageBuildReconciler) prepareBuildPrerequisites(
	ctx context.Context,
	b *v1.ImageBuild,
	bns string,
) (pushName string, pulls []string, waitRes *ctrl.Result, err error) {
	// Check concurrency slot BEFORE hitting APIReader for Secrets so queued builds
	// do not generate uncached Secret GET storms against the API server.
	if blocked, msg, cerr := r.tryAcquireConcurrencySlot(ctx, bns, b.Name); cerr != nil {
		return "", nil, nil, cerr
	} else if blocked {
		setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionQueued,
			metav1.ConditionTrue, "ConcurrencyLimitReached", msg)
		b.Status.Phase = v1.ImageBuildPending
		b.Status.Message = msg
		res := ctrl.Result{RequeueAfter: waitInterval}
		return "", nil, &res, nil
	}
	setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionQueued,
		metav1.ConditionFalse, "Scheduled", "build slot acquired")

	releaseOnReturn := true
	defer func() {
		if releaseOnReturn {
			r.releaseConcurrencySlot(bns, b.Name)
		}
	}()

	if err := r.ensureBuildNamespace(ctx, b.Namespace, bns); err != nil {
		return "", nil, nil, err
	}
	if !r.usesTokenExchange(b) {
		pushName = strings.TrimSpace(b.Spec.Destination.CredentialsSecretRef)
		if pushName == "" {
			pushName = naming.DefaultPushSecretName
		}
		found, err := r.pushSecretReady(ctx, bns, pushName)
		if err != nil {
			return "", nil, nil, err
		}
		if !found {
			msg := "waiting for the push Secret " + pushName + " of type " +
				string(corev1.SecretTypeDockerConfigJson) + " in namespace " + bns
			setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionCredentialsReady,
				metav1.ConditionFalse, "MissingPushSecret", msg)
			res := waitBuild(b, msg)
			return "", nil, &res, nil
		}
	}
	if srcSec := sourceCredentialsSecretRef(b.Spec.Source); srcSec != "" {
		waitMsg, failMsg, serr := r.checkSourceSecret(ctx, bns, pushName, srcSec, b.Spec.Source.Image != nil)
		if serr != nil {
			return "", nil, nil, serr
		}
		if failMsg != "" {
			failBuildWithReason(b, "InvalidSourceSecret", failMsg)
			res := ctrl.Result{}
			return "", nil, &res, nil
		}
		if waitMsg != "" {
			setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionCredentialsReady,
				metav1.ConditionFalse, "MissingSourceSecret", waitMsg)
			res := waitBuild(b, waitMsg)
			return "", nil, &res, nil
		}
	}
	if b.Spec.Build != nil && len(b.Spec.Build.Secrets) > 0 {
		waitMsg, failMsg, berr := r.checkBuildSecrets(ctx, bns, pushName, b.Spec.Build.Secrets)
		if berr != nil {
			return "", nil, nil, berr
		}
		if failMsg != "" {
			failBuildWithReason(b, "InvalidBuildSecret", failMsg)
			res := ctrl.Result{}
			return "", nil, &res, nil
		}
		if waitMsg != "" {
			setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionCredentialsReady,
				metav1.ConditionFalse, "MissingBuildSecret", waitMsg)
			res := waitBuild(b, waitMsg)
			return "", nil, &res, nil
		}
	}
	if !r.usesTokenExchange(b) {
		setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionCredentialsReady,
			metav1.ConditionTrue, "Ready", "all required credentials are ready")
	}

	pulls, err = r.pullSecretNames(ctx, bns, pushName)
	if err != nil {
		return "", nil, nil, err
	}
	releaseOnReturn = false
	return pushName, pulls, nil, nil
}

// startBuild prepares the build namespace and creates the Job.
func (r *ImageBuildReconciler) startBuild(ctx context.Context, b *v1.ImageBuild, opts imagebuild.Options) (ctrl.Result, error) {
	bns := opts.Namespace()
	pushName, pulls, waitRes, err := r.prepareBuildPrerequisites(ctx, b, bns)
	if err != nil {
		return ctrl.Result{}, err
	}
	if waitRes != nil {
		return *waitRes, nil
	}
	var ephPush, ephPull string
	if r.usesTokenExchange(b) {
		ephPush, ephPull, waitRes, err = r.prepareJobAuthSecrets(ctx, b, bns, b.Name, true)
		if err != nil {
			r.releaseConcurrencySlot(bns, b.Name)
			return ctrl.Result{}, err
		}
		if waitRes != nil {
			r.releaseConcurrencySlot(bns, b.Name)
			return *waitRes, nil
		}
		pushName = ephPush
		if ephPull != "" {
			pulls = append(slices.Clone(pulls), ephPull)
		}
	}
	opts.PushSecretName = pushName
	opts.PullSecretNames = pulls
	if r.Config.CacheClaimName != "" && b.Spec.Source.Image == nil {
		ready, cerr := r.cachePVCExists(ctx, bns, r.Config.CacheClaimName)
		if cerr != nil {
			r.deleteJobAuthSecretsByNames(ctx, bns, ephPush, ephPull)
			r.releaseConcurrencySlot(bns, b.Name)
			return ctrl.Result{}, cerr
		}
		opts.CachePVCReady = ready
	}
	job, err := imagebuild.Job(opts)
	if err != nil {
		r.deleteJobAuthSecretsByNames(ctx, bns, ephPush, ephPull)
		r.releaseConcurrencySlot(bns, b.Name)
		failBuildWithReason(b, "RenderFailed", err.Error())
		return ctrl.Result{}, nil
	}
	if err := r.Create(ctx, job); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			r.deleteJobAuthSecretsByNames(ctx, bns, ephPush, ephPull)
			r.releaseConcurrencySlot(bns, b.Name)
			return ctrl.Result{}, err
		}
		_ = r.Get(ctx, types.NamespacedName{Namespace: bns, Name: job.Name}, job)
	}
	if ephPush != "" || ephPull != "" {
		if oerr := r.attachJobOwnerRef(ctx, b, bns, job, ephPush, ephPull); oerr != nil {
			return ctrl.Result{}, oerr
		}
	}
	b.Status.Phase = v1.ImageBuildPending
	b.Status.Message = ""
	b.Status.Images = nil
	setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionReady,
		metav1.ConditionFalse, "Pending", "build job created")
	return ctrl.Result{}, nil
}

func sourceCredentialsSecretRef(src v1.ImageBuildSource) string {
	if src.Git != nil {
		return strings.TrimSpace(src.Git.CredentialsSecretRef)
	}
	if src.Archive != nil {
		return strings.TrimSpace(src.Archive.CredentialsSecretRef)
	}
	if src.Image != nil {
		return strings.TrimSpace(src.Image.CredentialsSecretRef)
	}
	return ""
}

func (r *ImageBuildReconciler) cachePVCExists(ctx context.Context, bns, claimName string) (bool, error) {
	if r.APIReader == nil || strings.TrimSpace(claimName) == "" {
		return false, nil
	}
	pvc := &metav1.PartialObjectMetadata{}
	pvc.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PersistentVolumeClaim"))
	err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: bns, Name: claimName}, pvc)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return pvc.DeletionTimestamp.IsZero(), nil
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

func (r *ImageBuildReconciler) checkSourceSecret(
	ctx context.Context,
	bns, pushName, name string,
	expectDockerConfig bool,
) (waitMsg, failMsg string, err error) {
	if name == pushName || name == naming.DefaultPushSecretName || strings.HasPrefix(name, naming.JobAuthSecretPrefix) {
		return "", fmt.Sprintf("source credentials Secret %q cannot reference the push Secret", name), nil
	}
	s := &corev1.Secret{}
	gerr := r.APIReader.Get(ctx, types.NamespacedName{Namespace: bns, Name: name}, s)
	if apierrors.IsNotFound(gerr) {
		return "waiting for the source credentials Secret " + name + " in namespace " + bns, "", nil
	}
	if gerr != nil {
		return "", "", gerr
	}
	if s.Labels[naming.LabelSourceSecret] != labelTrue {
		return "", fmt.Sprintf("source credentials Secret %s in namespace %s must carry label %s=true",
			name, bns, naming.LabelSourceSecret), nil
	}
	if expectDockerConfig {
		if s.Type != corev1.SecretTypeDockerConfigJson || len(s.Data[corev1.DockerConfigJsonKey]) == 0 {
			return "waiting for the source credentials Secret " + name + " of type " +
				string(corev1.SecretTypeDockerConfigJson) + " in namespace " + bns, "", nil
		}
		return "", "", nil
	}
	if len(s.Data["password"]) == 0 && len(s.Data["token"]) == 0 {
		return "waiting for the source credentials Secret " + name +
			" (with password or token key) in namespace " + bns, "", nil
	}
	return "", "", nil
}

func (r *ImageBuildReconciler) checkBuildSecrets(
	ctx context.Context,
	bns, pushName string,
	refs []v1.ImageBuildSecretRef,
) (waitMsg, failMsg string, err error) {
	for _, ref := range refs {
		if ref.SecretName == pushName || ref.SecretName == naming.DefaultPushSecretName ||
			strings.HasPrefix(ref.SecretName, naming.JobAuthSecretPrefix) {
			return "", fmt.Sprintf("build secret %q cannot reference the push Secret", ref.SecretName), nil
		}
		s := &corev1.Secret{}
		gerr := r.APIReader.Get(ctx, types.NamespacedName{Namespace: bns, Name: ref.SecretName}, s)
		if apierrors.IsNotFound(gerr) {
			return fmt.Sprintf("waiting for build Secret %s in namespace %s", ref.SecretName, bns), "", nil
		}
		if gerr != nil {
			return "", "", gerr
		}
		if s.Labels[naming.LabelBuildSecret] != labelTrue {
			return "", fmt.Sprintf("build Secret %s in namespace %s must carry label %s=true",
				ref.SecretName, bns, naming.LabelBuildSecret), nil
		}
		key := strings.TrimSpace(ref.Key)
		if key == "" {
			key = ref.ID
		}
		if _, ok := s.Data[key]; !ok {
			return fmt.Sprintf("waiting for key %q in build Secret %s/%s", key, bns, ref.SecretName), "", nil
		}
	}
	return "", "", nil
}

func (r *ImageBuildReconciler) tryAcquireConcurrencySlot(ctx context.Context, bns, buildName string) (bool, string, error) {
	r.concurrencyMu.Lock()
	defer r.concurrencyMu.Unlock()

	if !r.activeSeeded {
		r.activeBuilds = make(map[string]string)
		jobs := &batchv1.JobList{}
		if err := r.List(ctx, jobs); err != nil {
			return false, "", err
		}
		for i := range jobs.Items {
			j := &jobs.Items[i]
			bn := j.Labels[naming.LabelImageBuild]
			if bn == "" || !j.DeletionTimestamp.IsZero() {
				continue
			}
			if jobCondition(j, batchv1.JobComplete) != nil || jobCondition(j, batchv1.JobFailed) != nil || j.Status.Succeeded > 0 {
				continue
			}
			r.activeBuilds[j.Namespace+"/"+bn] = j.Namespace
		}
		r.activeSeeded = true
		metrics.SetActiveBuilds(string(v1.ImageBuildRunning), len(r.activeBuilds))
	}

	key := bns + "/" + buildName
	if _, already := r.activeBuilds[key]; already {
		return false, "", nil
	}
	if r.Config.MaxConcurrentBuildsPerNamespace > 0 {
		nsCount := 0
		for _, ns := range r.activeBuilds {
			if ns == bns {
				nsCount++
			}
		}
		if nsCount >= r.Config.MaxConcurrentBuildsPerNamespace {
			return true, fmt.Sprintf("queued: namespace active build limit (%d) reached",
				r.Config.MaxConcurrentBuildsPerNamespace), nil
		}
	}
	if r.Config.MaxConcurrentBuilds > 0 && len(r.activeBuilds) >= r.Config.MaxConcurrentBuilds {
		return true, fmt.Sprintf("queued: cluster active build limit (%d) reached",
			r.Config.MaxConcurrentBuilds), nil
	}
	r.activeBuilds[key] = bns
	metrics.SetActiveBuilds(string(v1.ImageBuildRunning), len(r.activeBuilds))
	return false, "", nil
}

func (r *ImageBuildReconciler) releaseConcurrencySlot(bns, buildName string) {
	r.concurrencyMu.Lock()
	defer r.concurrencyMu.Unlock()
	if r.activeBuilds == nil {
		return
	}
	key := bns + "/" + buildName
	if _, ok := r.activeBuilds[key]; ok {
		delete(r.activeBuilds, key)
		metrics.SetActiveBuilds(string(v1.ImageBuildRunning), len(r.activeBuilds))
	}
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

// ensureBuildNamespace creates the build namespace of a namespace, or fixes its labels.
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

// observeBuild maps the Job, and the pod it ran, to the phase and stage of the build.
func (r *ImageBuildReconciler) observeBuild(ctx context.Context, b *v1.ImageBuild, job *batchv1.Job, opts imagebuild.Options) ctrl.Result {
	if job.Status.StartTime != nil {
		b.Status.StartTime = job.Status.StartTime
	}
	pod, _ := r.buildPod(ctx, opts.Namespace(), b.Name)
	if pod != nil {
		if commit := extractCloneCommit(pod); commit != "" {
			b.Status.Commit = commit
		}
		if stage := deriveBuildStage(pod); stage != "" {
			b.Status.Stage = stage
		}
	}
	if c := jobCondition(job, batchv1.JobComplete); c != nil || job.Status.Succeeded > 0 {
		var result imagebuild.TerminationResult
		mainContainer := imagebuild.ContainerPush
		if b.Spec.Source.Image != nil {
			mainContainer = imagebuild.ContainerCopy
		}
		if pod != nil {
			t := containerTerminated(pod, mainContainer)
			if t == nil && time.Since(completionRefTime(c, job, b)) < 10*digestWait {
				// The pod status lags the Job status; wait briefly for the digest.
				return ctrl.Result{RequeueAfter: digestWait}
			}
			if t != nil && t.ExitCode == 0 {
				result = imagebuild.ParseTerminationResult(t.Message)
			}
			observePodStageMetrics(pod)
			if durs := extractStageDurations(pod); len(durs) > 0 {
				b.Status.StageDurations = durs
			}
		}
		b.Status.Phase = v1.ImageBuildSucceeded
		b.Status.Stage = v1.ImageBuildStageCompleted
		b.Status.Message = ""
		b.Status.Images = opts.Config.ImageRefsFor(b.Namespace, b.Spec.Destination)
		b.Status.Digest = result.Digest
		b.Status.SizeBytes = result.SizeBytes
		b.Status.LayerCount = result.LayerCount
		b.Status.Warnings = result.Warnings
		b.Status.CompletionTime = job.Status.CompletionTime
		setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionReady,
			metav1.ConditionTrue, "BuildSucceeded", "image built and pushed successfully")
		return ctrl.Result{}
	}
	if c := jobCondition(job, batchv1.JobFailed); c != nil {
		msg := c.Message
		if msg == "" {
			msg = c.Reason
		}
		reason := reasonBuildFailed
		if pod != nil {
			observePodStageMetrics(pod)
			if durs := extractStageDurations(pod); len(durs) > 0 {
				b.Status.StageDurations = durs
			}
			if detail, failContainer := failureDetailWithContainer(pod); detail != "" {
				msg += ", " + detail
				reason = failureReasonForContainer(failContainer)
			}
		}
		if c.Reason == "DeadlineExceeded" {
			reason = "Timeout"
		}
		failBuildWithReason(b, reason, truncate(msg, maxMessageBytes))
		b.Status.CompletionTime = job.Status.CompletionTime
		return ctrl.Result{}
	}
	if job.Status.Active > 0 {
		b.Status.Phase = v1.ImageBuildRunning
		setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionReady,
			metav1.ConditionFalse, "Running", "build pod is running")
	} else if b.Status.Phase != v1.ImageBuildRunning {
		b.Status.Phase = v1.ImageBuildPending
	}
	b.Status.Message = ""
	if pod != nil {
		if msg := startProblem(pod); msg != "" {
			b.Status.Message = msg
		}
	}
	return ctrl.Result{}
}

func deriveBuildStage(pod *corev1.Pod) v1.ImageBuildStage {
	if pod == nil {
		return ""
	}
	var last v1.ImageBuildStage
	for _, s := range allStatuses(pod) {
		var stage v1.ImageBuildStage
		switch s.Name {
		case imagebuild.ContainerClone:
			stage = v1.ImageBuildStageCloning
		case imagebuild.ContainerBuild:
			stage = v1.ImageBuildStageBuilding
		case imagebuild.ContainerPush:
			stage = v1.ImageBuildStagePushing
		case imagebuild.ContainerCopy:
			stage = v1.ImageBuildStageCopying
		default:
			continue
		}
		if s.State.Running != nil {
			return stage
		}
		if s.State.Terminated != nil {
			last = stage
		}
	}
	return last
}

func extractCloneCommit(pod *corev1.Pod) string {
	if t := containerTerminated(pod, imagebuild.ContainerClone); t != nil && t.ExitCode == 0 {
		return imagebuild.ParseCommit(t.Message)
	}
	return ""
}

func observePodStageMetrics(pod *corev1.Pod) {
	if pod == nil {
		return
	}
	for _, s := range allStatuses(pod) {
		t := s.State.Terminated
		if t == nil || t.StartedAt.IsZero() || t.FinishedAt.IsZero() {
			continue
		}
		if dur := t.FinishedAt.Sub(t.StartedAt.Time); dur > 0 {
			metrics.ObserveStageDuration(s.Name, dur)
		}
	}
}

func extractStageDurations(pod *corev1.Pod) map[string]string {
	if pod == nil {
		return nil
	}
	var out map[string]string
	for _, s := range allStatuses(pod) {
		t := s.State.Terminated
		if t == nil || t.StartedAt.IsZero() || t.FinishedAt.IsZero() {
			continue
		}
		if dur := t.FinishedAt.Sub(t.StartedAt.Time); dur >= 0 {
			if out == nil {
				out = map[string]string{}
			}
			out[s.Name] = dur.Round(time.Millisecond).String()
		}
	}
	return out
}

func (r *ImageBuildReconciler) recordTerminalMetrics(b *v1.ImageBuild) {
	reason := "Completed"
	if c := meta.FindStatusCondition(b.Status.Conditions, v1.ConditionReady); c != nil && c.Reason != "" {
		reason = c.Reason
	}
	var dur time.Duration
	if b.Status.StartTime != nil && b.Status.CompletionTime != nil {
		dur = b.Status.CompletionTime.Sub(b.Status.StartTime.Time)
	} else if !b.CreationTimestamp.IsZero() {
		dur = time.Since(b.CreationTimestamp.Time)
	}
	metrics.ObserveBuildCompleted(string(b.Status.Phase), reason, dur)
}

func failureReasonForContainer(container string) string {
	switch container {
	case imagebuild.ContainerClone:
		return "CloneFailed"
	case imagebuild.ContainerBuild:
		return reasonBuildFailed
	case imagebuild.ContainerPush:
		return "PushFailed"
	case imagebuild.ContainerCopy:
		return "CopyFailed"
	default:
		return reasonBuildFailed
	}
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
	msg, _ := failureDetailWithContainer(pod)
	return msg
}

func failureDetailWithContainer(pod *corev1.Pod) (string, string) {
	for _, s := range allStatuses(pod) {
		t := s.State.Terminated
		if t == nil || t.ExitCode == 0 {
			continue
		}
		msg := imagebuild.ExitMessage(s.Name, t.ExitCode)
		if m := strings.TrimSpace(t.Message); m != "" {
			msg += ": " + tail(m, maxMessageBytes/2)
		}
		return msg, s.Name
	}
	return "", ""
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
	return r.jobPod(ctx, bns, name, "")
}

func (r *ImageBuildReconciler) jobPod(ctx context.Context, bns, buildName, jobName string) (*corev1.Pod, error) {
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.MatchingFields{indexPodBuildKey: podBuildKey(bns, buildName)}); err != nil {
		return nil, err
	}
	var newest *corev1.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		if jobName != "" && p.Labels["job-name"] != jobName {
			continue
		}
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

// deleteJob deletes one Job of a build together with its pods.
func (r *ImageBuildReconciler) deleteJob(ctx context.Context, name, bns string) error {
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: bns}}
	return client.IgnoreNotFound(r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)))
}

// deleteAllBuildJobs deletes every Job associated with buildName in bns (single or multi-arch).
// It reads from the local Job cache first so terminal reconciles issue zero writes when no Job exists.
func (r *ImageBuildReconciler) deleteAllBuildJobs(ctx context.Context, buildName, bns string) error {
	seen := map[string]bool{}
	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs, client.InNamespace(bns), client.MatchingLabels{naming.LabelImageBuild: buildName}); err != nil {
		return err
	}
	for i := range jobs.Items {
		j := &jobs.Items[i]
		seen[j.Name] = true
		if !j.DeletionTimestamp.IsZero() {
			continue
		}
		if err := r.deleteJob(ctx, j.Name, bns); err != nil {
			return err
		}
	}
	if !seen[buildName] {
		job := &batchv1.Job{}
		err := r.Get(ctx, types.NamespacedName{Namespace: bns, Name: buildName}, job)
		if err == nil && job.DeletionTimestamp.IsZero() {
			if derr := r.deleteJob(ctx, buildName, bns); derr != nil {
				return derr
			}
		} else if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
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

func failBuildWithReason(b *v1.ImageBuild, reason, msg string) {
	b.Status.Phase = v1.ImageBuildFailed
	b.Status.Message = msg
	setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionReady, metav1.ConditionFalse, reason, msg)
}

func setBuildCondition(
	conds *[]metav1.Condition,
	gen int64,
	condType string,
	status metav1.ConditionStatus,
	reason, msg string,
) {
	meta.SetStatusCondition(conds, metav1.Condition{
		Type:               condType,
		Status:             status,
		ObservedGeneration: gen,
		Reason:             reason,
		Message:            truncate(msg, maxMessageBytes),
	})
}

// waitBuild keeps the build pending and checks again with exponential backoff
// based on the build's age so missing Secrets across thousands of namespaces
// do not hammer the API server.
func waitBuild(b *v1.ImageBuild, msg string) ctrl.Result {
	b.Status.Phase = v1.ImageBuildPending
	b.Status.Message = msg
	setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionReady, metav1.ConditionFalse, "Waiting", msg)
	return ctrl.Result{RequeueAfter: waitBackoff(b.CreationTimestamp.Time)}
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
