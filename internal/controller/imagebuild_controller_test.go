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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/imagebuild"
	"github.com/scclabs/imgbuild/pkg/naming"
)

const (
	ibNS      = "forge"
	ibBuildNS = "forge-build"
	// ibImage is the image of the inline builds, pushed to the test registry.
	ibImage = "cr.example.com:7443/forge/team/app:v1"

	// timeout covers the 10s wait for registry credentials.
	timeout  = 20 * time.Second
	interval = 100 * time.Millisecond
)

func inlineBuild(name string) *v1.ImageBuild {
	return imageBuild(name, v1.ImageBuildSource{Dockerfile: "FROM alpine\nRUN echo hi\n"})
}

func imageBuild(name string, src v1.ImageBuildSource) *v1.ImageBuild {
	return &v1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ibNS},
		Spec: v1.ImageBuildSpec{
			Source:      src,
			Destination: v1.ImageBuildDestination{Repository: "team/app", Tags: []v1.ImageBuildTag{"v1"}},
		},
	}
}

func getImageBuild(name string) *v1.ImageBuild {
	b := &v1.ImageBuild{}
	ExpectWithOffset(1, get(b, ibNS, name)()).To(Succeed())
	return b
}

func dockerConfigSecret(name, namespace string, labels map[string]string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)},
	}
}

func phaseOf(name string) func() v1.ImageBuildPhase {
	return func() v1.ImageBuildPhase {
		b := &v1.ImageBuild{}
		if err := get(b, ibNS, name)(); err != nil {
			return ""
		}
		return b.Status.Phase
	}
}

// buildPod creates the pod of a build Job with the given container states, as
// the Job controller and the kubelet would.
func createBuildPod(name string, init, main []corev1.ContainerStatus) {
	sc := &corev1.SecurityContext{
		RunAsNonRoot: new(true), AllowPrivilegeEscalation: new(false),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		Capabilities:   &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-pod", Namespace: ibBuildNS, Labels: map[string]string{
			naming.LabelManagedBy: naming.ManagedBy, naming.LabelImageBuild: name, naming.LabelSourceNamespace: ibNS,
		}},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers:    []corev1.Container{{Name: imagebuild.ContainerPush, Image: "img", SecurityContext: sc}},
		},
	}
	ExpectWithOffset(1, k8sClient.Create(ctx, pod)).To(Succeed())
	pod.Status.InitContainerStatuses = init
	pod.Status.ContainerStatuses = main
	ExpectWithOffset(1, k8sClient.Status().Update(ctx, pod)).To(Succeed())
}

func terminated(name string, code int32, msg string) corev1.ContainerStatus {
	return corev1.ContainerStatus{Name: name, State: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Message: msg},
	}}
}

// completeJob marks a build Job complete as the Job controller does.
func completeJob(name string) {
	Eventually(func() error {
		job := &batchv1.Job{}
		if err := get(job, ibBuildNS, name)(); err != nil {
			return err
		}
		now := metav1.Now()
		job.Status.StartTime = &now
		job.Status.CompletionTime = &now
		job.Status.Succeeded = 1
		job.Status.Conditions = []batchv1.JobCondition{
			{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue, LastTransitionTime: now},
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now},
		}
		return k8sClient.Status().Update(ctx, job)
	}, timeout, interval).Should(Succeed())
}

// failJob marks a build Job failed as the Job controller does.
func failJob(name, reason, message string) {
	Eventually(func() error {
		job := &batchv1.Job{}
		if err := get(job, ibBuildNS, name)(); err != nil {
			return err
		}
		now := metav1.Now()
		job.Status.StartTime = &now
		job.Status.Conditions = []batchv1.JobCondition{
			{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue, Reason: reason, Message: message, LastTransitionTime: now},
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: reason, Message: message, LastTransitionTime: now},
		}
		return k8sClient.Status().Update(ctx, job)
	}, timeout, interval).Should(Succeed())
}

var _ = Describe("ImageBuild controller", Ordered, func() {
	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ibNS}})).To(Succeed())
	})

	It("creates a restricted build namespace and waits for the push Secret", func() {
		Expect(k8sClient.Create(ctx, inlineBuild("app"))).To(Succeed())

		bns := &corev1.Namespace{}
		Eventually(get(bns, "", ibBuildNS), timeout, interval).Should(Succeed())
		Expect(bns.Labels).To(HaveKeyWithValue(naming.LabelManagedBy, naming.ManagedBy))
		Expect(bns.Labels).To(HaveKeyWithValue(naming.LabelSourceNamespace, ibNS))
		Expect(bns.Labels).To(HaveKeyWithValue("pod-security.kubernetes.io/enforce", "restricted"))

		np := &networkingv1.NetworkPolicy{}
		Eventually(get(np, ibBuildNS, NetworkPolicyName), timeout, interval).Should(Succeed())
		Expect(np.Spec.PolicyTypes).To(ConsistOf(networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress))

		Eventually(func() string { return getImageBuild("app").Status.Message }, timeout, interval).
			Should(ContainSubstring("waiting for the push Secret imgbuild-registry"))
		Expect(getImageBuild("app").Status.Phase).To(Equal(v1.ImageBuildPending))
		Expect(getImageBuild("app").Finalizers).To(ContainElement(naming.FinalizerImageBuild))
		Expect(apierrors.IsNotFound(get(&batchv1.Job{}, ibBuildNS, "app")())).To(BeTrue())
	})

	It("starts the Job once the push Secret is in the build namespace", func() {
		Expect(k8sClient.Create(ctx, dockerConfigSecret(naming.DefaultPushSecretName, ibBuildNS, nil))).To(Succeed())
		Expect(k8sClient.Create(ctx, dockerConfigSecret("pull-a", ibBuildNS,
			map[string]string{naming.LabelPullSecret: "true"}))).To(Succeed())

		job := &batchv1.Job{}
		Eventually(get(job, ibBuildNS, "app"), timeout, interval).Should(Succeed())
		spec := job.Spec.Template.Spec
		Expect(spec.InitContainers).To(HaveLen(1))
		Expect(spec.InitContainers[0].Name).To(Equal(imagebuild.ContainerBuild))
		Expect(spec.Containers[0].Name).To(Equal(imagebuild.ContainerPush))
		Expect(spec.Containers[0].Args).To(ContainElement("--destination=" + ibImage))

		var push, pull *corev1.Volume
		for i := range spec.Volumes {
			switch spec.Volumes[i].Name {
			case "push-auth":
				push = &spec.Volumes[i]
			case "pull-auth":
				pull = &spec.Volumes[i]
			}
		}
		Expect(push).NotTo(BeNil())
		Expect(push.Secret.SecretName).To(Equal(naming.DefaultPushSecretName))
		Expect(pull).NotTo(BeNil())
		Expect(pull.Projected.Sources).To(HaveLen(1))
		Expect(pull.Projected.Sources[0].Secret.Name).To(Equal("pull-a"))
		Expect(job.Spec.Template.Annotations).To(HaveKey(naming.AnnotationDockerfile))
		Eventually(func() string { return getImageBuild("app").Status.Message }, timeout, interval).Should(BeEmpty())

		// The operator never copies credentials: no Secret appears besides the ones created here.
		secrets := &corev1.SecretList{}
		Expect(k8sClient.List(ctx, secrets, client.InNamespace(ibBuildNS))).To(Succeed())
		Expect(secrets.Items).To(HaveLen(2))
	})

	It("records the digest and deletes the Job of a successful build", func() {
		createBuildPod("app", []corev1.ContainerStatus{terminated(imagebuild.ContainerBuild, 0, "")},
			[]corev1.ContainerStatus{terminated(imagebuild.ContainerPush, 0, testDigest+"\n")})
		completeJob("app")

		Eventually(phaseOf("app"), timeout, interval).Should(Equal(v1.ImageBuildSucceeded))
		b := getImageBuild("app")
		Expect(b.Status.Digest).To(Equal(testDigest))
		Expect(b.Status.Images).To(ConsistOf(ibImage))
		Expect(b.Status.CompletionTime).NotTo(BeNil())
		Eventually(func() bool { return apierrors.IsNotFound(get(&batchv1.Job{}, ibBuildNS, "app")()) }, timeout, interval).
			Should(BeTrue())
	})

	It("keeps the Job of a successful build that asks to retain it", func() {
		b := inlineBuild("kept")
		b.Annotations = map[string]string{naming.AnnotationRetainJob: "true"}
		Expect(k8sClient.Create(ctx, b)).To(Succeed())
		Eventually(get(&batchv1.Job{}, ibBuildNS, "kept"), timeout, interval).Should(Succeed())
		createBuildPod("kept", nil, []corev1.ContainerStatus{terminated(imagebuild.ContainerPush, 0, testDigest)})
		completeJob("kept")
		Eventually(phaseOf("kept"), timeout, interval).Should(Equal(v1.ImageBuildSucceeded))
		Consistently(get(&batchv1.Job{}, ibBuildNS, "kept"), 2*time.Second, interval).Should(Succeed())
	})

	It("names the failed container and quotes its message", func() {
		Expect(k8sClient.Create(ctx, imageBuild("broken", v1.ImageBuildSource{
			Git: &v1.GitSource{URL: "https://example.com/app.git", Revision: "main", ContextPath: ".", DockerfilePath: "Dockerfile"},
		}))).To(Succeed())
		job := &batchv1.Job{}
		Eventually(get(job, ibBuildNS, "broken"), timeout, interval).Should(Succeed())
		Expect(job.Spec.Template.Spec.InitContainers[0].Name).To(Equal(imagebuild.ContainerClone))

		createBuildPod("broken", []corev1.ContainerStatus{
			terminated(imagebuild.ContainerClone, 0, ""),
			terminated(imagebuild.ContainerBuild, 1, "Step 2/2: RUN false: exit status 1"),
		}, nil)
		failJob("broken", "BackoffLimitExceeded", "Job has reached the specified backoff limit")

		Eventually(phaseOf("broken"), timeout, interval).Should(Equal(v1.ImageBuildFailed))
		msg := getImageBuild("broken").Status.Message
		Expect(msg).To(ContainSubstring("Job has reached the specified backoff limit"))
		Expect(msg).To(ContainSubstring("the build container exited with code 1: Step 2/2: RUN false"))
		// Failed Jobs stay for their logs until the TTL.
		Consistently(get(&batchv1.Job{}, ibBuildNS, "broken"), 2*time.Second, interval).Should(Succeed())
	})

	It("uses the credentialsSecretRef as the push Secret", func() {
		b := inlineBuild("custom")
		b.Spec.Destination.CredentialsSecretRef = "external-push"
		Expect(k8sClient.Create(ctx, b)).To(Succeed())
		Eventually(func() string { return getImageBuild("custom").Status.Message }, timeout, interval).
			Should(ContainSubstring("waiting for the push Secret external-push"))

		Expect(k8sClient.Create(ctx, dockerConfigSecret("external-push", ibBuildNS, nil))).To(Succeed())
		job := &batchv1.Job{}
		Eventually(get(job, ibBuildNS, "custom"), timeout, interval).Should(Succeed())
		for _, v := range job.Spec.Template.Spec.Volumes {
			if v.Name == "push-auth" {
				Expect(v.Secret.SecretName).To(Equal("external-push"))
			}
		}
	})

	It("fails a build the operator must not run", func() {
		Expect(k8sClient.Create(ctx, imageBuild("ssrf", v1.ImageBuildSource{
			Git: &v1.GitSource{URL: "https://169.254.169.254/latest", Revision: "main", ContextPath: ".", DockerfilePath: "Dockerfile"},
		}))).To(Succeed())
		Eventually(phaseOf("ssrf"), timeout, interval).Should(Equal(v1.ImageBuildFailed))
		Expect(getImageBuild("ssrf").Status.Message).To(ContainSubstring("is not allowed"))
		Expect(apierrors.IsNotFound(get(&batchv1.Job{}, ibBuildNS, "ssrf")())).To(BeTrue())
	})

	It("deletes the Job when its ImageBuild is deleted", func() {
		Expect(k8sClient.Create(ctx, inlineBuild("gone"))).To(Succeed())
		Eventually(get(&batchv1.Job{}, ibBuildNS, "gone"), timeout, interval).Should(Succeed())
		Expect(k8sClient.Delete(ctx, getImageBuild("gone"))).To(Succeed())
		Eventually(func() bool { return apierrors.IsNotFound(get(&v1.ImageBuild{}, ibNS, "gone")()) }, timeout, interval).
			Should(BeTrue())
		Eventually(func() bool { return apierrors.IsNotFound(get(&batchv1.Job{}, ibBuildNS, "gone")()) }, timeout, interval).
			Should(BeTrue())
	})

	It("refuses to build inside a build namespace", func() {
		b := inlineBuild("nested")
		b.Namespace = ibBuildNS
		Expect(k8sClient.Create(ctx, b)).To(Succeed())
		Eventually(func() v1.ImageBuildPhase {
			got := &v1.ImageBuild{}
			if err := get(got, ibBuildNS, "nested")(); err != nil {
				return ""
			}
			return got.Status.Phase
		}, timeout, interval).Should(Equal(v1.ImageBuildFailed))
		Expect(apierrors.IsNotFound(get(&corev1.Namespace{}, "", ibBuildNS+"-build")())).To(BeTrue())
	})

	It("deletes the build namespace when its source namespace is deleted", func() {
		const src = "doomed"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: src}})).To(Succeed())
		b := inlineBuild("x")
		b.Namespace = src
		Expect(k8sClient.Create(ctx, b)).To(Succeed())
		Eventually(get(&corev1.Namespace{}, "", src+"-build"), timeout, interval).Should(Succeed())

		// An unmanaged namespace that only looks like a build namespace is never touched.
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "orphan-build"}})).To(Succeed())

		Expect(k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: src}})).To(Succeed())
		// envtest runs no namespace controller, so deletion stops at Terminating.
		Eventually(func() bool {
			ns := &corev1.Namespace{}
			return get(ns, "", src+"-build")() == nil && !ns.DeletionTimestamp.IsZero()
		}, timeout, interval).Should(BeTrue())
		ns := &corev1.Namespace{}
		Expect(get(ns, "", "orphan-build")()).To(Succeed())
		Expect(ns.DeletionTimestamp.IsZero()).To(BeTrue())
	})
})
