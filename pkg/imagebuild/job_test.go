package imagebuild

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/naming"
)

const testDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func gitSource(contextPath, dockerfilePath string) *v1.GitSource {
	return &v1.GitSource{URL: "https://example.com/app.git", Revision: "main", ContextPath: contextPath, DockerfilePath: dockerfilePath}
}

func testOptions(spec v1.ImageBuildSpec) Options {
	return Options{
		Name:          "app",
		Namespace:     "proj-build",
		Project:       "proj",
		HarborProject: "proj",
		Spec:          spec,
		Config: Config{
			GitImage:         "alpine/git:v2.54.0",
			Registry:         "harbor.example.com",
			RegistryInsecure: true,
		},
	}
}

func testBuildKitOptions(spec v1.ImageBuildSpec) Options {
	o := testOptions(spec)
	o.Config.BuilderMode = BuilderModeBuildKit
	o.Config.BuilderImage = DefaultBuildKitBuilderImage
	return o
}

func dest(tags ...string) v1.ImageBuildDestination {
	d := v1.ImageBuildDestination{Repository: "team/app"}
	for _, t := range tags {
		d.Tags = append(d.Tags, v1.ImageBuildTag(t))
	}
	return d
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
	tests := []struct {
		name                         string
		src                          v1.ImageBuildSource
		wantContext, wantDir, wantDF string
		wantErr                      bool
	}{
		{
			name:        "repository root",
			src:         v1.ImageBuildSource{Git: gitSource(".", "Dockerfile")},
			wantContext: "/workspace/src",
			wantDir:     "/workspace/src",
			wantDF:      "Dockerfile",
		},
		{
			name:        "nested context and Dockerfile",
			src:         v1.ImageBuildSource{Git: gitSource("svc/api", "svc/api/build/Dockerfile.prod")},
			wantContext: "/workspace/src/svc/api",
			wantDir:     "/workspace/src/svc/api/build",
			wantDF:      "Dockerfile.prod",
		},
		{
			name:        "inline Dockerfile wins over the repository",
			src:         v1.ImageBuildSource{Git: gitSource("svc", "Dockerfile"), Dockerfile: "FROM alpine"},
			wantContext: "/workspace/src/svc",
			wantDir:     "/workspace/dockerfile",
			wantDF:      DockerfileKey,
		},
		{
			name:        "inline Dockerfile without a repository",
			src:         v1.ImageBuildSource{Dockerfile: "FROM alpine"},
			wantContext: "/workspace/src",
			wantDir:     "/workspace/dockerfile",
			wantDF:      DockerfileKey,
		},
		{name: "neither repository nor Dockerfile", src: v1.ImageBuildSource{}, wantErr: true},
		{name: "context leaves the repository", src: v1.ImageBuildSource{Git: gitSource("../x", "Dockerfile")}, wantErr: true},
		{name: "Dockerfile path leaves the repository", src: v1.ImageBuildSource{Git: gitSource(".", "/etc/Dockerfile")}, wantErr: true},
		{name: "Dockerfile path is the root", src: v1.ImageBuildSource{Git: gitSource(".", ".")}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, dir, df, err := layout(tt.src)
			if (err != nil) != tt.wantErr {
				t.Fatalf("layout() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if ctx != tt.wantContext || dir != tt.wantDir || df != tt.wantDF {
				t.Errorf("layout() = (%q, %q, %q), want (%q, %q, %q)", ctx, dir, df, tt.wantContext, tt.wantDir, tt.wantDF)
			}
		})
	}
}

func TestImageRefs(t *testing.T) {
	got := ImageRefs("harbor.example.com", "proj", dest("v1", "latest"))
	want := []string{"harbor.example.com/proj/team/app:v1", "harbor.example.com/proj/team/app:latest"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ImageRefs() = %v, want %v", got, want)
	}
}

func TestConfigProjectFor(t *testing.T) {
	cfg := Config{Registry: "harbor.example.com", RegistryProjectPrefix: "ws-"}
	if got := cfg.ProjectFor("team-a", dest("v1")); got != "ws-team-a" {
		t.Fatalf("ProjectFor default registry = %q, want ws-team-a", got)
	}
	override := dest("v1")
	override.Registry = "ghcr.io/scclabs"
	if got := cfg.ProjectFor("team-a", override); got != "team-a" {
		t.Fatalf("ProjectFor override registry = %q, want team-a", got)
	}
	noPrefix := Config{Registry: "harbor.example.com"}
	if got := noPrefix.ProjectFor("team-a", dest("v1")); got != "team-a" {
		t.Fatalf("ProjectFor empty prefix = %q, want team-a", got)
	}
}

func TestOutputValue(t *testing.T) {
	refs := []string{"r/p/a:v1", "r/p/a:latest"}
	tests := []struct {
		insecure bool
		want     string
	}{
		{insecure: false, want: `type=image,"name=r/p/a:v1,r/p/a:latest",push=true`},
		{insecure: true, want: `type=image,"name=r/p/a:v1,r/p/a:latest",push=true,registry.insecure=true`},
	}
	for _, tt := range tests {
		if got := outputValue(refs, tt.insecure); got != tt.want {
			t.Errorf("outputValue(insecure=%v) = %q, want %q", tt.insecure, got, tt.want)
		}
	}
}

func TestParseDigest(t *testing.T) {
	tests := []struct {
		name, msg, want string
	}{
		{name: "digest with newline", msg: testDigest + "\n", want: testDigest},
		{name: "empty", msg: "", want: ""},
		{name: "short digest", msg: "sha256:abc", want: ""},
		{name: "uppercase hex", msg: strings.ToUpper(testDigest), want: ""},
		{name: "builder log instead of digest", msg: "error: push denied", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParseDigest(tt.msg); got != tt.want {
				t.Errorf("ParseDigest() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestValidateName(t *testing.T) {
	spec := v1.ImageBuildSpec{Source: v1.ImageBuildSource{Dockerfile: "FROM alpine"}}
	if err := Validate("Bad_Name", spec); err == nil {
		t.Error("Validate() accepted a name that is not a DNS label")
	}
	if err := Validate("app-1", spec); err != nil {
		t.Errorf("Validate() = %v, want nil", err)
	}
}

func TestJobFromRepository(t *testing.T) {
	o := testOptions(v1.ImageBuildSpec{
		Source:      v1.ImageBuildSource{Git: gitSource("svc", "svc/Dockerfile")},
		Destination: dest("v1"),
	})
	job, err := Job(o)
	if err != nil {
		t.Fatalf("Job() error = %v", err)
	}
	if job.Namespace != "proj-build" || job.Name != "app" {
		t.Errorf("Job() = %s/%s, want proj-build/app", job.Namespace, job.Name)
	}
	if got := job.Spec.Template.Labels[naming.LabelImageBuild]; got != "app" {
		t.Errorf("pod label %s = %q, want app", naming.LabelImageBuild, got)
	}
	if n := len(job.Spec.Template.Spec.InitContainers); n != 1 {
		t.Fatalf("init containers = %d, want 1 clone container", n)
	}
	clone := job.Spec.Template.Spec.InitContainers[0]
	if clone.Image != "alpine/git:v2.54.0" {
		t.Errorf("clone image = %q", clone.Image)
	}
	env := envMap(clone.Env)
	if env["GIT_URL"] != "https://example.com/app.git" || env["GIT_REVISION"] != "main" {
		t.Errorf("clone env = %v", env)
	}
	if env["GIT_CONFIG_VALUE_0"] != "*" || env["GIT_CONFIG_KEY_0"] != "safe.directory" {
		t.Errorf("clone env misses safe.directory: %v", env)
	}
	assertMount(t, clone, volSrc, workspaceSrc, false)
	assertMount(t, clone, volTmp, tmpDir, false)
	if clone.SecurityContext == nil || clone.SecurityContext.ReadOnlyRootFilesystem == nil ||
		!*clone.SecurityContext.ReadOnlyRootFilesystem {
		t.Errorf("clone ReadOnlyRootFilesystem = %+v, want true", clone.SecurityContext)
	}

	b := job.Spec.Template.Spec.Containers[0]
	if b.Image != DefaultUserspaceBuilderImage {
		t.Errorf("builder image = %q, want %q", b.Image, DefaultUserspaceBuilderImage)
	}
	if len(b.Command) != 0 {
		t.Errorf("builder command = %v, want empty to use image ENTRYPOINT", b.Command)
	}
	wantArgs := []string{
		"--context=/workspace/src/svc",
		"--dockerfile=/workspace/src/svc/Dockerfile",
		"--destination=harbor.example.com/proj/team/app:v1",
		"--workdir=/workspace/work",
		"--termination-log=/dev/termination-log",
		"--registry-insecure",
	}
	if !reflect.DeepEqual(b.Args, wantArgs) {
		t.Errorf("builder args = %q\nwant %q", b.Args, wantArgs)
	}
	bEnv := envMap(b.Env)
	if bEnv["DOCKER_CONFIG"] != dockerConfigDir || bEnv["PROOT_TMP_DIR"] != tmpDir || bEnv["TMPDIR"] != tmpDir {
		t.Errorf("builder env = %v", bEnv)
	}
	assertMount(t, b, volSrc, workspaceSrc, false)
	assertMount(t, b, volWork, workspaceWork, false)
	assertMount(t, b, volTmp, tmpDir, false)
	assertMount(t, b, volRegistry, dockerConfigDir, true)
	assertUserspaceSecurity(t, job.Spec.Template.Spec)
	assertNoVolume(t, job, volDockerfile)
	if cm := DockerfileConfigMap(o); cm != nil {
		t.Errorf("DockerfileConfigMap() = %v for a repository build, want nil", cm)
	}
}

func TestJobFromInlineDockerfile(t *testing.T) {
	o := testOptions(v1.ImageBuildSpec{
		Source:      v1.ImageBuildSource{Dockerfile: "FROM alpine\nRUN echo hi\n"},
		Destination: dest("v1", "latest"),
	})
	o.Config.RegistryMirrors = map[string]string{
		"quay.io":   "mir.example.com/quay.io",
		"docker.io": "mir.example.com/docker.io",
	}
	job, err := Job(o)
	if err != nil {
		t.Fatalf("Job() error = %v", err)
	}
	if n := len(job.Spec.Template.Spec.InitContainers); n != 0 {
		t.Errorf("init containers = %d, want none without a repository", n)
	}
	b := job.Spec.Template.Spec.Containers[0]
	wantArgs := []string{
		"--context=/workspace/src",
		"--dockerfile=/workspace/dockerfile/Dockerfile",
		"--destination=harbor.example.com/proj/team/app:v1",
		"--destination=harbor.example.com/proj/team/app:latest",
		"--workdir=/workspace/work",
		"--termination-log=/dev/termination-log",
		"--registry-insecure",
		"--registry-mirror=docker.io=mir.example.com/docker.io",
		"--registry-mirror=quay.io=mir.example.com/quay.io",
	}
	if !reflect.DeepEqual(b.Args, wantArgs) {
		t.Errorf("builder args = %q\nwant %q", b.Args, wantArgs)
	}
	assertMount(t, b, volDockerfile, dockerfileMount, true)
	vol := findVolume(job, volDockerfile)
	if vol == nil || vol.ConfigMap == nil || vol.ConfigMap.Name != "app" {
		t.Fatalf("dockerfile volume = %+v, want the ConfigMap of the build", vol)
	}
	cm := DockerfileConfigMap(o)
	if cm == nil || cm.Name != "app" || cm.Namespace != "proj-build" || cm.Data[DockerfileKey] != "FROM alpine\nRUN echo hi\n" {
		t.Errorf("DockerfileConfigMap() = %+v", cm)
	}
}

func TestJobRejectsInvalidPaths(t *testing.T) {
	o := testOptions(v1.ImageBuildSpec{
		Source:      v1.ImageBuildSource{Git: gitSource("../escape", "Dockerfile")},
		Destination: dest("v1"),
	})
	if _, err := Job(o); err == nil {
		t.Error("Job() accepted a context path that leaves the repository")
	}
}

func TestJobRegistryInsecureOff(t *testing.T) {
	o := testOptions(v1.ImageBuildSpec{
		Source:      v1.ImageBuildSource{Dockerfile: "FROM alpine"},
		Destination: dest("v1"),
	})
	o.Config.RegistryInsecure = false
	job, err := Job(o)
	if err != nil {
		t.Fatalf("Job() error = %v", err)
	}
	if slices.Contains(job.Spec.Template.Spec.Containers[0].Args, "--registry-insecure") {
		t.Errorf("userspace args %v set --registry-insecure for a TLS registry", job.Spec.Template.Spec.Containers[0].Args)
	}

	bk := testBuildKitOptions(v1.ImageBuildSpec{
		Source:      v1.ImageBuildSource{Dockerfile: "FROM alpine"},
		Destination: dest("v1"),
	})
	bk.Config.RegistryInsecure = false
	bkJob, err := Job(bk)
	if err != nil {
		t.Fatalf("Job(buildkit) error = %v", err)
	}
	out := ""
	for _, a := range bkJob.Spec.Template.Spec.Containers[0].Args {
		if strings.HasPrefix(a, "--output=") {
			out = a
		}
	}
	if strings.Contains(out, "registry.insecure") {
		t.Errorf("output %q sets registry.insecure for a TLS registry", out)
	}
}

func TestJobBuildKitFromRepository(t *testing.T) {
	o := testBuildKitOptions(v1.ImageBuildSpec{
		Source:      v1.ImageBuildSource{Git: gitSource("svc", "svc/Dockerfile")},
		Destination: dest("v1"),
	})
	job, err := Job(o)
	if err != nil {
		t.Fatalf("Job() error = %v", err)
	}
	b := job.Spec.Template.Spec.Containers[0]
	if b.Image != DefaultBuildKitBuilderImage {
		t.Errorf("builder image = %q", b.Image)
	}
	wantArgs := []string{
		"build",
		"--frontend=dockerfile.v0",
		"--local=context=/workspace/src/svc",
		"--local=dockerfile=/workspace/src/svc",
		"--opt=filename=Dockerfile",
		"--output=type=image,\"name=harbor.example.com/proj/team/app:v1\",push=true,registry.insecure=true",
	}
	if !reflect.DeepEqual(b.Args, wantArgs) {
		t.Errorf("builder args = %q\nwant %q", b.Args, wantArgs)
	}
	if got := envMap(b.Env)["BUILDKITD_FLAGS"]; got != "--oci-worker-no-process-sandbox" {
		t.Errorf("BUILDKITD_FLAGS = %q", got)
	}
	// Without ROOTLESSKIT, buildctl-daemonless.sh runs buildkitd under rootlesskit.
	if v, ok := envMap(b.Env)["ROOTLESSKIT"]; ok {
		t.Errorf("ROOTLESSKIT = %q, want unset", v)
	}
	assertBuilderSecurity(t, b)
	if hu := job.Spec.Template.Spec.HostUsers; hu != nil {
		t.Errorf("HostUsers = %v, want unset so the builder's rootlesskit has its subuid range", *hu)
	}
	assertNoVolume(t, job, volDockerfile)
	assertNoVolume(t, job, volWork)
	assertNoVolume(t, job, volTmp)
}

func assertUserspaceSecurity(t *testing.T, podSpec corev1.PodSpec) {
	t.Helper()
	psc := podSpec.SecurityContext
	if psc == nil || psc.RunAsNonRoot == nil || !*psc.RunAsNonRoot ||
		psc.FSGroup == nil || *psc.FSGroup != builderUID ||
		psc.SeccompProfile == nil || psc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("pod SecurityContext = %+v, want restricted defaults", psc)
	}
	sc := podSpec.Containers[0].SecurityContext
	if sc == nil || sc.SeccompProfile == nil || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("builder seccomp = %+v, want RuntimeDefault", sc)
	}
	if sc == nil || sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot ||
		sc.RunAsUser == nil || *sc.RunAsUser != builderUID ||
		sc.RunAsGroup == nil || *sc.RunAsGroup != builderUID {
		t.Errorf("builder uid/gid = %+v, want non-root %d:%d", sc, builderUID, builderUID)
	}
	if sc == nil || sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
		t.Errorf("builder readOnlyRootFilesystem = %+v, want true", sc)
	}
	if sc == nil || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
		t.Errorf("builder allowPrivilegeEscalation = %+v, want false", sc)
	}
	if sc == nil || sc.Capabilities == nil || !slices.Equal(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) ||
		len(sc.Capabilities.Add) != 0 {
		t.Errorf("builder capabilities = %+v, want drop ALL and no added capabilities", sc)
	}
}

func assertBuilderSecurity(t *testing.T, c corev1.Container) {
	t.Helper()
	sc := c.SecurityContext
	if sc == nil || sc.SeccompProfile == nil || sc.SeccompProfile.Type != corev1.SeccompProfileTypeLocalhost ||
		sc.SeccompProfile.LocalhostProfile == nil || *sc.SeccompProfile.LocalhostProfile != DefaultSeccompProfile {
		t.Errorf("builder seccomp = %+v, want Localhost %s", sc, DefaultSeccompProfile)
	}
	if sc == nil || sc.AppArmorProfile != nil {
		t.Errorf("builder apparmor = %+v, want unset", sc)
	}
	if sc == nil || sc.ProcMount != nil {
		t.Errorf("builder procMount = %+v, want unset", sc)
	}
	if sc == nil || sc.RunAsUser == nil || *sc.RunAsUser != builderUID {
		t.Errorf("builder runAsUser = %+v, want %d", sc, builderUID)
	}
	if sc == nil || sc.AllowPrivilegeEscalation == nil || !*sc.AllowPrivilegeEscalation {
		t.Errorf("builder allowPrivilegeEscalation = %+v, want true for newuidmap", sc)
	}
	if sc == nil || sc.Capabilities == nil || !slices.Equal(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) ||
		!slices.Equal(sc.Capabilities.Add, []corev1.Capability{"SETUID", "SETGID"}) {
		t.Errorf("builder capabilities = %+v, want drop ALL and add SETUID, SETGID", sc)
	}
}

func assertMount(t *testing.T, c corev1.Container, name, mountPath string, readOnly bool) {
	t.Helper()
	for _, m := range c.VolumeMounts {
		if m.Name == name {
			if m.MountPath != mountPath || m.ReadOnly != readOnly {
				t.Errorf("container %s mount %q = (%q, ro=%v), want (%q, ro=%v)",
					c.Name, name, m.MountPath, m.ReadOnly, mountPath, readOnly)
			}
			return
		}
	}
	t.Errorf("container %s missing mount %q (%s)", c.Name, name, mountPath)
}

func assertNoVolume(t *testing.T, job *batchv1.Job, name string) {
	t.Helper()
	if findVolume(job, name) != nil {
		t.Errorf("volume %q present, want absent", name)
	}
}

func findVolume(job *batchv1.Job, name string) *corev1.Volume {
	for i := range job.Spec.Template.Spec.Volumes {
		if v := &job.Spec.Template.Spec.Volumes[i]; v.Name == name {
			return v
		}
	}
	return nil
}

func envMap(env []corev1.EnvVar) map[string]string {
	m := map[string]string{}
	for _, e := range env {
		m[e.Name] = e.Value
	}
	return m
}

func TestJobSeccompProfileFromConfig(t *testing.T) {
	o := testBuildKitOptions(v1.ImageBuildSpec{Source: v1.ImageBuildSource{Dockerfile: "FROM alpine"}, Destination: dest("v1")})
	o.Config.SeccompProfile = "custom/build.json"
	job, err := Job(o)
	if err != nil {
		t.Fatalf("Job() error = %v", err)
	}
	sp := job.Spec.Template.Spec.Containers[0].SecurityContext.SeccompProfile
	if sp.Type != corev1.SeccompProfileTypeLocalhost || sp.LocalhostProfile == nil || *sp.LocalhostProfile != "custom/build.json" {
		t.Errorf("seccomp = %+v, want Localhost custom/build.json", sp)
	}
}

func TestJobWithoutMirrors(t *testing.T) {
	o := testBuildKitOptions(v1.ImageBuildSpec{Source: v1.ImageBuildSource{Dockerfile: "FROM alpine"}, Destination: dest("v1")})
	job, err := Job(o)
	if err != nil {
		t.Fatalf("Job() error = %v", err)
	}
	env := envMap(job.Spec.Template.Spec.Containers[0].Env)
	if _, ok := env["BUILDKITD_CONFIG"]; ok {
		t.Errorf("BUILDKITD_CONFIG = %q, want unset without mirrors", env["BUILDKITD_CONFIG"])
	}
	if env["BUILDKITD_FLAGS"] != "--oci-worker-no-process-sandbox" {
		t.Errorf("BUILDKITD_FLAGS = %q", env["BUILDKITD_FLAGS"])
	}
}

func TestJobWithMirrors(t *testing.T) {
	o := testBuildKitOptions(v1.ImageBuildSpec{Source: v1.ImageBuildSource{Dockerfile: "FROM alpine"}, Destination: dest("v1")})
	o.Config.RegistryMirrors = map[string]string{
		"quay.io":   "mir.example.com/quay.io",
		"docker.io": "mir.example.com/docker.io",
	}
	job, err := Job(o)
	if err != nil {
		t.Fatalf("Job() error = %v", err)
	}
	b := job.Spec.Template.Spec.Containers[0]
	env := envMap(b.Env)
	want := "[registry.\"docker.io\"]\n  mirrors = [\"mir.example.com/docker.io\"]\n" +
		"[registry.\"quay.io\"]\n  mirrors = [\"mir.example.com/quay.io\"]"
	if env["BUILDKITD_CONFIG"] != want {
		t.Errorf("BUILDKITD_CONFIG = %q\nwant %q", env["BUILDKITD_CONFIG"], want)
	}
	if env["BUILDKITD_FLAGS"] != "--config=/tmp/buildkitd.toml --oci-worker-no-process-sandbox" {
		t.Errorf("BUILDKITD_FLAGS = %q", env["BUILDKITD_FLAGS"])
	}
	if !strings.Contains(b.Command[2], `"$BUILDKITD_CONFIG" > /tmp/buildkitd.toml`) {
		t.Errorf("build script does not write the config:\n%s", b.Command[2])
	}
	// The push target stays untouched.
	if out := b.Args[len(b.Args)-1]; !strings.Contains(out, `"name=harbor.example.com/proj/team/app:v1"`) {
		t.Errorf("output = %q, want the registry as push target", out)
	}
}

func TestJobRuntimeClassName(t *testing.T) {
	u := testOptions(v1.ImageBuildSpec{Source: v1.ImageBuildSource{Dockerfile: "FROM alpine"}, Destination: dest("v1")})
	u.Config.RuntimeClassName = "gvisor"
	uJob, err := Job(u)
	if err != nil {
		t.Fatalf("Job(userspace+gvisor) error = %v", err)
	}
	if got := uJob.Spec.Template.Spec.RuntimeClassName; got == nil || *got != "gvisor" {
		t.Fatalf("userspace RuntimeClassName = %v, want gvisor", got)
	}
	assertUserspaceSecurity(t, uJob.Spec.Template.Spec)

	bk := testBuildKitOptions(v1.ImageBuildSpec{Source: v1.ImageBuildSource{Dockerfile: "FROM alpine"}, Destination: dest("v1")})
	bk.Config.RuntimeClassName = "gvisor"
	bkJob, err := Job(bk)
	if err != nil {
		t.Fatalf("Job(buildkit+gvisor) error = %v", err)
	}
	if got := bkJob.Spec.Template.Spec.RuntimeClassName; got == nil || *got != "gvisor" {
		t.Fatalf("buildkit RuntimeClassName = %v, want gvisor", got)
	}
	sp := bkJob.Spec.Template.Spec.Containers[0].SecurityContext.SeccompProfile
	if sp == nil || sp.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Fatalf("buildkit+gvisor seccomp = %+v, want RuntimeDefault when SeccompProfile is empty", sp)
	}

	bk.Config.SeccompProfile = "custom/kata.json"
	bkExplicit, err := Job(bk)
	if err != nil {
		t.Fatalf("Job(buildkit+gvisor+custom seccomp) error = %v", err)
	}
	sp2 := bkExplicit.Spec.Template.Spec.Containers[0].SecurityContext.SeccompProfile
	if sp2 == nil || sp2.Type != corev1.SeccompProfileTypeLocalhost || sp2.LocalhostProfile == nil || *sp2.LocalhostProfile != "custom/kata.json" {
		t.Fatalf("buildkit+gvisor+explicit seccomp = %+v, want Localhost custom/kata.json", sp2)
	}
}

func TestConfigHelpersAndValidate(t *testing.T) {
	if got := (Config{}).EffectiveBuilderMode(); got != BuilderModeUserspace {
		t.Errorf("empty EffectiveBuilderMode = %q, want %q", got, BuilderModeUserspace)
	}
	if got := (Config{BuilderMode: BuilderModeBuildKit}).EffectiveBuilderMode(); got != BuilderModeBuildKit {
		t.Errorf("buildkit EffectiveBuilderMode = %q", got)
	}
	if got := (Config{}).EffectiveBuilderImage(); got != DefaultUserspaceBuilderImage {
		t.Errorf("empty userspace EffectiveBuilderImage = %q", got)
	}
	if got := (Config{BuilderMode: BuilderModeBuildKit}).EffectiveBuilderImage(); got != DefaultBuildKitBuilderImage {
		t.Errorf("empty buildkit EffectiveBuilderImage = %q", got)
	}
	if got := (Config{BuilderImage: "custom:v1"}).EffectiveBuilderImage(); got != "custom:v1" {
		t.Errorf("override EffectiveBuilderImage = %q", got)
	}
	if got := (Config{}).PodSecurityLevel(); got != "restricted" {
		t.Errorf("userspace PodSecurityLevel = %q, want restricted", got)
	}
	if got := (Config{BuilderMode: BuilderModeBuildKit}).PodSecurityLevel(); got != "baseline" {
		t.Errorf("buildkit PodSecurityLevel = %q, want baseline", got)
	}

	tests := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{name: "none"},
		{name: "userspace", cfg: Config{BuilderMode: BuilderModeUserspace}},
		{name: "buildkit", cfg: Config{BuilderMode: BuilderModeBuildKit}},
		{name: "invalid builder mode", cfg: Config{BuilderMode: "kaniko"}, wantErr: true},
		{name: "valid runtimeClassName", cfg: Config{RuntimeClassName: "gvisor"}},
		{name: "valid subdomain runtimeClassName", cfg: Config{RuntimeClassName: "kata-qemu.example.com"}},
		{name: "invalid runtimeClassName uppercase", cfg: Config{RuntimeClassName: "GVisor"}, wantErr: true},
		{name: "invalid runtimeClassName slash", cfg: Config{RuntimeClassName: "bad/rc"}, wantErr: true},
		{name: "path", cfg: Config{RegistryMirrors: map[string]string{"docker.io": "mir.example.com/docker.io"}}},
		{name: "port", cfg: Config{RegistryMirrors: map[string]string{"registry.local:5000": "mir.example.com:8443"}}},
		{name: "scheme", cfg: Config{RegistryMirrors: map[string]string{"docker.io": "https://mir.example.com"}}, wantErr: true},
		{name: "quote", cfg: Config{RegistryMirrors: map[string]string{"docker.io": `mir.example.com/"x`}}, wantErr: true},
		{name: "newline", cfg: Config{RegistryMirrors: map[string]string{"docker.io": "mir.example.com\n[x]"}}, wantErr: true},
		{name: "bad host", cfg: Config{RegistryMirrors: map[string]string{`docker.io"]`: "mir.example.com"}}, wantErr: true},
		{name: "empty mirror", cfg: Config{RegistryMirrors: map[string]string{"docker.io": ""}}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestJobExcludeNodes(t *testing.T) {
	o := testOptions(v1.ImageBuildSpec{Source: v1.ImageBuildSource{Dockerfile: "FROM alpine"}, Destination: dest("v1")})
	job, err := Job(o)
	if err != nil {
		t.Fatalf("Job() error = %v", err)
	}
	if a := job.Spec.Template.Spec.Affinity; a != nil {
		t.Errorf("affinity = %+v, want none without excluded nodes", a)
	}
	o.Config.ExcludeNodes = []string{"gn-1", "gn-2"}
	job, err = Job(o)
	if err != nil {
		t.Fatalf("Job() error = %v", err)
	}
	a := job.Spec.Template.Spec.Affinity
	if a == nil || a.NodeAffinity == nil || a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		t.Fatalf("affinity = %+v, want required node affinity", a)
	}
	terms := a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) != 1 || len(terms[0].MatchExpressions) != 1 {
		t.Fatalf("terms = %+v", terms)
	}
	e := terms[0].MatchExpressions[0]
	if e.Key != corev1.LabelHostname || e.Operator != corev1.NodeSelectorOpNotIn || !slices.Equal(e.Values, []string{"gn-1", "gn-2"}) {
		t.Errorf("expression = %+v, want hostname NotIn gn-1, gn-2", e)
	}
}

// The chart ships the profile the build pods run with. Keep it from drifting to
// a profile that allows everything or that blocks what BuildKit needs.
func TestShippedSeccompProfile(t *testing.T) {
	data, err := os.ReadFile("../../charts/imgbuild/files/seccomp/imgbuild.json")
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		DefaultAction string   `json:"defaultAction"`
		Architectures []string `json:"architectures"`
		Syscalls      []struct {
			Action string   `json:"action"`
			Names  []string `json:"names"`
		} `json:"syscalls"`
	}
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	if p.DefaultAction != "SCMP_ACT_ERRNO" {
		t.Errorf("defaultAction = %q, want SCMP_ACT_ERRNO", p.DefaultAction)
	}
	// runc rejects an architecture name it does not know.
	for _, a := range p.Architectures {
		if !slices.Contains([]string{"SCMP_ARCH_X86_64", "SCMP_ARCH_X86", "SCMP_ARCH_X32"}, a) {
			t.Errorf("architecture %q is not one runc knows on x86", a)
		}
	}
	allowed := map[string]bool{}
	for _, r := range p.Syscalls {
		if r.Action == "SCMP_ACT_ALLOW" {
			for _, n := range r.Names {
				allowed[n] = true
			}
		}
	}
	// rootlesskit, runc and apt need these.
	for _, n := range []string{"unshare", "setns", "mount", "pivot_root", "sethostname", "clone", "clone3", "vfork", "setresuid", "getgroups"} {
		if !allowed[n] {
			t.Errorf("syscall %q is not allowed, BuildKit needs it", n)
		}
	}
	for _, n := range []string{"ptrace", "kexec_load", "bpf", "reboot", "init_module", "add_key", "landlock_create_ruleset"} {
		if allowed[n] {
			t.Errorf("syscall %q is allowed unconditionally", n)
		}
	}
}

func TestBaseImageScriptSynthesisAndOverrideRegistry(t *testing.T) {
	d := dest("v2")
	d.Registry = "override.example.com/custom"
	o := testOptions(v1.ImageBuildSpec{
		Source: v1.ImageBuildSource{
			BaseImage: "ubuntu:24.04",
			Script:    "apt-get update && apt-get install -y curl\n",
		},
		Destination: d,
	})
	o.Config.Registry = ""

	cm := DockerfileConfigMap(o)
	if cm == nil {
		t.Fatal("DockerfileConfigMap() = nil, want synthesized ConfigMap")
	}
	df := cm.Data[DockerfileKey]
	if !strings.HasPrefix(df, "FROM ubuntu:24.04\nUSER root\nRUN printf '%s' '") ||
		!strings.Contains(df, "| base64 -d | sh -eu") {
		t.Errorf("unexpected synthesized Dockerfile:\n%s", df)
	}
	if cm.Labels[naming.LabelWorkspace] != "proj" || cm.Labels[naming.LabelProject] != "proj" {
		t.Errorf("ConfigMap labels = %v, want workspace and project labels", cm.Labels)
	}

	job, err := Job(o)
	if err != nil {
		t.Fatalf("Job() error = %v", err)
	}
	if !slices.Contains(job.Spec.Template.Spec.Containers[0].Args, "--destination=override.example.com/custom/proj/team/app:v2") {
		t.Errorf("args = %q, want override registry destination", job.Spec.Template.Spec.Containers[0].Args)
	}

	invalidCases := []struct {
		name string
		spec v1.ImageBuildSpec
	}{
		{
			name: "baseImage missing script",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{BaseImage: "alpine:3.20"}, Destination: dest("v1")},
		},
		{
			name: "script missing baseImage",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{Script: "echo hi"}, Destination: dest("v1")},
		},
		{
			name: "baseImage with whitespace",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{BaseImage: "alpine 3.20", Script: "echo hi"}, Destination: dest("v1")},
		},
		{
			name: "invalid destination registry",
			spec: v1.ImageBuildSpec{
				Source:      v1.ImageBuildSource{Dockerfile: "FROM alpine"},
				Destination: v1.ImageBuildDestination{Registry: "https://bad.registry", Repository: "a", Tags: []v1.ImageBuildTag{"v1"}},
			},
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := Validate("app", tc.spec); err == nil {
				t.Errorf("Validate() succeeded for %s, want error", tc.name)
			}
		})
	}
}

func TestJobSecurityHardening(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{
			name: "userspace",
			opts: testOptions(v1.ImageBuildSpec{
				Source:      v1.ImageBuildSource{Git: gitSource("svc", "svc/Dockerfile")},
				Destination: dest("v1"),
			}),
		},
		{
			name: "buildkit",
			opts: testBuildKitOptions(v1.ImageBuildSpec{
				Source:      v1.ImageBuildSource{Git: gitSource("svc", "svc/Dockerfile")},
				Destination: dest("v1"),
			}),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job, err := Job(tc.opts)
			if err != nil {
				t.Fatalf("Job() error = %v", err)
			}
			podSpec := job.Spec.Template.Spec
			if podSpec.HostNetwork || podSpec.HostPID || podSpec.HostIPC {
				t.Fatalf("pod must not enable host namespaces: net=%v pid=%v ipc=%v", podSpec.HostNetwork, podSpec.HostPID, podSpec.HostIPC)
			}
			if podSpec.AutomountServiceAccountToken == nil || *podSpec.AutomountServiceAccountToken {
				t.Fatalf("AutomountServiceAccountToken = %v, want false", podSpec.AutomountServiceAccountToken)
			}
			if podSpec.EnableServiceLinks == nil || *podSpec.EnableServiceLinks {
				t.Fatalf("EnableServiceLinks = %v, want false", podSpec.EnableServiceLinks)
			}
			if podSpec.SecurityContext == nil || podSpec.SecurityContext.FSGroup == nil || *podSpec.SecurityContext.FSGroup != builderUID {
				t.Fatalf("PodSecurityContext = %+v, want FSGroup=%d", podSpec.SecurityContext, builderUID)
			}
			for _, v := range podSpec.Volumes {
				if v.HostPath != nil {
					t.Fatalf("hostPath volume %q is forbidden", v.Name)
				}
			}

			clone := podSpec.InitContainers[0]
			if clone.SecurityContext == nil ||
				clone.SecurityContext.RunAsNonRoot == nil || !*clone.SecurityContext.RunAsNonRoot ||
				clone.SecurityContext.RunAsUser == nil || *clone.SecurityContext.RunAsUser != builderUID ||
				clone.SecurityContext.AllowPrivilegeEscalation == nil || *clone.SecurityContext.AllowPrivilegeEscalation ||
				clone.SecurityContext.SeccompProfile == nil || clone.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault ||
				clone.SecurityContext.Capabilities == nil || !slices.Equal(clone.SecurityContext.Capabilities.Drop, []corev1.Capability{"ALL"}) {
				t.Fatalf("clone SecurityContext not properly hardened: %+v", clone.SecurityContext)
			}
			if envMap(clone.Env)["GIT_ALLOW_PROTOCOL"] != "https" {
				t.Fatalf("GIT_ALLOW_PROTOCOL = %q, want https", envMap(clone.Env)["GIT_ALLOW_PROTOCOL"])
			}
			if !strings.Contains(clone.Command[2], `--no-recurse-submodules -- "$GIT_URL" "$GIT_REVISION"`) {
				t.Fatalf("cloneScript missing option-injection guard: %s", clone.Command[2])
			}

			builder := podSpec.Containers[0]
			if tc.name == "userspace" {
				assertUserspaceSecurity(t, podSpec)
				if clone.SecurityContext.ReadOnlyRootFilesystem == nil || !*clone.SecurityContext.ReadOnlyRootFilesystem {
					t.Fatalf("userspace clone ReadOnlyRootFilesystem = %+v, want true", clone.SecurityContext)
				}
			} else {
				if builder.SecurityContext == nil || builder.SecurityContext.RunAsNonRoot == nil || !*builder.SecurityContext.RunAsNonRoot {
					t.Fatalf("builder RunAsNonRoot = %v, want true", builder.SecurityContext)
				}
			}
		})
	}
}

func TestValidateSecurityVectors(t *testing.T) {
	attacks := []struct {
		name string
		spec v1.ImageBuildSpec
	}{
		{
			name: "SSRF loopback IPv4",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: &v1.GitSource{URL: "https://127.0.0.1:6443/repo.git"}}, Destination: dest("v1")},
		},
		{
			name: "SSRF loopback IPv6",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: &v1.GitSource{URL: "https://[::1]/repo.git"}}, Destination: dest("v1")},
		},
		{
			name: "SSRF IPv4-mapped IPv6 loopback",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: &v1.GitSource{URL: "https://[::ffff:127.0.0.1]/repo.git"}}, Destination: dest("v1")},
		},
		{
			name: "SSRF cloud metadata IPv4",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: &v1.GitSource{URL: "https://169.254.169.254/latest/meta-data"}}, Destination: dest("v1")},
		},
		{
			name: "SSRF IPv4-mapped IPv6 metadata",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: &v1.GitSource{URL: "https://[::ffff:169.254.169.254]/meta"}}, Destination: dest("v1")},
		},
		{
			name: "SSRF GCP metadata DNS",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: &v1.GitSource{URL: "https://metadata.google.internal/computeMetadata"}}, Destination: dest("v1")},
		},
		{
			name: "SSRF localhost",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: &v1.GitSource{URL: "https://localhost/repo.git"}}, Destination: dest("v1")},
		},
		{
			name: "SSRF kubernetes service DNS",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: &v1.GitSource{URL: "https://kubernetes.default.svc/api"}}, Destination: dest("v1")},
		},
		{
			name: "SSRF cluster.local service DNS",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: &v1.GitSource{URL: "https://harbor.harbor-system.svc.cluster.local/repo.git"}}, Destination: dest("v1")},
		},
		{
			name: "non-https git URL",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: &v1.GitSource{URL: "file:///etc/passwd"}}, Destination: dest("v1")},
		},
		{
			name: "embedded git URL credentials",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: &v1.GitSource{URL: "https://user:s3cr3t@example.com/repo.git"}}, Destination: dest("v1")},
		},
		{
			name: "git revision option injection",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: &v1.GitSource{URL: "https://example.com/app.git", Revision: "--upload-pack=id"}}, Destination: dest("v1")},
		},
		{
			name: "git revision short flag injection",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: &v1.GitSource{URL: "https://example.com/app.git", Revision: "-o"}}, Destination: dest("v1")},
		},
		{
			name: "git revision newline injection",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: &v1.GitSource{URL: "https://example.com/app.git", Revision: "main\n--exec=id"}}, Destination: dest("v1")},
		},
		{
			name: "baseImage directive injection",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{BaseImage: `alpine"RUN`, Script: "echo hi"}, Destination: dest("v1")},
		},
		{
			name: "baseImage leading dash",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{BaseImage: "-alpine", Script: "echo hi"}, Destination: dest("v1")},
		},
		{
			name: "dockerfilePath buildctl opt comma injection",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: gitSource(".", "Dockerfile,opt=evil")}, Destination: dest("v1")},
		},
		{
			name: "dockerfilePath leading dash",
			spec: v1.ImageBuildSpec{Source: v1.ImageBuildSource{Git: gitSource(".", "-Dockerfile")}, Destination: dest("v1")},
		},
		{
			name: "destination registry path traversal",
			spec: v1.ImageBuildSpec{
				Source:      v1.ImageBuildSource{Dockerfile: "FROM alpine"},
				Destination: v1.ImageBuildDestination{Registry: "harbor.example.com/..", Repository: "team/app", Tags: []v1.ImageBuildTag{"v1"}},
			},
		},
		{
			name: "destination credentialsSecretRef traversal",
			spec: v1.ImageBuildSpec{
				Source:      v1.ImageBuildSource{Dockerfile: "FROM alpine"},
				Destination: v1.ImageBuildDestination{CredentialsSecretRef: "../other-ns/secret", Repository: "team/app", Tags: []v1.ImageBuildTag{"v1"}},
			},
		},
		{
			name: "destination tag comma injection",
			spec: v1.ImageBuildSpec{
				Source:      v1.ImageBuildSource{Dockerfile: "FROM alpine"},
				Destination: v1.ImageBuildDestination{Repository: "team/app", Tags: []v1.ImageBuildTag{"v1,registry.insecure=true"}},
			},
		},
	}

	for _, tc := range attacks {
		t.Run(tc.name, func(t *testing.T) {
			if err := Validate("app", tc.spec); err == nil {
				t.Fatalf("Validate() allowed attack vector %q", tc.name)
			}
		})
	}

	if err := (Config{Registry: "harbor.example.com/.."}).Validate(); err == nil {
		t.Fatal("Config.Validate() allowed registry path traversal")
	}
}
