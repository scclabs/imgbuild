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
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/imagebuild"
	"github.com/scclabs/imgbuild/pkg/naming"
)

// BenchmarkReconcileTerminalBuild measures the steady-state cost of a resync
// over finished builds: a cache read and nothing else.
func BenchmarkReconcileTerminalBuild(b *testing.B) {
	for _, n := range []int{100, 10000} {
		b.Run(fmt.Sprintf("builds=%d", n), func(b *testing.B) {
			c := fake.NewClientBuilder().WithScheme(testScheme(b)).WithObjects(terminalBuilds(n)...).Build()
			r := &ImageBuildReconciler{Client: c, APIReader: &failingReader{}}
			req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "b1"}}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := r.Reconcile(context.Background(), req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkCacheTransformPod measures the per-event cost of trimming a build pod for the cache.
func BenchmarkCacheTransformPod(b *testing.B) {
	job, err := imagebuild.Job(imagebuild.Options{
		Name: "app", SourceNamespace: "team-a", PushSecretName: naming.DefaultPushSecretName,
		Spec: v1.ImageBuildSpec{
			Source:      v1.ImageBuildSource{Dockerfile: "FROM alpine\nRUN echo hi\n"},
			Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
		},
		Config: imagebuild.Config{Registry: "r.example.com"},
	})
	if err != nil {
		b.Fatal(err)
	}
	template := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app-x", Namespace: "team-a-build", Labels: job.Spec.Template.Labels,
			Annotations: job.Spec.Template.Annotations},
		Spec: job.Spec.Template.Spec,
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := transformPod(template.DeepCopy()); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPodPredicate measures the filter that drops routine pod updates.
func BenchmarkPodPredicate(b *testing.B) {
	pred := podPredicate()
	oldPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Labels: map[string]string{naming.LabelImageBuild: "b"}}}
	newPod := oldPod.DeepCopy()
	newPod.Status.Phase = corev1.PodRunning
	ev := event.UpdateEvent{ObjectOld: oldPod, ObjectNew: newPod}
	b.ReportAllocs()
	for b.Loop() {
		if pred.Update(ev) {
			b.Fatal("routine update passed the predicate")
		}
	}
}
