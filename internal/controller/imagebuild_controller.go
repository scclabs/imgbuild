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
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/imagebuild"
	"github.com/scclabs/imgbuild/pkg/naming"
)

const (
	// waitInterval is the initial retry interval while a build waits for credentials.
	waitInterval = 10 * time.Second
	// maxWaitInterval caps the exponential backoff for missing credentials and queued safety requeues.
	maxWaitInterval = 5 * time.Minute
	// digestWait is how long a completed build waits for the push/copy container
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
	// OperatorNamespace is the namespace the operator itself runs in; protected against builds.
	OperatorNamespace string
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

	// concurrencyMu guards O(1) active/pending/queued build accounting and wakeup queue.
	concurrencyMu      sync.Mutex
	activeBuilds       map[string]string
	activeByNS         map[string]int
	pendingBuilds      map[string]struct{}
	queuedSet          map[types.NamespacedName]struct{}
	queuedOrder        []types.NamespacedName
	releasedBeforeSeed map[string]struct{}
	wakeCh             chan event.GenericEvent
	activeSeeded       bool
}

// +kubebuilder:rbac:groups=imgbuild.scclabs.dev,resources=imagebuilds,verbs=get;list;watch;patch;delete
// +kubebuilder:rbac:groups=imgbuild.scclabs.dev,resources=imagebuilds/status,verbs=get;patch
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
		if apierrors.IsNotFound(err) && !naming.IsProtectedNamespace(req.Namespace, r.OperatorNamespace) {
			r.releaseConcurrencySlot(naming.BuildNamespace(req.Namespace), req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if naming.IsProtectedNamespace(b.Namespace, r.OperatorNamespace) {
		log.Info("Skipping ImageBuild in protected namespace", "imagebuild", b.Name, "namespace", b.Namespace)
		return ctrl.Result{}, nil
	}
	bns := naming.BuildNamespace(b.Namespace)

	if !b.DeletionTimestamp.IsZero() {
		r.releaseConcurrencySlot(bns, b.Name)
		if !controllerutil.ContainsFinalizer(b, naming.FinalizerImageBuild) {
			return ctrl.Result{}, nil
		}
		// Jobs live in another namespace, so the finalizer deletes them directly
		// (bypassing informer cache lag on rapid create-then-delete races).
		if err := r.deleteBuildJobDirect(ctx, b.Name, bns); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.deleteBuildJobAuthSecrets(ctx, b.Name, bns); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.patchFinalizer(ctx, b, false)
	}
	if isTerminalPhase(b.Status.Phase) {
		return r.reconcileTerminal(ctx, b, bns, false)
	}

	origStatus := b.Status.DeepCopy()
	b.Status.ObservedGeneration = b.Generation

	// Validate static spec/config BEFORE attaching a finalizer so invalid ImageBuilds
	// never require extra finalizer patches or block deletion if the operator is absent.
	if b.Annotations[naming.AnnotationCancel] != labelTrue &&
		!controllerutil.ContainsFinalizer(b, naming.FinalizerImageBuild) {
		if reason, msg := r.validateBuildStatic(b); reason != "" {
			failBuildWithReason(b, reason, msg)
			if err := r.patchStatusAndRecord(ctx, b, origStatus); err != nil {
				return ctrl.Result{}, err
			}
			return r.reconcileTerminal(ctx, b, bns, true)
		}
	}

	if !controllerutil.ContainsFinalizer(b, naming.FinalizerImageBuild) {
		if err := r.patchFinalizer(ctx, b, true); err != nil {
			return ctrl.Result{}, err
		}
	}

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
	if !isTerminalPhase(origStatus.Phase) && isTerminalPhase(b.Status.Phase) {
		r.releaseConcurrencySlot(bns, b.Name)
		// Remove ephemeral per-Job Bearer token Secrets BEFORE patching terminal status
		// so transient deletion errors retry cleanly without leaking Secrets.
		if err := r.deleteBuildJobAuthSecrets(ctx, b.Name, bns); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.patchStatusAndRecord(ctx, b, origStatus); err != nil {
		return ctrl.Result{}, err
	}
	if isTerminalPhase(b.Status.Phase) {
		termRes, termErr := r.reconcileTerminal(ctx, b, bns, false)
		if termErr != nil {
			return termRes, termErr
		}
		return mergeRequeue(res, termRes), nil
	}
	return res, nil
}

func (r *ImageBuildReconciler) patchStatusAndRecord(ctx context.Context, b *v1.ImageBuild, origStatus *v1.ImageBuildStatus) error {
	if equality.Semantic.DeepEqual(*origStatus, b.Status) {
		return nil
	}
	patchBase := b.DeepCopy()
	patchBase.Status = *origStatus
	if err := r.Status().Patch(ctx, b, client.MergeFromWithOptions(patchBase, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	if b.Status.Phase != origStatus.Phase {
		logf.FromContext(ctx).Info("Image build changed phase", "imagebuild", b.Name, "phase", b.Status.Phase)
		r.recordPhase(b)
		if isTerminalPhase(b.Status.Phase) {
			r.recordTerminalMetrics(b)
		}
	}
	return nil
}

func (r *ImageBuildReconciler) validateBuildStatic(b *v1.ImageBuild) (reason, msg string) {
	if naming.IsBuildNamespace(b.Namespace) {
		return "InvalidNamespace", "ImageBuild cannot run inside a build namespace"
	}
	if !naming.BuildNamespaceValid(b.Namespace) {
		return "InvalidNamespace", "source namespace name is too long for a derived build namespace"
	}
	if r.Config.EffectiveRegistry(b.Spec.Destination) == "" {
		return "RegistryUnconfigured", "the operator has no image registry configured"
	}
	if err := r.Config.Validate(); err != nil {
		return "InvalidConfig", err.Error()
	}
	if err := imagebuild.ValidateInNamespace(b.Namespace, b.Name, b.Spec, r.Config); err != nil {
		return "ValidationFailed", err.Error()
	}
	return "", ""
}

func (r *ImageBuildReconciler) cancelBuild(ctx context.Context, b *v1.ImageBuild, bns string) error {
	if err := r.deleteBuildJobDirect(ctx, b.Name, bns); err != nil {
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

func (r *ImageBuildReconciler) reconcileTerminal(ctx context.Context, b *v1.ImageBuild, bns string, justTransitioned bool) (ctrl.Result, error) {
	r.releaseConcurrencySlot(bns, b.Name)
	if justTransitioned {
		// Always remove ephemeral per-Job Bearer token Secrets immediately upon terminal
		// phase, even when the build failed or carries retain-job=true.
		if err := r.deleteBuildJobAuthSecrets(ctx, b.Name, bns); err != nil {
			return ctrl.Result{}, err
		}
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
		if *b.Spec.TTLSecondsAfterFinished < 0 {
			return ctrl.Result{}, nil
		}
		ttl = time.Duration(*b.Spec.TTLSecondsAfterFinished) * time.Second
	} else {
		if r.Config.CompletedBuildTTL <= 0 {
			return ctrl.Result{}, nil
		}
		ttl = r.Config.CompletedBuildTTL
	}
	ref := b.CreationTimestamp.Time
	if b.Status.CompletionTime != nil && !b.Status.CompletionTime.IsZero() {
		ref = b.Status.CompletionTime.Time
	}
	if ref.IsZero() {
		return ctrl.Result{}, nil
	}
	if ttl > 0 {
		if remain := time.Until(ref.Add(ttl)); remain > 0 {
			return ctrl.Result{RequeueAfter: remain}, nil
		}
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

// collectJob deletes the Job, and with it the pod, of a successful build once
// its result is in the status (or after SucceededJobTTL when configured), and
// removes the finalizer once no Job remains so finished builds execute zero
// API calls on subsequent resyncs and can be deleted cleanly.
func (r *ImageBuildReconciler) collectJob(ctx context.Context, b *v1.ImageBuild, bns string) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(b, naming.FinalizerImageBuild) {
		return ctrl.Result{}, nil
	}
	if b.Status.Phase == v1.ImageBuildSucceeded {
		if b.Annotations[naming.AnnotationRetainJob] == labelTrue {
			return ctrl.Result{}, nil
		}
		if r.Config.SucceededJobTTL > 0 && b.Status.CompletionTime != nil && !b.Status.CompletionTime.IsZero() {
			if remain := time.Until(b.Status.CompletionTime.Add(r.Config.SucceededJobTTL)); remain > 0 {
				return ctrl.Result{RequeueAfter: remain}, nil
			}
		}
		if err := r.deleteBuildJob(ctx, b.Name, bns); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.patchFinalizer(ctx, b, false)
	}
	// Failed builds retain their Job until Kubernetes Job TTL expires; once the Job
	// is gone from the local cache (or was never created), drop the finalizer.
	job := &batchv1.Job{}
	err := r.Get(ctx, types.NamespacedName{Namespace: bns, Name: b.Name}, job)
	if apierrors.IsNotFound(err) {
		return ctrl.Result{}, r.patchFinalizer(ctx, b, false)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// reconcileBuild starts the Job of the build once and then maps its state to the status.
func (r *ImageBuildReconciler) reconcileBuild(ctx context.Context, b *v1.ImageBuild, bns string) (ctrl.Result, error) {
	if reason, msg := r.validateBuildStatic(b); reason != "" {
		failBuildWithReason(b, reason, msg)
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
		// Event-driven wakeCh wakes queued builds immediately when any slot frees;
		// maxWaitInterval is only a safety net against dropped events.
		res := ctrl.Result{RequeueAfter: maxWaitInterval}
		return "", nil, &res, nil
	}
	releaseOnReturn := true
	keepPendingOnRelease := false
	defer func() {
		if releaseOnReturn {
			if keepPendingOnRelease {
				r.releaseSlotKeepPending(bns, b.Name)
			} else {
				r.releaseConcurrencySlot(bns, b.Name)
			}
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
			r.setBuildPending(bns, b.Name, true)
			keepPendingOnRelease = true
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
			r.setBuildPending(bns, b.Name, true)
			keepPendingOnRelease = true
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
			r.setBuildPending(bns, b.Name, true)
			keepPendingOnRelease = true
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
	// Report the slot as acquired only once every prerequisite has passed, so a
	// build waiting for credentials does not claim it is scheduled.
	setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionQueued,
		metav1.ConditionFalse, "Scheduled", "build slot acquired")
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
			if b.Status.Phase == v1.ImageBuildPending {
				r.setBuildPending(bns, b.Name, true)
				r.releaseSlotKeepPending(bns, b.Name)
			} else {
				r.releaseConcurrencySlot(bns, b.Name)
			}
			return *waitRes, nil
		}
		pushName = ephPush
	}
	opts.PushSecretName = pushName
	opts.PullSecretNames = pulls
	opts.EphemeralPullSecretName = ephPull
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
		jobKey := types.NamespacedName{Namespace: bns, Name: job.Name}
		if gerr := r.Get(ctx, jobKey, job); gerr != nil || job.UID == "" {
			if r.APIReader != nil {
				_ = r.APIReader.Get(ctx, jobKey, job)
			}
		}
	}
	if ephPush != "" || ephPull != "" {
		if oerr := r.attachJobOwnerRef(ctx, b, bns, job, ephPush, ephPull); oerr != nil {
			return ctrl.Result{}, oerr
		}
	}
	b.Status.Phase = v1.ImageBuildPending
	b.Status.Message = ""
	b.Status.Images = nil
	r.setBuildPending(bns, b.Name, true)
	setBuildCondition(&b.Status.Conditions, b.Generation, v1.ConditionReady,
		metav1.ConditionFalse, "Pending", "build job created")
	return ctrl.Result{}, nil
}

// ensureBuildNamespace creates the build namespace of a namespace, or fixes its labels.
func (r *ImageBuildReconciler) ensureBuildNamespace(ctx context.Context, srcNS, bns string) error {
	return ensureManagedBuildNamespace(ctx, r.Client, r.NetworkPolicy, srcNS, bns)
}

func ensureManagedBuildNamespace(ctx context.Context, c client.Client, netpol *NetworkPolicyConfig, srcNS, bns string) error {
	managedLabels := map[string]string{
		naming.LabelManagedBy:       naming.ManagedBy,
		naming.LabelSourceNamespace: srcNS,
		podSecurityEnforce:          imagebuild.PodSecurityLevel,
	}
	existing := namespaceMeta()
	err := c.Get(ctx, types.NamespacedName{Name: bns}, existing)
	switch {
	case apierrors.IsNotFound(err):
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: bns, Labels: managedLabels}}
		if cerr := c.Create(ctx, ns); cerr != nil {
			if !apierrors.IsAlreadyExists(cerr) {
				return cerr
			}
			// Namespace was just created before the informer synced; ensure restricted PSS is enforced immediately.
			patch := client.RawPatch(types.MergePatchType, labelsPatch(map[string]string{
				podSecurityEnforce: imagebuild.PodSecurityLevel,
			}))
			if perr := c.Patch(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: bns}}, patch); perr != nil {
				return perr
			}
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
		return ensureBuildNetworkPolicy(ctx, c, netpol, srcNS, bns)
	}
	return nil
}

// deleteBuildJobDirect deletes the Job directly against the API server without
// relying on the informer cache, preventing orphan Jobs on rapid create-then-delete
// or create-then-cancel races before the watch cache catches up.
func (r *ImageBuildReconciler) deleteBuildJobDirect(ctx context.Context, buildName, bns string) error {
	return client.IgnoreNotFound(r.Delete(ctx,
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: buildName, Namespace: bns}},
		client.PropagationPolicy(metav1.DeletePropagationBackground),
	))
}

// deleteBuildJob deletes the single Job associated with buildName in bns.
// It checks the local Job cache first so steady-state reconciles issue zero writes.
func (r *ImageBuildReconciler) deleteBuildJob(ctx context.Context, buildName, bns string) error {
	job := &batchv1.Job{}
	err := r.Get(ctx, types.NamespacedName{Namespace: bns, Name: buildName}, job)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !job.DeletionTimestamp.IsZero() {
		return nil
	}
	return r.deleteBuildJobDirect(ctx, buildName, bns)
}

func (r *ImageBuildReconciler) recordPhase(b *v1.ImageBuild) {
	if r.Recorder == nil {
		return
	}
	switch b.Status.Phase {
	case v1.ImageBuildSucceeded:
		r.Recorder.Eventf(b, nil, corev1.EventTypeNormal, "BuildSucceeded", "Build", "Pushed %s", b.Status.Digest)
	case v1.ImageBuildFailed:
		r.Recorder.Eventf(b, nil, corev1.EventTypeWarning, failureEventReason(b), "Build", "%s", b.Status.Message)
	case v1.ImageBuildRunning:
		r.Recorder.Eventf(b, nil, corev1.EventTypeNormal, "BuildRunning", "Build", "The build pod is running")
	}
}

// failureEventReason returns the reason for a failure Event. It reuses the Ready
// condition reason (for example ValidationFailed or Timeout) so the Event and the
// condition agree; it falls back to BuildFailed when no reason is recorded.
func failureEventReason(b *v1.ImageBuild) string {
	if c := meta.FindStatusCondition(b.Status.Conditions, v1.ConditionReady); c != nil && c.Reason != "" {
		return c.Reason
	}
	return reasonBuildFailed
}

func failBuildWithReason(b *v1.ImageBuild, reason, msg string) {
	b.Status.Phase = v1.ImageBuildFailed
	b.Status.Message = msg
	if b.Status.CompletionTime == nil || b.Status.CompletionTime.IsZero() {
		now := metav1.Now()
		b.Status.CompletionTime = &now
	}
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
	wakeCh := r.ensureWakeChannel()
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1.ImageBuild{}, builder.WithPredicates(ibPreds...)).
		Watches(&batchv1.Job{}, byBuild, builder.WithPredicates(jobPredicate())).
		Watches(&corev1.Pod{}, byBuild, builder.WithPredicates(podPredicate())).
		WatchesRawSource(source.Channel(wakeCh, &handler.EnqueueRequestForObject{})).
		WithOptions(ctrlcontroller.Options{MaxConcurrentReconciles: concurrency}).
		Named("imgbuild").
		Complete(r)
}
