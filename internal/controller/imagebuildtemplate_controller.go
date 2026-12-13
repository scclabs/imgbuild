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
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/naming"
)

const (
	defaultTemplateSuccessHistory = 5
	defaultTemplateFailedHistory  = 3
)

// ImageBuildTemplateReconciler instantiates immutable ImageBuild objects from
// ImageBuildTemplate resources on a cron schedule or manual annotation trigger.
type ImageBuildTemplateReconciler struct {
	client.Client
	Scheme     *runtime.Scheme
	Recorder   events.EventRecorder
	Now        func() time.Time
	ShardIndex int
	ShardTotal int
}

// +kubebuilder:rbac:groups=imgbuild.scclabs.dev,resources=imagebuildtemplates,verbs=get;list;watch
// +kubebuilder:rbac:groups=imgbuild.scclabs.dev,resources=imagebuildtemplates/status,verbs=get;update;patch

func (r *ImageBuildTemplateReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

func (r *ImageBuildTemplateReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	tpl := &v1.ImageBuildTemplate{}
	if err := r.Get(ctx, req.NamespacedName, tpl); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !tpl.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	orig := tpl.DeepCopy()
	tpl.Status.ObservedGeneration = tpl.Generation
	now := r.now()

	var (
		requeue  time.Duration
		spawn    bool
		trigger  = strings.TrimSpace(tpl.Annotations[naming.AnnotationTrigger])
		schedNow bool
	)

	if trigger != "" && trigger != tpl.Status.LastTriggerNonce {
		spawn = true
	}

	var schedTime time.Time
	if schedExpr := strings.TrimSpace(tpl.Spec.Schedule); schedExpr != "" {
		sched, err := parseCronSchedule(schedExpr)
		if err != nil {
			setBuildCondition(&tpl.Status.Conditions, tpl.Generation, v1.ConditionReady,
				metav1.ConditionFalse, "InvalidSchedule", err.Error())
			return ctrl.Result{}, r.patchStatus(ctx, tpl, orig)
		}
		if !tpl.Spec.Suspend {
			base := tpl.CreationTimestamp.Time
			if tpl.Status.LastScheduleTime != nil && !tpl.Status.LastScheduleTime.IsZero() {
				base = tpl.Status.LastScheduleTime.Time
			}
			nextRun := sched.next(base)
			if !nextRun.IsZero() {
				if !now.Before(nextRun) {
					spawn = true
					schedNow = true
					schedTime = nextRun
					afterNext := sched.next(now)
					if !afterNext.IsZero() {
						requeue = afterNext.Sub(now)
					}
				} else {
					requeue = nextRun.Sub(now)
				}
			}
		}
	}

	if spawn {
		nameTS := now
		if schedNow && !schedTime.IsZero() {
			nameTS = schedTime
		}
		buildName := templateBuildName(tpl.Name, nameTS)
		ib := &v1.ImageBuild{
			ObjectMeta: metav1.ObjectMeta{
				Name:      buildName,
				Namespace: tpl.Namespace,
				Labels: map[string]string{
					naming.LabelTemplate: tpl.Name,
				},
			},
			Spec: *tpl.Spec.Template.DeepCopy(),
		}
		if r.Scheme != nil {
			if err := controllerutil.SetControllerReference(tpl, ib, r.Scheme); err != nil {
				return ctrl.Result{}, err
			}
		}
		if err := r.Create(ctx, ib); err != nil && !apierrors.IsAlreadyExists(err) {
			return ctrl.Result{}, err
		}
		log.Info("Created ImageBuild from ImageBuildTemplate",
			"template", tpl.Name, "namespace", tpl.Namespace, "imagebuild", buildName)
		if r.Recorder != nil {
			r.Recorder.Eventf(tpl, nil, corev1.EventTypeNormal, "BuildTriggered", "Schedule",
				"Created ImageBuild %s", buildName)
		}
		tpl.Status.LastBuildName = buildName
		if trigger != "" {
			tpl.Status.LastTriggerNonce = trigger
		}
		if schedNow {
			ts := metav1.NewTime(now)
			tpl.Status.LastScheduleTime = &ts
		}
	}

	if err := r.pruneHistory(ctx, tpl); err != nil {
		return ctrl.Result{}, err
	}

	setBuildCondition(&tpl.Status.Conditions, tpl.Generation, v1.ConditionReady,
		metav1.ConditionTrue, "Ready", "template reconciled")
	if err := r.patchStatus(ctx, tpl, orig); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

func (r *ImageBuildTemplateReconciler) patchStatus(ctx context.Context, tpl, orig *v1.ImageBuildTemplate) error {
	if equality.Semantic.DeepEqual(orig.Status, tpl.Status) {
		return nil
	}
	base := tpl.DeepCopy()
	base.Status = orig.Status
	return client.IgnoreNotFound(r.Status().Patch(ctx, tpl, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})))
}

func (r *ImageBuildTemplateReconciler) pruneHistory(ctx context.Context, tpl *v1.ImageBuildTemplate) error {
	successLimit := defaultTemplateSuccessHistory
	if tpl.Spec.SuccessfulBuildsHistoryLimit != nil {
		successLimit = int(*tpl.Spec.SuccessfulBuildsHistoryLimit)
	}
	failedLimit := defaultTemplateFailedHistory
	if tpl.Spec.FailedBuildsHistoryLimit != nil {
		failedLimit = int(*tpl.Spec.FailedBuildsHistoryLimit)
	}
	list := &v1.ImageBuildList{}
	if err := r.List(ctx, list,
		client.InNamespace(tpl.Namespace),
		client.MatchingLabels{naming.LabelTemplate: tpl.Name},
	); err != nil {
		return err
	}
	var succeeded, failed []*v1.ImageBuild
	for i := range list.Items {
		ib := &list.Items[i]
		if !ib.DeletionTimestamp.IsZero() {
			continue
		}
		switch ib.Status.Phase {
		case v1.ImageBuildSucceeded:
			succeeded = append(succeeded, ib)
		case v1.ImageBuildFailed:
			failed = append(failed, ib)
		}
	}
	for _, group := range []struct {
		items []*v1.ImageBuild
		limit int
	}{
		{succeeded, successLimit},
		{failed, failedLimit},
	} {
		if len(group.items) <= group.limit {
			continue
		}
		slices.SortFunc(group.items, func(a, b *v1.ImageBuild) int {
			if a.CreationTimestamp.Before(&b.CreationTimestamp) {
				return -1
			}
			if b.CreationTimestamp.Before(&a.CreationTimestamp) {
				return 1
			}
			return strings.Compare(a.Name, b.Name)
		})
		for _, old := range group.items[:len(group.items)-group.limit] {
			if err := client.IgnoreNotFound(r.Delete(ctx, old)); err != nil {
				return err
			}
		}
	}
	return nil
}

func templateBuildName(tplName string, now time.Time) string {
	suffix := fmt.Sprintf("-%d", now.Unix())
	maxPrefix := 63 - len(suffix)
	prefix := tplName
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
	}
	if prefix == "" {
		prefix = "imb"
	}
	return prefix + suffix
}

func imageBuildTemplatePredicate() predicate.Predicate {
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
			return e.ObjectOld.GetAnnotations()[naming.AnnotationTrigger] != e.ObjectNew.GetAnnotations()[naming.AnnotationTrigger]
		},
	}
}

// SetupWithManager registers ImageBuildTemplateReconciler with the manager.
func (r *ImageBuildTemplateReconciler) SetupWithManager(mgr ctrl.Manager) error {
	preds := []predicate.Predicate{imageBuildTemplatePredicate()}
	ownedPreds := []predicate.Predicate{ownedBuildTerminalPredicate()}
	if r.ShardTotal > 1 {
		sp := shardPredicate(r.ShardIndex, r.ShardTotal)
		preds = append(preds, sp)
		ownedPreds = append(ownedPreds, sp)
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1.ImageBuildTemplate{}, builder.WithPredicates(preds...)).
		Owns(&v1.ImageBuild{}, builder.WithPredicates(ownedPreds...)).
		Named("imgbuild-template").
		Complete(r)
}

// ownedBuildTerminalPredicate enqueues the owning ImageBuildTemplate only when
// a child ImageBuild transitions into a terminal phase (for history pruning).
func ownedBuildTerminalPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldB, ok1 := e.ObjectOld.(*v1.ImageBuild)
			newB, ok2 := e.ObjectNew.(*v1.ImageBuild)
			if !ok1 || !ok2 {
				return false
			}
			return !isTerminalPhase(oldB.Status.Phase) && isTerminalPhase(newB.Status.Phase)
		},
	}
}
