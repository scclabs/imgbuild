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
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/imagebuild"
	"github.com/scclabs/imgbuild/pkg/naming"
)

const (
	// buildContainer is the container of the build pod that runs the image builder.
	buildContainer = "build"
	// waitInterval is how often a build waiting for its registry credentials is checked.
	waitInterval = 10 * time.Second
	// fieldOwner is the server-side apply manager of the objects the operator writes.
	fieldOwner = "imgbuild"
	// podSecurityEnforce is the label that sets the Pod Security level of a namespace.
	podSecurityEnforce = "pod-security.kubernetes.io/enforce"
	// labelTrue is the string value used for boolean Kubernetes labels.
	labelTrue = "true"
	// DefaultMaxConcurrentReconciles is the default worker concurrency for ImageBuildReconciler.
	DefaultMaxConcurrentReconciles = 16

	lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

	indexPodBuildKey        = "imgbuild.scclabs.dev/pod-build-key"
	indexImageBuildActiveNS = "imgbuild.scclabs.dev/active-namespace"
	indexProjectMemberRBNS  = "imgbuild.scclabs.dev/project-member-ns"
	indexBuildMemberRBNS    = "imgbuild.scclabs.dev/build-member-ns"
)

// ImageBuildReconciler builds the images of ImageBuilds with a Job in the build
// namespace of their project and pushes them to the registry.
type ImageBuildReconciler struct {
	client.Client
	// APIReader reads objects outside the label-filtered cache.
	APIReader client.Reader
	// Recorder emits Kubernetes events for ImageBuild lifecycle and deprecation notices.
	Recorder events.EventRecorder
	// Config is the registry and builder images the operator runs with.
	Config imagebuild.Config
	// MaxConcurrentReconciles configures controller worker concurrency.
	MaxConcurrentReconciles int
}

// +kubebuilder:rbac:groups=imgbuild.scclabs.dev,resources=imagebuilds,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=imgbuild.scclabs.dev,resources=imagebuilds/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=imgbuild.scclabs.dev,resources=imagebuilds/finalizers,verbs=update
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;create;update;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;create;update;patch;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;list;watch;create;update;patch;delete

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
		// The build objects live in another namespace, so the finalizer deletes them.
		if err := r.deleteBuildObjects(ctx, b.Name, bns); err != nil {
			return ctrl.Result{}, err
		}
		controllerutil.RemoveFinalizer(b, naming.FinalizerImageBuild)
		return ctrl.Result{}, r.Update(ctx, b)
	}
	if controllerutil.AddFinalizer(b, naming.FinalizerImageBuild) {
		if err := r.Update(ctx, b); err != nil {
			return ctrl.Result{}, err
		}
	}
	if isTerminalPhase(b.Status.Phase) {
		return ctrl.Result{}, nil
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
		}
	}
	return res, nil
}

func isTerminalPhase(p v1.ImageBuildPhase) bool {
	return p == v1.ImageBuildSucceeded || p == v1.ImageBuildFailed
}

// reconcileBuild starts the Job of the build once and then maps its state to the status.
func (r *ImageBuildReconciler) reconcileBuild(ctx context.Context, b *v1.ImageBuild, bns string) (ctrl.Result, error) {
	if isTerminalPhase(b.Status.Phase) {
		return ctrl.Result{}, nil
	}
	if strings.HasSuffix(b.Namespace, naming.BuildNamespaceSuffix) {
		failBuild(b, "ImageBuild cannot run inside a build namespace")
		return ctrl.Result{}, nil
	}
	effectiveCfg := r.Config
	effectiveCfg.Registry = effectiveCfg.EffectiveRegistry(b.Spec.Destination)
	if effectiveCfg.Registry == "" {
		failBuild(b, "the operator has no image registry configured")
		return ctrl.Result{}, nil
	}
	if err := effectiveCfg.Validate(); err != nil {
		failBuild(b, err.Error())
		return ctrl.Result{}, nil
	}
	if err := imagebuild.Validate(b.Name, b.Spec); err != nil {
		failBuild(b, err.Error())
		return ctrl.Result{}, nil
	}
	pns := &corev1.Namespace{}
	if err := r.APIReader.Get(ctx, types.NamespacedName{Name: b.Namespace}, pns); err != nil {
		return ctrl.Result{}, err
	}
	project := naming.WorkspaceOfNamespace(pns)
	opts := imagebuild.Options{
		Name:          b.Name,
		Namespace:     bns,
		Project:       project,
		HarborProject: effectiveCfg.ProjectFor(b.Namespace, b.Spec.Destination),
		Spec:          b.Spec,
		Config:        effectiveCfg,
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
	if err := r.syncMemberBindings(ctx, b.Namespace, bns, project); err != nil {
		return ctrl.Result{}, err
	}
	r.observeBuild(ctx, b, job, opts)
	return ctrl.Result{}, nil
}

// startBuild prepares the build namespace, creates the Dockerfile ConfigMap and
// the Job. It waits while the registry credentials of the project are not there.
func (r *ImageBuildReconciler) startBuild(ctx context.Context, b *v1.ImageBuild, opts imagebuild.Options) (ctrl.Result, error) {
	if err := r.ensureBuildNamespace(ctx, b.Namespace, opts.Namespace, opts.Project); err != nil {
		return ctrl.Result{}, err
	}
	secretName, found, err := r.prepareRegistrySecret(ctx, b, opts)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !found {
		return waitBuild(b, "waiting for the registry credentials")
	}
	opts.RegistrySecretName = secretName
	if cm := imagebuild.DockerfileConfigMap(opts); cm != nil {
		if err := apply(ctx, r.Client, cm); err != nil {
			return ctrl.Result{}, err
		}
	}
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
	return ctrl.Result{}, nil
}

// ensureBuildNamespace creates the build namespace of a project and binds the
// project's members to it with the read-only build role. It enforces the Pod
// Security level required by the configured builder mode (restricted for
// userspace, baseline for buildkit).
func (r *ImageBuildReconciler) ensureBuildNamespace(ctx context.Context, projectNS, bns, project string) error {
	pssLevel := r.Config.PodSecurityLevel()
	existing := &corev1.Namespace{}
	err := r.APIReader.Get(ctx, types.NamespacedName{Name: bns}, existing)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if apierrors.IsNotFound(err) ||
		existing.Labels[naming.LabelManagedBy] != naming.ManagedBy ||
		existing.Labels[naming.LabelWorkspace] != project ||
		existing.Labels[naming.LabelProject] != project ||
		existing.Labels[podSecurityEnforce] != pssLevel {
		if err := apply(ctx, r.Client, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: bns, Labels: map[string]string{
				naming.LabelManagedBy: naming.ManagedBy,
				naming.LabelWorkspace: project,
				naming.LabelProject:   project,
				podSecurityEnforce:    pssLevel,
			}},
		}); err != nil {
			return err
		}
	}
	return r.syncMemberBindings(ctx, projectNS, bns, project)
}

// syncMemberBindings binds each member of the project to the build role in the
// build namespace, and deletes the bindings of members that are gone.
func (r *ImageBuildReconciler) syncMemberBindings(ctx context.Context, projectNS, bns, project string) error {
	rbs := &rbacv1.RoleBindingList{}
	if err := r.List(ctx, rbs, client.MatchingFields{indexProjectMemberRBNS: projectNS}); err != nil {
		return err
	}
	existingList := &rbacv1.RoleBindingList{}
	if err := r.List(ctx, existingList, client.MatchingFields{indexBuildMemberRBNS: bns}); err != nil {
		return err
	}
	existingByName := make(map[string]*rbacv1.RoleBinding, len(existingList.Items))
	for i := range existingList.Items {
		rb := &existingList.Items[i]
		existingByName[rb.Name] = rb
	}

	want := make(map[string]struct{}, len(rbs.Items))
	for i := range rbs.Items {
		rb := &rbs.Items[i]
		ws := rb.Labels[naming.LabelWorkspace]
		proj := rb.Labels[naming.LabelProject]
		if !strings.HasPrefix(rb.Name, naming.ProjectMemberBindingPrefix) || (ws != project && proj != project) {
			continue
		}
		name := naming.MemberBinding(strings.TrimPrefix(rb.Name, naming.ProjectMemberBindingPrefix))
		want[name] = struct{}{}
		if cur := existingByName[name]; cur != nil && memberBindingMatches(cur, project, rb.Subjects) {
			continue
		}
		if err := apply(ctx, r.Client, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: bns,
				Labels: map[string]string{
					naming.LabelManagedBy:     naming.ManagedBy,
					naming.LabelWorkspace:     project,
					naming.LabelProject:       project,
					naming.LabelMemberBinding: labelTrue,
				},
			},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: naming.BuildViewRole},
			Subjects: rb.Subjects,
		}); err != nil {
			return err
		}
	}
	for name, rb := range existingByName {
		if _, ok := want[name]; !ok {
			if err := client.IgnoreNotFound(r.Delete(ctx, rb)); err != nil {
				return err
			}
		}
	}
	return nil
}

func memberBindingMatches(rb *rbacv1.RoleBinding, project string, subjects []rbacv1.Subject) bool {
	return rb.Labels[naming.LabelManagedBy] == naming.ManagedBy &&
		rb.Labels[naming.LabelWorkspace] == project &&
		rb.Labels[naming.LabelProject] == project &&
		rb.Labels[naming.LabelMemberBinding] == labelTrue &&
		rb.RoleRef == (rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: naming.BuildViewRole}) &&
		slices.Equal(rb.Subjects, subjects)
}

// observeBuild maps the Job, and the pod it ran, to the phase of the build.
func (r *ImageBuildReconciler) observeBuild(ctx context.Context, b *v1.ImageBuild, job *batchv1.Job, opts imagebuild.Options) {
	if job.Status.StartTime != nil {
		b.Status.StartTime = job.Status.StartTime
	}
	if c := jobCondition(job, batchv1.JobComplete); c != nil || job.Status.Succeeded > 0 {
		b.Status.Phase = v1.ImageBuildSucceeded
		b.Status.Message = ""
		b.Status.Images = imagebuild.ImageRefs(opts.Config.Registry, opts.HarborProject, b.Spec.Destination)
		b.Status.CompletionTime = job.Status.CompletionTime
		// The digest is informational: the image is pushed without it.
		if pod, err := r.buildPod(ctx, opts.Namespace, b.Name); err == nil && pod != nil {
			b.Status.Digest = imagebuild.ParseDigest(terminationMessage(pod))
		}
		return
	}
	if c := jobCondition(job, batchv1.JobFailed); c != nil {
		msg := c.Message
		if msg == "" {
			msg = c.Reason
		}
		if pod, err := r.buildPod(ctx, opts.Namespace, b.Name); err == nil && pod != nil {
			if t := buildTerminated(pod); t != nil && t.ExitCode != 0 {
				msg += ", the build container exited with code " + strconv.Itoa(int(t.ExitCode))
			}
		}
		failBuild(b, msg)
		b.Status.CompletionTime = job.Status.CompletionTime
		return
	}
	if job.Status.Active > 0 {
		b.Status.Phase = v1.ImageBuildRunning
	} else {
		b.Status.Phase = v1.ImageBuildPending
	}
	b.Status.Message = ""
	// A pod that cannot start, such as one on a node without the seccomp profile,
	// stays pending until the Job times out. Say why meanwhile.
	if pod, err := r.buildPod(ctx, opts.Namespace, b.Name); err == nil && pod != nil {
		if msg := startProblem(pod); msg != "" {
			b.Status.Message = msg
		}
	}
}

// startProblem describes why a container of the pod cannot start, or returns "".
// The kubelet reports these in the waiting state of the container, where a
// missing or invalid seccomp profile shows up too.
func startProblem(pod *corev1.Pod) string {
	statuses := make([]corev1.ContainerStatus, 0, len(pod.Status.InitContainerStatuses)+len(pod.Status.ContainerStatuses))
	statuses = append(statuses, pod.Status.InitContainerStatuses...)
	statuses = append(statuses, pod.Status.ContainerStatuses...)
	for _, s := range statuses {
		w := s.State.Waiting
		if w == nil {
			continue
		}
		switch w.Reason {
		case "CreateContainerConfigError", "CreateContainerError", "RunContainerError":
			msg := fmt.Sprintf("the %s container cannot start on node %s: %s", s.Name, pod.Spec.NodeName, w.Reason)
			if w.Message != "" {
				msg += ": " + w.Message
			}
			return msg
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

// buildTerminated is the terminated state of the build container, or nil.
func buildTerminated(pod *corev1.Pod) *corev1.ContainerStateTerminated {
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name == buildContainer && s.State.Terminated != nil {
			return s.State.Terminated
		}
	}
	return nil
}

// terminationMessage is the message the build container wrote when it exited successfully.
func terminationMessage(pod *corev1.Pod) string {
	if t := buildTerminated(pod); t != nil && t.ExitCode == 0 {
		return t.Message
	}
	return ""
}

// prepareRegistrySecret locates the push registry Secret (preferring the build
// namespace over the deprecated project namespace fallback), merges any external
// pull Secrets labeled imgbuild.scclabs.dev/pull-secret=true from the project
// namespace, and writes a per-build runtime Secret in the build namespace.
func (r *ImageBuildReconciler) prepareRegistrySecret(
	ctx context.Context,
	b *v1.ImageBuild,
	opts imagebuild.Options,
) (string, bool, error) {
	log := logf.FromContext(ctx)
	candidates := []string{
		naming.DefaultRegistrySecretName,
		naming.RegistrySecretName,
		naming.LegacyRegistrySecretName,
	}
	if name := strings.TrimSpace(b.Spec.Destination.CredentialsSecretRef); name != "" {
		candidates = []string{name}
	}

	pushSecret, found, err := findRegistrySecret(ctx, r.APIReader, opts.Namespace, candidates)
	if err != nil {
		return "", false, err
	}
	fromProjectNS := false
	if !found {
		pushSecret, found, err = findRegistrySecret(ctx, r.APIReader, b.Namespace, candidates)
		if err != nil {
			return "", false, err
		}
		if !found {
			return "", false, nil
		}
		fromProjectNS = true
		log.Info("Deprecated push registry secret in project namespace; provision it directly in the build namespace",
			"imagebuild", b.Name, "namespace", b.Namespace, "secret", pushSecret.Name, "buildNamespace", opts.Namespace)
		if r.Recorder != nil {
			r.Recorder.Eventf(b, nil, corev1.EventTypeWarning, "DeprecatedPushSecretLocation", "Reconcile",
				"Push registry Secret %s/%s should be provisioned in build namespace %s instead of the project namespace",
				b.Namespace, pushSecret.Name, opts.Namespace)
		}
	}

	pullSecrets := &corev1.SecretList{}
	if err := r.APIReader.List(ctx, pullSecrets,
		client.InNamespace(b.Namespace),
		client.MatchingLabels{naming.LabelPullSecret: labelTrue},
	); err != nil {
		return "", false, err
	}
	slices.SortFunc(pullSecrets.Items, func(a, b corev1.Secret) int {
		return cmp.Compare(a.Name, b.Name)
	})
	var pullCfgs [][]byte
	for i := range pullSecrets.Items {
		s := &pullSecrets.Items[i]
		if fromProjectNS && s.Name == pushSecret.Name {
			continue
		}
		if s.Type != corev1.SecretTypeDockerConfigJson {
			continue
		}
		if raw := s.Data[corev1.DockerConfigJsonKey]; len(raw) > 0 {
			pullCfgs = append(pullCfgs, raw)
		}
	}

	merged, err := imagebuild.MergeDockerConfigJSON(pushSecret.Data[corev1.DockerConfigJsonKey], pullCfgs...)
	if err != nil {
		return "", false, err
	}
	secretName := naming.BuildRegistrySecret(b.Name)
	data := map[string][]byte{corev1.DockerConfigJsonKey: merged}
	if err := apply(ctx, r.Client, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: opts.Namespace,
			Labels:    imagebuild.Labels(opts),
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: data,
	}); err != nil {
		return "", false, err
	}
	return secretName, true, nil
}

func findRegistrySecret(
	ctx context.Context,
	reader client.Reader,
	ns string,
	candidates []string,
) (*corev1.Secret, bool, error) {
	for _, name := range candidates {
		s := &corev1.Secret{}
		err := reader.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, s)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		// Never allow referencing another build's per-build runtime Secret or a non-dockerconfigjson Secret.
		if s.Labels[naming.LabelImageBuild] != "" {
			continue
		}
		if s.Type != corev1.SecretTypeDockerConfigJson || len(s.Data[corev1.DockerConfigJsonKey]) == 0 {
			continue
		}
		return s, true, nil
	}
	return nil, false, nil
}

// deleteBuildObjects deletes the Job, with its pods, the Dockerfile ConfigMap,
// and the per-build runtime registry Secret.
func (r *ImageBuildReconciler) deleteBuildObjects(ctx context.Context, name, bns string) error {
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: bns}}
	if err := client.IgnoreNotFound(r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground))); err != nil {
		return err
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: bns}}
	if err := client.IgnoreNotFound(r.Delete(ctx, cm)); err != nil {
		return err
	}
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: naming.BuildRegistrySecret(name), Namespace: bns}}
	return client.IgnoreNotFound(r.Delete(ctx, sec))
}

// apply server-side applies obj as the operator's field owner, taking over its fields.
func apply(ctx context.Context, c client.Client, obj client.Object) error {
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return err
	}
	u := &unstructured.Unstructured{Object: m}
	gvk, err := c.GroupVersionKindFor(obj)
	if err != nil {
		return err
	}
	u.SetGroupVersionKind(gvk)
	unstructured.RemoveNestedField(u.Object, "metadata", "creationTimestamp")
	unstructured.RemoveNestedField(u.Object, "status")
	return c.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(fieldOwner), client.ForceOwnership)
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

// waitBuild keeps the build pending and checks again later.
func waitBuild(b *v1.ImageBuild, msg string) (ctrl.Result, error) {
	b.Status.Phase = v1.ImageBuildPending
	b.Status.Message = msg
	return ctrl.Result{RequeueAfter: waitInterval}, nil
}

// CacheOptions returns controller-runtime cache options that restrict watches to
// build-managed Jobs/Pods and strip heavy unused fields to minimize RSS at scale.
func CacheOptions() cache.Options {
	buildReq, err := labels.NewRequirement(naming.LabelImageBuild, selection.Exists, nil)
	if err != nil {
		panic(err)
	}
	buildSelector := labels.NewSelector().Add(*buildReq)
	return cache.Options{
		DefaultTransform: stripCommonMeta,
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}: {
				Label:     buildSelector,
				Transform: transformPod,
			},
			&batchv1.Job{}: {
				Label:     buildSelector,
				Transform: transformJob,
			},
			&rbacv1.RoleBinding{}: {
				Transform: transformRoleBinding,
			},
			&v1.ImageBuild{}: {
				Transform: stripCommonMeta,
			},
		},
	}
}

func stripCommonMeta(obj any) (any, error) {
	if meta, ok := obj.(metav1.Object); ok {
		meta.SetManagedFields(nil)
		if ann := meta.GetAnnotations(); len(ann) > 0 {
			delete(ann, lastAppliedAnnotation)
			if len(ann) == 0 {
				meta.SetAnnotations(nil)
			}
		}
	}
	return obj, nil
}

func transformPod(obj any) (any, error) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return stripCommonMeta(obj)
	}
	pod.ManagedFields = nil
	pod.Annotations = nil
	pod.OwnerReferences = nil
	pod.Finalizers = nil
	pod.Spec = corev1.PodSpec{NodeName: pod.Spec.NodeName}
	pod.Status = corev1.PodStatus{
		InitContainerStatuses: trimContainerStatuses(pod.Status.InitContainerStatuses),
		ContainerStatuses:     trimContainerStatuses(pod.Status.ContainerStatuses),
	}
	return pod, nil
}

func trimContainerStatuses(in []corev1.ContainerStatus) []corev1.ContainerStatus {
	if len(in) == 0 {
		return nil
	}
	out := make([]corev1.ContainerStatus, len(in))
	for i := range in {
		out[i] = corev1.ContainerStatus{
			Name:  in[i].Name,
			State: in[i].State,
		}
	}
	return out
}

func transformJob(obj any) (any, error) {
	job, ok := obj.(*batchv1.Job)
	if !ok {
		return stripCommonMeta(obj)
	}
	job.ManagedFields = nil
	job.Annotations = nil
	job.OwnerReferences = nil
	job.Finalizers = nil
	job.Spec = batchv1.JobSpec{}
	return job, nil
}

func transformRoleBinding(obj any) (any, error) {
	rb, ok := obj.(*rbacv1.RoleBinding)
	if !ok {
		return stripCommonMeta(obj)
	}
	rb.ManagedFields = nil
	rb.Annotations = nil
	rb.OwnerReferences = nil
	rb.Finalizers = nil
	return rb, nil
}

func podBuildKey(namespace, buildName string) string {
	return namespace + "/" + buildName
}

func isProjectMemberBinding(o client.Object) bool {
	return strings.HasPrefix(o.GetName(), naming.ProjectMemberBindingPrefix) &&
		(o.GetLabels()[naming.LabelWorkspace] != "" || o.GetLabels()[naming.LabelProject] != "")
}

// RegisterFieldIndexes registers all cache field indexes used by ImageBuildReconciler.
func RegisterFieldIndexes(ctx context.Context, indexer client.FieldIndexer) error {
	if err := indexer.IndexField(ctx, &corev1.Pod{}, indexPodBuildKey, func(o client.Object) []string {
		name := o.GetLabels()[naming.LabelImageBuild]
		if name == "" {
			return nil
		}
		return []string{podBuildKey(o.GetNamespace(), name)}
	}); err != nil {
		return err
	}
	if err := indexer.IndexField(ctx, &v1.ImageBuild{}, indexImageBuildActiveNS, func(o client.Object) []string {
		ib, ok := o.(*v1.ImageBuild)
		if !ok || isTerminalPhase(ib.Status.Phase) {
			return nil
		}
		return []string{ib.Namespace}
	}); err != nil {
		return err
	}
	if err := indexer.IndexField(ctx, &rbacv1.RoleBinding{}, indexProjectMemberRBNS, func(o client.Object) []string {
		if !isProjectMemberBinding(o) {
			return nil
		}
		return []string{o.GetNamespace()}
	}); err != nil {
		return err
	}
	return indexer.IndexField(ctx, &rbacv1.RoleBinding{}, indexBuildMemberRBNS, func(o client.Object) []string {
		if o.GetLabels()[naming.LabelMemberBinding] != labelTrue {
			return nil
		}
		return []string{o.GetNamespace()}
	})
}

func hasBuildLabel(o client.Object) bool {
	return o != nil && o.GetLabels()[naming.LabelImageBuild] != ""
}

func imageBuildPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return false
			}
			if e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() {
				return true
			}
			return e.ObjectOld.GetDeletionTimestamp().IsZero() && !e.ObjectNew.GetDeletionTimestamp().IsZero()
		},
	}
}

func jobPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			job, ok := e.Object.(*batchv1.Job)
			if !ok || !hasBuildLabel(job) {
				return false
			}
			return job.Status.Active > 0 || job.Status.Succeeded > 0 || job.Status.Failed > 0 || len(job.Status.Conditions) > 0
		},
		DeleteFunc:  func(e event.DeleteEvent) bool { return hasBuildLabel(e.Object) },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldJob, okOld := e.ObjectOld.(*batchv1.Job)
			newJob, okNew := e.ObjectNew.(*batchv1.Job)
			if !okOld || !okNew || !hasBuildLabel(newJob) {
				return false
			}
			return oldJob.Status.Active != newJob.Status.Active ||
				oldJob.Status.Succeeded != newJob.Status.Succeeded ||
				oldJob.Status.Failed != newJob.Status.Failed ||
				!equality.Semantic.DeepEqual(oldJob.Status.StartTime, newJob.Status.StartTime) ||
				!equality.Semantic.DeepEqual(oldJob.Status.CompletionTime, newJob.Status.CompletionTime) ||
				!equality.Semantic.DeepEqual(oldJob.Status.Conditions, newJob.Status.Conditions)
		},
	}
}

func podPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			pod, ok := e.Object.(*corev1.Pod)
			if !ok || !hasBuildLabel(pod) {
				return false
			}
			return startProblem(pod) != "" || buildTerminated(pod) != nil
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPod, okOld := e.ObjectOld.(*corev1.Pod)
			newPod, okNew := e.ObjectNew.(*corev1.Pod)
			if !okOld || !okNew || !hasBuildLabel(newPod) {
				return false
			}
			return startProblem(oldPod) != startProblem(newPod) ||
				!terminatedEqual(buildTerminated(oldPod), buildTerminated(newPod))
		},
	}
}

func terminatedEqual(a, b *corev1.ContainerStateTerminated) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.ExitCode == b.ExitCode && a.Message == b.Message
}

func memberBindingPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return isProjectMemberBinding(e.Object) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return isProjectMemberBinding(e.Object) },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldRB, okOld := e.ObjectOld.(*rbacv1.RoleBinding)
			newRB, okNew := e.ObjectNew.(*rbacv1.RoleBinding)
			if !okOld || !okNew || !isProjectMemberBinding(newRB) {
				return false
			}
			return !slices.Equal(oldRB.Subjects, newRB.Subjects) ||
				oldRB.Labels[naming.LabelWorkspace] != newRB.Labels[naming.LabelWorkspace] ||
				oldRB.Labels[naming.LabelProject] != newRB.Labels[naming.LabelProject]
		},
	}
}

func enqueueActiveBuildsForMember(c client.Reader) handler.MapFunc {
	return func(ctx context.Context, o client.Object) []reconcile.Request {
		list := &v1.ImageBuildList{}
		if err := c.List(ctx, list,
			client.MatchingFields{indexImageBuildActiveNS: o.GetNamespace()},
			client.Limit(1),
		); err != nil || len(list.Items) == 0 {
			return nil
		}
		return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(&list.Items[0])}}
	}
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
		if name == "" {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{
			Namespace: naming.ProjectOfBuildNamespace(o.GetNamespace()), Name: name,
		}}}
	})
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1.ImageBuild{}, builder.WithPredicates(imageBuildPredicate())).
		Watches(&batchv1.Job{}, byBuild, builder.WithPredicates(jobPredicate())).
		Watches(&corev1.Pod{}, byBuild, builder.WithPredicates(podPredicate())).
		Watches(&rbacv1.RoleBinding{},
			handler.EnqueueRequestsFromMapFunc(enqueueActiveBuildsForMember(mgr.GetClient())),
			builder.WithPredicates(memberBindingPredicate()),
		).
		WithOptions(ctrlcontroller.Options{MaxConcurrentReconciles: concurrency}).
		Named("imgbuild").
		Complete(r)
}
