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
	"encoding/json"
	"errors"
	"hash/fnv"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/naming"
)

const (
	indexPodBuildKey      = "imgbuild.scclabs.dev/pod-build-key"
	lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"
)

var errBuildNamespaceTerminating = errors.New("the build namespace is terminating")

// namespaceMeta returns an empty metadata-only Namespace, read from the
// metadata cache so that namespace specs and statuses are never cached.
func namespaceMeta() *metav1.PartialObjectMetadata {
	ns := &metav1.PartialObjectMetadata{}
	ns.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Namespace"))
	return ns
}

const (
	patchKeyMetadata = "metadata"
	patchKeyLabels   = "labels"
)

// labelsPatch is a JSON merge patch that sets the given labels.
func labelsPatch(l map[string]string) []byte {
	b, _ := json.Marshal(map[string]any{patchKeyMetadata: map[string]any{patchKeyLabels: l}})
	return b
}

// CacheOptions returns controller-runtime cache options that restrict watches to
// the Jobs, pods and NetworkPolicies the operator manages and strip the fields
// the operator does not read, to keep memory flat at scale.
func CacheOptions() cache.Options {
	return CacheOptionsForShard(0, 0)
}

// CacheOptionsForShard returns cache options that additionally strip non-local
// shard objects down to bare identity stubs when shardTotal > 1 so Informer
// heap usage scales down linearly as O(N/K) across K sharded replicas.
func CacheOptionsForShard(shardIndex, shardTotal int) cache.Options {
	buildReq, err := labels.NewRequirement(naming.LabelImageBuild, selection.Exists, nil)
	if err != nil {
		panic(err)
	}
	managed := labels.SelectorFromSet(labels.Set{naming.LabelManagedBy: naming.ManagedBy})
	buildSelector := labels.NewSelector().Add(*buildReq)
	return cache.Options{
		DefaultTransform: stripCommonMeta,
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}: {
				Label:     buildSelector,
				Transform: transformPodForShard(shardIndex, shardTotal),
			},
			&batchv1.Job{}: {
				Label:     buildSelector,
				Transform: transformJobForShard(shardIndex, shardTotal),
			},
			&networkingv1.NetworkPolicy{}: {
				Label:     managed,
				Transform: transformNetworkPolicyForShard(shardIndex, shardTotal),
			},
			&v1.ImageBuild{}: {
				Transform: transformImageBuildForShard(shardIndex, shardTotal),
			},
			namespaceMeta(): {Transform: transformNamespace},
		},
	}
}

func stripForeignObjectMeta(meta metav1.Object) {
	meta.SetManagedFields(nil)
	meta.SetLabels(nil)
	meta.SetAnnotations(nil)
	meta.SetOwnerReferences(nil)
	meta.SetFinalizers(nil)
}

func transformImageBuildForShard(shardIndex, shardTotal int) func(any) (any, error) {
	if shardTotal <= 1 {
		return transformImageBuild
	}
	return func(obj any) (any, error) {
		b, ok := obj.(*v1.ImageBuild)
		if !ok {
			return stripCommonMeta(obj)
		}
		if !inShard(b.Namespace, shardIndex, shardTotal) {
			stripForeignObjectMeta(b)
			b.Spec = v1.ImageBuildSpec{}
			b.Status = v1.ImageBuildStatus{}
			return b, nil
		}
		return transformImageBuild(b)
	}
}

func transformPodForShard(shardIndex, shardTotal int) func(any) (any, error) {
	if shardTotal <= 1 {
		return transformPod
	}
	return func(obj any) (any, error) {
		pod, ok := obj.(*corev1.Pod)
		if !ok {
			return stripCommonMeta(obj)
		}
		if !inShard(naming.SourceOfBuildNamespace(pod.Namespace), shardIndex, shardTotal) {
			stripForeignObjectMeta(pod)
			pod.Spec = corev1.PodSpec{}
			pod.Status = corev1.PodStatus{}
			return pod, nil
		}
		return transformPod(pod)
	}
}

func transformJobForShard(shardIndex, shardTotal int) func(any) (any, error) {
	if shardTotal <= 1 {
		return transformJob
	}
	return func(obj any) (any, error) {
		job, ok := obj.(*batchv1.Job)
		if !ok {
			return stripCommonMeta(obj)
		}
		if !inShard(naming.SourceOfBuildNamespace(job.Namespace), shardIndex, shardTotal) {
			stripForeignObjectMeta(job)
			job.Spec = batchv1.JobSpec{}
			job.Status = batchv1.JobStatus{}
			return job, nil
		}
		return transformJob(job)
	}
}

func transformNetworkPolicyForShard(shardIndex, shardTotal int) func(any) (any, error) {
	if shardTotal <= 1 {
		return stripCommonMeta
	}
	return func(obj any) (any, error) {
		np, ok := obj.(*networkingv1.NetworkPolicy)
		if !ok {
			return stripCommonMeta(obj)
		}
		if !inShard(naming.SourceOfBuildNamespace(np.Namespace), shardIndex, shardTotal) {
			stripForeignObjectMeta(np)
			np.Spec = networkingv1.NetworkPolicySpec{}
			return np, nil
		}
		return stripCommonMeta(np)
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

// transformImageBuild drops the inline Dockerfile and script of finished
// builds, which are never read again and may be up to 64 KiB each.
func transformImageBuild(obj any) (any, error) {
	b, ok := obj.(*v1.ImageBuild)
	if !ok {
		return stripCommonMeta(obj)
	}
	b.ManagedFields = nil
	if b.Annotations != nil {
		delete(b.Annotations, lastAppliedAnnotation)
		if len(b.Annotations) == 0 {
			b.Annotations = nil
		}
	}
	if isTerminalPhase(b.Status.Phase) {
		b.Spec.Source.Dockerfile = ""
		b.Spec.Source.Script = ""
	}
	return b, nil
}

func transformNamespace(obj any) (any, error) {
	if meta, ok := obj.(metav1.Object); ok {
		meta.SetManagedFields(nil)
		meta.SetAnnotations(nil)
		meta.SetOwnerReferences(nil)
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
		out[i] = corev1.ContainerStatus{Name: in[i].Name, State: in[i].State}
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

func podBuildKey(namespace, buildName string) string {
	return namespace + "/" + buildName
}

// RegisterFieldIndexes registers all cache field indexes used by ImageBuildReconciler.
func RegisterFieldIndexes(ctx context.Context, indexer client.FieldIndexer) error {
	return indexer.IndexField(ctx, &corev1.Pod{}, indexPodBuildKey, func(o client.Object) []string {
		name := o.GetLabels()[naming.LabelImageBuild]
		if name == "" {
			return nil
		}
		return []string{podBuildKey(o.GetNamespace(), name)}
	})
}

func hasBuildLabel(o client.Object) bool {
	return o != nil && o.GetLabels()[naming.LabelImageBuild] != ""
}

func imageBuildPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		DeleteFunc: func(e event.DeleteEvent) bool {
			b, ok := e.Object.(*v1.ImageBuild)
			if !ok {
				return true
			}
			// Reconcile deleted non-terminal builds so concurrency slots and pending
			// gauges are released even when finalizers were stripped externally.
			return !isTerminalPhase(b.Status.Phase) || len(b.Finalizers) > 0
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return false
			}
			if e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() {
				return true
			}
			if e.ObjectOld.GetDeletionTimestamp().IsZero() && !e.ObjectNew.GetDeletionTimestamp().IsZero() {
				return true
			}
			oldAnn := e.ObjectOld.GetAnnotations()
			newAnn := e.ObjectNew.GetAnnotations()
			return oldAnn[naming.AnnotationRetainJob] != newAnn[naming.AnnotationRetainJob] ||
				oldAnn[naming.AnnotationCancel] != newAnn[naming.AnnotationCancel]
		},
	}
}

// inShard reports whether namespace belongs to the given shard.
func inShard(namespace string, shardIndex, shardTotal int) bool {
	if shardTotal <= 1 {
		return true
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(namespace))
	return int(h.Sum32()%uint32(shardTotal)) == shardIndex
}

func shardPredicate(shardIndex, shardTotal int) predicate.Predicate {
	match := func(o client.Object) bool {
		return o != nil && inShard(o.GetNamespace(), shardIndex, shardTotal)
	}
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return match(e.Object) },
		UpdateFunc:  func(e event.UpdateEvent) bool { return match(e.ObjectNew) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return match(e.Object) },
		GenericFunc: func(e event.GenericEvent) bool { return match(e.Object) },
	}
}

// namespaceGCPredicate filters namespace metadata events so unrelated updates
// to ordinary namespaces never enqueue useless GC reconciles.
func namespaceGCPredicate() predicate.Predicate {
	isManagedBuildNS := func(o client.Object) bool {
		return o != nil && naming.IsBuildNamespace(o.GetName()) && o.GetLabels()[naming.LabelManagedBy] == naming.ManagedBy
	}
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return isManagedBuildNS(e.Object)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return e.Object != nil && !naming.IsBuildNamespace(e.Object.GetName())
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return false
			}
			if e.ObjectOld.GetDeletionTimestamp().IsZero() && !e.ObjectNew.GetDeletionTimestamp().IsZero() {
				return !naming.IsBuildNamespace(e.ObjectNew.GetName())
			}
			return isManagedBuildNS(e.ObjectNew) &&
				e.ObjectOld.GetLabels()[naming.LabelManagedBy] != e.ObjectNew.GetLabels()[naming.LabelManagedBy]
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
			return startProblem(pod) != "" || anyTerminated(pod) || anyRunning(pod)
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
				!terminatedStatesEqual(oldPod, newPod) ||
				!runningStatesEqual(oldPod, newPod)
		},
	}
}

func anyRunning(pod *corev1.Pod) bool {
	for _, s := range allStatuses(pod) {
		if s.State.Running != nil {
			return true
		}
	}
	return false
}

func runningStatesEqual(a, b *corev1.Pod) bool {
	as, bs := allStatuses(a), allStatuses(b)
	if len(as) != len(bs) {
		return false
	}
	for i := range as {
		if as[i].Name != bs[i].Name || (as[i].State.Running != nil) != (bs[i].State.Running != nil) {
			return false
		}
	}
	return true
}

func anyTerminated(pod *corev1.Pod) bool {
	for _, s := range allStatuses(pod) {
		if s.State.Terminated != nil {
			return true
		}
	}
	return false
}

// terminatedStatesEqual reports whether every container of both pods
// terminated the same way, so only container exits trigger reconciles.
func terminatedStatesEqual(a, b *corev1.Pod) bool {
	as, bs := allStatuses(a), allStatuses(b)
	if len(as) != len(bs) {
		return false
	}
	for i := range as {
		if as[i].Name != bs[i].Name || !terminatedEqual(as[i].State.Terminated, bs[i].State.Terminated) {
			return false
		}
	}
	return true
}

func terminatedEqual(a, b *corev1.ContainerStateTerminated) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.ExitCode == b.ExitCode && a.Message == b.Message
}
