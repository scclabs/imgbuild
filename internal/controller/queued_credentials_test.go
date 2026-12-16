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
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/imagebuild"
	"github.com/scclabs/imgbuild/pkg/naming"
)

// A build that is waiting for its push Secret must not report that a build
// slot was acquired: the Queued condition is only set once prerequisites pass.
func TestImageBuildMissingPushSecretDoesNotReportScheduled(t *testing.T) {
	s := newTestScheme(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}}
	bns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "team-a-build",
		Labels: map[string]string{
			naming.LabelManagedBy:       naming.ManagedBy,
			naming.LabelSourceNamespace: "team-a",
			podSecurityEnforce:          imagebuild.PodSecurityLevel,
		},
	}}
	ib := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "no-secret", Namespace: "team-a"},
		Spec: v1.ImageBuildSpec{
			Source:      v1.ImageBuildSource{Dockerfile: "FROM scratch\n"},
			Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
		},
	}
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&v1.ImageBuild{}).
		WithObjects(ns, bns, ib).
		WithIndex(&corev1.Pod{}, indexPodBuildKey, func(o client.Object) []string {
			return []string{podBuildKey(o.GetNamespace(), o.GetLabels()[naming.LabelImageBuild])}
		}).
		Build()
	r := &ImageBuildReconciler{
		Client:    NewGuardedClient(c, "imgbuild-system"),
		APIReader: c,
		Config: imagebuild.Config{
			Registry:                        "harbor.example.com",
			MaxConcurrentBuildsPerNamespace: 4,
		},
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "no-secret"},
	}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var got v1.ImageBuild
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "no-secret"}, &got); err != nil {
		t.Fatal(err)
	}
	if cond := meta.FindStatusCondition(got.Status.Conditions, v1.ConditionQueued); cond != nil && cond.Reason == "Scheduled" {
		t.Fatalf("expected no Scheduled Queued condition while push Secret is missing, got %+v", cond)
	}
	if cred := meta.FindStatusCondition(got.Status.Conditions, v1.ConditionCredentialsReady); cred == nil || cred.Status != metav1.ConditionFalse {
		t.Fatalf("expected CredentialsReady=False, got %+v", cred)
	}
}
