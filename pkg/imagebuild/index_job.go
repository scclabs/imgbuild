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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/naming"
)

const (
	// JobRolePlatform labels per-platform sub-Jobs in a multi-arch build.
	JobRolePlatform = "platform"
	// JobRoleIndex labels the OCI Image Index aggregation Job in a multi-arch build.
	JobRoleIndex = "index"
)

// PlatformSlug converts a platform string such as "linux/arm/v7" into a DNS-safe slug ("linux-arm-v7").
func PlatformSlug(platform string) string {
	return naming.SanitizeName(platform)
}

// PlatformJobName returns a deterministic DNS-1123 Job name (<=63 chars) for a platform sub-Job.
func PlatformJobName(buildName, platform string) string {
	return suffixedJobName(buildName, PlatformSlug(platform))
}

// IndexJobName returns a deterministic DNS-1123 Job name (<=63 chars) for the OCI Index Job.
func IndexJobName(buildName string) string {
	return suffixedJobName(buildName, "index")
}

// PlatformTempRef returns the temporary tag reference used by a platform sub-Job before index assembly.
func PlatformTempRef(cfg Config, namespace, buildName string, dest v1.ImageBuildDestination, platform string) string {
	slug := PlatformSlug(platform)
	tag := "imgbuild-" + buildName + "-" + slug
	if len(tag) > 128 {
		sum := sha256.Sum256([]byte(buildName + ":" + platform))
		tag = "imgbuild-" + hex.EncodeToString(sum[:12]) + "-" + slug
	}
	return cfg.RepositoryRef(namespace, dest) + ":" + tag
}

func suffixedJobName(base, suffix string) string {
	const maxLen = 63
	full := base + "-" + suffix
	if len(full) <= maxLen {
		return full
	}
	sum := sha256.Sum256([]byte(full))
	hash := hex.EncodeToString(sum[:4])
	avail := maxLen - len(suffix) - len(hash) - 2
	if avail < 1 {
		return "imb-" + hash
	}
	prefix := strings.TrimRight(base[:min(len(base), avail)], "-")
	if prefix == "" {
		prefix = "imb"
	}
	return prefix + "-" + hash + "-" + suffix
}

// IndexJobOptions describes the pure-Go aggregation Job that publishes a multi-arch OCI Image Index.
type IndexJobOptions struct {
	Name            string
	SourceNamespace string
	PushSecretName  string
	// PlatformDigests maps each platform (e.g. "linux/amd64") to its pushed sha256 digest.
	PlatformDigests map[string]string
	Destination     v1.ImageBuildDestination
	Config          Config
}

// Namespace is the build namespace the Index Job runs in.
func (o IndexJobOptions) Namespace() string { return naming.BuildNamespace(o.SourceNamespace) }

// IndexJob renders a pure-Go single-container Job under restricted PSS that assembles
// and pushes a multi-platform OCI Image Index using only the push credentials.
func IndexJob(o IndexJobOptions) (*batchv1.Job, error) {
	if err := o.Config.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(o.PushSecretName) == "" {
		return nil, fmt.Errorf("a push Secret is required")
	}
	if len(o.PlatformDigests) == 0 {
		return nil, fmt.Errorf("at least one platform digest is required")
	}
	cfg := o.Config
	registry := cfg.EffectiveRegistry(o.Destination)
	if registry == "" {
		return nil, fmt.Errorf("no image registry is configured")
	}
	repoRef := cfg.RepositoryRef(o.SourceNamespace, o.Destination)
	destRefs := cfg.ImageRefsFor(o.SourceNamespace, o.Destination)

	tmpLimit := resource.MustParse("256Mi")
	volumes := []corev1.Volume{
		{Name: volTmp, VolumeSource: emptyDir(&tmpLimit)},
		{Name: volPush, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  o.PushSecretName,
			Items:       []corev1.KeyToPath{{Key: corev1.DockerConfigJsonKey, Path: "config.json"}},
			DefaultMode: new(int32(0o440)),
		}}},
	}
	mounts := []corev1.VolumeMount{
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
		mounts = append(mounts, corev1.VolumeMount{Name: volCA, MountPath: caBundleDir, ReadOnly: true})
	}

	args := []string{"index"}
	for _, plat := range slices.Sorted(maps.Keys(o.PlatformDigests)) {
		dg := strings.TrimSpace(o.PlatformDigests[plat])
		if ParseDigest(dg) == "" {
			return nil, fmt.Errorf("invalid digest %q for platform %q", dg, plat)
		}
		args = append(args, "--manifest="+plat+"="+repoRef+"@"+dg)
	}
	for _, ref := range destRefs {
		args = append(args, "--destination="+ref)
	}
	args = append(args, "--termination-log="+terminationLog, "--auth-dir="+pushAuthDir)
	args = append(args, cfg.registryArgs()...)
	args = append(args, cfg.networkArgs(true)...)

	labels := map[string]string{
		naming.LabelManagedBy:       naming.ManagedBy,
		naming.LabelSourceNamespace: o.SourceNamespace,
		naming.LabelImageBuild:      o.Name,
		naming.LabelJobRole:         JobRoleIndex,
	}
	var runtimeClassName *string
	if cfg.RuntimeClassName != "" {
		runtimeClassName = new(cfg.RuntimeClassName)
	}
	var ttl *int32
	if cfg.JobTTL > 0 {
		ttl = new(int32(cfg.JobTTL / time.Second))
	}

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      IndexJobName(o.Name),
			Namespace: o.Namespace(),
			Labels:    labels,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            new(int32(0)),
			ActiveDeadlineSeconds:   new(int64(15 * time.Minute / time.Second)),
			TTLSecondsAfterFinished: ttl,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					RuntimeClassName:             runtimeClassName,
					NodeSelector:                 maps.Clone(cfg.NodeSelector),
					Tolerations:                  slices.Clone(cfg.Tolerations),
					AutomountServiceAccountToken: new(false),
					EnableServiceLinks:           new(false),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   new(true),
						FSGroup:        new(int64(builderUID)),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:  ContainerIndex,
						Image: cfg.EffectiveExecutorImage(),
						Args:  args,
						Env: []corev1.EnvVar{
							{Name: "TMPDIR", Value: tmpDir},
							{Name: "HOME", Value: tmpDir},
						},
						VolumeMounts:             mounts,
						Resources:                auxResources(),
						SecurityContext:          restrictedSecurityContext(),
						TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
					}},
					Volumes: volumes,
				},
			},
		},
	}, nil
}
