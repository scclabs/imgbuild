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
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/imagebuild"
	"github.com/scclabs/imgbuild/pkg/naming"
)

const testDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func testScheme(tb testing.TB) *k8sruntime.Scheme {
	tb.Helper()
	s := k8sruntime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		tb.Fatal(err)
	}
	if err := v1.AddToScheme(s); err != nil {
		tb.Fatal(err)
	}
	return s
}

// failingReader fails every read, proving a code path never reaches the API server directly.
type failingReader struct{ calls atomic.Int64 }

func (f *failingReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	f.calls.Add(1)
	return errors.New("unexpected live read")
}

func (f *failingReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	f.calls.Add(1)
	return errors.New("unexpected live list")
}

func TestGuardedClientRefusesWritesOutsideBuildNamespaces(t *testing.T) {
	c := NewGuardedClient(fake.NewClientBuilder().WithScheme(testScheme(t)).Build(), "imgbuild-build")
	ctx := context.Background()
	refused := []client.Object{
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default"}},
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "team-a"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "-build"}},
		// The operator namespace is protected even when it is named like a build namespace.
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "imgbuild-build"}},
	}
	for _, o := range refused {
		if err := c.Create(ctx, o); !errors.Is(err, ErrWriteOutsideBuildNamespace) {
			t.Errorf("Create(%T %s/%s) = %v, want refused", o, o.GetNamespace(), o.GetName(), err)
		}
		if err := c.Delete(ctx, o); !errors.Is(err, ErrWriteOutsideBuildNamespace) {
			t.Errorf("Delete(%T %s/%s) = %v, want refused", o, o.GetNamespace(), o.GetName(), err)
		}
	}
	allowed := []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a-build"}},
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "team-a-build"}},
		&v1.ImageBuild{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "team-a"}},
	}
	for _, o := range allowed {
		if err := c.Create(ctx, o); err != nil {
			t.Errorf("Create(%T %s/%s) = %v", o, o.GetNamespace(), o.GetName(), err)
		}
	}
}

func TestCacheTransforms(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "b1-pod", Namespace: "proj-build",
			Labels:        map[string]string{naming.LabelImageBuild: "b1"},
			Annotations:   map[string]string{naming.AnnotationDockerfile: strings.Repeat("x", 1000)},
			ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubelet"}},
		},
		Spec: corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: "push", Image: "img"}}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: "push", Image: "img",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: testDigest}},
		}}},
	}
	got, _ := transformPod(pod)
	p := got.(*corev1.Pod)
	if p.Annotations != nil || len(p.ManagedFields) != 0 || len(p.Spec.Containers) != 0 || p.Status.ContainerStatuses[0].Image != "" {
		t.Fatalf("pod not stripped: %+v", p)
	}
	if p.Spec.NodeName != "node-1" || p.Status.ContainerStatuses[0].State.Terminated.Message != testDigest {
		t.Fatalf("pod lost needed fields: %+v", p)
	}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "b1", ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "c"}}},
		Spec:       batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{NodeName: "n"}}},
		Status:     batchv1.JobStatus{Active: 1},
	}
	got, _ = transformJob(job)
	if j := got.(*batchv1.Job); j.Spec.Template.Spec.NodeName != "" || j.Status.Active != 1 {
		t.Fatalf("job transform: %+v", j)
	}

	ib := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "b1", Annotations: map[string]string{lastAppliedAnnotation: "{}", "keep": "1"}},
		Spec:       v1.ImageBuildSpec{Source: v1.ImageBuildSource{Dockerfile: "FROM a", Script: "echo"}},
	}
	got, _ = transformImageBuild(ib.DeepCopy())
	if b := got.(*v1.ImageBuild); b.Spec.Source.Dockerfile == "" || b.Annotations[lastAppliedAnnotation] != "" || b.Annotations["keep"] != "1" {
		t.Fatalf("active ImageBuild transform: %+v", b)
	}
	ib.Status.Phase = v1.ImageBuildSucceeded
	got, _ = transformImageBuild(ib)
	if b := got.(*v1.ImageBuild); b.Spec.Source.Dockerfile != "" || b.Spec.Source.Script != "" {
		t.Fatalf("terminal ImageBuild keeps its Dockerfile: %+v", b.Spec.Source)
	}
}

func TestPredicatesFilterNoise(t *testing.T) {
	ibPred := imageBuildPredicate()
	ib1 := &v1.ImageBuild{ObjectMeta: metav1.ObjectMeta{Name: "b1", Generation: 1}}
	ib2 := ib1.DeepCopy()
	ib2.Status.Phase = v1.ImageBuildPending
	if ibPred.Update(event.UpdateEvent{ObjectOld: ib1, ObjectNew: ib2}) {
		t.Fatal("status-only ImageBuild update triggered a reconcile")
	}
	ib3 := ib2.DeepCopy()
	now := metav1.Now()
	ib3.DeletionTimestamp = &now
	if !ibPred.Update(event.UpdateEvent{ObjectOld: ib2, ObjectNew: ib3}) {
		t.Fatal("deletion did not trigger a reconcile")
	}

	pPred := podPredicate()
	p1 := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1", Labels: map[string]string{naming.LabelImageBuild: "b1"}}}
	p2 := p1.DeepCopy()
	p2.Status.Phase = corev1.PodRunning
	if pPred.Update(event.UpdateEvent{ObjectOld: p1, ObjectNew: p2}) {
		t.Fatal("routine pod update triggered a reconcile")
	}
	p3 := p2.DeepCopy()
	p3.Status.InitContainerStatuses = []corev1.ContainerStatus{{
		Name: imagebuild.ContainerClone, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 128}},
	}}
	if !pPred.Update(event.UpdateEvent{ObjectOld: p2, ObjectNew: p3}) {
		t.Fatal("clone exit did not trigger a reconcile")
	}
	p4 := p3.DeepCopy()
	p4.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: imagebuild.ContainerPush, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull"}},
	}}
	if !pPred.Update(event.UpdateEvent{ObjectOld: p3, ObjectNew: p4}) {
		t.Fatal("start problem did not trigger a reconcile")
	}
}

func TestFailureDetailNamesFirstFailedContainer(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{
		InitContainerStatuses: []corev1.ContainerStatus{
			{Name: "clone", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
			{Name: "build", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: 1, Message: strings.Repeat("x", 4000) + "RUN failed: exit 2",
			}}},
		},
	}}
	got := failureDetail(pod)
	if !strings.HasPrefix(got, "the build container exited with code 1: ...") || !strings.HasSuffix(got, "RUN failed: exit 2") {
		t.Fatalf("failureDetail() = %q", got)
	}
	if len(got) > maxMessageBytes {
		t.Fatalf("failureDetail() is %d bytes", len(got))
	}
}

func TestNetworkPolicyRender(t *testing.T) {
	np := NetworkPolicyConfig{DeniedCIDRs: DefaultDeniedCIDRs}.NetworkPolicy("team-a", "team-a-build")
	if np.Namespace != "team-a-build" || len(np.Spec.Ingress) != 0 || len(np.Spec.PolicyTypes) != 2 {
		t.Fatalf("policy = %+v", np)
	}
	peers := np.Spec.Egress[1].To
	// Default policy must NOT allow arbitrary in-cluster pods (no empty NamespaceSelector).
	if len(peers) != 2 || peers[0].IPBlock == nil || peers[0].IPBlock.Except[0] != "169.254.0.0/16" ||
		peers[1].IPBlock == nil || peers[1].IPBlock.Except[0] != "fe80::/10" {
		t.Fatalf("default egress = %+v", peers)
	}

	npAllowed := NetworkPolicyConfig{
		DeniedCIDRs:       DefaultDeniedCIDRs,
		AllowedNamespaces: []string{"registry", "registry", "mirror-ns"},
	}.NetworkPolicy("team-a", "team-a-build")
	allowedPeers := npAllowed.Spec.Egress[1].To
	if len(allowedPeers) != 4 ||
		allowedPeers[0].NamespaceSelector == nil ||
		allowedPeers[0].NamespaceSelector.MatchLabels[corev1.LabelMetadataName] != "mirror-ns" ||
		allowedPeers[1].NamespaceSelector.MatchLabels[corev1.LabelMetadataName] != "registry" {
		t.Fatalf("allowedNamespaces egress = %+v", allowedPeers)
	}
}

func terminalBuilds(n int) []client.Object {
	objs := make([]client.Object, 0, n)
	for i := range n {
		objs = append(objs, &v1.ImageBuild{
			ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("b%d", i), Namespace: "team-a",
			},
			Spec:   v1.ImageBuildSpec{Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}}},
			Status: v1.ImageBuildStatus{Phase: v1.ImageBuildSucceeded, Digest: testDigest},
		})
	}
	return objs
}

// TestTerminalReconcileIsFree checks the hot path of a cluster with many
// finished builds: reconciling one reads only the cache and writes nothing.
func TestTerminalReconcileIsFree(t *testing.T) {
	var writes atomic.Int64
	count := func(context.Context, client.WithWatch, client.Object, ...any) { writes.Add(1) }
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(terminalBuilds(3)...).
		WithStatusSubresource(&v1.ImageBuild{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, o client.Object, _ ...client.CreateOption) error {
				count(ctx, c, o)
				return nil
			},
			Patch: func(ctx context.Context, c client.WithWatch, o client.Object, _ client.Patch, _ ...client.PatchOption) error {
				count(ctx, c, o)
				return nil
			},
			Delete: func(ctx context.Context, c client.WithWatch, o client.Object, _ ...client.DeleteOption) error {
				count(ctx, c, o)
				return nil
			},
		}).Build()
	reader := &failingReader{}
	r := &ImageBuildReconciler{Client: c, APIReader: reader, Config: imagebuild.Config{Registry: "r.example.com"}}
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "b1"}})
	if err != nil || res.RequeueAfter != 0 {
		t.Fatalf("Reconcile() = %+v, %v", res, err)
	}
	if reader.calls.Load() != 0 || writes.Load() != 0 {
		t.Fatalf("terminal reconcile made %d live reads and %d writes", reader.calls.Load(), writes.Load())
	}
}

// TestSucceededBuildDeletesItsJob checks the success path collects the Job
// right away and removes the finalizer unless the build asks to retain it.
func TestSucceededBuildDeletesItsJob(t *testing.T) {
	for _, retain := range []bool{false, true} {
		b := terminalBuilds(1)[0].(*v1.ImageBuild)
		b.Finalizers = []string{naming.FinalizerImageBuild}
		if retain {
			b.Annotations = map[string]string{naming.AnnotationRetainJob: "true"}
		}
		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: b.Name, Namespace: "team-a-build"}}
		c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(b, job).Build()
		r := &ImageBuildReconciler{Client: NewGuardedClient(c, ""), APIReader: &failingReader{}}
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(b)}); err != nil {
			t.Fatal(err)
		}
		err := c.Get(context.Background(), client.ObjectKeyFromObject(job), &batchv1.Job{})
		if exists := err == nil; exists != retain {
			t.Errorf("retain=%t: Job exists=%t", retain, exists)
		}
		updated := &v1.ImageBuild{}
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(b), updated); err != nil {
			t.Fatal(err)
		}
		if hasFin := len(updated.Finalizers) > 0; hasFin != retain {
			t.Errorf("retain=%t: hasFinalizer=%t, want %t", retain, hasFin, retain)
		}
	}
}

func TestEnsureNetworkPolicyIsIdempotent(t *testing.T) {
	var patches atomic.Int64
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
			patches.Add(1)
			return c.Patch(ctx, o, p, opts...)
		},
	}).Build()
	r := &ImageBuildReconciler{Client: c, NetworkPolicy: &NetworkPolicyConfig{DeniedCIDRs: DefaultDeniedCIDRs}}
	for range 3 {
		if err := r.ensureNetworkPolicy(context.Background(), "team-a", "team-a-build"); err != nil {
			t.Fatal(err)
		}
	}
	np := &networkingv1.NetworkPolicy{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "team-a-build", Name: NetworkPolicyName}, np); err != nil {
		t.Fatal(err)
	}
	if patches.Load() != 0 {
		t.Fatalf("unchanged NetworkPolicy was patched %d times", patches.Load())
	}
}

func TestObserveBuildDoesNotRegressFromRunningToPending(t *testing.T) {
	b := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "b1", Namespace: "team-a"},
		Spec: v1.ImageBuildSpec{
			Source:      v1.ImageBuildSource{Dockerfile: "FROM alpine:3.20\n"},
			Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
		},
		Status: v1.ImageBuildStatus{Phase: v1.ImageBuildRunning},
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "b1", Namespace: "team-a-build"},
		Status:     batchv1.JobStatus{Active: 0, Succeeded: 0},
	}
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	r := &ImageBuildReconciler{Client: c}
	opts := imagebuild.Options{
		Name:            "b1",
		SourceNamespace: "team-a",
		Spec:            b.Spec,
		Config:          imagebuild.Config{Registry: "reg.example.com"},
	}
	_ = r.observeBuild(context.Background(), b, job, opts)
	if b.Status.Phase != v1.ImageBuildRunning {
		t.Fatalf("Phase = %q, want %q", b.Status.Phase, v1.ImageBuildRunning)
	}
}

func TestEnsureBuildNamespaceDoesNotAdoptUserNamespace(t *testing.T) {
	userNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a-build"}}
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(userNS).Build()
	r := &ImageBuildReconciler{Client: NewGuardedClient(c, "")}
	if err := r.ensureBuildNamespace(context.Background(), "team-a", "team-a-build"); err != nil {
		t.Fatal(err)
	}
	got := &corev1.Namespace{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "team-a-build"}, got); err != nil {
		t.Fatal(err)
	}
	if got.Labels[podSecurityEnforce] != imagebuild.PodSecurityLevel {
		t.Fatalf("PSS label = %q, want %q", got.Labels[podSecurityEnforce], imagebuild.PodSecurityLevel)
	}
	if got.Labels[naming.LabelManagedBy] != "" {
		t.Fatalf("user-created namespace was adopted with managed-by=%q", got.Labels[naming.LabelManagedBy])
	}
}

func TestGuardedClientBlocksDeleteAllOfAndForeignStatus(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	g := NewGuardedClient(c, "imgbuild-system")
	if err := g.DeleteAllOf(context.Background(), &batchv1.Job{}, client.InNamespace("team-a-build")); !errors.Is(err, ErrWriteOutsideBuildNamespace) {
		t.Fatalf("DeleteAllOf err = %v, want ErrWriteOutsideBuildNamespace", err)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"}}
	if err := g.Status().Update(context.Background(), pod); !errors.Is(err, ErrWriteOutsideBuildNamespace) {
		t.Fatalf("Status().Update(default pod) err = %v, want ErrWriteOutsideBuildNamespace", err)
	}
}

func TestTruncateAndTailPreserveValidUTF8(t *testing.T) {
	s := strings.Repeat("中文日志错误", 10)
	tr := truncate(s, 10)
	if !utf8.ValidString(tr) {
		t.Fatalf("truncate produced invalid UTF-8: %q", tr)
	}
	tl := tail(s, 10)
	if !utf8.ValidString(tl) {
		t.Fatalf("tail produced invalid UTF-8: %q", tl)
	}
}

func TestCompletionRefTimeDoesNotLoopWhenConditionNil(t *testing.T) {
	past := metav1.NewTime(time.Now().Add(-time.Minute))
	b := &v1.ImageBuild{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: past}}
	job := &batchv1.Job{Status: batchv1.JobStatus{Succeeded: 1}}
	ref := completionRefTime(nil, job, b)
	if time.Since(ref) < 30*time.Second {
		t.Fatalf("completionRefTime = %v, expected past time to prevent infinite requeue", ref)
	}
}

func TestWaitBackoffGrowsAndCaps(t *testing.T) {
	if d := waitBackoff(time.Now().Add(-10 * time.Second)); d != waitInterval {
		t.Fatalf("age 10s backoff = %v, want %v", d, waitInterval)
	}
	if d := waitBackoff(time.Now().Add(-2 * time.Minute)); d != 30*time.Second {
		t.Fatalf("age 2m backoff = %v, want 30s", d)
	}
	if d := waitBackoff(time.Now().Add(-time.Hour)); d != maxWaitInterval {
		t.Fatalf("age 1h backoff = %v, want %v", d, maxWaitInterval)
	}
}

func TestInShardPartitionsNamespaces(t *testing.T) {
	if !inShard("any", 0, 0) || !inShard("any", 0, 1) {
		t.Fatal("disabled sharding must accept all namespaces")
	}
	seen := 0
	for i := range 3 {
		if inShard("team-a", i, 3) {
			seen++
		}
	}
	if seen != 1 {
		t.Fatalf("namespace matched %d shards out of 3, want 1", seen)
	}
}

func TestSecurity_NetworkPolicyBlocksPrivateCIDRsAndRestrictsDNS(t *testing.T) {
	cfg := NetworkPolicyConfig{DeniedCIDRs: DefaultDeniedCIDRs}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultDeniedCIDRs must validate: %v", err)
	}
	if err := (NetworkPolicyConfig{DeniedCIDRs: []string{"not-a-cidr"}}).Validate(); err == nil {
		t.Fatal("invalid CIDR must fail Validate")
	}
	np := cfg.NetworkPolicy("team-a", "team-a-build")
	if len(np.Spec.Egress) != 2 {
		t.Fatalf("egress rules = %d, want 2", len(np.Spec.Egress))
	}
	// Rule 0: DNS port 53 (UDP/TCP) must be allowed without `to` so NodeLocal DNSCache works on Cilium.
	if len(np.Spec.Egress[0].Ports) != 2 || len(np.Spec.Egress[0].To) != 0 {
		t.Fatalf("DNS egress rule unexpected: %+v", np.Spec.Egress[0])
	}
	// Rule 1: IPBlock 0.0.0.0/0 must exclude RFC1918 + link-local.
	var v4Except []string
	for _, peer := range np.Spec.Egress[1].To {
		if peer.IPBlock != nil && peer.IPBlock.CIDR == "0.0.0.0/0" {
			v4Except = peer.IPBlock.Except
		}
	}
	for _, mustDeny := range []string{"169.254.0.0/16", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"} {
		if !slices.Contains(v4Except, mustDeny) {
			t.Fatalf("NetworkPolicy 0.0.0.0/0 Except %v missing %s", v4Except, mustDeny)
		}
	}
}

func TestBug_CronImpossibleDateAndVixieOR(t *testing.T) {
	if _, err := parseCronSchedule("0 0 31 2 *"); err == nil {
		t.Fatal("expected Feb 31 cron schedule to be rejected")
	}
	// Standard Vixie cron: when both DOM (15) and DOW (Mon=1) are restricted, EITHER matches.
	sched, err := parseCronSchedule("0 0 15 * 1")
	if err != nil {
		t.Fatalf("parseCronSchedule: %v", err)
	}
	// 2026-01-04 is Sunday; next match must be Monday 2026-01-05 (DOW=1), NOT waiting for 15th.
	got := sched.next(time.Date(2026, 1, 4, 12, 0, 0, 0, time.UTC))
	want := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("Vixie OR next = %v, want %v", got, want)
	}
}

func TestBug_ConcurrencyLimiterAtomicSlots(t *testing.T) {
	r := &ImageBuildReconciler{
		activeSeeded: true,
		activeBuilds: map[string]string{},
	}
	r.Config.MaxConcurrentBuilds = 2
	r.Config.MaxConcurrentBuildsPerNamespace = 1

	if blocked, _, err := r.tryAcquireConcurrencySlot(context.Background(), "ns-a-build", "b1"); err != nil || blocked {
		t.Fatalf("b1 acquire: blocked=%v err=%v", blocked, err)
	}
	// Second build in same namespace must be blocked immediately without JobList.
	if blocked, _, err := r.tryAcquireConcurrencySlot(context.Background(), "ns-a-build", "b2"); err != nil || !blocked {
		t.Fatalf("b2 same-ns must be blocked: blocked=%v err=%v", blocked, err)
	}
	// Build in another namespace takes 2nd global slot.
	if blocked, _, err := r.tryAcquireConcurrencySlot(context.Background(), "ns-b-build", "b3"); err != nil || blocked {
		t.Fatalf("b3 acquire: blocked=%v err=%v", blocked, err)
	}
	// 3rd build hits global limit.
	if blocked, _, err := r.tryAcquireConcurrencySlot(context.Background(), "ns-c-build", "b4"); err != nil || !blocked {
		t.Fatalf("b4 global limit must block: blocked=%v err=%v", blocked, err)
	}
	r.releaseConcurrencySlot("ns-a-build", "b1")
	if blocked, _, err := r.tryAcquireConcurrencySlot(context.Background(), "ns-a-build", "b2"); err != nil || blocked {
		t.Fatalf("b2 after release should succeed: blocked=%v err=%v", blocked, err)
	}
}
