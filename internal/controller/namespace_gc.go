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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/scclabs/imgbuild/pkg/naming"
)

// BuildNamespaceGCReconciler deletes a build namespace the operator created
// once its source namespace is deleted, together with the Jobs, pods and
// registry Secrets in it.
type BuildNamespaceGCReconciler struct {
	client.Client
	// APIReader confirms that the source namespace is gone before deleting.
	APIReader client.Reader
	// ShardIndex and ShardTotal optionally partition namespace GC across replicas.
	ShardIndex int
	ShardTotal int
}

func (r *BuildNamespaceGCReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	bns := req.Name
	if !naming.IsBuildNamespace(bns) {
		return reconcile.Result{}, nil
	}
	build := namespaceMeta()
	if err := r.Get(ctx, types.NamespacedName{Name: bns}, build); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	source := naming.SourceOfBuildNamespace(bns)
	if build.Labels[naming.LabelManagedBy] != naming.ManagedBy ||
		build.Labels[naming.LabelSourceNamespace] != source ||
		!build.DeletionTimestamp.IsZero() {
		return reconcile.Result{}, nil
	}
	gone, err := r.sourceGone(ctx, source)
	if err != nil || !gone {
		return reconcile.Result{}, err
	}
	logf.FromContext(ctx).Info("Deleting build namespace of deleted namespace", "namespace", bns, "sourceNamespace", source)
	return reconcile.Result{}, client.IgnoreNotFound(r.Delete(ctx, build, client.Preconditions{UID: &build.UID}))
}

// sourceGone reports whether the source namespace is deleted or terminating,
// confirmed with a live read so a stale cache never deletes a build namespace.
func (r *BuildNamespaceGCReconciler) sourceGone(ctx context.Context, source string) (bool, error) {
	ns := namespaceMeta()
	err := r.Get(ctx, types.NamespacedName{Name: source}, ns)
	if err == nil && ns.DeletionTimestamp.IsZero() {
		return false, nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	live := namespaceMeta()
	err = r.APIReader.Get(ctx, types.NamespacedName{Name: source}, live)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return !live.DeletionTimestamp.IsZero(), nil
}

// SetupWithManager watches namespace metadata and maps every namespace to the
// build namespace it is, or owns.
func (r *BuildNamespaceGCReconciler) SetupWithManager(mgr manager.Manager) error {
	toBuildNS := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		name := o.GetName()
		source := name
		if !naming.IsBuildNamespace(name) || o.GetLabels()[naming.LabelManagedBy] != naming.ManagedBy {
			name = naming.BuildNamespace(name)
		} else {
			source = naming.SourceOfBuildNamespace(name)
		}
		if !inShard(source, r.ShardIndex, r.ShardTotal) {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: name}}}
	})
	return ctrl.ControllerManagedBy(mgr).
		Named("imgbuild-namespace-gc").
		WatchesMetadata(namespaceMeta(), toBuildNS, ctrl.WithPredicates(namespaceGCPredicate())).
		Complete(r)
}
