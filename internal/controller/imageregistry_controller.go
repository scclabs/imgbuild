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
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/metrics"
	"github.com/scclabs/imgbuild/pkg/naming"
	"github.com/scclabs/imgbuild/pkg/registry"
)

const (
	defaultServiceAccountName = "default"
	minRobotRotateRequeue     = time.Minute
	registryConflictRetry     = 5 * time.Minute

	robotSlotA       = "a"
	robotSlotB       = "b"
	harborKindProj   = "project"
	harborResRepo    = "repository"
	harborActionPull = "pull"
	harborActionPush = "push"

	registryPhaseReady    = "Ready"
	registryPhaseConflict = "Conflict"
	registryPhaseError    = "Error"
	registryPhaseDisabled = "Disabled"

	reasonDisabled                  = "Disabled"
	reasonProvisioned               = "Provisioned"
	reasonReservedNamespace         = "ReservedNamespace"
	reasonReservedProjectName       = "ReservedProjectName"
	reasonProjectConflict           = "ProjectConflict"
	reasonRegistryError             = "RegistryError"
	reasonSameNamespacePushDisabled = "SameNamespacePushDisabled"
)

var reservedHarborProjects = map[string]struct{}{
	"library":                 {},
	defaultServiceAccountName: {},
	kubeSystemNamespace:       {},
	"kube-public":             {},
	"kube-node-lease":         {},
}

// ImageRegistryReconciler provisions Harbor projects and dual-slot rotating
// pull/push robot credentials for ImageRegistry resources.
//
// NOTE: Do NOT add +kubebuilder:rbac markers here. The default manager
// ClusterRole stays read-only on Secrets; when registry.enabled=true the Helm
// chart renders templates/registry-rbac.yaml with the additional verbs.
type ImageRegistryReconciler struct {
	client.Client
	APIReader               client.Reader
	Harbor                  registry.Provider
	Recorder                events.EventRecorder
	NetworkPolicy           *NetworkPolicyConfig
	OperatorNamespace       string
	ReservedNamespaces      []string
	ReservedProjects        []string
	AllowSameNamespacePush  bool
	MaxConcurrentReconciles int
	ShardIndex              int
	ShardTotal              int
	Now                     func() time.Time

	oidcMu    sync.Mutex
	oidcGroup map[string]string
}

func (r *ImageRegistryReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now().UTC()
}

func (r *ImageRegistryReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *ImageRegistryReconciler) isReservedNamespace(ns string) bool {
	if ns == "" || naming.IsBuildNamespace(ns) || slices.Contains(protectedNamespaces, ns) {
		return true
	}
	if r.OperatorNamespace != "" && ns == r.OperatorNamespace {
		return true
	}
	return slices.Contains(r.ReservedNamespaces, ns)
}

func (r *ImageRegistryReconciler) getOIDCGroup(ns string) (string, bool) {
	r.oidcMu.Lock()
	defer r.oidcMu.Unlock()
	if r.oidcGroup == nil {
		return "", false
	}
	v, ok := r.oidcGroup[ns]
	return v, ok
}

func (r *ImageRegistryReconciler) setOIDCGroup(ns, group string) {
	r.oidcMu.Lock()
	if r.oidcGroup == nil {
		r.oidcGroup = map[string]string{}
	}
	r.oidcGroup[ns] = group
	r.oidcMu.Unlock()
}

func (r *ImageRegistryReconciler) clearOIDCGroup(ns string) {
	r.oidcMu.Lock()
	delete(r.oidcGroup, ns)
	r.oidcMu.Unlock()
}

func (r *ImageRegistryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	ir := &v1.ImageRegistry{}
	if err := r.Get(ctx, req.NamespacedName, ir); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	ns := ir.Namespace

	if !ir.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(ir, naming.FinalizerImageRegistry) {
			return ctrl.Result{}, nil
		}
		if err := r.finalize(ctx, ir, ns); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.patchFinalizer(ctx, ir, false)
	}
	if !controllerutil.ContainsFinalizer(ir, naming.FinalizerImageRegistry) {
		if err := r.patchFinalizer(ctx, ir, true); err != nil {
			return ctrl.Result{}, err
		}
	}

	orig := ir.DeepCopy()
	ir.Status.ObservedGeneration = ir.Generation

	if registry.IsNil(r.Harbor) {
		ir.Status.Phase = registryPhaseDisabled
		ir.Status.Message = "harbor integration is not enabled on this operator"
		setReadyCondition(&ir.Status.Conditions, ir.Generation, metav1.ConditionTrue, reasonDisabled, ir.Status.Message)
		return ctrl.Result{}, r.patchStatusIfChanged(ctx, ir, orig)
	}

	if r.isReservedNamespace(ns) {
		ir.Status.Phase = registryPhaseConflict
		ir.Status.Message = fmt.Sprintf("namespace %s is reserved by the platform", ns)
		setReadyCondition(&ir.Status.Conditions, ir.Generation, metav1.ConditionFalse, reasonReservedNamespace, ir.Status.Message)
		if readyConditionReason(orig.Status.Conditions) != reasonReservedNamespace {
			r.recordWarningf(ir, reasonReservedNamespace, "Validate",
				"Namespace %s is reserved by the platform", ns)
		}
		return ctrl.Result{}, r.patchStatusIfChanged(ctx, ir, orig)
	}

	curNS := &corev1.Namespace{}
	if err := r.reader().Get(ctx, types.NamespacedName{Name: ns}, curNS); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if !curNS.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	if ir.Spec.Enabled != nil && !*ir.Spec.Enabled {
		if err := r.cleanupSecrets(ctx, ns); err != nil {
			setReadyCondition(&ir.Status.Conditions, ir.Generation, metav1.ConditionFalse, "RevokeFailed", err.Error())
			_ = r.patchStatusIfChanged(ctx, ir, orig)
			return ctrl.Result{}, fmt.Errorf("revoke registry credentials: %w", err)
		}
		ir.Status = v1.ImageRegistryStatus{
			ObservedGeneration: ir.Generation,
			Phase:              registryPhaseDisabled,
			Message:            "registry integration disabled via spec.enabled",
			Conditions:         ir.Status.Conditions,
		}
		setReadyCondition(&ir.Status.Conditions, ir.Generation, metav1.ConditionTrue, reasonDisabled, ir.Status.Message)
		return ctrl.Result{}, r.patchStatusIfChanged(ctx, ir, orig)
	}

	requeueAfter, err := r.reconcileHarbor(ctx, ir, orig, curNS)
	if err != nil {
		_ = r.patchStatusIfChanged(ctx, ir, orig)
		return ctrl.Result{}, err
	}
	if !meta.IsStatusConditionTrue(orig.Status.Conditions, v1.ConditionReady) &&
		meta.IsStatusConditionTrue(ir.Status.Conditions, v1.ConditionReady) {
		log.Info("Reconciled ImageRegistry", "namespace", ns, "project", ir.Status.Project)
	}
	return ctrl.Result{RequeueAfter: requeueAfter}, r.patchStatusIfChanged(ctx, ir, orig)
}

func (r *ImageRegistryReconciler) patchFinalizer(ctx context.Context, ir *v1.ImageRegistry, add bool) error {
	base := ir.DeepCopy()
	if add {
		controllerutil.AddFinalizer(ir, naming.FinalizerImageRegistry)
	} else {
		controllerutil.RemoveFinalizer(ir, naming.FinalizerImageRegistry)
	}
	return client.IgnoreNotFound(r.Patch(ctx, ir, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})))
}

func (r *ImageRegistryReconciler) patchStatusIfChanged(ctx context.Context, ir, orig *v1.ImageRegistry) error {
	if equality.Semantic.DeepEqual(orig.Status, ir.Status) {
		return nil
	}
	base := ir.DeepCopy()
	base.Status = orig.Status
	return client.IgnoreNotFound(r.Status().Patch(ctx, ir, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})))
}

func (r *ImageRegistryReconciler) recordWarningf(obj client.Object, reason, action, msgFmt string, args ...any) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(obj, nil, corev1.EventTypeWarning, reason, action, msgFmt, args...)
}

func effectivePushSecretMode(ir *v1.ImageRegistry) v1.PushSecretMode {
	if ir == nil || ir.Spec.PushSecret == "" {
		return v1.PushSecretBuildNamespace
	}
	return ir.Spec.PushSecret
}

func (r *ImageRegistryReconciler) reconcileHarbor(
	ctx context.Context, ir, orig *v1.ImageRegistry, curNS *corev1.Namespace,
) (time.Duration, error) {
	ns := curNS.Name
	prevConflict := ir.Status.Phase == registryPhaseConflict
	cfg := r.Harbor.Config()
	projectName := r.Harbor.ProjectName(ns)
	if p := strings.TrimSpace(ir.Spec.Project); p != "" {
		projectName = strings.ToLower(p)
	}
	if reason, msg := validateHarborProjectName(projectName, cfg.PublicProject, r.ReservedProjects...); reason != "" {
		ir.Status.Phase = registryPhaseConflict
		ir.Status.Project = projectName
		ir.Status.Message = msg
		setReadyCondition(&ir.Status.Conditions, ir.Generation, metav1.ConditionFalse, reason, msg)
		if !prevConflict {
			r.recordWarningf(ir, reasonProjectConflict, "ProvisionRegistry",
				"Registry project %q rejected: %s", projectName, msg)
		}
		return registryConflictRetry, nil
	}
	if effectivePushSecretMode(ir) == v1.PushSecretSameNamespace && !r.AllowSameNamespacePush {
		msg := "spec.pushSecret=SameNamespace requires --registry-allow-same-namespace-push=true"
		ir.Status.Phase = registryPhaseError
		ir.Status.Message = msg
		setReadyCondition(&ir.Status.Conditions, ir.Generation, metav1.ConditionFalse, reasonSameNamespacePushDisabled, msg)
		if readyConditionReason(orig.Status.Conditions) != reasonSameNamespacePushDisabled {
			r.recordWarningf(ir, reasonSameNamespacePushDisabled, "Validate", "%s", msg)
		}
		return 0, nil
	}

	quotaBytes := cfg.StorageQuotaBytes
	if ir.Spec.StorageQuota != nil {
		quotaBytes = ir.Spec.StorageQuota.Value()
	}
	robotBase := harborRobotBaseName(projectName, cfg.ClusterName)
	oidcGroup := strings.TrimSpace(ir.Spec.OIDCAdminGroup)

	var knownID int64
	if ir.Status.Project == projectName {
		knownID = ir.Status.ProjectID
	}
	owner := formatRegistryOwner(cfg.ClusterName, string(curNS.UID))
	proj, err := r.Harbor.EnsureProject(ctx, registry.EnsureProjectRequest{
		Name:              projectName,
		StorageQuotaBytes: quotaBytes,
		Owner:             owner,
		AllowAdopt:        ir.Spec.AllowAdopt,
		KnownProjectID:    knownID,
		ClaimUnlabeled:    false,
	})
	if err != nil {
		if errors.Is(err, registry.ErrProjectConflict) {
			ir.Status.Phase = registryPhaseConflict
			ir.Status.Project = projectName
			ir.Status.Message = err.Error()
			setReadyCondition(&ir.Status.Conditions, ir.Generation, metav1.ConditionFalse, reasonProjectConflict, err.Error())
			if !prevConflict {
				r.recordWarningf(ir, reasonProjectConflict, "ProvisionRegistry",
					"Registry project %q conflict: %s", projectName, err.Error())
			}
			return registryConflictRetry, nil
		}
		ir.Status.Phase = registryPhaseError
		ir.Status.Project = projectName
		ir.Status.Message = err.Error()
		setReadyCondition(&ir.Status.Conditions, ir.Generation, metav1.ConditionFalse, reasonRegistryError, err.Error())
		return 0, fmt.Errorf("ensure harbor project %s: %w", projectName, err)
	}

	if proj.Owner == owner {
		if oidcGroup != "" {
			if prevGroup, ok := r.getOIDCGroup(ns); !ok || prevGroup != oidcGroup || orig.Status.ObservedGeneration != ir.Generation {
				if err := r.Harbor.EnsureOIDCGroupMember(ctx, proj.Name, oidcGroup); err != nil {
					setReadyCondition(&ir.Status.Conditions, ir.Generation, metav1.ConditionFalse, "OIDCGroupBindFailed", err.Error())
					return 0, fmt.Errorf("bind harbor OIDC group %s: %w", oidcGroup, err)
				}
				r.setOIDCGroup(ns, oidcGroup)
			}
		} else {
			r.clearOIDCGroup(ns)
		}

		if err := r.syncHarborProjectPolicies(ctx, ir, proj); err != nil {
			return 0, err
		}
	}

	rotateNonce := strings.TrimSpace(ir.Annotations[naming.AnnotationRotateAt])
	forceRotate := rotateNonce != "" && rotateNonce != ir.Status.LastRotatedNonce

	now := r.now()
	reader := r.reader()
	ownerDesc := "ns/" + ns
	tenantLabels := map[string]string{
		naming.LabelManagedBy: naming.ManagedBy,
	}

	pullRes, err := reconcileHarborRobotSecret(
		ctx, r.Client, reader, r.Harbor, now, ownerDesc,
		ns, naming.DefaultPullSecretName, robotBase+"-pull", tenantLabels,
		harborPullPermissions(proj.Name, cfg.PublicProject), forceRotate,
	)
	if err != nil {
		setReadyCondition(&ir.Status.Conditions, ir.Generation, metav1.ConditionFalse, "PullSecretFailed", err.Error())
		return 0, fmt.Errorf("reconcile pull robot secret: %w", err)
	}
	pullRequeue, pullDockerCfg := pullRes.requeue, pullRes.dockerCfg

	var saRequeue time.Duration
	attachDefault := ir.Spec.AttachToDefaultSA == nil || *ir.Spec.AttachToDefaultSA
	if attachDefault {
		saRequeue, err = ensureDefaultSAPullSecret(ctx, r.Client, reader, ns, naming.DefaultPullSecretName)
	} else {
		err = removeDefaultSAPullSecret(ctx, r.Client, reader, ns, naming.DefaultPullSecretName)
	}
	if err != nil {
		setReadyCondition(&ir.Status.Conditions, ir.Generation, metav1.ConditionFalse, "ServiceAccountPatchFailed", err.Error())
		return 0, fmt.Errorf("sync default serviceaccount imagePullSecrets: %w", err)
	}

	pushRequeue, pushSecretName, err := r.reconcilePushSecret(
		ctx, reader, ir, ns, ownerDesc, proj.Name, robotBase, pullDockerCfg, tenantLabels, now, forceRotate,
	)
	if err != nil {
		return 0, err
	}
	if forceRotate {
		ir.Status.LastRotatedNonce = rotateNonce
	}

	var quotaQty *resource.Quantity
	if quotaBytes > 0 {
		quotaQty = resource.NewQuantity(quotaBytes, resource.BinarySI)
	}
	var usedQty *resource.Quantity
	if proj.StorageUsedBytes != nil && *proj.StorageUsedBytes >= 0 {
		usedQty = resource.NewQuantity(*proj.StorageUsedBytes, resource.BinarySI)
	}

	ir.Status.Phase = registryPhaseReady
	ir.Status.Project = proj.Name
	ir.Status.ProjectID = proj.ProjectID
	ir.Status.ProjectURL = r.Harbor.ConsoleURL(proj.ProjectID)
	ir.Status.OCIPrefix = r.Harbor.OCIPrefix(proj.Name)
	ir.Status.PublicOCIPrefix = r.Harbor.PublicOCIPrefix()
	ir.Status.PullSecret = naming.DefaultPullSecretName
	ir.Status.PushSecret = pushSecretName
	ir.Status.StorageQuota = quotaQty
	ir.Status.StorageUsed = usedQty
	ir.Status.Message = ""
	setReadyCondition(&ir.Status.Conditions, ir.Generation, metav1.ConditionTrue,
		reasonProvisioned, fmt.Sprintf("harbor project %s is ready", proj.Name))
	return minPositiveDuration(pullRequeue, saRequeue, pushRequeue), nil
}

func (r *ImageRegistryReconciler) syncHarborProjectPolicies(
	ctx context.Context,
	ir *v1.ImageRegistry,
	proj *registry.Project,
) error {
	policyProvider, ok := r.Harbor.(registry.ProjectPolicyProvider)
	if !ok || (ir.Spec.AutoScan == nil && len(ir.Spec.ImmutableTagPatterns) == 0 && ir.Spec.TagRetention == nil) {
		return nil
	}
	var ret *registry.TagRetentionPolicy
	if ir.Spec.TagRetention != nil {
		ret = &registry.TagRetentionPolicy{
			KeepLastCount:     ir.Spec.TagRetention.KeepLastCount,
			KeepDays:          ir.Spec.TagRetention.KeepDays,
			ExcludeTagPattern: ir.Spec.TagRetention.ExcludeTagPattern,
			Schedule:          ir.Spec.TagRetention.Schedule,
		}
	}
	if err := policyProvider.SyncProjectPolicies(ctx, proj.ProjectID, proj.Name, registry.ProjectPolicies{
		AutoScan:             ir.Spec.AutoScan,
		ImmutableTagPatterns: ir.Spec.ImmutableTagPatterns,
		TagRetention:         ret,
	}); err != nil {
		setReadyCondition(&ir.Status.Conditions, ir.Generation, metav1.ConditionFalse, "PolicySyncFailed", err.Error())
		return fmt.Errorf("sync harbor project policies for %s: %w", proj.Name, err)
	}
	return nil
}

func (r *ImageRegistryReconciler) reconcilePushSecret(
	ctx context.Context,
	reader client.Reader,
	ir *v1.ImageRegistry,
	ns, ownerDesc, projectName, robotBase string,
	pullDockerCfg []byte,
	tenantLabels map[string]string,
	now time.Time,
	forceRotate bool,
) (time.Duration, string, error) {
	bns := naming.BuildNamespace(ns)
	buildLabels := map[string]string{
		naming.LabelManagedBy:       naming.ManagedBy,
		naming.LabelSourceNamespace: ns,
	}

	mode := effectivePushSecretMode(ir)
	switch mode {
	case v1.PushSecretBuildNamespace, v1.PushSecretSameNamespace:
		if err := ensureManagedBuildNamespace(ctx, r.Client, r.NetworkPolicy, ns, bns); err != nil {
			setReadyCondition(&ir.Status.Conditions, ir.Generation, metav1.ConditionFalse, "BuildNamespaceFailed", err.Error())
			return 0, "", fmt.Errorf("ensure build namespace %s: %w", bns, err)
		}
		pushRes, err := reconcileHarborRobotSecret(
			ctx, r.Client, reader, r.Harbor, now, ownerDesc,
			bns, naming.DefaultPushSecretName, robotBase+"-push", buildLabels,
			harborPushPermissions(projectName), forceRotate,
		)
		if err != nil {
			setReadyCondition(&ir.Status.Conditions, ir.Generation, metav1.ConditionFalse, "PushSecretFailed", err.Error())
			return 0, "", fmt.Errorf("reconcile push robot secret: %w", err)
		}
		buildPullLabels := map[string]string{
			naming.LabelManagedBy:       naming.ManagedBy,
			naming.LabelSourceNamespace: ns,
			naming.LabelPullSecret:      labelTrue,
		}
		if err := syncManagedDockerConfigSecret(
			ctx, r.Client, reader, bns, naming.DefaultPullSecretName, buildPullLabels, nil, pullDockerCfg,
		); err != nil {
			setReadyCondition(&ir.Status.Conditions, ir.Generation, metav1.ConditionFalse, "BuildPullSecretFailed", err.Error())
			return 0, "", fmt.Errorf("mirror pull secret to build namespace %s: %w", bns, err)
		}
		if mode == v1.PushSecretSameNamespace {
			if err := syncManagedDockerConfigSecret(
				ctx, r.Client, reader, ns, naming.DefaultPushSecretName, tenantLabels, pushRes.mirrorAnnotations, pushRes.dockerCfg,
			); err != nil {
				setReadyCondition(&ir.Status.Conditions, ir.Generation, metav1.ConditionFalse, "PushSecretFailed", err.Error())
				return 0, "", fmt.Errorf("mirror push secret to tenant namespace %s: %w", ns, err)
			}
		} else if r.AllowSameNamespacePush {
			if err := revokeHarborRobotSecret(
				ctx, r.Client, reader, r.Harbor, ownerDesc,
				types.NamespacedName{Namespace: ns, Name: naming.DefaultPushSecretName}, tenantLabels,
			); err != nil {
				return 0, "", err
			}
		}
		return pushRes.requeue, naming.DefaultPushSecretName, nil

	default:
		// PushSecretNone: clean up any previously managed push Secret and mirrored pull Secret.
		if err := revokeHarborRobotSecret(
			ctx, r.Client, reader, r.Harbor, ownerDesc,
			types.NamespacedName{Namespace: bns, Name: naming.DefaultPushSecretName}, buildLabels,
		); err != nil {
			return 0, "", err
		}
		if err := deleteManagedSecret(ctx, r.Client, reader, types.NamespacedName{Namespace: bns, Name: naming.DefaultPullSecretName}, buildLabels); err != nil {
			return 0, "", err
		}
		if r.AllowSameNamespacePush {
			if err := revokeHarborRobotSecret(
				ctx, r.Client, reader, r.Harbor, ownerDesc,
				types.NamespacedName{Namespace: ns, Name: naming.DefaultPushSecretName}, tenantLabels,
			); err != nil {
				return 0, "", err
			}
		}
		return 0, "", nil
	}
}

func (r *ImageRegistryReconciler) cleanupSecrets(ctx context.Context, ns string) error {
	r.clearOIDCGroup(ns)
	ownerDesc := "ns/" + ns
	reader := r.reader()
	tenantLabels := map[string]string{naming.LabelManagedBy: naming.ManagedBy}
	buildLabels := map[string]string{
		naming.LabelManagedBy:       naming.ManagedBy,
		naming.LabelSourceNamespace: ns,
	}
	bns := naming.BuildNamespace(ns)

	if err := revokeHarborRobotSecret(
		ctx, r.Client, reader, r.Harbor, ownerDesc,
		types.NamespacedName{Namespace: ns, Name: naming.DefaultPullSecretName}, tenantLabels,
	); err != nil {
		return err
	}
	if err := removeDefaultSAPullSecret(ctx, r.Client, reader, ns, naming.DefaultPullSecretName); err != nil {
		return err
	}

	if err := revokeHarborRobotSecret(
		ctx, r.Client, reader, r.Harbor, ownerDesc,
		types.NamespacedName{Namespace: bns, Name: naming.DefaultPushSecretName}, buildLabels,
	); err != nil {
		return err
	}
	if err := deleteManagedSecret(ctx, r.Client, reader, types.NamespacedName{Namespace: bns, Name: naming.DefaultPullSecretName}, buildLabels); err != nil {
		return err
	}
	// Always attempt to revoke any legacy tenant-namespace push Secret even if
	// AllowSameNamespacePush was subsequently disabled.
	if err := revokeHarborRobotSecret(
		ctx, r.Client, reader, r.Harbor, ownerDesc,
		types.NamespacedName{Namespace: ns, Name: naming.DefaultPushSecretName}, tenantLabels,
	); err != nil {
		return err
	}
	return nil
}

func (r *ImageRegistryReconciler) finalize(ctx context.Context, ir *v1.ImageRegistry, ns string) error {
	log := logf.FromContext(ctx)
	if !r.isReservedNamespace(ns) {
		if err := r.cleanupSecrets(ctx, ns); err != nil {
			return err
		}
	}
	if registry.IsNil(r.Harbor) || ir.Spec.DeletionPolicy != v1.DeletionDelete || ir.Status.Project == "" {
		return nil
	}
	curNS := &corev1.Namespace{}
	if err := r.reader().Get(ctx, types.NamespacedName{Name: ns}, curNS); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	project := ir.Status.Project
	owner, found, err := r.Harbor.ProjectOwner(ctx, project)
	if err != nil {
		return fmt.Errorf("check harbor project %s owner: %w", project, err)
	}
	if !found {
		return nil
	}
	want := formatRegistryOwner(r.Harbor.Config().ClusterName, string(curNS.UID))
	if owner != want {
		log.Info("Retaining Harbor project not owned by ImageRegistry",
			"namespace", ns, "project", project, "owner", owner)
		return nil
	}
	if err := r.Harbor.DeleteProject(ctx, project); err != nil {
		if errors.Is(err, registry.ErrProjectNotEmpty) {
			log.Info("Retaining non-empty Harbor project for ImageRegistry", "namespace", ns, "project", project)
			return nil
		}
		return fmt.Errorf("delete harbor project %s: %w", project, err)
	}
	log.Info("Deleted Harbor project for ImageRegistry", "namespace", ns, "project", project)
	return nil
}

// SetupWithManager registers ImageRegistryReconciler with the manager.
func (r *ImageRegistryReconciler) SetupWithManager(mgr ctrl.Manager) error {
	concurrency := r.MaxConcurrentReconciles
	if concurrency <= 0 {
		concurrency = DefaultMaxConcurrentReconciles
	}
	preds := []predicate.Predicate{imageRegistryPredicate()}
	if r.ShardTotal > 1 {
		preds = append(preds, shardPredicate(r.ShardIndex, r.ShardTotal))
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1.ImageRegistry{}, builder.WithPredicates(preds...)).
		WithOptions(ctrlcontroller.Options{MaxConcurrentReconciles: concurrency}).
		Named("imageregistry").
		Complete(r)
}

func imageRegistryPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return false
			}
			if e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() {
				return true
			}
			if e.ObjectOld.GetAnnotations()[naming.AnnotationRotateAt] != e.ObjectNew.GetAnnotations()[naming.AnnotationRotateAt] {
				return true
			}
			return e.ObjectOld.GetDeletionTimestamp().IsZero() && !e.ObjectNew.GetDeletionTimestamp().IsZero()
		},
	}
}

func validateHarborProjectName(projectName, publicProject string, extraReserved ...string) (reason, msg string) {
	if len(projectName) < 2 {
		return "InvalidProjectName", fmt.Sprintf("harbor project name %q must be at least 2 characters", projectName)
	}
	if _, reserved := reservedHarborProjects[projectName]; reserved {
		return reasonReservedProjectName, fmt.Sprintf("harbor project name %q is reserved by the platform", projectName)
	}
	for _, raw := range extraReserved {
		if reserved := strings.TrimSpace(raw); reserved != "" && strings.EqualFold(projectName, reserved) {
			return reasonReservedProjectName, fmt.Sprintf("harbor project name %q is reserved by the platform", projectName)
		}
	}
	if publicProject != "" && strings.EqualFold(projectName, publicProject) {
		return reasonReservedProjectName, fmt.Sprintf("harbor project name %q conflicts with platform public project", projectName)
	}
	return "", ""
}

func harborRobotBaseName(projectName, clusterName string) string {
	slug := naming.SanitizeName(strings.TrimSpace(clusterName))
	if slug == "" {
		return projectName
	}
	return projectName + "-" + slug
}

func formatRegistryOwner(clusterName, id string) string {
	cluster := strings.TrimSpace(clusterName)
	if cluster == "" {
		return id
	}
	return cluster + "/" + id
}

func harborPullPermissions(projectName, publicProject string) []registry.Permission {
	perms := []registry.Permission{
		{
			Kind:      harborKindProj,
			Namespace: projectName,
			Access:    []registry.Access{{Resource: harborResRepo, Action: harborActionPull}},
		},
	}
	if publicProject != "" && publicProject != projectName {
		perms = append(perms, registry.Permission{
			Kind:      harborKindProj,
			Namespace: publicProject,
			Access:    []registry.Access{{Resource: harborResRepo, Action: harborActionPull}},
		})
	}
	return perms
}

func harborPushPermissions(projectName string) []registry.Permission {
	return []registry.Permission{
		{
			Kind:      harborKindProj,
			Namespace: projectName,
			Access: []registry.Access{
				{Resource: harborResRepo, Action: harborActionPull},
				{Resource: harborResRepo, Action: harborActionPush},
			},
		},
	}
}

func registrySecretOwned(sec *corev1.Secret, requiredLabels map[string]string) bool {
	if sec == nil || sec.Labels[naming.LabelManagedBy] != naming.ManagedBy {
		return false
	}
	for k, v := range requiredLabels {
		if sec.Labels[k] != v {
			return false
		}
	}
	return true
}

func parsePendingRetirement(ann map[string]string) (int64, time.Time) {
	if len(ann) == 0 {
		return 0, time.Time{}
	}
	id, err := strconv.ParseInt(ann[naming.AnnotationRobotPrevID], 10, 64)
	if err != nil || id <= 0 {
		return 0, time.Time{}
	}
	t, err := time.Parse(time.RFC3339, ann[naming.AnnotationRobotPrevRetireAt])
	if err != nil {
		return id, time.Time{}
	}
	return id, t
}

func minPositiveDuration(ds ...time.Duration) time.Duration {
	var best time.Duration
	for _, d := range ds {
		if d <= 0 {
			continue
		}
		if best == 0 || d < best {
			best = d
		}
	}
	return best
}

func nextRobotRotateDelay(now, exp time.Time, cfg registry.Config) time.Duration {
	if exp.IsZero() {
		return 0
	}
	rotateWindow := time.Duration(float64(cfg.RobotTTL) * cfg.RotationThreshold)
	delay := exp.Sub(now) - rotateWindow
	if delay < minRobotRotateRequeue {
		return minRobotRotateRequeue
	}
	return delay
}

type robotSecretResult struct {
	requeue           time.Duration
	dockerCfg         []byte
	mirrorAnnotations map[string]string
}

func mirrorRobotAnnotations(slot, name, expiresAt string) map[string]string {
	ann := map[string]string{}
	if slot != "" {
		ann[naming.AnnotationRobotSlot] = slot
	}
	if name != "" {
		ann[naming.AnnotationRobotName] = name
	}
	if expiresAt != "" {
		ann[naming.AnnotationRobotExpiresAt] = expiresAt
	}
	return ann
}

func reconcileHarborRobotSecret(
	ctx context.Context,
	c client.Client,
	reader client.Reader,
	hc registry.Provider,
	now time.Time,
	ownerDesc string,
	ns, secretName, robotPrefix string,
	labels map[string]string,
	perms []registry.Permission,
	forceRotate bool,
) (robotSecretResult, error) {
	log := logf.FromContext(ctx)
	cfg := hc.Config()
	if reader == nil {
		reader = c
	}

	key := types.NamespacedName{Namespace: ns, Name: secretName}
	cur := &corev1.Secret{}
	err := reader.Get(ctx, key, cur)
	exists := true
	if apierrors.IsNotFound(err) {
		exists = false
		cur = nil
	} else if err != nil {
		return robotSecretResult{}, err
	}

	if exists && !registrySecretOwned(cur, labels) {
		return robotSecretResult{}, fmt.Errorf("registry Secret %s/%s already exists and is not managed by %s", ns, secretName, ownerDesc)
	}

	var requeue time.Duration
	if exists {
		prevID, retireAt := parsePendingRetirement(cur.Annotations)
		if prevID > 0 {
			if !now.Before(retireAt) {
				if err := hc.DeleteRobot(ctx, prevID); err != nil {
					metrics.IncRegistryRotationFailure(ns, secretName)
					return robotSecretResult{}, fmt.Errorf("retire previous harbor robot %d: %w", prevID, err)
				}
				log.Info("Retired previous Harbor robot slot", "owner", ownerDesc, "secret", secretName, "robotID", prevID)
				if err := clearSecretRetirementAnnotations(ctx, c, cur); err != nil {
					metrics.IncRegistryRotationFailure(ns, secretName)
					return robotSecretResult{}, err
				}
			} else {
				requeue = retireAt.Sub(now)
			}
		}
	}

	needsProvision := !exists || len(cur.Data[corev1.DockerConfigJsonKey]) == 0 || forceRotate
	var curSlot string
	var curID int64
	var curExp time.Time
	var curRobotName string
	if exists && len(cur.Data[corev1.DockerConfigJsonKey]) > 0 {
		curSlot = cur.Annotations[naming.AnnotationRobotSlot]
		curID, _ = strconv.ParseInt(cur.Annotations[naming.AnnotationRobotID], 10, 64)
		curRobotName = cur.Annotations[naming.AnnotationRobotName]
		exp, parseErr := time.Parse(time.RFC3339, cur.Annotations[naming.AnnotationRobotExpiresAt])
		if parseErr != nil {
			needsProvision = true
		} else if !strings.HasSuffix(curRobotName, "$"+robotPrefix+"-"+curSlot) &&
			!strings.HasSuffix(curRobotName, "+"+robotPrefix+"-"+curSlot) &&
			curRobotName != robotPrefix+"-"+curSlot {
			needsProvision = true
		} else {
			curExp = exp
			rotateWindow := time.Duration(float64(cfg.RobotTTL) * cfg.RotationThreshold)
			if exp.Sub(now) <= rotateWindow {
				needsProvision = true
			}
		}
	}
	if !needsProvision {
		metrics.ObserveRegistryRobotExpiryAt(ns, secretName, curExp)
		requeue = minPositiveDuration(requeue, nextRobotRotateDelay(now, curExp, cfg))
		return robotSecretResult{
			requeue:           requeue,
			dockerCfg:         cur.Data[corev1.DockerConfigJsonKey],
			mirrorAnnotations: mirrorRobotAnnotations(curSlot, curRobotName, cur.Annotations[naming.AnnotationRobotExpiresAt]),
		}, nil
	}

	nextSlot := robotSlotA
	if curSlot == robotSlotA {
		nextSlot = robotSlotB
	}
	shortName := robotPrefix + "-" + nextSlot
	robot, err := hc.CreateRobot(ctx, registry.CreateRobotRequest{
		Name:        shortName,
		Description: fmt.Sprintf("Managed by imgbuild operator for %s (slot %s)", ownerDesc, nextSlot),
		Level:       "system",
		Permissions: perms,
	})
	if err != nil {
		metrics.IncRegistryRotationFailure(ns, secretName)
		return robotSecretResult{}, err
	}

	dockerCfg, err := registry.DockerConfigJSON(hc.RegistryHost(), robot.Name, robot.Secret)
	if err != nil {
		metrics.IncRegistryRotationFailure(ns, secretName)
		return robotSecretResult{}, err
	}

	expiresAt := robot.ExpiresAt.UTC().Format(time.RFC3339)
	annotations := map[string]string{
		naming.AnnotationRobotSlot:      nextSlot,
		naming.AnnotationRobotName:      robot.Name,
		naming.AnnotationRobotID:        strconv.FormatInt(robot.ID, 10),
		naming.AnnotationRobotExpiresAt: expiresAt,
	}
	if curID > 0 && curID != robot.ID {
		retireAt := now.Add(cfg.RotationGracePeriod)
		annotations[naming.AnnotationRobotPrevID] = strconv.FormatInt(curID, 10)
		annotations[naming.AnnotationRobotPrevRetireAt] = retireAt.UTC().Format(time.RFC3339)
		requeue = minPositiveDuration(requeue, cfg.RotationGracePeriod)
	}

	// If a previous robot slot is still pending retirement during a double
	// rotation within RotationGracePeriod, retire it now so it is never orphaned.
	if exists {
		retireSupersededPreviousRobot(ctx, hc, cur, curID, robot.ID, ownerDesc, ns, secretName)
	}

	if err := syncManagedDockerConfigSecret(ctx, c, reader, ns, secretName, labels, annotations, dockerCfg); err != nil {
		rollbackProvisionedRobot(ctx, hc, robot.ID, ownerDesc, ns, secretName)
		metrics.IncRegistryRotationFailure(ns, secretName)
		return robotSecretResult{}, err
	}
	metrics.ObserveRegistryRobotExpiryAt(ns, secretName, robot.ExpiresAt)
	requeue = minPositiveDuration(requeue, nextRobotRotateDelay(now, robot.ExpiresAt, cfg))
	log.Info("Provisioned Harbor robot Secret",
		"owner", ownerDesc, "namespace", ns, "secret", secretName, "slot", nextSlot, "robot", robot.Name)
	return robotSecretResult{
		requeue:           requeue,
		dockerCfg:         dockerCfg,
		mirrorAnnotations: mirrorRobotAnnotations(nextSlot, robot.Name, expiresAt),
	}, nil
}

func syncManagedDockerConfigSecret(
	ctx context.Context,
	c client.Client,
	reader client.Reader,
	ns, name string,
	labels, annotations map[string]string,
	dockerCfg []byte,
) error {
	if reader == nil {
		reader = c
	}
	existing := &corev1.Secret{}
	err := reader.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, existing)
	switch {
	case apierrors.IsNotFound(err):
		sec := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Namespace:   ns,
				Labels:      maps.Clone(labels),
				Annotations: maps.Clone(annotations),
			},
			Type: corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{corev1.DockerConfigJsonKey: dockerCfg},
		}
		return c.Create(ctx, sec)
	case err != nil:
		return err
	}
	if !registrySecretOwned(existing, map[string]string{naming.LabelManagedBy: naming.ManagedBy}) {
		return fmt.Errorf("registry Secret %s/%s already exists and is not managed by imgbuild", ns, name)
	}
	labelsMatch := true
	for k, v := range labels {
		if existing.Labels[k] != v {
			labelsMatch = false
			break
		}
	}
	annMatch := true
	for k, v := range annotations {
		if existing.Annotations[k] != v {
			annMatch = false
			break
		}
	}
	if labelsMatch && annMatch && existing.Type == corev1.SecretTypeDockerConfigJson &&
		bytes.Equal(existing.Data[corev1.DockerConfigJsonKey], dockerCfg) {
		return nil
	}
	updated := existing.DeepCopy()
	if updated.Labels == nil {
		updated.Labels = map[string]string{}
	}
	maps.Copy(updated.Labels, labels)
	if updated.Annotations == nil && len(annotations) > 0 {
		updated.Annotations = map[string]string{}
	}
	if updated.Annotations != nil {
		// Clear stale retirement annotations if not present in the new annotation set.
		for _, k := range []string{naming.AnnotationRobotPrevID, naming.AnnotationRobotPrevRetireAt} {
			if _, keep := annotations[k]; !keep {
				delete(updated.Annotations, k)
			}
		}
		maps.Copy(updated.Annotations, annotations)
	}
	updated.Type = corev1.SecretTypeDockerConfigJson
	if updated.Data == nil {
		updated.Data = map[string][]byte{}
	}
	updated.Data[corev1.DockerConfigJsonKey] = dockerCfg
	return c.Update(ctx, updated)
}

func retireSupersededPreviousRobot(
	ctx context.Context,
	hc registry.Provider,
	cur *corev1.Secret,
	curID, newID int64,
	ownerDesc, ns, secretName string,
) {
	prevID, _ := parsePendingRetirement(cur.Annotations)
	if prevID <= 0 || prevID == curID || prevID == newID {
		return
	}
	if derr := hc.DeleteRobot(ctx, prevID); derr != nil {
		logf.FromContext(ctx).Error(derr, "Failed to retire superseded previous Harbor robot",
			"owner", ownerDesc, "namespace", ns, "secret", secretName, "robotID", prevID)
	}
}

func rollbackProvisionedRobot(
	ctx context.Context,
	hc registry.Provider,
	robotID int64,
	ownerDesc, ns, secretName string,
) {
	if derr := hc.DeleteRobot(ctx, robotID); derr != nil {
		logf.FromContext(ctx).Error(derr, "Failed to roll back Harbor robot after Secret sync error",
			"owner", ownerDesc, "namespace", ns, "secret", secretName, "robotID", robotID)
	}
}

func clearSecretRetirementAnnotations(ctx context.Context, c client.Client, cur *corev1.Secret) error {
	orig := cur.DeepCopy()
	delete(cur.Annotations, naming.AnnotationRobotPrevID)
	delete(cur.Annotations, naming.AnnotationRobotPrevRetireAt)
	return c.Patch(ctx, cur, client.MergeFrom(orig))
}

func revokeHarborRobotSecret(
	ctx context.Context,
	c client.Client,
	reader client.Reader,
	hc registry.Provider,
	ownerDesc string,
	target types.NamespacedName,
	requiredLabels map[string]string,
) error {
	log := logf.FromContext(ctx)
	if reader == nil {
		reader = c
	}
	sec := &corev1.Secret{}
	err := reader.Get(ctx, target, sec)
	if apierrors.IsNotFound(err) {
		metrics.DeleteRegistryRobotMetrics(target.Namespace, target.Name)
		return nil
	}
	if err != nil {
		return err
	}
	if !registrySecretOwned(sec, requiredLabels) {
		log.Info("Skipping unmanaged Secret during Harbor robot revocation",
			"owner", ownerDesc, "namespace", target.Namespace, "secret", target.Name)
		return nil
	}
	if !registry.IsNil(hc) {
		for _, key := range []string{naming.AnnotationRobotID, naming.AnnotationRobotPrevID} {
			id, _ := strconv.ParseInt(sec.Annotations[key], 10, 64)
			if id > 0 {
				if err := hc.DeleteRobot(ctx, id); err != nil {
					return fmt.Errorf("revoke harbor robot %d for %s: %w", id, target, err)
				}
				log.Info("Revoked Harbor robot", "owner", ownerDesc, "robotID", id)
			}
		}
	}
	if err := c.Delete(ctx, sec); client.IgnoreNotFound(err) != nil {
		return err
	}
	metrics.DeleteRegistryRobotMetrics(target.Namespace, target.Name)
	return nil
}

func deleteManagedSecret(
	ctx context.Context,
	c client.Client,
	reader client.Reader,
	target types.NamespacedName,
	requiredLabels map[string]string,
) error {
	if reader == nil {
		reader = c
	}
	sec := &corev1.Secret{}
	err := reader.Get(ctx, target, sec)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !registrySecretOwned(sec, requiredLabels) {
		return nil
	}
	return client.IgnoreNotFound(c.Delete(ctx, sec))
}

func ensureDefaultSAPullSecret(ctx context.Context, c client.Client, reader client.Reader, ns, secretName string) (time.Duration, error) {
	if reader == nil {
		reader = c
	}
	sa := &corev1.ServiceAccount{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: ns, Name: defaultServiceAccountName}, sa); err != nil {
		if apierrors.IsNotFound(err) {
			return 2 * time.Second, nil
		}
		return 0, err
	}
	for _, ref := range sa.ImagePullSecrets {
		if ref.Name == secretName {
			return 0, nil
		}
	}
	orig := sa.DeepCopy()
	sa.ImagePullSecrets = append(sa.ImagePullSecrets, corev1.LocalObjectReference{Name: secretName})
	return 0, c.Patch(ctx, sa, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
}

func removeDefaultSAPullSecret(ctx context.Context, c client.Client, reader client.Reader, ns, secretName string) error {
	if reader == nil {
		reader = c
	}
	sa := &corev1.ServiceAccount{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: ns, Name: defaultServiceAccountName}, sa); err != nil {
		return client.IgnoreNotFound(err)
	}
	orig := sa.DeepCopy()
	kept := make([]corev1.LocalObjectReference, 0, len(sa.ImagePullSecrets))
	for _, ref := range sa.ImagePullSecrets {
		if ref.Name != secretName {
			kept = append(kept, ref)
		}
	}
	if len(kept) == len(orig.ImagePullSecrets) {
		return nil
	}
	sa.ImagePullSecrets = kept
	return c.Patch(ctx, sa, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
}

func setReadyCondition(conds *[]metav1.Condition, gen int64, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(conds, metav1.Condition{
		Type:               v1.ConditionReady,
		Status:             status,
		ObservedGeneration: gen,
		Reason:             reason,
		Message:            msg,
	})
}

func readyConditionReason(conds []metav1.Condition) string {
	c := meta.FindStatusCondition(conds, v1.ConditionReady)
	if c == nil {
		return ""
	}
	return c.Reason
}
