package imagebuild

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/naming"
)

const testDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func gitSource(contextPath, dockerfilePath string) *v1.GitSource {
	return &v1.GitSource{URL: "https://example.com/app.git", Revision: "main", ContextPath: contextPath, DockerfilePath: dockerfilePath}
}

func testConfig() Config {
	return Config{
		ExecutorImage:    "ghcr.io/scclabs/imgbuild-executor:test",
		Registry:         "registry.registry.svc.cluster.local:5000",
		RegistryInsecure: true,
		RegistryMirrors:  map[string]string{"docker.io": "mirror.example.com/docker.io"},
		StorageLimit:     resource.MustParse("10Gi"),
		JobTTL:           time.Hour,
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")},
		},
	}
}

func testOptions(spec v1.ImageBuildSpec) Options {
	return Options{
		Name:            "app",
		SourceNamespace: "proj",
		PushSecretName:  naming.DefaultPushSecretName,
		Spec:            spec,
		Config:          testConfig(),
	}
}

func dest(tags ...string) v1.ImageBuildDestination {
	d := v1.ImageBuildDestination{Repository: "team/app"}
	for _, t := range tags {
		d.Tags = append(d.Tags, v1.ImageBuildTag(t))
	}
	return d
}

func mustJob(t *testing.T, o Options) *batchv1.Job {
	t.Helper()
	job, err := Job(o)
	if err != nil {
		t.Fatalf("Job() error = %v", err)
	}
	return job
}

func container(t *testing.T, job *batchv1.Job, name string) corev1.Container {
	t.Helper()
	spec := job.Spec.Template.Spec
	for _, c := range append(slices.Clone(spec.InitContainers), spec.Containers...) {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("container %q not found", name)
	return corev1.Container{}
}

func hasContainer(job *batchv1.Job, name string) bool {
	spec := job.Spec.Template.Spec
	for _, c := range append(slices.Clone(spec.InitContainers), spec.Containers...) {
		if c.Name == name {
			return true
		}
	}
	return false
}

func mount(c corev1.Container, volume string) *corev1.VolumeMount {
	for i := range c.VolumeMounts {
		if c.VolumeMounts[i].Name == volume {
			return &c.VolumeMounts[i]
		}
	}
	return nil
}

func findVolume(job *batchv1.Job, name string) *corev1.Volume {
	for i := range job.Spec.Template.Spec.Volumes {
		if v := &job.Spec.Template.Spec.Volumes[i]; v.Name == name {
			return v
		}
	}
	return nil
}

func TestCleanPath(t *testing.T) {
	tests := []struct {
		in, want string
		wantErr  bool
	}{
		{in: "", want: "."},
		{in: ".", want: "."},
		{in: "app/src", want: "app/src"},
		{in: "./app/", want: "app"},
		{in: "app/../lib", want: "lib"},
		{in: "/etc/passwd", wantErr: true},
		{in: "../secret", wantErr: true},
		{in: "app/../../secret", wantErr: true},
	}
	for _, tt := range tests {
		got, err := CleanPath(tt.in)
		if (err != nil) != tt.wantErr {
			t.Errorf("CleanPath(%q) error = %v, wantErr %v", tt.in, err, tt.wantErr)
			continue
		}
		if got != tt.want {
			t.Errorf("CleanPath(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestLayout(t *testing.T) {
	inline := "/workspace/dockerfile/Dockerfile"
	tests := []struct {
		name              string
		src               v1.ImageBuildSource
		wantContext, want string
		wantErr           bool
	}{
		{name: "repository root", src: v1.ImageBuildSource{Git: gitSource(".", "Dockerfile")},
			wantContext: "/workspace/src", want: "/workspace/src/Dockerfile"},
		{name: "nested", src: v1.ImageBuildSource{Git: gitSource("svc/api", "svc/api/build/Dockerfile.prod")},
			wantContext: "/workspace/src/svc/api", want: "/workspace/src/svc/api/build/Dockerfile.prod"},
		{name: "inline wins", src: v1.ImageBuildSource{Git: gitSource("svc", "Dockerfile"), Dockerfile: "FROM alpine"},
			wantContext: "/workspace/src/svc", want: inline},
		{name: "inline without repository", src: v1.ImageBuildSource{Dockerfile: "FROM alpine"},
			wantContext: "/workspace/src", want: inline},
		{name: "nothing", src: v1.ImageBuildSource{}, wantErr: true},
		{name: "context escapes", src: v1.ImageBuildSource{Git: gitSource("../x", "Dockerfile")}, wantErr: true},
		{name: "absolute Dockerfile", src: v1.ImageBuildSource{Git: gitSource(".", "/etc/Dockerfile")}, wantErr: true},
		{name: "Dockerfile is root", src: v1.ImageBuildSource{Git: gitSource(".", ".")}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, df, err := layout(tt.src)
			if (err != nil) != tt.wantErr {
				t.Fatalf("layout() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && (ctx != tt.wantContext || df != tt.want) {
				t.Errorf("layout() = (%q, %q), want (%q, %q)", ctx, df, tt.wantContext, tt.want)
			}
		})
	}
}

func TestImageRefsAndRepositoryPath(t *testing.T) {
	cfg := Config{Registry: "harbor.example.com/", RepositoryPrefix: "ws-"}
	got := cfg.ImageRefsFor("team-a", dest("v1", "latest"))
	want := []string{"harbor.example.com/ws-team-a/team/app:v1", "harbor.example.com/ws-team-a/team/app:latest"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ImageRefsFor() = %v, want %v", got, want)
	}
	override := dest("v1")
	override.Registry = "ghcr.io/scclabs"
	if got := cfg.ImageRefsFor("team-a", override); got[0] != "ghcr.io/scclabs/team-a/team/app:v1" {
		t.Errorf("override ImageRefsFor() = %v, prefix must not apply", got)
	}
}

func TestParseDigest(t *testing.T) {
	for msg, want := range map[string]string{
		testDigest + "\n":              testDigest,
		"":                             "",
		"sha256:abc":                   "",
		strings.ToUpper(testDigest):    "",
		"error: push denied":           "",
		"log line\n" + testDigest + "": "",
	} {
		if got := ParseDigest(msg); got != want {
			t.Errorf("ParseDigest(%q) = %q, want %q", msg, got, want)
		}
	}
}

// TestJobThreeStages checks the privilege split: only push sees the push
// Secret, only build runs user code, and clone sees no credentials at all.
func TestJobThreeStages(t *testing.T) {
	o := testOptions(v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: gitSource("svc", "svc/Dockerfile")}, Destination: dest("v1", "latest")})
	o.PullSecretNames = []string{"zz-pull", "aa-pull"}
	job := mustJob(t, o)
	spec := job.Spec.Template.Spec

	if job.Namespace != "proj-build" || job.Name != "app" {
		t.Fatalf("Job %s/%s, want proj-build/app", job.Namespace, job.Name)
	}
	if got := []string{spec.InitContainers[0].Name, spec.InitContainers[1].Name, spec.Containers[0].Name}; !slices.Equal(got, []string{"clone", "build", "push"}) {
		t.Fatalf("containers = %v", got)
	}

	clone, build, push := container(t, job, ContainerClone), container(t, job, ContainerBuild), container(t, job, ContainerPush)
	for _, c := range []corev1.Container{clone, build} {
		if mount(c, volPush) != nil {
			t.Errorf("%s mounts the push Secret", c.Name)
		}
	}
	if mount(clone, volPull) != nil {
		t.Error("clone mounts the pull Secrets")
	}
	if m := mount(push, volPush); m == nil || !m.ReadOnly || m.MountPath != pushAuthDir {
		t.Errorf("push mount = %+v", m)
	}
	if m := mount(build, volSrc); m == nil || !m.ReadOnly {
		t.Errorf("build must mount the source read-only: %+v", m)
	}
	if m := mount(push, volOCI); m == nil || !m.ReadOnly {
		t.Errorf("push must mount the layout read-only: %+v", m)
	}
	if m := mount(build, volPull); m == nil || !m.ReadOnly {
		t.Errorf("build pull mount = %+v", m)
	}

	if !slices.Equal(clone.Args[:4], []string{"clone", "--url=https://example.com/app.git", "--revision=main", "--dest=/workspace/src"}) {
		t.Errorf("clone args = %q", clone.Args)
	}
	if slices.ContainsFunc(clone.Args, func(a string) bool { return strings.Contains(a, "registry") }) {
		t.Errorf("clone must not be allowed to reach the registry: %q", clone.Args)
	}
	for _, want := range []string{
		"build", "--context=/workspace/src/svc", "--dockerfile=/workspace/src/svc/Dockerfile",
		"--oci-layout=/workspace/oci", "--auth-dir=" + pullAuthDir,
		"--registry-mirror=docker.io=mirror.example.com/docker.io",
		"--insecure-registry=registry.registry.svc.cluster.local:5000",
		"--allow-host=registry.registry.svc.cluster.local:5000", "--allow-host=mirror.example.com",
	} {
		if !slices.Contains(build.Args, want) {
			t.Errorf("build args %q miss %q", build.Args, want)
		}
	}
	for _, want := range []string{
		"push", "--destination=registry.registry.svc.cluster.local:5000/proj/team/app:v1",
		"--destination=registry.registry.svc.cluster.local:5000/proj/team/app:latest",
		"--termination-log=/dev/termination-log", "--auth-dir=" + pushAuthDir,
	} {
		if !slices.Contains(push.Args, want) {
			t.Errorf("push args %q miss %q", push.Args, want)
		}
	}
	// Pull and push credentials stay separate: pull-auth-dir is only for remote base layers,
	// while auth-dir is only for destination pushes.
	if !slices.Contains(push.Args, "--pull-auth-dir="+pullAuthDir) || !slices.Contains(push.Args, "--auth-dir="+pushAuthDir) {
		t.Errorf("push args missing separated auth dirs: %q", push.Args)
	}
	if slices.Contains(push.Args, "--auth-dir="+pullAuthDir) {
		t.Errorf("push must not mix pullAuthDir into push --auth-dir: %q", push.Args)
	}

	pull := findVolume(job, volPull)
	if pull == nil || pull.Projected == nil || len(pull.Projected.Sources) != 2 {
		t.Fatalf("pull volume = %+v", pull)
	}
	first := pull.Projected.Sources[0].Secret
	if first.Name != "aa-pull" || first.Items[0].Path != "000-aa-pull.json" || first.Optional == nil || !*first.Optional {
		t.Errorf("first pull projection = %+v", first)
	}
	if v := findVolume(job, volPush); v == nil || v.Secret.SecretName != naming.DefaultPushSecretName || v.Secret.Items[0].Path != "config.json" {
		t.Errorf("push volume = %+v", v)
	}
	for _, c := range []corev1.Container{clone, build, push} {
		if c.TerminationMessagePolicy != corev1.TerminationMessageFallbackToLogsOnError {
			t.Errorf("%s termination message policy = %q", c.Name, c.TerminationMessagePolicy)
		}
	}
	if build.Resources.Limits.Memory().String() != "4Gi" {
		t.Errorf("build resources = %+v", build.Resources)
	}
}

func TestJobRestrictedPodSecurity(t *testing.T) {
	job := mustJob(t, testOptions(v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: gitSource(".", "Dockerfile")}, Destination: dest("v1")}))
	spec := job.Spec.Template.Spec
	if spec.HostNetwork || spec.HostPID || spec.HostIPC {
		t.Fatal("pod must not use host namespaces")
	}
	if spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken {
		t.Fatal("service account token must not be mounted")
	}
	if spec.EnableServiceLinks == nil || *spec.EnableServiceLinks {
		t.Fatal("service links must be disabled")
	}
	if spec.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault || !*spec.SecurityContext.RunAsNonRoot {
		t.Fatalf("pod security context = %+v", spec.SecurityContext)
	}
	for _, v := range spec.Volumes {
		if v.HostPath != nil {
			t.Fatalf("hostPath volume %q", v.Name)
		}
		if v.EmptyDir != nil && v.EmptyDir.SizeLimit == nil {
			t.Errorf("emptyDir %q has no size limit", v.Name)
		}
	}
	for _, c := range append(slices.Clone(spec.InitContainers), spec.Containers...) {
		sc := c.SecurityContext
		if sc == nil || !*sc.RunAsNonRoot || *sc.RunAsUser != builderUID || !*sc.ReadOnlyRootFilesystem ||
			*sc.AllowPrivilegeEscalation || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault ||
			!slices.Equal(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) || len(sc.Capabilities.Add) > 0 {
			t.Errorf("%s security context not restricted: %+v", c.Name, sc)
		}
		if mount(c, volTmp) == nil {
			t.Errorf("%s has no writable /tmp", c.Name)
		}
	}
	if *job.Spec.BackoffLimit != 0 || *job.Spec.TTLSecondsAfterFinished != 3600 || *job.Spec.ActiveDeadlineSeconds != 3600 {
		t.Errorf("job spec = %+v", job.Spec)
	}
}

func TestJobInlineDockerfileUsesDownwardAPI(t *testing.T) {
	df := "FROM alpine\nRUN echo hi\n"
	job := mustJob(t, testOptions(v1.ImageBuildSpec{Source: v1.ImageBuildSource{Dockerfile: df}, Destination: dest("v1")}))
	if hasContainer(job, ContainerClone) {
		t.Error("no clone container without a repository")
	}
	if got := job.Spec.Template.Annotations[naming.AnnotationDockerfile]; got != df {
		t.Errorf("annotation = %q", got)
	}
	v := findVolume(job, volDockerfile)
	if v == nil || v.DownwardAPI == nil || v.DownwardAPI.Items[0].FieldRef.FieldPath != "metadata.annotations['"+naming.AnnotationDockerfile+"']" {
		t.Fatalf("dockerfile volume = %+v", v)
	}
	build := container(t, job, ContainerBuild)
	if !slices.Contains(build.Args, "--dockerfile=/workspace/dockerfile/Dockerfile") {
		t.Errorf("build args = %q", build.Args)
	}
	if findVolume(job, volPull) != nil || slices.ContainsFunc(build.Args, func(a string) bool { return strings.HasPrefix(a, "--auth-dir") }) {
		t.Error("no pull credentials without pull Secrets")
	}
}

func TestJobOptionalSettings(t *testing.T) {
	o := testOptions(v1.ImageBuildSpec{Source: v1.ImageBuildSource{Dockerfile: "FROM alpine"}, Destination: dest("v1")})
	o.Config.RuntimeClassName = "gvisor"
	o.Config.NodeSelector = map[string]string{"pool": "build"}
	o.Config.Tolerations = []corev1.Toleration{{Key: "build", Operator: corev1.TolerationOpExists}}
	o.Config.CacheClaimName = "imgbuild-cache"
	o.CachePVCReady = true
	o.Config.AllowedHosts = []string{"git.internal"}
	o.Config.AllowedCIDRs = []string{"10.1.0.0/16"}
	o.Config.RegistryInsecure = false
	job := mustJob(t, o)
	spec := job.Spec.Template.Spec
	if *spec.RuntimeClassName != "gvisor" || spec.NodeSelector["pool"] != "build" || len(spec.Tolerations) != 1 {
		t.Errorf("pod spec = %+v", spec)
	}
	if v := findVolume(job, volCache); v == nil || v.PersistentVolumeClaim.ClaimName != "imgbuild-cache" {
		t.Errorf("cache volume = %+v", v)
	}
	build := container(t, job, ContainerBuild)
	for _, want := range []string{"--cache-dir=/workspace/cache", "--allow-host=git.internal", "--allow-cidr=10.1.0.0/16"} {
		if !slices.Contains(build.Args, want) {
			t.Errorf("build args %q miss %q", build.Args, want)
		}
	}
	if slices.ContainsFunc(build.Args, func(a string) bool { return strings.HasPrefix(a, "--insecure-registry") }) {
		t.Error("insecure registry flag set while RegistryInsecure is off")
	}
}

func TestJobRequiresPushSecretAndRegistry(t *testing.T) {
	o := testOptions(v1.ImageBuildSpec{Source: v1.ImageBuildSource{Dockerfile: "FROM alpine"}, Destination: dest("v1")})
	o.PushSecretName = ""
	if _, err := Job(o); err == nil {
		t.Error("Job() without a push Secret succeeded")
	}
	o = testOptions(o.Spec)
	o.Config.Registry = ""
	if _, err := Job(o); err == nil {
		t.Error("Job() without a registry succeeded")
	}
}

func TestBaseImageScriptSynthesis(t *testing.T) {
	src := v1.ImageBuildSource{BaseImage: "ubuntu:24.04", Script: "apt-get update\n"}
	df := EffectiveDockerfile(src)
	if !strings.HasPrefix(df, "FROM ubuntu:24.04\nUSER root\nRUN printf '%s' '") || !strings.Contains(df, "command -v bash") {
		t.Errorf("synthesized Dockerfile:\n%s", df)
	}
	d := dest("v2")
	d.Registry = "override.example.com/custom"
	o := testOptions(v1.ImageBuildSpec{Source: src, Destination: d})
	o.Config.Registry = ""
	o.Config.AllowCustomDestinationRegistry = true
	push := container(t, mustJob(t, o), ContainerPush)
	if !slices.Contains(push.Args, "--destination=override.example.com/custom/proj/team/app:v2") {
		t.Errorf("push args = %q", push.Args)
	}
}

func TestConfigValidate(t *testing.T) {
	if err := testConfig().Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}
	for name, mutate := range map[string]func(*Config){
		"runtime class": func(c *Config) { c.RuntimeClassName = "Bad_Class" },
		"registry":      func(c *Config) { c.Registry = "https://harbor" },
		"prefix":        func(c *Config) { c.RepositoryPrefix = "../x" },
		"mirror host":   func(c *Config) { c.RegistryMirrors = map[string]string{"Docker.IO ": "m.example.com"} },
		"mirror":        func(c *Config) { c.RegistryMirrors = map[string]string{"docker.io": "http://m"} },
		"allowed host":  func(c *Config) { c.AllowedHosts = []string{"a b"} },
		"allowed cidr":  func(c *Config) { c.AllowedCIDRs = []string{"nope"} },
		"cache claim":   func(c *Config) { c.CacheClaimName = "Bad_Claim" },
		"negative TTL":  func(c *Config) { c.JobTTL = -time.Second },
	} {
		c := testConfig()
		mutate(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("Validate() accepted invalid %s", name)
		}
	}
	if (Config{}).EffectiveExecutorImage() != DefaultExecutorImage {
		t.Error("EffectiveExecutorImage() default")
	}
}

func TestValidateSecurityVectors(t *testing.T) {
	git := func(url, rev string) v1.ImageBuildSpec {
		return v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: &v1.GitSource{URL: url, Revision: rev}}, Destination: dest("v1")}
	}
	inline := func(d v1.ImageBuildDestination) v1.ImageBuildSpec {
		return v1.ImageBuildSpec{Source: v1.ImageBuildSource{Dockerfile: "FROM alpine"}, Destination: d}
	}
	attacks := map[string]v1.ImageBuildSpec{
		"SSRF loopback":               git("https://127.0.0.1:6443/repo.git", ""),
		"SSRF loopback IPv6":          git("https://[::1]/repo.git", ""),
		"SSRF mapped loopback":        git("https://[::ffff:127.0.0.1]/repo.git", ""),
		"SSRF metadata":               git("https://169.254.169.254/latest/meta-data", ""),
		"SSRF metadata DNS":           git("https://metadata.google.internal/computeMetadata", ""),
		"SSRF localhost":              git("https://localhost/repo.git", ""),
		"SSRF kubernetes":             git("https://kubernetes.default.svc/api", ""),
		"non-https":                   git("file:///etc/passwd", ""),
		"embedded credentials":        git("https://user:s3cr3t@example.com/repo.git", ""),
		"revision option injection":   git("https://example.com/app.git", "--upload-pack=id"),
		"revision newline":            git("https://example.com/app.git", "main\n--exec=id"),
		"baseImage directive":         {Source: v1.ImageBuildSource{BaseImage: `alpine"RUN`, Script: "echo"}, Destination: dest("v1")},
		"baseImage dash":              {Source: v1.ImageBuildSource{BaseImage: "-alpine", Script: "echo"}, Destination: dest("v1")},
		"baseImage without script":    {Source: v1.ImageBuildSource{BaseImage: "alpine"}, Destination: dest("v1")},
		"script without baseImage":    {Source: v1.ImageBuildSource{Script: "echo"}, Destination: dest("v1")},
		"dockerfilePath dash":         {Source: v1.ImageBuildSource{Git: gitSource(".", "-Dockerfile")}, Destination: dest("v1")},
		"registry traversal":          inline(v1.ImageBuildDestination{Registry: "harbor.example.com/..", Repository: "a", Tags: []v1.ImageBuildTag{"v1"}}),
		"registry scheme":             inline(v1.ImageBuildDestination{Registry: "https://bad.registry", Repository: "a", Tags: []v1.ImageBuildTag{"v1"}}),
		"registry metadata":           inline(v1.ImageBuildDestination{Registry: "169.254.169.254", Repository: "a", Tags: []v1.ImageBuildTag{"v1"}}),
		"registry localhost":          inline(v1.ImageBuildDestination{Registry: "localhost:5000", Repository: "a", Tags: []v1.ImageBuildTag{"v1"}}),
		"credentialsSecretRef escape": inline(v1.ImageBuildDestination{CredentialsSecretRef: "../ns/secret", Repository: "a", Tags: []v1.ImageBuildTag{"v1"}}),
		"tag injection":               inline(v1.ImageBuildDestination{Repository: "a", Tags: []v1.ImageBuildTag{"v1,x=y"}}),
		"no tags":                     inline(v1.ImageBuildDestination{Repository: "a"}),
		"oversized inline Dockerfile": {Source: v1.ImageBuildSource{Dockerfile: "FROM alpine\n" + strings.Repeat("#", MaxInlineDockerfileBytes)}, Destination: dest("v1")},
	}
	for name, spec := range attacks {
		if err := Validate("app", spec); err == nil {
			t.Errorf("Validate() allowed %s", name)
		}
	}
	if err := Validate("Bad_Name", inline(dest("v1"))); err == nil {
		t.Error("Validate() accepted an invalid name")
	}
	// Cluster-internal Git hosts are checked at dial time, not rejected up front.
	internal := v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: gitSource(".", "Dockerfile")}, Destination: dest("v1")}
	internal.Source.Git.URL = "https://gitea.gitea.svc.cluster.local/a/b.git"
	if err := Validate("app", internal); err != nil {
		t.Errorf("Validate() rejected an internal Git host: %v", err)
	}
}
