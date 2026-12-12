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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/naming"
)

const (
	labelRegistryEnabled  = "enabled"
	labelRegistryDisabled = "disabled"
)

// RegistryAutoProvisionReconciler watches Namespace metadata and automatically
// creates ImageRegistry/default in namespaces matching Selector or labelled
// imgbuild.scclabs.dev/registry=enabled (excluding reserved namespaces,
// *-build namespaces, and namespaces explicitly labelled
// imgbuild.scclabs.dev/registry=disabled).
type RegistryAutoProvisionReconciler struct {
	client.Client
	Selector           labels.Selector
	OperatorNamespace  string
	ReservedNamespaces []string
	DefaultPushSecret  v1.PushSecretMode
	ShardIndex         int
	ShardTotal         int
}

func (r *RegistryAutoProvisionReconciler) isReservedNamespace(ns string) bool {
	if ns == "" || naming.IsBuildNamespace(ns) || slices.Contains(protectedNamespaces, ns) {
		return true
	}
	if r.OperatorNamespace != "" && ns == r.OperatorNamespace {
		return true
	}
	return slices.Contains(r.ReservedNamespaces, ns)
}

func (r *RegistryAutoProvisionReconciler) shouldProvision(ns string, lbls map[string]string) bool {
	if r.isReservedNamespace(ns) {
		return false
	}
	if lbls[naming.LabelRegistry] == labelRegistryDisabled {
		return false
	}
	if lbls[naming.LabelRegistry] == labelRegistryEnabled {
		return true
	}
	if r.Selector != nil && !r.Selector.Empty() {
		return r.Selector.Matches(labels.Set(lbls))
	}
	return false
}

func (r *RegistryAutoProvisionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	nsName := req.Name
	if r.isReservedNamespace(nsName) {
		return ctrl.Result{}, nil
	}
	ns := namespaceMeta()
	if err := r.Get(ctx, types.NamespacedName{Name: nsName}, ns); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !ns.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	if !r.shouldProvision(ns.Name, ns.Labels) {
		return ctrl.Result{}, nil
	}

	existing := &v1.ImageRegistry{}
	err := r.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: naming.SingletonImageRegistryName}, existing)
	if err == nil {
		return ctrl.Result{}, nil
	}
	if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}

	pushMode := r.DefaultPushSecret
	if pushMode == "" {
		pushMode = v1.PushSecretBuildNamespace
	}
	ir := &v1.ImageRegistry{
		ObjectMeta: metav1.ObjectMeta{
			Name:      naming.SingletonImageRegistryName,
			Namespace: ns.Name,
			Labels: map[string]string{
				naming.LabelManagedBy:   naming.ManagedBy,
				naming.LabelAutoCreated: labelTrue,
			},
		},
		Spec: v1.ImageRegistrySpec{
			PushSecret:     pushMode,
			DeletionPolicy: v1.DeletionRetain,
		},
	}
	if err := r.Create(ctx, ir); err != nil && !apierrors.IsAlreadyExists(err) {
		return ctrl.Result{}, err
	}
	logf.FromContext(ctx).Info("Auto-provisioned ImageRegistry for namespace", "namespace", ns.Name)
	return ctrl.Result{}, nil
}

// SetupWithManager registers RegistryAutoProvisionReconciler with the manager.
func (r *RegistryAutoProvisionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	matchNS := func(o client.Object) bool {
		if o == nil || !o.GetDeletionTimestamp().IsZero() {
			return false
		}
		if r.ShardTotal > 1 && !inShard(o.GetName(), r.ShardIndex, r.ShardTotal) {
			return false
		}
		return r.shouldProvision(o.GetName(), o.GetLabels())
	}
	pred := predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return matchNS(e.Object) },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return matchNS(e.ObjectNew) && !matchNS(e.ObjectOld)
		},
	}
	toNS := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: o.GetName()}}}
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("imageregistry-autoprovision").
		WatchesMetadata(namespaceMeta(), toNS, builder.WithPredicates(pred)).
		Complete(r)
}
