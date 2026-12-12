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

package imagebuild

import (
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
)

func TestJobSecurityBoundariesForNewFeatures(t *testing.T) {
	depth := int32(0)
	job, err := Job(Options{
		Name:            "app-build",
		SourceNamespace: "team-a",
		PushSecretName:  "imgbuild-registry",
		PullSecretNames: []string{"pull-1"},
		Config: Config{
			Registry:                 "harbor.example.com",
			CustomCAConfigMapName:    "imgbuild-ca",
			HTTPProxy:                "http://proxy.corp:8080",
			HTTPSProxy:               "http://proxy.corp:8443",
			NoProxy:                  "harbor.example.com",
			AllowedBaseImagePrefixes: []string{"harbor.example.com/base/"},
			CacheClaimName:           "imgbuild-cache",
			CacheMaxBytes:            1024 * 1024 * 1024,
			MaxBuildTimeout:          2 * time.Hour,
			MaxBuildCPULimit:         resource.MustParse("8"),
			MaxBuildMemoryLimit:      resource.MustParse("16Gi"),
		},
		Spec: v1.ImageBuildSpec{
			Source: v1.ImageBuildSource{
				Git: &v1.GitSource{
					URL:                  "https://git.example.com/team/app.git",
					Revision:             "main",
					DockerfilePath:       "Dockerfile",
					CredentialsSecretRef: "git-token",
					Depth:                &depth,
					Submodules:           true,
				},
			},
			Destination: v1.ImageBuildDestination{
				Repository: "app",
				Tags:       []v1.ImageBuildTag{"v1"},
			},
			Build: &v1.ImageBuildOptions{
				Args:        map[string]string{"ENV": "prod"},
				Target:      "runtime",
				Labels:      map[string]string{"team": "a"},
				Annotations: map[string]string{"org.example/ci": "1"},
				Secrets: []v1.ImageBuildSecretRef{
					{ID: "npmrc", SecretName: "team-npmrc", Key: ".npmrc"},
				},
			},
			Cache: &v1.ImageBuildCache{
				Enabled:      true,
				Tag:          "cache-main",
				ExtraSources: []string{"harbor.example.com/team-a/app:cache-base"},
			},
			Platforms: []v1.ImageBuildPlatform{"linux/arm64"},
			Timeout:   &metav1.Duration{Duration: 90 * time.Minute},
			Resources: &corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("6"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Job render failed: %v", err)
	}

	pod := job.Spec.Template.Spec
	if pod.NodeSelector["kubernetes.io/arch"] != "arm64" || pod.NodeSelector["kubernetes.io/os"] != "linux" {
		t.Fatalf("unexpected nodeSelector: %v", pod.NodeSelector)
	}
	if *job.Spec.ActiveDeadlineSeconds != int64(90*time.Minute/time.Second) {
		t.Fatalf("ActiveDeadlineSeconds = %d, want 5400", *job.Spec.ActiveDeadlineSeconds)
	}

	var cloneC, buildC, pushC *corev1.Container
	for i := range pod.InitContainers {
		switch pod.InitContainers[i].Name {
		case ContainerClone:
			cloneC = &pod.InitContainers[i]
		case ContainerBuild:
			buildC = &pod.InitContainers[i]
		}
	}
	pushC = &pod.Containers[0]

	hasMount := func(c *corev1.Container, vol string) bool {
		for _, m := range c.VolumeMounts {
			if m.Name == vol {
				return true
			}
		}
		return false
	}

	// Strict three-stage credential isolation assertions:
	if !hasMount(cloneC, volGitAuth) || hasMount(cloneC, volPull) || hasMount(cloneC, volPush) || hasMount(cloneC, volBuildSecrets) {
		t.Fatalf("clone container mounts violate isolation: %+v", cloneC.VolumeMounts)
	}
	if hasMount(buildC, volGitAuth) || hasMount(buildC, volPush) || !hasMount(buildC, volPull) || !hasMount(buildC, volBuildSecrets) {
		t.Fatalf("build container mounts violate isolation: %+v", buildC.VolumeMounts)
	}
	if hasMount(pushC, volGitAuth) || hasMount(pushC, volBuildSecrets) || !hasMount(pushC, volPush) || !hasMount(pushC, volPull) {
		t.Fatalf("push container mounts violate isolation: %+v", pushC.VolumeMounts)
	}
	if !hasMount(cloneC, volCA) || !hasMount(buildC, volCA) || !hasMount(pushC, volCA) {
		t.Fatal("custom CA ConfigMap must be mounted into clone, build, and push")
	}

	for _, wantArg := range []string{
		"--build-arg=ENV=prod",
		"--target=runtime",
		"--label=team=a",
		"--annotation=org.example/ci=1",
		"--platform=linux/arm64",
		"--allowed-base-image-prefix=harbor.example.com/base/",
		"--secret=npmrc=/var/run/imgbuild/secrets/npmrc",
		"--cache-from=harbor.example.com/team-a/app:cache-main",
		"--write-cache-metadata=true",
		"--cache-max-bytes=1073741824",
		"--ca-file=/var/run/imgbuild/ca/ca-certificates.crt",
		"--http-proxy=http://proxy.corp:8080",
	} {
		if !slices.Contains(buildC.Args, wantArg) {
			t.Errorf("build container missing arg %q in %v", wantArg, buildC.Args)
		}
	}
	if !slices.Contains(pushC.Args, "--cache-to=harbor.example.com/team-a/app:cache-main") {
		t.Errorf("push container missing --cache-to in %v", pushC.Args)
	}
	if !slices.Contains(cloneC.Args, "--auth-dir="+gitAuthDir) || !slices.Contains(cloneC.Args, "--depth=0") || !slices.Contains(cloneC.Args, "--submodules=true") {
		t.Errorf("clone container args missing git flags: %v", cloneC.Args)
	}
}

func TestValidateRejectsPushSecretAsBuildSecretAndResourceCapExceeded(t *testing.T) {
	baseSpec := v1.ImageBuildSpec{
		Source:      v1.ImageBuildSource{Dockerfile: "FROM scratch\n"},
		Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
	}

	s1 := *baseSpec.DeepCopy()
	s1.Build = &v1.ImageBuildOptions{
		Secrets: []v1.ImageBuildSecretRef{{ID: "leak", SecretName: "imgbuild-registry"}},
	}
	if err := Validate("b1", s1); err == nil || !strings.Contains(err.Error(), "push Secret") {
		t.Fatalf("expected error blocking push secret in build.secrets, got: %v", err)
	}

	s2 := *baseSpec.DeepCopy()
	s2.Timeout = &metav1.Duration{Duration: 5 * time.Hour}
	if err := ValidateWithConfig("b2", s2, Config{MaxBuildTimeout: 2 * time.Hour}); err == nil {
		t.Fatal("expected error when spec.timeout exceeds MaxBuildTimeout")
	}

	s3 := *baseSpec.DeepCopy()
	s3.Resources = &corev1.ResourceRequirements{
		Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("16")},
	}
	if err := ValidateWithConfig("b3", s3, Config{MaxBuildCPULimit: resource.MustParse("4")}); err == nil {
		t.Fatal("expected error when spec.resources exceeds MaxBuildCPULimit")
	}
}

func TestIndexJobRendering(t *testing.T) {
	job, err := IndexJob(IndexJobOptions{
		Name:            "multi",
		SourceNamespace: "team-a",
		PushSecretName:  "imgbuild-registry",
		PlatformDigests: map[string]string{
			"linux/amd64": "sha256:" + strings.Repeat("a", 64),
			"linux/arm64": "sha256:" + strings.Repeat("b", 64),
		},
		Destination: v1.ImageBuildDestination{
			Repository: "app",
			Tags:       []v1.ImageBuildTag{"v1", "latest"},
		},
		Config: Config{Registry: "harbor.example.com"},
	})
	if err != nil {
		t.Fatalf("IndexJob: %v", err)
	}
	if len(job.Spec.Template.Spec.InitContainers) != 0 || len(job.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("IndexJob must have exactly 1 container and 0 init containers")
	}
	c := job.Spec.Template.Spec.Containers[0]
	if c.Name != ContainerIndex || c.SecurityContext == nil || !*c.SecurityContext.ReadOnlyRootFilesystem {
		t.Fatalf("IndexJob container violates restricted PSS: %+v", c)
	}
	if !slices.Contains(c.Args, "--destination=harbor.example.com/team-a/app:v1") ||
		!slices.Contains(c.Args, "--destination=harbor.example.com/team-a/app:latest") {
		t.Fatalf("IndexJob args missing destinations: %v", c.Args)
	}
}
