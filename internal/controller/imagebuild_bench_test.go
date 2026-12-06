package controller

import (
	"context"
	"fmt"
	"runtime"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	k8scache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/imagebuild"
	"github.com/scclabs/imgbuild/pkg/naming"
)

func benchScheme(b *testing.B) *k8sruntime.Scheme {
	b.Helper()
	s := k8sruntime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		b.Fatal(err)
	}
	if err := v1.AddToScheme(s); err != nil {
		b.Fatal(err)
	}
	return s
}

// indexedCacheClient wraps fake.Client with client-go cache.Indexer per watched
// resource type so List() with MatchingFields exercises the same O(1) ByIndex
// path as controller-runtime's CacheReader, rather than fakeClient's O(N) tracker scan.
type indexedCacheClient struct {
	client.Client
	pods        k8scache.Indexer
	imageBuilds k8scache.Indexer
	roleBinds   k8scache.Indexer
}

func newIndexedCacheClient(b *testing.B, s *k8sruntime.Scheme, objs ...client.Object) *indexedCacheClient {
	b.Helper()
	pods := k8scache.NewIndexer(k8scache.MetaNamespaceKeyFunc, k8scache.Indexers{
		k8scache.NamespaceIndex: k8scache.MetaNamespaceIndexFunc,
		indexPodBuildKey: func(obj any) ([]string, error) {
			p := obj.(*corev1.Pod)
			if name := p.Labels[naming.LabelImageBuild]; name != "" {
				return []string{podBuildKey(p.Namespace, name)}, nil
			}
			return nil, nil
		},
	})
	ibs := k8scache.NewIndexer(k8scache.MetaNamespaceKeyFunc, k8scache.Indexers{
		k8scache.NamespaceIndex: k8scache.MetaNamespaceIndexFunc,
		indexImageBuildActiveNS: func(obj any) ([]string, error) {
			ib := obj.(*v1.ImageBuild)
			if isTerminalPhase(ib.Status.Phase) {
				return nil, nil
			}
			return []string{ib.Namespace}, nil
		},
	})
	rbs := k8scache.NewIndexer(k8scache.MetaNamespaceKeyFunc, k8scache.Indexers{
		k8scache.NamespaceIndex: k8scache.MetaNamespaceIndexFunc,
		indexProjectMemberRBNS: func(obj any) ([]string, error) {
			rb := obj.(*rbacv1.RoleBinding)
			if isProjectMemberBinding(rb) {
				return []string{rb.Namespace}, nil
			}
			return nil, nil
		},
		indexBuildMemberRBNS: func(obj any) ([]string, error) {
			rb := obj.(*rbacv1.RoleBinding)
			if rb.Labels[naming.LabelMemberBinding] == labelTrue {
				return []string{rb.Namespace}, nil
			}
			return nil, nil
		},
	})
	for _, o := range objs {
		switch v := o.(type) {
		case *corev1.Pod:
			_ = pods.Add(v)
		case *v1.ImageBuild:
			_ = ibs.Add(v)
		case *rbacv1.RoleBinding:
			_ = rbs.Add(v)
		}
	}
	base := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(objs...).
		WithStatusSubresource(&v1.ImageBuild{}).
		Build()
	return &indexedCacheClient{Client: base, pods: pods, imageBuilds: ibs, roleBinds: rbs}
}

func (c *indexedCacheClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	var lo client.ListOptions
	lo.ApplyOptions(opts)

	var idx k8scache.Indexer
	switch list.(type) {
	case *corev1.PodList:
		idx = c.pods
	case *v1.ImageBuildList:
		idx = c.imageBuilds
	case *rbacv1.RoleBindingList:
		idx = c.roleBinds
	default:
		return c.Client.List(ctx, list, opts...)
	}

	var items []any
	var err error
	if lo.FieldSelector != nil {
		reqs := lo.FieldSelector.Requirements()
		if len(reqs) == 1 {
			items, err = idx.ByIndex(reqs[0].Field, reqs[0].Value)
		}
	} else if lo.Namespace != "" {
		items, err = idx.ByIndex(k8scache.NamespaceIndex, lo.Namespace)
	} else {
		items = idx.List()
	}
	if err != nil {
		return err
	}

	switch out := list.(type) {
	case *corev1.PodList:
		for _, item := range items {
			p := item.(*corev1.Pod)
			if lo.LabelSelector != nil && !lo.LabelSelector.Matches(labels.Set(p.Labels)) {
				continue
			}
			out.Items = append(out.Items, *p.DeepCopy())
			if lo.Limit > 0 && int64(len(out.Items)) >= lo.Limit {
				break
			}
		}
	case *v1.ImageBuildList:
		for _, item := range items {
			ib := item.(*v1.ImageBuild)
			if lo.LabelSelector != nil && !lo.LabelSelector.Matches(labels.Set(ib.Labels)) {
				continue
			}
			out.Items = append(out.Items, *ib.DeepCopy())
			if lo.Limit > 0 && int64(len(out.Items)) >= lo.Limit {
				break
			}
		}
	case *rbacv1.RoleBindingList:
		for _, item := range items {
			rb := item.(*rbacv1.RoleBinding)
			if lo.LabelSelector != nil && !lo.LabelSelector.Matches(labels.Set(rb.Labels)) {
				continue
			}
			out.Items = append(out.Items, *rb.DeepCopy())
			if lo.Limit > 0 && int64(len(out.Items)) >= lo.Limit {
				break
			}
		}
	}
	return nil
}

func realisticPodTemplate(b testing.TB) *corev1.Pod {
	b.Helper()
	job, err := imagebuild.Job(imagebuild.Options{
		Name:          "build-0",
		Namespace:     "proj-build",
		Project:       "proj",
		HarborProject: "proj",
		Spec: v1.ImageBuildSpec{
			Source: v1.ImageBuildSource{
				Git: &v1.GitSource{URL: "https://example.com/org/repo.git", Revision: "main", ContextPath: "svc", DockerfilePath: "svc/Dockerfile"},
			},
			Destination: v1.ImageBuildDestination{Repository: "team/app", Tags: []v1.ImageBuildTag{"v1", "latest"}},
		},
		Config: imagebuild.Config{
			BuilderImage:    "moby/buildkit:v0.34.1-rootless",
			GitImage:        "alpine/git:v2.54.0",
			Registry:        "harbor.example.com",
			RegistryMirrors: map[string]string{"docker.io": "mirror.example.com/docker.io"},
			ExcludeNodes:    []string{"node-a", "node-b"},
		},
	})
	if err != nil {
		b.Fatal(err)
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "build-0-pod",
			Namespace:   "proj-build",
			Labels:      map[string]string{naming.LabelImageBuild: "build-0"},
			Annotations: map[string]string{lastAppliedAnnotation: `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"build-0-pod"}}`},
			ManagedFields: []metav1.ManagedFieldsEntry{{
				Manager: "kube-controller-manager", Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: "v1", FieldsType: "FieldsV1",
				FieldsV1: metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{}},"f:spec":{"f:containers":{},"f:initContainers":{},"f:volumes":{}}}`),
			}},
		},
		Spec: job.Spec.Template.Spec,
		Status: corev1.PodStatus{
			Phase: corev1.PodSucceeded,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodInitialized, Status: corev1.ConditionTrue},
				{Type: corev1.PodReady, Status: corev1.ConditionFalse},
				{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
			},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:    buildContainer,
				Image:   "moby/buildkit:v0.34.1-rootless",
				ImageID: "docker-pullable://moby/buildkit@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
				},
			}},
		},
	}
}

func seedPodObjects(n int) []client.Object {
	objs := make([]client.Object, 0, n)
	for i := range n {
		objs = append(objs, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("build-%d-pod", i),
				Namespace: "proj-build",
				Labels:    map[string]string{naming.LabelImageBuild: fmt.Sprintf("build-%d", i)},
			},
			Spec: corev1.PodSpec{
				NodeName: "node-1",
				Containers: []corev1.Container{{
					Name:  buildContainer,
					Image: "moby/buildkit:v0.34.1-rootless",
					Env: []corev1.EnvVar{
						{Name: "BUILDKITD_FLAGS", Value: "--oci-worker-no-process-sandbox"},
						{Name: "DOCKER_CONFIG", Value: "/var/run/imgbuild/docker"},
					},
				}},
			},
			Status: corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:  buildContainer,
					Image: "moby/buildkit:v0.34.1-rootless",
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
					},
				}},
			},
		})
	}
	return objs
}

func seedImageBuildObjects(n int) []client.Object {
	objs := make([]client.Object, 0, n+2)
	objs = append(objs,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "proj", Labels: map[string]string{naming.LabelWorkspace: "proj"}}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "proj-build", Labels: map[string]string{naming.LabelWorkspace: "proj", naming.LabelProject: "proj"}}},
	)
	for i := range n {
		phase := v1.ImageBuildSucceeded
		if i == n-1 {
			phase = v1.ImageBuildRunning
		}
		objs = append(objs, &v1.ImageBuild{
			ObjectMeta: metav1.ObjectMeta{
				Name:       fmt.Sprintf("build-%d", i),
				Namespace:  "proj",
				Finalizers: []string{naming.FinalizerImageBuild},
			},
			Spec: v1.ImageBuildSpec{
				Source:      v1.ImageBuildSource{Dockerfile: "FROM alpine:3.20\nRUN echo ok\n"},
				Destination: v1.ImageBuildDestination{Repository: "team/app", Tags: []v1.ImageBuildTag{"v1"}},
			},
			Status: v1.ImageBuildStatus{Phase: phase},
		})
	}
	return objs
}

func BenchmarkBuildPodLookup(b *testing.B) {
	for _, n := range []int{100, 10000} {
		b.Run(fmt.Sprintf("BaselineScan/N=%d", n), func(b *testing.B) {
			s := benchScheme(b)
			c := newIndexedCacheClient(b, s, seedPodObjects(n)...)
			target := fmt.Sprintf("build-%d", n-1)
			ctx := context.Background()

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				pods := &corev1.PodList{}
				if err := c.List(ctx, pods, client.InNamespace("proj-build"), client.MatchingLabels{naming.LabelImageBuild: target}); err != nil {
					b.Fatal(err)
				}
				if len(pods.Items) != 1 {
					b.Fatalf("expected 1 pod, got %d", len(pods.Items))
				}
			}
		})
		b.Run(fmt.Sprintf("Indexed/N=%d", n), func(b *testing.B) {
			s := benchScheme(b)
			c := newIndexedCacheClient(b, s, seedPodObjects(n)...)
			r := &ImageBuildReconciler{Client: c, APIReader: c}
			target := fmt.Sprintf("build-%d", n-1)
			ctx := context.Background()

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				pod, err := r.buildPod(ctx, "proj-build", target)
				if err != nil || pod == nil {
					b.Fatalf("buildPod failed: pod=%v err=%v", pod, err)
				}
			}
		})
	}
}

func BenchmarkMemberEnqueue(b *testing.B) {
	for _, n := range []int{100, 10000} {
		b.Run(fmt.Sprintf("BaselineScan/N=%d", n), func(b *testing.B) {
			s := benchScheme(b)
			c := newIndexedCacheClient(b, s, seedImageBuildObjects(n)...)
			rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "project-member-alice", Namespace: "proj"}}
			ctx := context.Background()

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				list := &v1.ImageBuildList{}
				if err := c.List(ctx, list, client.InNamespace(rb.GetNamespace())); err != nil {
					b.Fatal(err)
				}
				if len(list.Items) != n {
					b.Fatalf("expected %d items, got %d", n, len(list.Items))
				}
			}
		})
		b.Run(fmt.Sprintf("IndexedActive/N=%d", n), func(b *testing.B) {
			s := benchScheme(b)
			c := newIndexedCacheClient(b, s, seedImageBuildObjects(n)...)
			rb := &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "project-member-alice",
					Namespace: "proj",
					Labels:    map[string]string{naming.LabelWorkspace: "proj"},
				},
			}
			mapFn := enqueueActiveBuildsForMember(c)
			ctx := context.Background()

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				reqs := mapFn(ctx, rb)
				if len(reqs) != 1 {
					b.Fatalf("expected 1 active request, got %d", len(reqs))
				}
			}
		})
	}
}

func BenchmarkReconcileTerminalBuild(b *testing.B) {
	for _, n := range []int{100, 10000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			s := benchScheme(b)
			c := newIndexedCacheClient(b, s, seedImageBuildObjects(n)...)
			r := &ImageBuildReconciler{
				Client:    c,
				APIReader: c,
				Config: imagebuild.Config{
					BuilderImage: "moby/buildkit:v0.34.1-rootless",
					GitImage:     "alpine/git:v2.54.0",
					Registry:     "harbor.example.com",
				},
			}
			req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "proj", Name: "build-0"}}
			ctx := context.Background()

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, err := r.Reconcile(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkJobObserve(b *testing.B) {
	for _, n := range []int{100, 10000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			s := benchScheme(b)
			objs := seedPodObjects(n)
			target := fmt.Sprintf("build-%d", n-1)
			objs = append(objs,
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "proj", Labels: map[string]string{naming.LabelWorkspace: "proj"}}},
				&v1.ImageBuild{
					ObjectMeta: metav1.ObjectMeta{Name: target, Namespace: "proj", Finalizers: []string{naming.FinalizerImageBuild}},
					Spec: v1.ImageBuildSpec{
						Source:      v1.ImageBuildSource{Dockerfile: "FROM alpine:3.20"},
						Destination: v1.ImageBuildDestination{Repository: "team/app", Tags: []v1.ImageBuildTag{"v1"}},
					},
					Status: v1.ImageBuildStatus{Phase: v1.ImageBuildRunning},
				},
				&batchv1.Job{
					ObjectMeta: metav1.ObjectMeta{Name: target, Namespace: "proj-build", Labels: map[string]string{naming.LabelImageBuild: target}},
					Status:     batchv1.JobStatus{Active: 1},
				},
			)
			c := newIndexedCacheClient(b, s, objs...)
			r := &ImageBuildReconciler{
				Client:    c,
				APIReader: c,
				Config: imagebuild.Config{
					BuilderImage: "moby/buildkit:v0.34.1-rootless",
					GitImage:     "alpine/git:v2.54.0",
					Registry:     "harbor.example.com",
				},
			}
			req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "proj", Name: target}}
			ctx := context.Background()

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, err := r.Reconcile(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCacheTransformPod(b *testing.B) {
	for _, n := range []int{100, 10000} {
		template := realisticPodTemplate(b)

		b.Run(fmt.Sprintf("BaselineRetained/N=%d", n), func(b *testing.B) {
			runtime.GC()
			var mBefore, mAfter runtime.MemStats
			runtime.ReadMemStats(&mBefore)
			store := make([]*corev1.Pod, n)
			for i := range n {
				store[i] = template.DeepCopy()
			}
			runtime.GC()
			runtime.ReadMemStats(&mAfter)
			retained := max(int64(0), int64(mAfter.HeapAlloc)-int64(mBefore.HeapAlloc))
			b.ReportMetric(float64(retained)/float64(n), "retained-B/obj")
			runtime.KeepAlive(store)
		})
		b.Run(fmt.Sprintf("StrippedRetained/N=%d", n), func(b *testing.B) {
			runtime.GC()
			var mBefore, mAfter runtime.MemStats
			runtime.ReadMemStats(&mBefore)
			store := make([]*corev1.Pod, n)
			for i := range n {
				p := template.DeepCopy()
				out, err := transformPod(p)
				if err != nil {
					b.Fatal(err)
				}
				store[i] = out.(*corev1.Pod)
			}
			runtime.GC()
			runtime.ReadMemStats(&mAfter)
			retained := max(int64(0), int64(mAfter.HeapAlloc)-int64(mBefore.HeapAlloc))
			b.ReportMetric(float64(retained)/float64(n), "retained-B/obj")
			runtime.KeepAlive(store)
		})
	}
}

func BenchmarkPodPredicate(b *testing.B) {
	pred := podPredicate()
	oldPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "proj-build", Labels: map[string]string{naming.LabelImageBuild: "b1"}},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	}
	newPod := oldPod.DeepCopy()
	newPod.Status.Phase = corev1.PodRunning
	ev := event.UpdateEvent{ObjectOld: oldPod, ObjectNew: newPod}
	b.ReportAllocs()
	for b.Loop() {
		if pred.Update(ev) {
			b.Fatal("expected routine pod status update to be filtered")
		}
	}
}
