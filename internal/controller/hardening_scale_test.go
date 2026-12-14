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
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/imagebuild"
	"github.com/scclabs/imgbuild/pkg/naming"
)

func TestBug_ProtectedNamespaceSkipsWithZeroWrites(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme(t)
	for _, ns := range []string{"kube-system", "default", "my-operator-ns"} {
		t.Run(ns, func(t *testing.T) {
			ib := &v1.ImageBuild{
				ObjectMeta: metav1.ObjectMeta{Name: "blocked", Namespace: ns},
				Spec: v1.ImageBuildSpec{
					Source:      v1.ImageBuildSource{Dockerfile: "FROM alpine:3.20"},
					Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
				},
			}
			raw := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1.ImageBuild{}).WithObjects(ib).Build()
			r := &ImageBuildReconciler{
				Client:            NewGuardedClient(raw, "my-operator-ns"),
				APIReader:         &failingReader{},
				OperatorNamespace: "my-operator-ns",
				Config:            imagebuild.Config{Registry: "cr.example.com"},
			}
			res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "blocked"}})
			if err != nil || res.RequeueAfter != 0 {
				t.Fatalf("expected clean skip in protected ns %s, got res=%+v err=%v", ns, res, err)
			}
			got := &v1.ImageBuild{}
			if err := raw.Get(ctx, types.NamespacedName{Namespace: ns, Name: "blocked"}, got); err != nil {
				t.Fatal(err)
			}
			if len(got.Finalizers) != 0 || got.Status.Phase != "" {
				t.Fatalf("protected ns ImageBuild must not be modified: finalizers=%v phase=%q", got.Finalizers, got.Status.Phase)
			}
		})
	}
}

func TestBug_ValidationFailureDoesNotAddFinalizer(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme(t)
	longNS := strings.Repeat("a", 58) // 58 + len("-build") = 64 > 63
	ib := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "too-long-ns", Namespace: longNS},
		Spec: v1.ImageBuildSpec{
			Source:      v1.ImageBuildSource{Dockerfile: "FROM alpine:3.20"},
			Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
		},
	}
	raw := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1.ImageBuild{}).WithObjects(ib).Build()
	r := &ImageBuildReconciler{
		Client:    NewGuardedClient(raw, "imgbuild-system"),
		APIReader: &failingReader{},
		Config:    imagebuild.Config{Registry: "cr.example.com"},
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: longNS, Name: "too-long-ns"}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	got := &v1.ImageBuild{}
	if err := raw.Get(ctx, types.NamespacedName{Namespace: longNS, Name: "too-long-ns"}, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.ImageBuildFailed {
		t.Fatalf("expected Failed phase, got %q", got.Status.Phase)
	}
	if controllerutil.ContainsFinalizer(got, naming.FinalizerImageBuild) {
		t.Fatal("validation-failed ImageBuild must not carry finalizer")
	}
}

func TestSecurity_PullSecretNamesExcludesDefaultPushAndJobAuth(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme(t)
	bns := "team-a-build"
	makeSecret := func(name string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: bns,
				Labels:    map[string]string{naming.LabelPullSecret: labelTrue},
			},
			Type: corev1.SecretTypeDockerConfigJson,
		}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		makeSecret("good-pull"),
		makeSecret(naming.DefaultPushSecretName),
		makeSecret("custom-push"),
		makeSecret(naming.JobAuthSecretPrefix+"deadbeef-push"),
		makeSecret(naming.JobAuthSecretPrefix+"deadbeef-pull"),
	).Build()

	r := &ImageBuildReconciler{APIReader: c}
	got, err := r.pullSecretNames(ctx, bns, "custom-push")
	if err != nil {
		t.Fatalf("pullSecretNames: %v", err)
	}
	if len(got) != 1 || got[0] != "good-pull" {
		t.Fatalf("pullSecretNames leaked forbidden secrets: got %v, want [good-pull]", got)
	}
}

func TestBug_ObserveBuildWaitsWhenPodLagsJobComplete(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme(t)
	now := metav1.Now()
	b := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "team-a"},
		Spec: v1.ImageBuildSpec{
			Source:      v1.ImageBuildSource{Dockerfile: "FROM alpine:3.20"},
			Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
		},
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "team-a-build"},
		Status: batchv1.JobStatus{
			Succeeded:      1,
			CompletionTime: &now,
			Conditions: []batchv1.JobCondition{{
				Type:               batchv1.JobComplete,
				Status:             corev1.ConditionTrue,
				LastTransitionTime: now,
			}},
		},
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithIndex(&corev1.Pod{}, indexPodBuildKey, func(o client.Object) []string {
			if n := o.GetLabels()[naming.LabelImageBuild]; n != "" {
				return []string{podBuildKey(o.GetNamespace(), n)}
			}
			return nil
		}).
		Build()
	r := &ImageBuildReconciler{Client: c}
	opts := imagebuild.Options{Name: "app", SourceNamespace: "team-a", Spec: b.Spec, Config: imagebuild.Config{Registry: "cr.example.com"}}

	// Pod missing right after Job completion -> MUST wait digestWait instead of marking Succeeded with empty digest.
	res := r.observeBuild(ctx, b, job, opts)
	if res.RequeueAfter != digestWait {
		t.Fatalf("expected RequeueAfter=%v when pod lags JobComplete, got %v", digestWait, res.RequeueAfter)
	}
	if b.Status.Phase == v1.ImageBuildSucceeded {
		t.Fatal("must not mark Succeeded while waiting for lagging pod")
	}

	// After wait window expires without a pod, it converges to Succeeded cleanly.
	old := metav1.NewTime(time.Now().Add(-time.Minute))
	job.Status.CompletionTime = &old
	job.Status.Conditions[0].LastTransitionTime = old
	res = r.observeBuild(ctx, b, job, opts)
	if res.RequeueAfter != 0 || b.Status.Phase != v1.ImageBuildSucceeded {
		t.Fatalf("expected convergence to Succeeded after wait window, got res=%+v phase=%q", res, b.Status.Phase)
	}
}

func TestPerf_TerminalReconcileTokenExchangeDoesZeroAPICalls(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme(t)
	done := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "finished", Namespace: "team-a"},
		Spec: v1.ImageBuildSpec{
			Source:      v1.ImageBuildSource{Dockerfile: "FROM alpine:3.20"},
			Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
		},
		Status: v1.ImageBuildStatus{Phase: v1.ImageBuildSucceeded},
	}
	raw := fake.NewClientBuilder().WithScheme(scheme).WithObjects(done).Build()
	r := &ImageBuildReconciler{
		// Guard forbids Secret writes too; APIReader fails on ANY uncached read.
		Client:    NewGuardedClient(raw, "imgbuild-system"),
		APIReader: &failingReader{},
		Config: imagebuild.Config{
			Registry:     "cr.example.com",
			PushAuthMode: imagebuild.PushAuthModeTokenExchange,
		},
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "finished"}}); err != nil {
		t.Fatalf("steady-state terminal reconcile must perform 0 API calls, got err: %v", err)
	}
}

func TestPerf_EventDrivenQueueWakeup(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	r := &ImageBuildReconciler{
		Client: c,
		Config: imagebuild.Config{MaxConcurrentBuilds: 1},
	}
	wakeCh := r.ensureWakeChannel()

	if blocked, _, err := r.tryAcquireConcurrencySlot(ctx, "ns-a-build", "b1"); err != nil || blocked {
		t.Fatalf("b1 acquire: blocked=%v err=%v", blocked, err)
	}
	if blocked, _, err := r.tryAcquireConcurrencySlot(ctx, "ns-b-build", "b2"); err != nil || !blocked {
		t.Fatalf("b2 expected queued: blocked=%v err=%v", blocked, err)
	}
	r.releaseConcurrencySlot("ns-a-build", "b1")

	select {
	case ev := <-wakeCh:
		if ev.Object.GetNamespace() != "ns-b" || ev.Object.GetName() != "b2" {
			t.Fatalf("unexpected wakeup target: %s/%s", ev.Object.GetNamespace(), ev.Object.GetName())
		}
	default:
		t.Fatal("expected immediate GenericEvent wakeup on slot release")
	}
}

func TestScale_ShardedCacheStripsForeignObjects(t *testing.T) {
	// Pick two namespaces guaranteed to land on different shards with shardTotal=2.
	var ownNS, foreignNS string
	for i := range 100 {
		ns := fmt.Sprintf("tenant-%d", i)
		if inShard(ns, 0, 2) && ownNS == "" {
			ownNS = ns
		} else if !inShard(ns, 0, 2) && foreignNS == "" {
			foreignNS = ns
		}
		if ownNS != "" && foreignNS != "" {
			break
		}
	}
	opts := CacheOptionsForShard(0, 2)
	var ibTransform, podTransform, jobTransform, npTransform func(any) (any, error)
	for obj, byObj := range opts.ByObject {
		switch obj.(type) {
		case *v1.ImageBuild:
			ibTransform = byObj.Transform
		case *corev1.Pod:
			podTransform = byObj.Transform
		case *batchv1.Job:
			jobTransform = byObj.Transform
		case *networkingv1.NetworkPolicy:
			npTransform = byObj.Transform
		}
	}

	// ImageBuild
	ownIB := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "b1", Namespace: ownNS, Labels: map[string]string{"k": "v"}},
		Spec:       v1.ImageBuildSpec{Source: v1.ImageBuildSource{Dockerfile: "FROM alpine"}},
	}
	foreignIB := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "b2", Namespace: foreignNS, Labels: map[string]string{"k": "v"}},
		Spec:       v1.ImageBuildSpec{Source: v1.ImageBuildSource{Dockerfile: strings.Repeat("A", 4096)}},
	}
	gotOwn, err := ibTransform(ownIB)
	if err != nil || gotOwn.(*v1.ImageBuild).Spec.Source.Dockerfile == "" {
		t.Fatalf("local shard ImageBuild should preserve Spec: %v", err)
	}
	gotForeign, err := ibTransform(foreignIB)
	if err != nil {
		t.Fatal(err)
	}
	fib := gotForeign.(*v1.ImageBuild)
	if fib.Spec.Source.Dockerfile != "" || len(fib.Labels) != 0 {
		t.Fatalf("foreign shard ImageBuild was not stripped: spec=%+v labels=%v", fib.Spec, fib.Labels)
	}

	// Pod & Job & NetworkPolicy
	fpod, err := podTransform(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: naming.BuildNamespace(foreignNS), Labels: map[string]string{naming.LabelImageBuild: "b2"}},
		Spec:       corev1.PodSpec{NodeName: "node-1"},
	})
	if err != nil || fpod.(*corev1.Pod).Spec.NodeName != "" || len(fpod.(*corev1.Pod).Labels) != 0 {
		t.Fatalf("foreign shard Pod was not stripped: %+v err=%v", fpod, err)
	}

	fjob, err := jobTransform(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "j1", Namespace: naming.BuildNamespace(foreignNS), Labels: map[string]string{naming.LabelImageBuild: "b2"}},
		Status:     batchv1.JobStatus{Active: 1},
	})
	if err != nil || fjob.(*batchv1.Job).Status.Active != 0 || len(fjob.(*batchv1.Job).Labels) != 0 {
		t.Fatalf("foreign shard Job was not stripped: %+v err=%v", fjob, err)
	}

	fnp, err := npTransform(&networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "np1", Namespace: naming.BuildNamespace(foreignNS)},
		Spec:       networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}},
	})
	if err != nil || len(fnp.(*networkingv1.NetworkPolicy).Spec.PolicyTypes) != 0 {
		t.Fatalf("foreign shard NetworkPolicy was not stripped: %+v err=%v", fnp, err)
	}
}

func BenchmarkConcurrencySlot10KActive(b *testing.B) {
	c := fake.NewClientBuilder().WithScheme(testScheme(b)).Build()
	r := &ImageBuildReconciler{
		Client:       c,
		Config:       imagebuild.Config{MaxConcurrentBuilds: 20000, MaxConcurrentBuildsPerNamespace: 50},
		activeSeeded: true,
		activeBuilds: make(map[string]string, 10000),
		activeByNS:   make(map[string]int, 1000),
	}
	for i := range 10000 {
		bns := fmt.Sprintf("tenant-%04d-build", i%1000)
		key := fmt.Sprintf("%s/build-%05d", bns, i)
		r.activeBuilds[key] = bns
		r.activeByNS[bns]++
	}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		bns := fmt.Sprintf("tenant-%04d-build", i%1000)
		name := fmt.Sprintf("bench-%d", i)
		if blocked, _, err := r.tryAcquireConcurrencySlot(ctx, bns, name); err != nil || blocked {
			b.Fatalf("acquire failed: blocked=%v err=%v", blocked, err)
		}
		r.releaseConcurrencySlot(bns, name)
	}
}
