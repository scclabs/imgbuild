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
		CachePVCReady:   true,
		Config: Config{
			Registry:                 "harbor.example.com",
			CustomCAConfigMapName:    "imgbuild-ca",
			HTTPProxy:                "http://proxy.corp:8080",
			HTTPSProxy:               "http://proxy.corp:8443",
			NoProxy:                  "harbor.example.com",
			AllowedBaseImagePrefixes: []string{"harbor.example.com/base/"},
			CacheClaimName:           "imgbuild-cache",
			CacheMaxBytes:            1024 * 1024 * 1024,
			ScratchStorageClass:      "local-nvme",
			LayerCompression:         LayerCompressionZstd,
			BuildRunEnv:              map[string]string{"PIP_INDEX_URL": "https://pypi.internal/simple"},
			MaxImageSize:             resource.MustParse("50Gi"),
			MaxLayerBytes:            resource.MustParse("32Gi"),
			MaxFileBytes:             resource.MustParse("8Gi"),
			MaxLayerEntries:          800000,
			PushMemoryLimit:          resource.MustParse("4Gi"),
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
			Platform: "linux/arm64",
			Timeout:  &metav1.Duration{Duration: 90 * time.Minute},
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
		"--layer-compression=zstd",
		"--run-env=PIP_INDEX_URL=https://pypi.internal/simple",
		"--max-layer-bytes=34359738368",
		"--max-file-bytes=8589934592",
		"--max-layer-entries=800000",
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
	if !slices.Contains(pushC.Args, "--cache-to=harbor.example.com/team-a/app:cache-main") ||
		!slices.Contains(pushC.Args, "--max-image-bytes=53687091200") {
		t.Errorf("push container missing expected args in %v", pushC.Args)
	}
	if pushC.Resources.Limits.Memory().String() != "4Gi" {
		t.Errorf("push memory limit = %s, want 4Gi", pushC.Resources.Limits.Memory().String())
	}
	for _, v := range pod.Volumes {
		if (v.Name == volWork || v.Name == volOCI) && (v.Ephemeral == nil || *v.Ephemeral.VolumeClaimTemplate.Spec.StorageClassName != "local-nvme") {
			t.Errorf("expected Generic Ephemeral Volume with storageClass local-nvme for %s, got %+v", v.Name, v.VolumeSource)
		}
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

func TestCopyJobAndBaseImagePackagesAndCustomRegistryPolicy(t *testing.T) {
	// 1. Custom destination.registry rejected by default, allowed when opted in.
	customSpec := v1.ImageBuildSpec{
		Source: v1.ImageBuildSource{Dockerfile: "FROM scratch\n"},
		Destination: v1.ImageBuildDestination{
			Registry:   "external.example.com",
			Repository: "app",
			Tags:       []v1.ImageBuildTag{"v1"},
		},
	}
	if err := ValidateWithConfig("custom-deny", customSpec, Config{Registry: "harbor.example.com"}); err == nil {
		t.Fatal("expected custom destination.registry to be rejected when AllowCustomDestinationRegistry=false")
	}
	if err := ValidateWithConfig("custom-allow", customSpec, Config{
		Registry:                       "harbor.example.com",
		AllowCustomDestinationRegistry: true,
	}); err != nil {
		t.Fatalf("expected custom destination.registry to succeed when allowed: %v", err)
	}

	// 2. External image copy Job rendering.
	copyJob, err := Job(Options{
		Name:            "import-pytorch",
		SourceNamespace: "team-a",
		PushSecretName:  "imgbuild-registry",
		PullSecretNames: []string{"pull-1"},
		Config: Config{
			Registry:                 "harbor.example.com",
			MaxImageSize:             resource.MustParse("50Gi"),
			AllowedBaseImagePrefixes: []string{"nvcr.io/nvidia/"},
		},
		Spec: v1.ImageBuildSpec{
			Source: v1.ImageBuildSource{
				Image: &v1.ImageSource{
					Ref:                  "nvcr.io/nvidia/pytorch:24.08-py3",
					CredentialsSecretRef: "ngc-pull",
					PreserveAllPlatforms: true,
				},
			},
			Destination: v1.ImageBuildDestination{
				Repository: "base/pytorch",
				Tags:       []v1.ImageBuildTag{"24.08"},
			},
		},
	})
	if err != nil {
		t.Fatalf("Job(source.image): %v", err)
	}
	if len(copyJob.Spec.Template.Spec.InitContainers) != 0 || len(copyJob.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("copy Job must have 0 init containers and 1 copy container")
	}
	cc := copyJob.Spec.Template.Spec.Containers[0]
	if cc.Name != ContainerCopy || cc.SecurityContext == nil || !*cc.SecurityContext.ReadOnlyRootFilesystem {
		t.Fatalf("copy container violates restricted PSS: %+v", cc)
	}
	for _, want := range []string{
		"copy",
		"--source=nvcr.io/nvidia/pytorch:24.08-py3",
		"--destination=harbor.example.com/team-a/base/pytorch:24.08",
		"--preserve-all-platforms=true",
		"--pull-auth-dir=" + pullAuthDir,
		"--pull-auth-dir=" + sourceAuthDir,
		"--auth-dir=" + pushAuthDir,
		"--max-image-bytes=53687091200",
	} {
		if !slices.Contains(cc.Args, want) {
			t.Errorf("copy container missing arg %q in %v", want, cc.Args)
		}
	}

	// 3. BaseImage + structured packages + shell synthesis and --preserve-base-user=true.
	pkgJob, err := Job(Options{
		Name:            "ai-env",
		SourceNamespace: "team-a",
		PushSecretName:  "imgbuild-registry",
		CachePVCReady:   false,
		Config: Config{
			Registry:       "harbor.example.com",
			CacheClaimName: "missing-pvc",
		},
		Spec: v1.ImageBuildSpec{
			Source: v1.ImageBuildSource{
				BaseImage: "ubuntu:22.04",
				Packages: &v1.ImageBuildPackages{
					Apt: []string{"curl", "git"},
					Pip: []string{"torch==2.5.0", "transformers>=4.45"},
				},
				Script: "echo ready",
				Shell:  "bash",
			},
			Destination: v1.ImageBuildDestination{
				Repository: "ai/env",
				Tags:       []v1.ImageBuildTag{"v1"},
			},
		},
	})
	if err != nil {
		t.Fatalf("Job(packages): %v", err)
	}
	bc := pkgJob.Spec.Template.Spec.InitContainers[0]
	if !slices.Contains(bc.Args, "--preserve-base-user=true") {
		t.Errorf("synthesized baseImage build must pass --preserve-base-user=true: %v", bc.Args)
	}
	for _, v := range pkgJob.Spec.Template.Spec.Volumes {
		if v.Name == volCache {
			t.Fatal("missing cache PVC must not be mounted when CachePVCReady=false")
		}
	}
	df := EffectiveDockerfile(v1.ImageBuildSource{
		BaseImage: "ubuntu:22.04",
		Packages:  &v1.ImageBuildPackages{Pip: []string{"vllm"}},
		Shell:     "auto",
	})
	if !strings.Contains(df, "command -v bash") {
		t.Errorf("auto shell Dockerfile unexpected: %s", df)
	}

	// Reject shell injection in package specifier.
	badPkg := v1.ImageBuildSpec{
		Source: v1.ImageBuildSource{
			BaseImage: "ubuntu:22.04",
			Packages:  &v1.ImageBuildPackages{Pip: []string{"torch; rm -rf /"}},
		},
		Destination: v1.ImageBuildDestination{Repository: "ai/env", Tags: []v1.ImageBuildTag{"v1"}},
	}
	if err := Validate("bad-pkg", badPkg); err == nil {
		t.Fatal("expected shell metacharacter in package specifier to be rejected")
	}

	// ParseTerminationResult handles both JSON and legacy bare digest.
	d := "sha256:" + strings.Repeat("a", 64)
	if got := ParseTerminationResult(d); got.Digest != d {
		t.Fatalf("legacy digest parse = %+v", got)
	}
	jres := ParseTerminationResult(`{"digest":"` + d + `","sizeBytes":1234,"layerCount":3,"warnings":["warn1"]}`)
	if jres.Digest != d || jres.SizeBytes != 1234 || jres.LayerCount != 3 || len(jres.Warnings) != 1 {
		t.Fatalf("JSON termination parse = %+v", jres)
	}
}

func TestHardenedValidationAndEphemeralPullPrecedence(t *testing.T) {
	// 1. Ephemeral pull secret must be mounted separately AFTER user pull secrets.
	job, err := Job(Options{
		Name:                    "tok-prec",
		SourceNamespace:         "team-a",
		PushSecretName:          "imgbuild-job-1234-push",
		PullSecretNames:         []string{"zzz-user-pull"},
		EphemeralPullSecretName: "imgbuild-job-1234-pull",
		Config: Config{
			Registry:       "registry.example.com",
			ProxyStrictDNS: true,
		},
		Spec: v1.ImageBuildSpec{
			Source:      v1.ImageBuildSource{Dockerfile: "FROM scratch\n"},
			Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
		},
	})
	if err != nil {
		t.Fatalf("Job: %v", err)
	}
	bc := job.Spec.Template.Spec.InitContainers[0]
	pullIdx := slices.Index(bc.Args, "--auth-dir="+pullAuthDir)
	jobPullIdx := slices.Index(bc.Args, "--auth-dir="+jobPullAuthDir)
	if pullIdx < 0 || jobPullIdx < 0 || jobPullIdx <= pullIdx {
		t.Fatalf("ephemeral pull auth dir must follow user pull auth dir: args=%v", bc.Args)
	}
	if !slices.Contains(bc.Args, "--proxy-strict-dns=true") {
		t.Fatalf("missing --proxy-strict-dns=true in %v", bc.Args)
	}
	// Inline build without git/archive must omit meta volume and use 1Mi src limit.
	for _, v := range job.Spec.Template.Spec.Volumes {
		if v.Name == volMeta {
			t.Fatal("meta volume should not be created when no git/archive source exists")
		}
		if v.Name == volSrc && (v.EmptyDir == nil || v.EmptyDir.SizeLimit == nil || v.EmptyDir.SizeLimit.String() != "1Mi") {
			t.Fatalf("inline build volSrc should have 1Mi limit, got %+v", v.VolumeSource)
		}
	}

	// 2. Requests exceeding default limits must fail validation.
	cfgWithLimits := Config{
		Registry: "registry.example.com",
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
		},
	}
	reqSpec := v1.ImageBuildSpec{
		Source:      v1.ImageBuildSource{Dockerfile: "FROM scratch\n"},
		Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
		Resources: &corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")},
		},
	}
	if err := ValidateWithConfig("req-over-lim", reqSpec, cfgWithLimits); err == nil {
		t.Fatal("expected error when effective CPU request exceeds limit")
	}

	// 3. 64 KiB script must fit inside synthesized Dockerfile cap.
	bigScript := v1.ImageBuildSpec{
		Source: v1.ImageBuildSource{
			BaseImage: "ubuntu:22.04",
			Script:    strings.Repeat("a", 65536),
		},
		Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
	}
	if err := ValidateWithConfig("big-script", bigScript, Config{Registry: "registry.example.com"}); err != nil {
		t.Fatalf("64KiB script should pass validation, got: %v", err)
	}

	// 4. source.image with non-nil cache (even enabled=false) must be rejected.
	imgWithCache := v1.ImageBuildSpec{
		Source:      v1.ImageBuildSource{Image: &v1.ImageSource{Ref: "registry.example.com/public/a:v1"}},
		Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
		Cache:       &v1.ImageBuildCache{Enabled: false, Tag: "buildcache"},
	}
	if err := ValidateWithConfig("img-cache", imgWithCache, Config{Registry: "registry.example.com"}); err == nil {
		t.Fatal("expected error combining source.image with spec.cache")
	}

	// 5. AllowedBaseImagePrefixes checked upfront for source.image and source.baseImage.
	if err := ValidateWithConfig("bad-img-prefix", v1.ImageBuildSpec{
		Source:      v1.ImageBuildSource{Image: &v1.ImageSource{Ref: "evil.io/a:v1"}},
		Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
	}, Config{Registry: "registry.example.com", AllowedBaseImagePrefixes: []string{"registry.example.com/public/"}}); err == nil {
		t.Fatal("expected source.image prefix rejection")
	}

	// 6. >57 char source namespace rejected in Job().
	if _, err := Job(Options{
		Name:            "long-ns-build",
		SourceNamespace: strings.Repeat("a", 58),
		PushSecretName:  "imgbuild-registry",
		Config:          Config{Registry: "registry.example.com"},
		Spec: v1.ImageBuildSpec{
			Source:      v1.ImageBuildSource{Dockerfile: "FROM scratch\n"},
			Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
		},
	}); err == nil {
		t.Fatal("expected error when <ns>-build exceeds 63 chars")
	}

	// 7. Source credentialsSecretRef must reject push Secret names, and host:port prefixes + traversal checks work.
	if err := ValidateInNamespace("team-a", "git-push-sec", v1.ImageBuildSpec{
		Source: v1.ImageBuildSource{
			Git: &v1.GitSource{URL: "https://git.example.com/org/repo.git", CredentialsSecretRef: "imgbuild-registry"},
		},
		Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
	}, Config{Registry: "registry.example.com:7443"}); err == nil {
		t.Fatal("expected git.credentialsSecretRef referencing push Secret to be rejected")
	}
	portCfg := Config{
		Registry:                 "registry.example.com:7443",
		AllowedBaseImagePrefixes: []string{"registry.example.com:7443/public/"},
	}
	if err := ValidateInNamespace("team-a", "port-base-ok", v1.ImageBuildSpec{
		Source: v1.ImageBuildSource{
			BaseImage: "registry.example.com:7443/public/ubuntu:24.04",
			Script:    "echo ok",
		},
		Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
		Cache: &v1.ImageBuildCache{
			Enabled:      true,
			ExtraSources: []string{"registry.example.com:7443/team-a/app:cache"},
		},
	}, portCfg); err != nil {
		t.Fatalf("expected host:port allowed prefix and tenant extraSource to succeed: %v", err)
	}
	if err := ValidateInNamespace("team-a", "dot-traversal-deny", v1.ImageBuildSpec{
		Source: v1.ImageBuildSource{
			BaseImage: "registry.example.com:7443/public/../team-b/secret:v1",
			Script:    "echo nope",
		},
		Destination: v1.ImageBuildDestination{Repository: "app", Tags: []v1.ImageBuildTag{"v1"}},
	}, portCfg); err == nil {
		t.Fatal("expected .. traversal in baseImage to be rejected")
	}
}
