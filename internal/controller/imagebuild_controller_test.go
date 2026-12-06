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
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/imagebuild"
	"github.com/scclabs/imgbuild/pkg/naming"
)

const (
	ibProject = "imgbuild"
	ibNS      = "forge-imgbuild"
	ibBuildNS = "forge-imgbuild-build"
	// ibImage is the image of the inline builds, pushed to the test registry.
	ibImage = "cr.example.com:7443/forge-imgbuild/team/app:v1"

	timeout  = 10 * time.Second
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
		// The workspace operator labels the project namespace, keeps the registry robot
		// secret in it and binds each member with a project-member RoleBinding.
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name:   ibNS,
			Labels: map[string]string{naming.LabelProject: ibProject},
		}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: naming.RegistrySecretName, Namespace: ibNS},
			Type:       corev1.SecretTypeDockerConfigJson,
			Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)},
		})).To(Succeed())
		for _, member := range []string{"alice", "bob"} {
			Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name: naming.ProjectMemberBindingPrefix + member, Namespace: ibNS,
					Labels: map[string]string{naming.LabelProject: ibProject},
				},
				RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "project-edit"},
				Subjects: []rbacv1.Subject{{
					Kind: rbacv1.ServiceAccountKind, Name: ibProject + "." + member, Namespace: "project-members",
				}},
			})).To(Succeed())
		}
	})

	It("starts a Job for an inline Dockerfile in a baseline build namespace", func() {
		Expect(k8sClient.Create(ctx, inlineBuild("app"))).To(Succeed())

		// The build namespace is created by the first build of the project.
		bns := &corev1.Namespace{}
		Eventually(get(bns, "", ibBuildNS), timeout, interval).Should(Succeed())
		Expect(bns.Labels[naming.LabelProject]).To(Equal(ibProject))
		Expect(bns.Labels["pod-security.kubernetes.io/enforce"]).To(Equal("baseline"))

		// Members get the read-only build role, not the edit role of the project.
		for _, member := range []string{"alice", "bob"} {
			rb := &rbacv1.RoleBinding{}
			Eventually(get(rb, ibBuildNS, naming.MemberBinding(member)), timeout, interval).Should(Succeed())
			Expect(rb.RoleRef.Name).To(Equal(naming.BuildViewRole),
				"member %s must not get an edit role in the build namespace", member)
			Expect(rb.Subjects).To(HaveLen(1))
			Expect(rb.Subjects[0].Name).To(Equal(ibProject + "." + member))
		}

		// The per-build runtime registry credentials are created in the build namespace.
		Eventually(get(&corev1.Secret{}, ibBuildNS, naming.BuildRegistrySecret("app")), timeout, interval).Should(Succeed())

		job := &batchv1.Job{}
		Eventually(get(job, ibBuildNS, "app"), timeout, interval).Should(Succeed())
		Expect(job.Labels[naming.LabelImageBuild]).To(Equal("app"))
		Expect(job.Labels[naming.LabelProject]).To(Equal(ibProject))
		Expect(job.Spec.Template.Spec.Containers[0].Args).To(ContainElement(HavePrefix(
			`--output=type=image,"name=` + ibImage + `",push=true`)))
		sp := job.Spec.Template.Spec.Containers[0].SecurityContext.SeccompProfile
		Expect(sp.Type).To(Equal(corev1.SeccompProfileTypeLocalhost))
		Expect(*sp.LocalhostProfile).To(Equal(imagebuild.DefaultSeccompProfile))

		cm := &corev1.ConfigMap{}
		Expect(get(cm, ibBuildNS, "app")()).To(Succeed())
		Expect(cm.Data[imagebuild.DockerfileKey]).To(Equal("FROM alpine\nRUN echo hi\n"))

		Eventually(func() v1.ImageBuildPhase { return getImageBuild("app").Status.Phase }, timeout, interval).
			Should(Equal(v1.ImageBuildPending))
	})

	It("clones a repository into the build Job", func() {
		b := imageBuild("repo", v1.ImageBuildSource{Git: &v1.GitSource{
			URL: "https://example.com/app.git", Revision: "main", ContextPath: "svc", DockerfilePath: "svc/Dockerfile",
		}})
		Expect(k8sClient.Create(ctx, b)).To(Succeed())

		job := &batchv1.Job{}
		Eventually(get(job, ibBuildNS, "repo"), timeout, interval).Should(Succeed())
		Expect(job.Spec.Template.Spec.InitContainers).To(HaveLen(1))
		Expect(job.Spec.Template.Spec.InitContainers[0].Name).To(Equal("clone"))
		Expect(job.Spec.Template.Spec.Containers[0].Args).To(ContainElements(
			"--local=context=/workspace/src/svc",
			"--local=dockerfile=/workspace/src/svc",
			"--opt=filename=Dockerfile",
		))
	})

	It("marks a build Succeeded with its image references when the Job completes", func() {
		Eventually(get(&batchv1.Job{}, ibBuildNS, "app"), timeout, interval).Should(Succeed())
		completeJob("app")

		Eventually(func() v1.ImageBuildPhase { return getImageBuild("app").Status.Phase }, timeout, interval).
			Should(Equal(v1.ImageBuildSucceeded))
		b := getImageBuild("app")
		Expect(b.Status.Images).To(Equal([]string{ibImage}))
		Expect(b.Status.CompletionTime).NotTo(BeNil())
		Expect(b.Status.Message).To(BeEmpty())
	})

	It("marks a build Failed with the reason of its Job", func() {
		Expect(k8sClient.Create(ctx, inlineBuild("broken"))).To(Succeed())
		Eventually(get(&batchv1.Job{}, ibBuildNS, "broken"), timeout, interval).Should(Succeed())
		failJob("broken", "BackoffLimitExceeded", "Job has reached the specified backoff limit")

		Eventually(func() v1.ImageBuildPhase { return getImageBuild("broken").Status.Phase }, timeout, interval).
			Should(Equal(v1.ImageBuildFailed))
		Expect(getImageBuild("broken").Status.Message).To(ContainSubstring("backoff limit"))
	})

	It("says why the build pod cannot start while the build is pending", func() {
		Expect(k8sClient.Create(ctx, inlineBuild("stuck"))).To(Succeed())
		Eventually(get(&batchv1.Job{}, ibBuildNS, "stuck"), timeout, interval).Should(Succeed())

		// A node without the seccomp profile leaves the pod in CreateContainerError.
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "stuck-pod", Namespace: ibBuildNS,
				Labels: map[string]string{naming.LabelImageBuild: "stuck"},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "build", Image: "busybox"}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: "build",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
				Reason:  "CreateContainerError",
				Message: "cannot load seccomp profile: no such file or directory",
			}},
		}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		Eventually(func() string { return getImageBuild("stuck").Status.Message }, timeout, interval).
			Should(And(ContainSubstring("the build container cannot start"), ContainSubstring("seccomp profile")))
		Expect(getImageBuild("stuck").Status.Phase).To(Equal(v1.ImageBuildPending))
	})

	It("fails a build whose context leaves the repository without creating a Job", func() {
		b := imageBuild("escape", v1.ImageBuildSource{Git: &v1.GitSource{
			URL: "https://example.com/app.git", ContextPath: "../x",
		}})
		Expect(k8sClient.Create(ctx, b)).To(Succeed())

		Eventually(func() v1.ImageBuildPhase { return getImageBuild("escape").Status.Phase }, timeout, interval).
			Should(Equal(v1.ImageBuildFailed))
		Expect(getImageBuild("escape").Status.Message).To(ContainSubstring("leaves the repository"))
		Expect(apierrors.IsNotFound(get(&batchv1.Job{}, ibBuildNS, "escape")())).To(BeTrue())
	})

	It("fails a build whose name is not a DNS label", func() {
		Expect(k8sClient.Create(ctx, inlineBuild("a.b"))).To(Succeed())

		Eventually(func() v1.ImageBuildPhase { return getImageBuild("a.b").Status.Phase }, timeout, interval).
			Should(Equal(v1.ImageBuildFailed))
		Expect(getImageBuild("a.b").Status.Message).To(ContainSubstring("is not a DNS label"))
		Expect(apierrors.IsNotFound(get(&batchv1.Job{}, ibBuildNS, "a.b")())).To(BeTrue())
	})

	It("deletes the Job, the Dockerfile ConfigMap and the runtime registry Secret with the ImageBuild", func() {
		Expect(k8sClient.Delete(ctx, getImageBuild("app"))).To(Succeed())

		Eventually(func() bool { return apierrors.IsNotFound(get(&batchv1.Job{}, ibBuildNS, "app")()) },
			timeout, interval).Should(BeTrue())
		Eventually(func() bool { return apierrors.IsNotFound(get(&corev1.ConfigMap{}, ibBuildNS, "app")()) },
			timeout, interval).Should(BeTrue())
		Eventually(func() bool {
			return apierrors.IsNotFound(get(&corev1.Secret{}, ibBuildNS, naming.BuildRegistrySecret("app"))())
		}, timeout, interval).Should(BeTrue())
		Eventually(func() bool { return apierrors.IsNotFound(get(&v1.ImageBuild{}, ibNS, "app")()) },
			timeout, interval).Should(BeTrue())
	})

	It("runs script builds in unlabeled standalone namespaces with custom registry and secret", func() {
		const plainNS = "standalone-team"
		const plainBuildNS = "standalone-team-build"
		const customSecret = "my-docker-creds"

		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: plainNS},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: customSecret, Namespace: plainNS},
			Type:       corev1.SecretTypeDockerConfigJson,
			Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)},
		})).To(Succeed())

		b := &v1.ImageBuild{
			ObjectMeta: metav1.ObjectMeta{Name: "script-build", Namespace: plainNS},
			Spec: v1.ImageBuildSpec{
				Source: v1.ImageBuildSource{
					BaseImage: "ubuntu:24.04",
					Script:    "echo custom build step\n",
				},
				Destination: v1.ImageBuildDestination{
					Registry:             "ghcr.io/scclabs",
					CredentialsSecretRef: customSecret,
					Repository:           "demo/tool",
					Tags:                 []v1.ImageBuildTag{"v1"},
				},
			},
		}
		Expect(k8sClient.Create(ctx, b)).To(Succeed())

		bns := &corev1.Namespace{}
		Eventually(get(bns, "", plainBuildNS), timeout, interval).Should(Succeed())
		Expect(bns.Labels[naming.LabelWorkspace]).To(Equal(plainNS))

		job := &batchv1.Job{}
		Eventually(get(job, plainBuildNS, "script-build"), timeout, interval).Should(Succeed())
		Expect(job.Spec.Template.Spec.Containers[0].Args).To(ContainElement(HavePrefix(
			`--output=type=image,"name=ghcr.io/scclabs/standalone-team/demo/tool:v1",push=true`)))

		cm := &corev1.ConfigMap{}
		Expect(get(cm, plainBuildNS, "script-build")()).To(Succeed())
		Expect(cm.Data[imagebuild.DockerfileKey]).To(ContainSubstring("FROM ubuntu:24.04"))

		now := metav1.Now()
		job.Status.StartTime = &now
		job.Status.CompletionTime = &now
		job.Status.Succeeded = 1
		job.Status.Conditions = []batchv1.JobCondition{
			{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue, LastTransitionTime: now},
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now},
		}
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())

		Eventually(func() []string {
			cur := &v1.ImageBuild{}
			_ = get(cur, plainNS, "script-build")()
			return cur.Status.Images
		}, timeout, interval).Should(Equal([]string{"ghcr.io/scclabs/standalone-team/demo/tool:v1"}))
	})

	It("supports workspace v2 label workspace.scclabs.dev/name and imgbuild-registry Secret", func() {
		const v2NS = "ws-v2-ns"
		const v2BuildNS = "ws-v2-ns-build"

		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:   v2NS,
				Labels: map[string]string{naming.LabelWorkspace: "team-v2"},
			},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: naming.DefaultRegistrySecretName, Namespace: v2NS},
			Type:       corev1.SecretTypeDockerConfigJson,
			Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)},
		})).To(Succeed())

		b := &v1.ImageBuild{
			ObjectMeta: metav1.ObjectMeta{Name: "v2-build", Namespace: v2NS},
			Spec: v1.ImageBuildSpec{
				Source:      v1.ImageBuildSource{Dockerfile: "FROM alpine\n"},
				Destination: v1.ImageBuildDestination{Repository: "svc/app", Tags: []v1.ImageBuildTag{"latest"}},
			},
		}
		Expect(k8sClient.Create(ctx, b)).To(Succeed())

		job := &batchv1.Job{}
		Eventually(get(job, v2BuildNS, "v2-build"), timeout, interval).Should(Succeed())
		Expect(job.Labels[naming.LabelWorkspace]).To(Equal("team-v2"))
	})

	It("reads push credentials directly from the build namespace and merges external pull secrets", func() {
		const isoNS = "ws-isolated"
		const isoBuildNS = "ws-isolated-build"

		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:   isoNS,
				Labels: map[string]string{naming.LabelWorkspace: "isolated"},
			},
		})).To(Succeed())
		// Pre-create build namespace with push Secret provisioned directly by workspace operator
		// (no push Secret exists in the business namespace isoNS).
		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: isoBuildNS},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: naming.RegistrySecretName, Namespace: isoBuildNS},
			Type:       corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{
				corev1.DockerConfigJsonKey: []byte(`{"auths":{"cr.example.com:7443":{"auth":"cHVzaA=="}}}`),
			},
		})).To(Succeed())
		// External pull Secret in business namespace with both a new registry and a colliding host.
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ext-ghcr-pull",
				Namespace: isoNS,
				Labels:    map[string]string{naming.LabelPullSecret: "true"},
			},
			Type: corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{
				corev1.DockerConfigJsonKey: []byte(`{"auths":{"ghcr.io":{"auth":"cHVsbA=="},"cr.example.com:7443":{"auth":"bG93"}}}`),
			},
		})).To(Succeed())

		b := &v1.ImageBuild{
			ObjectMeta: metav1.ObjectMeta{Name: "iso-build", Namespace: isoNS},
			Spec: v1.ImageBuildSpec{
				Source:      v1.ImageBuildSource{Dockerfile: "FROM ghcr.io/org/base:v1\n"},
				Destination: v1.ImageBuildDestination{Repository: "svc/app", Tags: []v1.ImageBuildTag{"v1"}},
			},
		}
		Expect(k8sClient.Create(ctx, b)).To(Succeed())

		job := &batchv1.Job{}
		Eventually(get(job, isoBuildNS, "iso-build"), timeout, interval).Should(Succeed())

		var mountedSecret string
		for _, v := range job.Spec.Template.Spec.Volumes {
			if v.Secret != nil {
				mountedSecret = v.Secret.SecretName
			}
		}
		Expect(mountedSecret).To(Equal(naming.BuildRegistrySecret("iso-build")))

		runtimeSec := &corev1.Secret{}
		Expect(get(runtimeSec, isoBuildNS, naming.BuildRegistrySecret("iso-build"))()).To(Succeed())
		cfg := string(runtimeSec.Data[corev1.DockerConfigJsonKey])
		Expect(cfg).To(ContainSubstring(`"ghcr.io":{"auth":"cHVsbA=="}`))
		Expect(cfg).To(ContainSubstring(`"cr.example.com:7443":{"auth":"cHVzaA=="}`))

		// Ensure the workspace operator's push Secret in isoBuildNS was not modified.
		origPush := &corev1.Secret{}
		Expect(get(origPush, isoBuildNS, naming.RegistrySecretName)()).To(Succeed())
		Expect(string(origPush.Data[corev1.DockerConfigJsonKey])).NotTo(ContainSubstring("ghcr.io"))
	})

	It("rejects ImageBuilds created inside a -build namespace", func() {
		b := &v1.ImageBuild{
			ObjectMeta: metav1.ObjectMeta{Name: "nested-build", Namespace: ibBuildNS},
			Spec: v1.ImageBuildSpec{
				Source:      v1.ImageBuildSource{Dockerfile: "FROM alpine\n"},
				Destination: v1.ImageBuildDestination{Repository: "team/app", Tags: []v1.ImageBuildTag{"v1"}},
			},
		}
		Expect(k8sClient.Create(ctx, b)).To(Succeed())

		Eventually(func() v1.ImageBuildPhase { return getImageBuildIn(ibBuildNS, "nested-build").Status.Phase }, timeout, interval).
			Should(Equal(v1.ImageBuildFailed))
		Expect(getImageBuildIn(ibBuildNS, "nested-build").Status.Message).To(ContainSubstring("build namespace"))
	})

	It("blocks hijacking non-dockerconfigjson or another build's runtime Secret via credentialsSecretRef", func() {
		const secNS = "sec-isolation"
		const secBuildNS = "sec-isolation-build"

		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: secNS}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: secBuildNS}})).To(Succeed())
		// Opaque Secret in project namespace must never be copied as registry creds.
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "opaque-app-secret", Namespace: secNS},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{"api-key": []byte("secret-value"), corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)},
		})).To(Succeed())
		// Another build's per-build runtime Secret in secBuildNS must not be reused.
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      naming.BuildRegistrySecret("other"),
				Namespace: secBuildNS,
				Labels:    map[string]string{naming.LabelImageBuild: "other"},
			},
			Type: corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"cr.example.com:7443":{"auth":"b3RoZXI="}}}`)},
		})).To(Succeed())

		b1 := &v1.ImageBuild{
			ObjectMeta: metav1.ObjectMeta{Name: "hijack-opaque", Namespace: secNS},
			Spec: v1.ImageBuildSpec{
				Source: v1.ImageBuildSource{Dockerfile: "FROM alpine\n"},
				Destination: v1.ImageBuildDestination{
					CredentialsSecretRef: "opaque-app-secret",
					Repository:           "team/app",
					Tags:                 []v1.ImageBuildTag{"v1"},
				},
			},
		}
		Expect(k8sClient.Create(ctx, b1)).To(Succeed())

		b2 := &v1.ImageBuild{
			ObjectMeta: metav1.ObjectMeta{Name: "hijack-runtime", Namespace: secNS},
			Spec: v1.ImageBuildSpec{
				Source: v1.ImageBuildSource{Dockerfile: "FROM alpine\n"},
				Destination: v1.ImageBuildDestination{
					CredentialsSecretRef: naming.BuildRegistrySecret("other"),
					Repository:           "team/app",
					Tags:                 []v1.ImageBuildTag{"v1"},
				},
			},
		}
		Expect(k8sClient.Create(ctx, b2)).To(Succeed())

		Eventually(func() string { return getImageBuildIn(secNS, "hijack-opaque").Status.Message }, timeout, interval).
			Should(ContainSubstring("waiting for the registry credentials"))
		Eventually(func() string { return getImageBuildIn(secNS, "hijack-runtime").Status.Message }, timeout, interval).
			Should(ContainSubstring("waiting for the registry credentials"))
		Expect(apierrors.IsNotFound(get(&batchv1.Job{}, secBuildNS, "hijack-opaque")())).To(BeTrue())
		Expect(apierrors.IsNotFound(get(&batchv1.Job{}, secBuildNS, "hijack-runtime")())).To(BeTrue())
	})
})

func getImageBuildIn(ns, name string) *v1.ImageBuild {
	b := &v1.ImageBuild{}
	ExpectWithOffset(1, get(b, ns, name)()).To(Succeed())
	return b
}
