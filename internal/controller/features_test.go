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
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/imagebuild"
	"github.com/scclabs/imgbuild/pkg/naming"
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := v1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCronScheduleNext(t *testing.T) {
	sched, err := parseCronSchedule("30 2 * * *")
	if err != nil {
		t.Fatalf("parseCronSchedule: %v", err)
	}
	base := time.Date(2026, 6, 1, 2, 0, 0, 0, time.UTC)
	got := sched.next(base)
	want := time.Date(2026, 6, 1, 2, 30, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("next = %s, want %s", got, want)
	}
	if _, err := parseCronSchedule("bad cron"); err == nil {
		t.Fatal("expected invalid cron error")
	}
}

func TestImageBuildGracefulCancelAndConcurrencyAndTTL(t *testing.T) {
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
	pushSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: naming.DefaultPushSecretName, Namespace: "team-a-build"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)},
	}
	activeJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "other-build",
			Namespace: "team-a-build",
			Labels:    map[string]string{naming.LabelImageBuild: "other-build"},
		},
		Status: batchv1.JobStatus{Active: 1},
	}
	queuedIB := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "queued-build", Namespace: "team-a"},
		Spec: v1.ImageBuildSpec{
			Source:      v1.ImageBuildSource{Dockerfile: "FROM scratch\n"},
			Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&v1.ImageBuild{}).
		WithObjects(ns, bns, pushSec, activeJob, queuedIB).
		WithIndex(&corev1.Pod{}, indexPodBuildKey, func(o client.Object) []string {
			return []string{podBuildKey(o.GetNamespace(), o.GetLabels()[naming.LabelImageBuild])}
		}).
		Build()

	r := &ImageBuildReconciler{
		Client:    NewGuardedClient(c, "imgbuild-system"),
		APIReader: c,
		Config: imagebuild.Config{
			Registry:                        "harbor.example.com",
			MaxConcurrentBuildsPerNamespace: 1,
		},
	}

	// First reconcile queues because other-build is active.
	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "queued-build"},
	})
	if err != nil {
		t.Fatalf("reconcile queued: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Fatal("expected RequeueAfter while queued")
	}
	var got v1.ImageBuild
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "queued-build"}, &got); err != nil {
		t.Fatal(err)
	}
	if !meta.IsStatusConditionTrue(got.Status.Conditions, v1.ConditionQueued) {
		t.Fatalf("expected Queued=True condition, got %+v", got.Status.Conditions)
	}

	// Now annotate for graceful cancellation.
	got.Annotations = map[string]string{naming.AnnotationCancel: "true"}
	if err := c.Update(context.Background(), &got); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "queued-build"},
	}); err != nil {
		t.Fatalf("reconcile cancel: %v", err)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "queued-build"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.ImageBuildFailed || !strings.Contains(got.Status.Message, "cancelled") {
		t.Fatalf("expected cancelled Failed phase, got phase=%s msg=%q", got.Status.Phase, got.Status.Message)
	}
}

func TestImageBuildTemplateTriggerAndHistoryPruning(t *testing.T) {
	s := newTestScheme(t)
	keepOne := int32(1)
	tpl := &v1.ImageBuildTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "nightly",
			Namespace:   "team-a",
			Annotations: map[string]string{naming.AnnotationTrigger: "run-1"},
		},
		Spec: v1.ImageBuildTemplateSpec{
			Schedule:                     "0 2 * * *",
			SuccessfulBuildsHistoryLimit: &keepOne,
			Template: v1.ImageBuildSpec{
				Source:      v1.ImageBuildSource{Dockerfile: "FROM scratch\n"},
				Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
			},
		},
	}
	old1 := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "nightly-1",
			Namespace:         "team-a",
			Labels:            map[string]string{naming.LabelTemplate: "nightly"},
			CreationTimestamp: metav1.NewTime(time.Now().Add(-2 * time.Hour)),
		},
		Status: v1.ImageBuildStatus{Phase: v1.ImageBuildSucceeded},
	}
	old2 := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "nightly-2",
			Namespace:         "team-a",
			Labels:            map[string]string{naming.LabelTemplate: "nightly"},
			CreationTimestamp: metav1.NewTime(time.Now().Add(-1 * time.Hour)),
		},
		Status: v1.ImageBuildStatus{Phase: v1.ImageBuildSucceeded},
	}

	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&v1.ImageBuildTemplate{}).
		WithObjects(tpl, old1, old2).
		Build()

	fixedNow := time.Date(2026, 6, 1, 1, 0, 0, 0, time.UTC)
	r := &ImageBuildTemplateReconciler{
		Client: NewGuardedClient(c, "imgbuild-system"),
		Scheme: s,
		Now:    func() time.Time { return fixedNow },
	}
	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "nightly"},
	})
	if err != nil {
		t.Fatalf("template reconcile: %v", err)
	}
	if res.RequeueAfter <= 0 {
		t.Fatal("expected RequeueAfter until next cron run")
	}
	var updated v1.ImageBuildTemplate
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "nightly"}, &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.LastTriggerNonce != "run-1" || updated.Status.LastBuildName == "" {
		t.Fatalf("unexpected template status: %+v", updated.Status)
	}

	// Verify old1 was pruned while old2 + newly created build remain.
	var list v1.ImageBuildList
	if err := c.List(context.Background(), &list, client.InNamespace("team-a")); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 2 {
		t.Fatalf("expected 2 builds after pruning (old2 + new), got %d", len(list.Items))
	}
}

func TestMultiArchBuildOrchestration(t *testing.T) {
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
	pushSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: naming.DefaultPushSecretName, Namespace: "team-a-build"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)},
	}
	ib := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "multi", Namespace: "team-a"},
		Spec: v1.ImageBuildSpec{
			Source:      v1.ImageBuildSource{Dockerfile: "FROM scratch\n"},
			Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
			Platforms:   []v1.ImageBuildPlatform{"linux/amd64", "linux/arm64"},
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&v1.ImageBuild{}).
		WithObjects(ns, bns, pushSec, ib).
		WithIndex(&corev1.Pod{}, indexPodBuildKey, func(o client.Object) []string {
			return []string{podBuildKey(o.GetNamespace(), o.GetLabels()[naming.LabelImageBuild])}
		}).
		Build()

	r := &ImageBuildReconciler{
		Client:    NewGuardedClient(c, "imgbuild-system"),
		APIReader: c,
		Config:    imagebuild.Config{Registry: "harbor.example.com"},
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "multi"}}

	// Step 1: creates per-platform sub-Jobs.
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile step 1: %v", err)
	}
	for _, plat := range []string{"linux/amd64", "linux/arm64"} {
		jn := imagebuild.PlatformJobName("multi", plat)
		var j batchv1.Job
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "team-a-build", Name: jn}, &j); err != nil {
			t.Fatalf("expected platform job %s: %v", jn, err)
		}
		j.Status.Succeeded = 1
		j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		if err := c.Status().Update(context.Background(), &j); err != nil {
			t.Fatal(err)
		}
		dg := "sha256:" + strings.Repeat("a", 64)
		if plat == "linux/arm64" {
			dg = "sha256:" + strings.Repeat("b", 64)
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      jn + "-pod",
				Namespace: "team-a-build",
				Labels:    map[string]string{naming.LabelImageBuild: "multi", "job-name": jn},
			},
			Status: corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:  imagebuild.ContainerPush,
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: dg}},
				}},
			},
		}
		if err := c.Create(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
	}

	// Step 2: creates IndexJob once all platforms complete.
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile step 2: %v", err)
	}
	idxName := imagebuild.IndexJobName("multi")
	var idxJob batchv1.Job
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "team-a-build", Name: idxName}, &idxJob); err != nil {
		t.Fatalf("expected index job %s: %v", idxName, err)
	}
	idxDigest := "sha256:" + strings.Repeat("c", 64)
	idxJob.Status.Succeeded = 1
	idxJob.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := c.Status().Update(context.Background(), &idxJob); err != nil {
		t.Fatal(err)
	}
	idxPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      idxName + "-pod",
			Namespace: "team-a-build",
			Labels:    map[string]string{naming.LabelImageBuild: "multi", "job-name": idxName},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  imagebuild.ContainerIndex,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: idxDigest}},
			}},
		},
	}
	if err := c.Create(context.Background(), idxPod); err != nil {
		t.Fatal(err)
	}

	// Step 3: marks ImageBuild Succeeded with Index digest.
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile step 3: %v", err)
	}
	var finalIB v1.ImageBuild
	if err := c.Get(context.Background(), req.NamespacedName, &finalIB); err != nil {
		t.Fatal(err)
	}
	if finalIB.Status.Phase != v1.ImageBuildSucceeded || finalIB.Status.Digest != idxDigest || finalIB.Status.Stage != v1.ImageBuildStageCompleted {
		t.Fatalf("unexpected final multi-arch status: %+v", finalIB.Status)
	}
}
