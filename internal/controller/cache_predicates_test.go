package controller

import (
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/naming"
)

func TestCacheTransforms(t *testing.T) {
	opts := CacheOptions()
	if opts.DefaultTransform == nil {
		t.Fatal("expected DefaultTransform")
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "b1-pod",
			Namespace:   "proj-build",
			Labels:      map[string]string{naming.LabelImageBuild: "b1"},
			Annotations: map[string]string{lastAppliedAnnotation: "{}"},
			ManagedFields: []metav1.ManagedFieldsEntry{{
				Manager: "kubelet",
			}},
		},
		Spec: corev1.PodSpec{
			NodeName:   "node-1",
			Containers: []corev1.Container{{Name: buildContainer, Image: "img"}},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  buildContainer,
				Image: "img",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: "sha256:abc"}},
			}},
		},
	}
	resPod, err := transformPod(pod)
	if err != nil {
		t.Fatalf("transformPod: %v", err)
	}
	gotPod := resPod.(*corev1.Pod)
	if len(gotPod.ManagedFields) != 0 || gotPod.Annotations != nil || len(gotPod.Spec.Containers) != 0 {
		t.Fatalf("pod fields not stripped: %+v", gotPod)
	}
	if gotPod.Spec.NodeName != "node-1" || gotPod.Status.ContainerStatuses[0].State.Terminated.Message != "sha256:abc" {
		t.Fatalf("needed pod fields stripped: %+v", gotPod)
	}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:          "b1",
			Namespace:     "proj-build",
			Labels:        map[string]string{naming.LabelImageBuild: "b1"},
			ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "ctrl"}},
		},
		Spec:   batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{NodeName: "n"}}},
		Status: batchv1.JobStatus{Active: 1},
	}
	resJob, err := transformJob(job)
	if err != nil {
		t.Fatalf("transformJob: %v", err)
	}
	gotJob := resJob.(*batchv1.Job)
	if len(gotJob.ManagedFields) != 0 || len(gotJob.Spec.Template.Spec.NodeName) != 0 || gotJob.Status.Active != 1 {
		t.Fatalf("unexpected transformed job: %+v", gotJob)
	}

	ib := &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{
			Name:          "b1",
			Annotations:   map[string]string{lastAppliedAnnotation: "{}", "keep": "1"},
			ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubectl"}},
		},
	}
	resIB, err := stripCommonMeta(ib)
	if err != nil {
		t.Fatalf("stripCommonMeta: %v", err)
	}
	gotIB := resIB.(*v1.ImageBuild)
	if len(gotIB.ManagedFields) != 0 || gotIB.Annotations[lastAppliedAnnotation] != "" || gotIB.Annotations["keep"] != "1" {
		t.Fatalf("unexpected stripped ImageBuild: %+v", gotIB)
	}
}

func TestPredicatesFilterNoise(t *testing.T) {
	ibPred := imageBuildPredicate()
	ib1 := &v1.ImageBuild{ObjectMeta: metav1.ObjectMeta{Name: "b1", Generation: 1}}
	ib2 := ib1.DeepCopy()
	ib2.Status.Phase = v1.ImageBuildPending
	if ibPred.Update(event.UpdateEvent{ObjectOld: ib1, ObjectNew: ib2}) {
		t.Fatal("expected status-only ImageBuild update to be skipped")
	}
	ib3 := ib2.DeepCopy()
	ib3.Generation = 2
	if !ibPred.Update(event.UpdateEvent{ObjectOld: ib2, ObjectNew: ib3}) {
		t.Fatal("expected generation change to trigger reconcile")
	}

	pPred := podPredicate()
	p1 := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1", Labels: map[string]string{naming.LabelImageBuild: "b1"}}}
	p2 := p1.DeepCopy()
	p2.Status.Phase = corev1.PodRunning
	if pPred.Update(event.UpdateEvent{ObjectOld: p1, ObjectNew: p2}) {
		t.Fatal("expected routine pod phase update to be skipped")
	}
	p3 := p2.DeepCopy()
	p3.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  buildContainer,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CreateContainerError"}},
	}}
	if !pPred.Update(event.UpdateEvent{ObjectOld: p2, ObjectNew: p3}) {
		t.Fatal("expected pod startProblem update to trigger reconcile")
	}

	rbPred := memberBindingPredicate()
	rb1 := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "project-member-alice",
			Labels: map[string]string{naming.LabelWorkspace: "proj"},
		},
		Subjects: []rbacv1.Subject{{Kind: "User", Name: "alice"}},
	}
	rb2 := rb1.DeepCopy()
	rb2.ResourceVersion = "99"
	if rbPred.Update(event.UpdateEvent{ObjectOld: rb1, ObjectNew: rb2}) {
		t.Fatal("expected identical member RoleBinding update to be skipped")
	}
}
