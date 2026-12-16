// Package imagebuild renders the Job that builds and pushes an ImageBuild. It
// does no I/O, so the rendering can be tested on its own.
//
// The Job runs three containers with separate privileges:
//
//   - clone (init): fetches the Git or Archive context; mounts only optional
//     source credentials and never mounts registry credentials.
//   - build (init): runs the Dockerfile, including untrusted RUN steps, and
//     writes an OCI image layout; mounts only read-only pull credentials and
//     explicitly labeled build secrets, never push or git credentials.
//   - push: pure Go that validates the layout and pushes it; it runs no user
//     code and is the only container that mounts the push credentials.
package imagebuild

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/naming"
)

// Options describes one ImageBuild rendered into a Job.
type Options struct {
	// Name is the ImageBuild name.
	Name string
	// SourceNamespace is the namespace of the ImageBuild.
	SourceNamespace string
	// PushSecretName is the dockerconfigjson Secret in the build namespace
	// mounted into the push/copy container only.
	PushSecretName string
	// PullSecretNames are user-managed dockerconfigjson Secrets in the build namespace
	// mounted read-only into the build and push/copy containers.
	PullSecretNames []string
	// EphemeralPullSecretName optionally names a controller-minted short-lived
	// token-exchange pull Secret mounted at higher precedence than PullSecretNames
	// so stale user pull Secrets can never override fresh bearer tokens.
	EphemeralPullSecretName string
	// CachePVCReady indicates that Config.CacheClaimName exists in <ns>-build
	// and can be safely mounted without stalling the build pod in Pending.
	CachePVCReady bool
	Spec          v1.ImageBuildSpec
	Config        Config
}

// Namespace is the build namespace the Job runs in.
func (o Options) Namespace() string { return naming.BuildNamespace(o.SourceNamespace) }

// Labels returns the labels of the Job and the pods of an ImageBuild.
func Labels(o Options) map[string]string {
	role := JobRoleBuild
	if o.Spec.Source.Image != nil {
		role = JobRoleCopy
	}
	l := map[string]string{
		naming.LabelManagedBy:       naming.ManagedBy,
		naming.LabelSourceNamespace: o.SourceNamespace,
		naming.LabelImageBuild:      o.Name,
		naming.LabelJobRole:         role,
	}
	if o.Spec.Platform != "" {
		l[naming.LabelPlatform] = PlatformSlug(string(o.Spec.Platform))
	}
	return l
}

func restrictedSecurityContext() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		RunAsNonRoot:             new(true),
		RunAsUser:                new(int64(builderUID)),
		RunAsGroup:               new(int64(builderUID)),
		ReadOnlyRootFilesystem:   new(true),
		AllowPrivilegeEscalation: new(false),
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{capAll}},
	}
}

// auxResources are the resources of the clone container.
func auxResources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("50m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
		Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
	}
}

// pushResources are the resources of the push and copy containers (defaults to 2Gi memory limit).
func pushResources(cfg Config) corev1.ResourceRequirements {
	memLimit := resource.MustParse("2Gi")
	if !cfg.PushMemoryLimit.IsZero() {
		memLimit = cfg.PushMemoryLimit.DeepCopy()
	}
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("50m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
		Limits: corev1.ResourceList{corev1.ResourceMemory: memLimit},
	}
}

func emptyDir(limit *resource.Quantity) corev1.VolumeSource {
	ed := &corev1.EmptyDirVolumeSource{}
	if limit != nil && !limit.IsZero() {
		ed.SizeLimit = new(limit.DeepCopy())
	}
	return corev1.VolumeSource{EmptyDir: ed}
}

func scratchVolume(storageClass string, limit *resource.Quantity) corev1.VolumeSource {
	sc := strings.TrimSpace(storageClass)
	if sc == "" {
		return emptyDir(limit)
	}
	size := resource.MustParse("20Gi")
	if limit != nil && !limit.IsZero() {
		size = limit.DeepCopy()
	}
	return corev1.VolumeSource{
		Ephemeral: &corev1.EphemeralVolumeSource{
			VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					StorageClassName: new(sc),
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceStorage: size},
					},
				},
			},
		},
	}
}

func effectiveTmpLimit(cfg Config, storage resource.Quantity) resource.Quantity {
	if !cfg.TmpLimit.IsZero() {
		return cfg.TmpLimit.DeepCopy()
	}
	if !storage.IsZero() {
		return storage.DeepCopy()
	}
	return resource.MustParse("4Gi")
}

func effectiveBuildResources(cfg Config, override *corev1.ResourceRequirements) corev1.ResourceRequirements {
	res := *cfg.Resources.DeepCopy()
	if override == nil {
		return res
	}
	if res.Requests == nil && len(override.Requests) > 0 {
		res.Requests = corev1.ResourceList{}
	}
	if res.Limits == nil && len(override.Limits) > 0 {
		res.Limits = corev1.ResourceList{}
	}
	for _, k := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		if v, ok := override.Requests[k]; ok {
			res.Requests[k] = v.DeepCopy()
		}
		if v, ok := override.Limits[k]; ok {
			res.Limits[k] = v.DeepCopy()
		}
	}
	return res
}

func appendPullAuthVolumes(
	o Options,
	volumes []corev1.Volume,
) (outVolumes []corev1.Volume, pullMounts []corev1.VolumeMount, pullAuthDirs []string) {
	outVolumes = volumes
	if len(o.PullSecretNames) > 0 {
		sources := make([]corev1.VolumeProjection, 0, len(o.PullSecretNames))
		for i, name := range slices.Sorted(slices.Values(o.PullSecretNames)) {
			sources = append(sources, corev1.VolumeProjection{Secret: &corev1.SecretProjection{
				LocalObjectReference: corev1.LocalObjectReference{Name: name},
				// A pull Secret deleted before the pod starts must not block the build.
				Optional: new(true),
				Items: []corev1.KeyToPath{{
					Key: corev1.DockerConfigJsonKey, Path: fmt.Sprintf("%03d-%s.json", i, name),
				}},
			}})
		}
		outVolumes = append(outVolumes, corev1.Volume{Name: volPull, VolumeSource: corev1.VolumeSource{
			Projected: &corev1.ProjectedVolumeSource{Sources: sources, DefaultMode: new(int32(0o440))},
		}})
		pullMounts = append(pullMounts, corev1.VolumeMount{Name: volPull, MountPath: pullAuthDir, ReadOnly: true})
		pullAuthDirs = append(pullAuthDirs, pullAuthDir)
	}
	if eph := strings.TrimSpace(o.EphemeralPullSecretName); eph != "" {
		outVolumes = append(outVolumes, corev1.Volume{Name: volJobPull, VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName:  eph,
				Items:       []corev1.KeyToPath{{Key: corev1.DockerConfigJsonKey, Path: dockerConfigFileName}},
				DefaultMode: new(int32(0o440)),
			},
		}})
		pullMounts = append(pullMounts, corev1.VolumeMount{Name: volJobPull, MountPath: jobPullAuthDir, ReadOnly: true})
		pullAuthDirs = append(pullAuthDirs, jobPullAuthDir)
	}
	return outVolumes, pullMounts, pullAuthDirs
}

func validateJobOptions(o Options) (string, error) {
	if err := o.Config.Validate(); err != nil {
		return "", err
	}
	if !naming.BuildNamespaceValid(o.SourceNamespace) {
		return "", fmt.Errorf("source namespace %q cannot form a valid build namespace (exceeds %d chars)",
			o.SourceNamespace, naming.MaxNamespaceLength)
	}
	if err := ValidateInNamespace(o.SourceNamespace, o.Name, o.Spec, o.Config); err != nil {
		return "", err
	}
	if strings.TrimSpace(o.PushSecretName) == "" {
		return "", fmt.Errorf("a push Secret is required")
	}
	registry := o.Config.EffectiveRegistry(o.Spec.Destination)
	if registry == "" {
		return "", fmt.Errorf("no image registry is configured")
	}
	return registry, nil
}

func effectiveStorageLimit(cfg Config, spec v1.ImageBuildSpec) resource.Quantity {
	if spec.StorageLimit != nil && !spec.StorageLimit.IsZero() {
		return spec.StorageLimit.DeepCopy()
	}
	return cfg.StorageLimit
}

func prepareBuildVolumesAndMounts(
	o Options,
	cfg Config,
	storage, tmpLimit resource.Quantity,
	hasExternalCtx bool,
) (
	volumes []corev1.Volume,
	buildMounts []corev1.VolumeMount,
	pullMounts []corev1.VolumeMount,
	pullDirs []string,
	caMounts []corev1.VolumeMount,
	podAnnotations map[string]string,
) {
	srcLimit := storage
	if !hasExternalCtx {
		srcLimit = resource.MustParse("1Mi")
	}
	volumes = []corev1.Volume{
		{Name: volSrc, VolumeSource: emptyDir(&srcLimit)},
		{Name: volWork, VolumeSource: scratchVolume(cfg.ScratchStorageClass, &storage)},
		{Name: volOCI, VolumeSource: scratchVolume(cfg.ScratchStorageClass, &storage)},
		{Name: volTmp, VolumeSource: emptyDir(&tmpLimit)},
		{Name: volPush, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  o.PushSecretName,
			Items:       []corev1.KeyToPath{{Key: corev1.DockerConfigJsonKey, Path: dockerConfigFileName}},
			DefaultMode: new(int32(0o440)),
		}}},
	}
	if hasExternalCtx {
		metaLimit := resource.MustParse("1Mi")
		volumes = append(volumes, corev1.Volume{Name: volMeta, VolumeSource: emptyDir(&metaLimit)})
	}
	if caCM := strings.TrimSpace(cfg.CustomCAConfigMapName); caCM != "" {
		volumes = append(volumes, corev1.Volume{Name: volCA, VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: caCM},
				Optional:             new(true),
				Items:                []corev1.KeyToPath{{Key: caBundleKey, Path: caBundleKey}},
			},
		}})
		caMounts = []corev1.VolumeMount{{Name: volCA, MountPath: caBundleDir, ReadOnly: true}}
	}
	volumes, pullMounts, pullDirs = appendPullAuthVolumes(o, volumes)

	buildMounts = []corev1.VolumeMount{
		{Name: volSrc, MountPath: workspaceSrc, ReadOnly: true},
		{Name: volWork, MountPath: workspaceWork},
		{Name: volOCI, MountPath: workspaceOCI},
		{Name: volTmp, MountPath: tmpDir},
	}
	if hasExternalCtx {
		buildMounts = append(buildMounts, corev1.VolumeMount{Name: volMeta, MountPath: workspaceMeta, ReadOnly: true})
	}
	buildMounts = append(buildMounts, pullMounts...)
	buildMounts = append(buildMounts, caMounts...)
	if df := EffectiveDockerfile(o.Spec.Source); df != "" {
		podAnnotations = map[string]string{naming.AnnotationDockerfile: df}
		volumes = append(volumes, corev1.Volume{Name: volDockerfile, VolumeSource: corev1.VolumeSource{
			DownwardAPI: &corev1.DownwardAPIVolumeSource{Items: []corev1.DownwardAPIVolumeFile{{
				Path:     DockerfileName,
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.annotations['" + naming.AnnotationDockerfile + "']"},
			}}},
		}})
		buildMounts = append(buildMounts, corev1.VolumeMount{Name: volDockerfile, MountPath: dockerfileMount, ReadOnly: true})
	}
	return volumes, buildMounts, pullMounts, pullDirs, caMounts, podAnnotations
}

func appendBuildConfigFlags(o Options, cfg Config, buildArgs []string) []string {
	if UsesSynthesizedDockerfile(o.Spec.Source) {
		buildArgs = append(buildArgs, "--preserve-base-user=true")
	}
	if comp := strings.ToLower(strings.TrimSpace(cfg.LayerCompression)); comp != "" && comp != LayerCompressionGzip {
		buildArgs = append(buildArgs, "--layer-compression="+comp)
	}
	for _, k := range slices.Sorted(maps.Keys(cfg.BuildRunEnv)) {
		buildArgs = append(buildArgs, "--run-env="+k+"="+cfg.BuildRunEnv[k])
	}
	buildArgs = append(buildArgs, cfg.extractionLimitArgs()...)
	if targetPlatform := string(o.Spec.Platform); targetPlatform != "" {
		buildArgs = append(buildArgs, "--platform="+targetPlatform)
	}
	for _, prefix := range cfg.effectiveAllowedBasePrefixes(o.SourceNamespace, o.Spec.Destination) {
		buildArgs = append(buildArgs, "--allowed-base-image-prefix="+prefix)
	}
	return buildArgs
}

// Job renders the Job that clones/builds/pushes an image (or imports an external
// image when spec.source.image is set), under the restricted Pod Security level.
func Job(o Options) (*batchv1.Job, error) {
	registry, err := validateJobOptions(o)
	if err != nil {
		return nil, err
	}
	cfg := o.Config
	refs := ImageRefs(registry, cfg.RepositoryPath(o.SourceNamespace, o.Spec.Destination), o.Spec.Destination)
	if o.Spec.Source.Image != nil {
		return renderCopyJob(o, refs), nil
	}

	contextDir, dockerfilePath, err := layout(o.Spec.Source)
	if err != nil {
		return nil, err
	}
	labels := Labels(o)
	storage := effectiveStorageLimit(cfg, o.Spec)
	tmpLimit := effectiveTmpLimit(cfg, storage)
	hasExternalCtx := o.Spec.Source.Git != nil || o.Spec.Source.Archive != nil

	volumes, buildMounts, pullMounts, pullDirs, caMounts, podAnnotations := prepareBuildVolumesAndMounts(
		o, cfg, storage, tmpLimit, hasExternalCtx,
	)

	buildArgs := []string{
		"build",
		"--context=" + contextDir,
		"--dockerfile=" + dockerfilePath,
		"--oci-layout=" + workspaceOCI,
		"--workdir=" + workspaceWork,
	}
	if hasExternalCtx {
		buildArgs = append(buildArgs, "--context-root="+workspaceSrc, "--meta-dir="+workspaceMeta)
	}
	for _, dir := range pullDirs {
		buildArgs = append(buildArgs, "--auth-dir="+dir)
	}
	if cfg.CacheClaimName != "" && o.CachePVCReady {
		volumes = append(volumes, corev1.Volume{Name: volCache, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: cfg.CacheClaimName},
		}})
		buildMounts = append(buildMounts, corev1.VolumeMount{Name: volCache, MountPath: workspaceCache})
		buildArgs = append(buildArgs, "--cache-dir="+workspaceCache)
		if cfg.CacheMaxBytes > 0 {
			buildArgs = append(buildArgs, "--cache-max-bytes="+strconv.FormatInt(cfg.CacheMaxBytes, 10))
		}
	}
	buildArgs = appendBuildConfigFlags(o, cfg, buildArgs)
	buildArgs, volumes, buildMounts = appendBuildOptions(o.Spec.Build, buildArgs, volumes, buildMounts)

	var cacheRef string
	cacheRef, buildArgs = appendRemoteCacheArgs(o, cfg, buildArgs)
	buildArgs = append(buildArgs, cfg.registryArgs()...)
	buildArgs = append(buildArgs, cfg.networkArgs(true)...)

	image := cfg.EffectiveExecutorImage()
	tmpEnv := []corev1.EnvVar{
		{Name: "TMPDIR", Value: tmpDir},
		{Name: "HOME", Value: tmpDir},
	}
	var inits []corev1.Container
	cloneContainer, gitAuthVol := renderSourceInitContainer(o.Spec.Source, image, tmpEnv, caMounts, cfg)
	if cloneContainer != nil {
		if gitAuthVol != nil {
			volumes = append(volumes, *gitAuthVol)
		}
		inits = append(inits, *cloneContainer)
	}
	inits = append(inits, corev1.Container{
		Name:  ContainerBuild,
		Image: image,
		Args:  buildArgs,
		Env: append([]corev1.EnvVar{
			{Name: "PROOT_TMP_DIR", Value: tmpDir},
		}, tmpEnv...),
		VolumeMounts:             buildMounts,
		Resources:                effectiveBuildResources(cfg, o.Spec.Resources),
		SecurityContext:          restrictedSecurityContext(),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	})

	pushArgs := []string{"push", "--oci-layout=" + workspaceOCI}
	for _, ref := range refs {
		pushArgs = append(pushArgs, "--destination="+ref)
	}
	pushArgs = append(pushArgs, "--termination-log="+terminationLog)
	if !cfg.MaxImageSize.IsZero() {
		pushArgs = append(pushArgs, "--max-image-bytes="+strconv.FormatInt(cfg.MaxImageSize.Value(), 10))
	}
	if cacheRef != "" {
		pushArgs = append(pushArgs, "--cache-to="+cacheRef)
	}
	for _, dir := range pullDirs {
		pushArgs = append(pushArgs, "--pull-auth-dir="+dir)
	}
	pushArgs = append(pushArgs, "--auth-dir="+pushAuthDir)
	pushArgs = append(pushArgs, cfg.registryArgs()...)
	pushArgs = append(pushArgs, cfg.networkArgs(true)...)
	pushMounts := make([]corev1.VolumeMount, 0, 3+len(pullMounts)+len(caMounts))
	pushMounts = append(pushMounts,
		corev1.VolumeMount{Name: volOCI, MountPath: workspaceOCI, ReadOnly: true},
		corev1.VolumeMount{Name: volTmp, MountPath: tmpDir},
	)
	pushMounts = append(pushMounts, pullMounts...)
	pushMounts = append(pushMounts, caMounts...)
	pushMounts = append(pushMounts, corev1.VolumeMount{Name: volPush, MountPath: pushAuthDir, ReadOnly: true})
	push := corev1.Container{
		Name:                     ContainerPush,
		Image:                    image,
		Args:                     pushArgs,
		Env:                      tmpEnv,
		VolumeMounts:             pushMounts,
		Resources:                pushResources(cfg),
		SecurityContext:          restrictedSecurityContext(),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	}

	return wrapJobSpec(o, labels, podAnnotations, string(o.Spec.Platform), inits, push, volumes), nil
}

func renderCopyJob(o Options, refs []string) *batchv1.Job {
	cfg := o.Config
	imgSrc := o.Spec.Source.Image
	labels := Labels(o)
	tmpLimit := resource.MustParse("1Gi")
	volumes := []corev1.Volume{
		{Name: volTmp, VolumeSource: emptyDir(&tmpLimit)},
		{Name: volPush, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  o.PushSecretName,
			Items:       []corev1.KeyToPath{{Key: corev1.DockerConfigJsonKey, Path: dockerConfigFileName}},
			DefaultMode: new(int32(0o440)),
		}}},
	}
	copyMounts := []corev1.VolumeMount{
		{Name: volTmp, MountPath: tmpDir},
		{Name: volPush, MountPath: pushAuthDir, ReadOnly: true},
	}
	if caCM := strings.TrimSpace(cfg.CustomCAConfigMapName); caCM != "" {
		volumes = append(volumes, corev1.Volume{Name: volCA, VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: caCM},
				Optional:             new(true),
				Items:                []corev1.KeyToPath{{Key: caBundleKey, Path: caBundleKey}},
			},
		}})
		copyMounts = append(copyMounts, corev1.VolumeMount{Name: volCA, MountPath: caBundleDir, ReadOnly: true})
	}

	copyArgs := []string{
		"copy",
		"--source=" + strings.TrimSpace(imgSrc.Ref),
	}
	for _, ref := range refs {
		copyArgs = append(copyArgs, "--destination="+ref)
	}
	copyArgs = append(copyArgs, "--termination-log="+terminationLog)
	if imgSrc.PreserveAllPlatforms {
		copyArgs = append(copyArgs, "--preserve-all-platforms=true")
	}
	if o.Spec.Platform != "" {
		copyArgs = append(copyArgs, "--platform="+string(o.Spec.Platform))
	}
	for _, prefix := range cfg.effectiveAllowedBasePrefixes(o.SourceNamespace, o.Spec.Destination) {
		copyArgs = append(copyArgs, "--allowed-base-image-prefix="+prefix)
	}
	if !cfg.MaxImageSize.IsZero() {
		copyArgs = append(copyArgs, "--max-image-bytes="+strconv.FormatInt(cfg.MaxImageSize.Value(), 10))
	}
	var pullMounts []corev1.VolumeMount
	var pullDirs []string
	volumes, pullMounts, pullDirs = appendPullAuthVolumes(o, volumes)
	copyMounts = append(copyMounts, pullMounts...)
	for _, dir := range pullDirs {
		copyArgs = append(copyArgs, "--pull-auth-dir="+dir)
	}
	if srcCred := strings.TrimSpace(imgSrc.CredentialsSecretRef); srcCred != "" {
		volumes = append(volumes, corev1.Volume{Name: volSourceAuth, VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName:  srcCred,
				Items:       []corev1.KeyToPath{{Key: corev1.DockerConfigJsonKey, Path: dockerConfigFileName}},
				DefaultMode: new(int32(0o440)),
			},
		}})
		copyMounts = append(copyMounts, corev1.VolumeMount{Name: volSourceAuth, MountPath: sourceAuthDir, ReadOnly: true})
		copyArgs = append(copyArgs, "--pull-auth-dir="+sourceAuthDir)
	}
	copyArgs = append(copyArgs, "--auth-dir="+pushAuthDir)
	copyArgs = append(copyArgs, cfg.registryArgs()...)
	copyArgs = append(copyArgs, cfg.networkArgs(true)...)

	copyContainer := corev1.Container{
		Name:  ContainerCopy,
		Image: cfg.EffectiveExecutorImage(),
		Args:  copyArgs,
		Env: []corev1.EnvVar{
			{Name: "TMPDIR", Value: tmpDir},
			{Name: "HOME", Value: tmpDir},
		},
		VolumeMounts:             copyMounts,
		Resources:                pushResources(cfg),
		SecurityContext:          restrictedSecurityContext(),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	}
	// Remote copy is architecture-independent, so do not pin nodeSelector to spec.platform.
	return wrapJobSpec(o, labels, nil, "", nil, copyContainer, volumes)
}

func wrapJobSpec(
	o Options,
	labels, podAnnotations map[string]string,
	targetPlatform string,
	inits []corev1.Container,
	mainContainer corev1.Container,
	volumes []corev1.Volume,
) *batchv1.Job {
	cfg := o.Config
	var runtimeClassName *string
	if cfg.RuntimeClassName != "" {
		runtimeClassName = new(cfg.RuntimeClassName)
	}
	var ttl *int32
	if cfg.JobTTL > 0 {
		secs := max(int32((cfg.JobTTL+time.Second-1)/time.Second), int32(1))
		ttl = new(secs)
	}
	timeout := Timeout
	if o.Spec.Timeout != nil && o.Spec.Timeout.Duration > 0 {
		timeout = o.Spec.Timeout.Duration
	}
	deadlineSecs := max(int64((timeout+time.Second-1)/time.Second), int64(1))
	nodeSelector := platformNodeSelector(cfg.NodeSelector, targetPlatform)

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: o.Name, Namespace: o.Namespace(), Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:            new(int32(0)),
			ActiveDeadlineSeconds:   new(deadlineSecs),
			TTLSecondsAfterFinished: ttl,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: podAnnotations},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					RuntimeClassName:             runtimeClassName,
					NodeSelector:                 nodeSelector,
					Tolerations:                  slices.Clone(cfg.Tolerations),
					AutomountServiceAccountToken: new(false),
					EnableServiceLinks:           new(false),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   new(true),
						FSGroup:        new(int64(builderUID)),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					InitContainers: inits,
					Containers:     []corev1.Container{mainContainer},
					Volumes:        volumes,
				},
			},
		},
	}
}

func appendBuildOptions(
	b *v1.ImageBuildOptions,
	buildArgs []string,
	volumes []corev1.Volume,
	buildMounts []corev1.VolumeMount,
) ([]string, []corev1.Volume, []corev1.VolumeMount) {
	if b == nil {
		return buildArgs, volumes, buildMounts
	}
	for _, k := range slices.Sorted(maps.Keys(b.Args)) {
		buildArgs = append(buildArgs, "--build-arg="+k+"="+b.Args[k])
	}
	if t := strings.TrimSpace(b.Target); t != "" {
		buildArgs = append(buildArgs, "--target="+t)
	}
	for _, k := range slices.Sorted(maps.Keys(b.Labels)) {
		buildArgs = append(buildArgs, "--label="+k+"="+b.Labels[k])
	}
	for _, k := range slices.Sorted(maps.Keys(b.Annotations)) {
		buildArgs = append(buildArgs, "--annotation="+k+"="+b.Annotations[k])
	}
	if len(b.Secrets) > 0 {
		projections := make([]corev1.VolumeProjection, 0, len(b.Secrets))
		for _, sec := range b.Secrets {
			key := strings.TrimSpace(sec.Key)
			if key == "" {
				key = sec.ID
			}
			projections = append(projections, corev1.VolumeProjection{Secret: &corev1.SecretProjection{
				LocalObjectReference: corev1.LocalObjectReference{Name: sec.SecretName},
				Items:                []corev1.KeyToPath{{Key: key, Path: sec.ID}},
			}})
			buildArgs = append(buildArgs, "--secret="+sec.ID+"="+buildSecretsDir+"/"+sec.ID)
		}
		volumes = append(volumes, corev1.Volume{Name: volBuildSecrets, VolumeSource: corev1.VolumeSource{
			Projected: &corev1.ProjectedVolumeSource{Sources: projections, DefaultMode: new(int32(0o440))},
		}})
		buildMounts = append(buildMounts, corev1.VolumeMount{
			Name: volBuildSecrets, MountPath: buildSecretsDir, ReadOnly: true,
		})
	}
	return buildArgs, volumes, buildMounts
}

func appendRemoteCacheArgs(o Options, cfg Config, buildArgs []string) (string, []string) {
	if o.Spec.Cache == nil || !o.Spec.Cache.Enabled {
		return "", buildArgs
	}
	cacheTag := strings.TrimSpace(o.Spec.Cache.Tag)
	if cacheTag == "" {
		cacheTag = DefaultCacheTag
	}
	cacheRef := cfg.RepositoryRef(o.SourceNamespace, o.Spec.Destination) + ":" + cacheTag
	buildArgs = append(buildArgs, "--cache-from="+cacheRef, "--write-cache-metadata=true")
	for _, extra := range o.Spec.Cache.ExtraSources {
		if e := strings.TrimSpace(extra); e != "" {
			buildArgs = append(buildArgs, "--cache-from="+e)
		}
	}
	return cacheRef, buildArgs
}

func renderSourceInitContainer(
	src v1.ImageBuildSource,
	image string,
	tmpEnv []corev1.EnvVar,
	caMounts []corev1.VolumeMount,
	cfg Config,
) (*corev1.Container, *corev1.Volume) {
	mounts := []corev1.VolumeMount{
		{Name: volSrc, MountPath: workspaceSrc},
		{Name: volMeta, MountPath: workspaceMeta},
		{Name: volTmp, MountPath: tmpDir},
	}
	mounts = append(mounts, caMounts...)
	var authVol *corev1.Volume

	if g := src.Git; g != nil {
		revision := g.Revision
		if revision == "" {
			revision = "HEAD"
		}
		args := []string{
			"clone",
			"--url=" + g.URL,
			"--revision=" + revision,
			"--dest=" + workspaceSrc,
			"--meta-dir=" + workspaceMeta,
			"--termination-log=" + terminationLog,
		}
		if g.Depth != nil {
			args = append(args, "--depth="+strconv.Itoa(int(*g.Depth)))
		}
		if g.Submodules {
			args = append(args, "--submodules=true")
		}
		if ref := strings.TrimSpace(g.CredentialsSecretRef); ref != "" {
			authVol = sourceAuthVolume(ref)
			mounts = append(mounts, corev1.VolumeMount{Name: volGitAuth, MountPath: gitAuthDir, ReadOnly: true})
			args = append(args, "--auth-dir="+gitAuthDir)
		}
		args = append(args, cfg.networkArgs(false)...)
		return &corev1.Container{
			Name:                     ContainerClone,
			Image:                    image,
			Args:                     args,
			Env:                      tmpEnv,
			VolumeMounts:             mounts,
			Resources:                auxResources(),
			SecurityContext:          restrictedSecurityContext(),
			TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		}, authVol
	}

	if a := src.Archive; a != nil {
		args := []string{
			"fetch-archive",
			"--url=" + a.URL,
			"--sha256=" + strings.ToLower(strings.TrimSpace(a.SHA256)),
			"--dest=" + workspaceSrc,
			"--meta-dir=" + workspaceMeta,
		}
		if a.StripComponents > 0 {
			args = append(args, "--strip-components="+strconv.Itoa(int(a.StripComponents)))
		}
		if ref := strings.TrimSpace(a.CredentialsSecretRef); ref != "" {
			authVol = sourceAuthVolume(ref)
			mounts = append(mounts, corev1.VolumeMount{Name: volGitAuth, MountPath: gitAuthDir, ReadOnly: true})
			args = append(args, "--auth-dir="+gitAuthDir)
		}
		args = append(args, cfg.extractionLimitArgs()...)
		args = append(args, cfg.networkArgs(false)...)
		return &corev1.Container{
			Name:                     ContainerClone,
			Image:                    image,
			Args:                     args,
			Env:                      tmpEnv,
			VolumeMounts:             mounts,
			Resources:                auxResources(),
			SecurityContext:          restrictedSecurityContext(),
			TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		}, authVol
	}

	return nil, nil
}

// sourceAuthVolume mounts only whitelisted credential keys from a source Secret
// (username, password, token) into the clone container. Each key uses its own
// optional SecretProjection so missing optional keys (e.g. password when only
// token is set) do not suppress the remaining keys.
func sourceAuthVolume(secretName string) *corev1.Volume {
	keys := []string{"username", "password", "token"}
	sources := make([]corev1.VolumeProjection, 0, len(keys))
	for _, k := range keys {
		sources = append(sources, corev1.VolumeProjection{
			Secret: &corev1.SecretProjection{
				LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
				Optional:             new(true),
				Items:                []corev1.KeyToPath{{Key: k, Path: k}},
			},
		})
	}
	return &corev1.Volume{
		Name: volGitAuth,
		VolumeSource: corev1.VolumeSource{
			Projected: &corev1.ProjectedVolumeSource{
				DefaultMode: new(int32(0o440)),
				Sources:     sources,
			},
		},
	}
}

func platformNodeSelector(base map[string]string, platform string) map[string]string {
	out := maps.Clone(base)
	p := strings.TrimSpace(platform)
	if p == "" {
		return out
	}
	parts := strings.Split(p, "/")
	if len(parts) < 2 {
		return out
	}
	if out == nil {
		out = map[string]string{}
	}
	out["kubernetes.io/os"] = parts[0]
	out["kubernetes.io/arch"] = parts[1]
	return out
}
