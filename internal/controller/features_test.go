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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

func TestImageBuildExternalImageCopyAndStatusMetadata(t *testing.T) {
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
	srcSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ngc-creds",
			Namespace: "team-a-build",
			Labels:    map[string]string{naming.LabelSourceSecret: "true"},
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"nvcr.io":{"auth":"dTp0"}}}`)},
	}
	ib := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "import-img", Namespace: "team-a"},
		Spec: v1.ImageBuildSpec{
			Source: v1.ImageBuildSource{
				Image: &v1.ImageSource{
					Ref:                  "nvcr.io/nvidia/pytorch:24.08-py3",
					CredentialsSecretRef: "ngc-creds",
					PreserveAllPlatforms: true,
				},
			},
			Destination: v1.ImageBuildDestination{Repository: "base/pytorch", Tags: []v1.ImageBuildTag{"24.08"}},
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&v1.ImageBuild{}).
		WithObjects(ns, bns, pushSec, srcSec, ib).
		WithIndex(&corev1.Pod{}, indexPodBuildKey, func(o client.Object) []string {
			return []string{podBuildKey(o.GetNamespace(), o.GetLabels()[naming.LabelImageBuild])}
		}).
		Build()

	r := &ImageBuildReconciler{
		Client:    NewGuardedClient(c, "imgbuild-system"),
		APIReader: c,
		Config:    imagebuild.Config{Registry: "harbor.example.com"},
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "import-img"}}

	// Step 1: creates copy Job.
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile step 1: %v", err)
	}
	var j batchv1.Job
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "team-a-build", Name: "import-img"}, &j); err != nil {
		t.Fatalf("expected copy Job: %v", err)
	}
	if len(j.Spec.Template.Spec.Containers) != 1 || j.Spec.Template.Spec.Containers[0].Name != imagebuild.ContainerCopy {
		t.Fatalf("expected single copy container, got %+v", j.Spec.Template.Spec.Containers)
	}

	// Step 2: simulate copy Job completion with structured JSON termination payload.
	wantDigest := "sha256:" + strings.Repeat("d", 64)
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(12 * time.Second)
	j.Status.Succeeded = 1
	j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := c.Status().Update(context.Background(), &j); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "import-img-pod",
			Namespace: "team-a-build",
			Labels:    map[string]string{naming.LabelImageBuild: "import-img", "job-name": "import-img"},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: imagebuild.ContainerCopy,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					ExitCode:   0,
					StartedAt:  metav1.NewTime(t0),
					FinishedAt: metav1.NewTime(t1),
					Message:    `{"digest":"` + wantDigest + `","sizeBytes":2048,"layerCount":2,"warnings":["sample advisory"]}`,
				}},
			}},
		},
	}
	if err := c.Create(context.Background(), pod); err != nil {
		t.Fatal(err)
	}

	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile step 2: %v", err)
	}
	var finalIB v1.ImageBuild
	if err := c.Get(context.Background(), req.NamespacedName, &finalIB); err != nil {
		t.Fatal(err)
	}
	if finalIB.Status.Phase != v1.ImageBuildSucceeded || finalIB.Status.Digest != wantDigest ||
		finalIB.Status.SizeBytes != 2048 || finalIB.Status.LayerCount != 2 ||
		len(finalIB.Status.Warnings) != 1 || finalIB.Status.StageDurations["copy"] != "12s" {
		t.Fatalf("unexpected final status: %+v", finalIB.Status)
	}
	ready := meta.FindStatusCondition(finalIB.Status.Conditions, v1.ConditionReady)
	if ready == nil || ready.Message != "image imported and pushed successfully" {
		t.Fatalf("expected copy Ready message to say imported, got %+v", ready)
	}
}

func TestImageBuildCachePVCExistsCheck(t *testing.T) {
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
		ObjectMeta: metav1.ObjectMeta{Name: "no-pvc-build", Namespace: "team-a"},
		Spec: v1.ImageBuildSpec{
			Source:      v1.ImageBuildSource{Dockerfile: "FROM scratch\n"},
			Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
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
		Config:    imagebuild.Config{Registry: "harbor.example.com", CacheClaimName: "imgbuild-cache"},
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "no-pvc-build"},
	}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var j batchv1.Job
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "team-a-build", Name: "no-pvc-build"}, &j); err != nil {
		t.Fatal(err)
	}
	for _, v := range j.Spec.Template.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			t.Fatalf("missing cache PVC must not be mounted: %+v", v)
		}
	}
}

func TestFailedBuildSetsCompletionTimeAndRespectsTTLAndGuardBlocksUnstructured(t *testing.T) {
	s := newTestScheme(t)
	createdAt := metav1.NewTime(time.Now().Add(-2 * time.Hour))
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
		ObjectMeta: metav1.ObjectMeta{
			Name:              "failed-ttl-build",
			Namespace:         "team-a",
			CreationTimestamp: createdAt,
		},
		Spec: v1.ImageBuildSpec{
			Source:      v1.ImageBuildSource{Dockerfile: "FROM scratch\n"},
			Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
		},
	}
	failedJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "failed-ttl-build",
			Namespace: "team-a-build",
			Labels:    map[string]string{naming.LabelImageBuild: "failed-ttl-build"},
		},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{{
				Type:    batchv1.JobFailed,
				Status:  corev1.ConditionTrue,
				Reason:  "BackoffLimitExceeded",
				Message: "Job has reached the specified backoff limit",
			}},
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&v1.ImageBuild{}).
		WithObjects(ns, bns, pushSec, ib, failedJob).
		WithIndex(&corev1.Pod{}, indexPodBuildKey, func(o client.Object) []string {
			return []string{podBuildKey(o.GetNamespace(), o.GetLabels()[naming.LabelImageBuild])}
		}).
		Build()

	guarded := NewGuardedClient(c, "imgbuild-system")
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("v1")
	u.SetKind("Secret")
	u.SetNamespace("team-a-build")
	u.SetName("sneaky")
	if err := guarded.Create(context.Background(), u); err == nil {
		t.Fatal("expected guardedClient to block unstructured Secret write")
	}

	r := &ImageBuildReconciler{
		Client:    guarded,
		APIReader: c,
		Config:    imagebuild.Config{Registry: "harbor.example.com", CompletedBuildTTL: time.Hour},
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "failed-ttl-build"}}

	// First reconcile transitions ImageBuild to Failed with a non-nil CompletionTime.
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile failed build: %v", err)
	}
	var got v1.ImageBuild
	if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.ImageBuildFailed || got.Status.CompletionTime == nil {
		t.Fatalf("expected Failed phase with non-nil CompletionTime, got %+v", got.Status)
	}

	// Second reconcile must NOT immediately delete the failed build despite CreationTimestamp being 2h old.
	res, err := r.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatalf("reconcile terminal TTL check: %v", err)
	}
	if res.RequeueAfter <= 0 {
		t.Fatalf("expected positive RequeueAfter before CompletedBuildTTL expires, got %v", res.RequeueAfter)
	}
	if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatalf("failed build was prematurely deleted before CompletedBuildTTL: %v", err)
	}
}
