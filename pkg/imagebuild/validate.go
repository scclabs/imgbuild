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
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
	"github.com/scclabs/imgbuild/pkg/naming"
	"github.com/scclabs/imgbuild/pkg/netguard"
)

// Validate reports whether the build can run. The CRD checks the shape of the
// spec; this checks what the CRD cannot, such as paths that leave the repository,
// SSRF targets, and CLI option injection.
func Validate(name string, spec v1.ImageBuildSpec) error {
	return ValidateWithConfig(name, spec, Config{AllowCustomDestinationRegistry: true})
}

// ValidateWithConfig checks both static spec validity and platform upper bounds.
func ValidateWithConfig(name string, spec v1.ImageBuildSpec, cfg Config) error {
	return ValidateInNamespace("", name, spec, cfg)
}

// ValidateInNamespace checks static spec validity, platform upper bounds, and
// namespace-scoped policy constraints when namespace is non-empty.
func ValidateInNamespace(namespace, name string, spec v1.ImageBuildSpec, cfg Config) error {
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		return fmt.Errorf("name %q is not a DNS label: %s", name, strings.Join(errs, "; "))
	}
	if err := validateDestination(spec.Destination, cfg); err != nil {
		return err
	}
	effPrefixes := cfg.effectiveAllowedBasePrefixes(namespace, spec.Destination)
	if err := validateSource(spec.Source, spec.Destination.CredentialsSecretRef, effPrefixes); err != nil {
		return err
	}
	if spec.Source.Image != nil {
		if spec.Build != nil {
			return fmt.Errorf("spec.build cannot be set when source.image is used")
		}
		if spec.Cache != nil {
			return fmt.Errorf("spec.cache cannot be set when source.image is used")
		}
		if spec.Source.Image.PreserveAllPlatforms && spec.Platform != "" {
			return fmt.Errorf("source.image.preserveAllPlatforms cannot be combined with spec.platform")
		}
	}
	if err := validateBuildOptions(spec.Build, spec.Destination.CredentialsSecretRef); err != nil {
		return err
	}
	if err := validateCacheOptions(spec.Cache, effPrefixes); err != nil {
		return err
	}
	if err := validatePlatform(spec.Platform); err != nil {
		return err
	}
	if err := validateResourceCaps(spec, cfg); err != nil {
		return err
	}
	if spec.Source.Image == nil {
		if _, _, err := layout(spec.Source); err != nil {
			return err
		}
		if len(spec.Source.Dockerfile) > MaxInlineDockerfileBytes {
			return fmt.Errorf("the inline Dockerfile is %d bytes, more than %d",
				len(spec.Source.Dockerfile), MaxInlineDockerfileBytes)
		}
		if df := EffectiveDockerfile(spec.Source); len(df) > MaxSynthesizedDockerfileBytes {
			return fmt.Errorf("the synthesized Dockerfile is %d bytes, more than %d",
				len(df), MaxSynthesizedDockerfileBytes)
		}
	}
	return nil
}

func validateDestination(dest v1.ImageBuildDestination, cfg Config) error {
	if reg := normalizeRegistry(dest.Registry); reg != "" {
		if !cfg.AllowCustomDestinationRegistry {
			return fmt.Errorf(
				"destination.registry %q is not allowed: custom destination registries are disabled by operator policy",
				dest.Registry,
			)
		}
		if !isValidRegistryRef(reg) {
			return fmt.Errorf("destination registry %q is not a domain with an optional path", dest.Registry)
		}
		if netguard.IsBlockedHostname(registryHost(reg)) {
			return fmt.Errorf("destination registry host %q is not allowed", registryHost(reg))
		}
	}
	if ref := strings.TrimSpace(dest.CredentialsSecretRef); ref != "" {
		if errs := validation.IsDNS1123Subdomain(ref); len(errs) > 0 {
			return fmt.Errorf("credentialsSecretRef %q is not a valid Secret name: %s", ref, strings.Join(errs, "; "))
		}
	}
	if len(dest.Repository) > 200 || !repoPattern.MatchString(dest.Repository) {
		return fmt.Errorf("destination repository %q is invalid", dest.Repository)
	}
	if len(dest.Tags) == 0 {
		return fmt.Errorf("at least one destination tag is required")
	}
	for _, t := range dest.Tags {
		if !tagPattern.MatchString(string(t)) {
			return fmt.Errorf("destination tag %q is invalid", t)
		}
	}
	return nil
}

func (c Config) effectiveAllowedBasePrefixes(namespace string, dest v1.ImageBuildDestination) []string {
	if len(c.AllowedBaseImagePrefixes) == 0 {
		return nil
	}
	out := make([]string, 0, len(c.AllowedBaseImagePrefixes)+1)
	for _, p := range c.AllowedBaseImagePrefixes {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	if reg := c.EffectiveRegistry(dest); reg != "" {
		if ns := strings.TrimSpace(namespace); ns != "" {
			out = append(out, reg+"/"+c.RepositoryPath(ns, dest)+"/")
		} else {
			out = append(out, reg+"/")
		}
	}
	return out
}

func validateSource(src v1.ImageBuildSource, pushSecretRef string, allowedPrefixes []string) error {
	if src.Image != nil {
		if src.Git != nil || src.Archive != nil || src.Dockerfile != "" ||
			strings.TrimSpace(src.BaseImage) != "" || strings.TrimSpace(src.Script) != "" ||
			src.Packages != nil || strings.TrimSpace(src.Shell) != "" {
			return fmt.Errorf("source.image cannot be combined with other source fields")
		}
		return validateImageSource(src.Image, pushSecretRef, allowedPrefixes)
	}
	if src.Dockerfile != "" && (strings.TrimSpace(src.BaseImage) != "" ||
		strings.TrimSpace(src.Script) != "" || src.Packages != nil || strings.TrimSpace(src.Shell) != "") {
		return fmt.Errorf("source.dockerfile cannot be combined with baseImage, script, packages, or shell")
	}
	if src.Git != nil && src.Archive != nil {
		return fmt.Errorf("source.git and source.archive cannot both be set")
	}
	if src.Git != nil {
		if err := validateGitSource(src.Git, pushSecretRef); err != nil {
			return err
		}
	}
	if src.Archive != nil {
		if err := validateArchiveSource(src.Archive, pushSecretRef); err != nil {
			return err
		}
	}
	if base := strings.TrimSpace(src.BaseImage); base != "" {
		if hasInvalidImageRefPath(base) {
			return fmt.Errorf("source.baseImage %q contains invalid path segments", src.BaseImage)
		}
		if len(allowedPrefixes) > 0 && !matchesAllowedBasePrefix(base, allowedPrefixes) {
			return fmt.Errorf("source.baseImage %q is not allowed by allowed-base-image-prefix policy", base)
		}
	}
	if sh := strings.TrimSpace(src.Shell); sh != "" {
		switch sh {
		case "auto", "bash", "sh":
		default:
			return fmt.Errorf("source.shell %q must be auto, bash, or sh", src.Shell)
		}
	}
	if src.Packages != nil {
		return validatePackages(src.Packages)
	}
	return nil
}

func validateGitRevision(rev string) error {
	if rev == "" {
		return nil
	}
	if strings.HasPrefix(rev, "-") {
		return fmt.Errorf("git.revision %q must not start with '-'", rev)
	}
	if hasControlOrSpace(rev) || strings.Contains(rev, "..") {
		return fmt.Errorf("git.revision %q contains invalid characters", rev)
	}
	return nil
}

func validateSourceCredentialsRef(field, rawRef, pushSecretRef string) error {
	ref := strings.TrimSpace(rawRef)
	if ref == "" {
		return nil
	}
	if errs := validation.IsDNS1123Subdomain(ref); len(errs) > 0 {
		return fmt.Errorf("%s %q is invalid: %s", field, ref, strings.Join(errs, "; "))
	}
	pushName := strings.TrimSpace(pushSecretRef)
	if pushName == "" {
		pushName = naming.DefaultPushSecretName
	}
	if ref == pushName || ref == naming.DefaultPushSecretName || strings.HasPrefix(ref, naming.JobAuthSecretPrefix) {
		return fmt.Errorf("%s %q cannot reference a push or job auth Secret", field, ref)
	}
	return nil
}

func validateGitSource(g *v1.GitSource, pushSecretRef string) error {
	if err := validateHTTPSURL("git.url", g.URL); err != nil {
		return err
	}
	if err := validateGitRevision(g.Revision); err != nil {
		return err
	}
	if err := validateSourceCredentialsRef("git.credentialsSecretRef", g.CredentialsSecretRef, pushSecretRef); err != nil {
		return err
	}
	if g.Depth != nil && *g.Depth < 0 {
		return fmt.Errorf("git.depth %d must not be negative", *g.Depth)
	}
	return nil
}

func validateArchiveSource(a *v1.ArchiveSource, pushSecretRef string) error {
	if err := validateHTTPSURL("archive.url", a.URL); err != nil {
		return err
	}
	if !sha256Pattern.MatchString(strings.ToLower(strings.TrimSpace(a.SHA256))) {
		return fmt.Errorf("archive.sha256 must be 64 lowercase hex characters")
	}
	if err := validateSourceCredentialsRef(
		"archive.credentialsSecretRef", a.CredentialsSecretRef, pushSecretRef,
	); err != nil {
		return err
	}
	if a.StripComponents < 0 || a.StripComponents > 16 {
		return fmt.Errorf("archive.stripComponents %d must be between 0 and 16", a.StripComponents)
	}
	return nil
}

func validateImageSource(img *v1.ImageSource, pushSecretRef string, allowedPrefixes []string) error {
	ref := strings.TrimSpace(img.Ref)
	if ref == "" {
		return fmt.Errorf("source.image.ref is required")
	}
	if hasControlOrSpace(ref) || strings.Contains(ref, "://") ||
		strings.HasPrefix(ref, "-") || hasInvalidImageRefPath(ref) {
		return fmt.Errorf("source.image.ref %q is invalid", img.Ref)
	}
	first, _, hasSlash := strings.Cut(ref, "/")
	if hasSlash && (strings.ContainsAny(first, ".:") || strings.EqualFold(first, "localhost")) {
		if netguard.IsBlockedHostname(first) {
			return fmt.Errorf("source.image.ref host %q is not allowed", first)
		}
	}
	if len(allowedPrefixes) > 0 && !matchesAllowedBasePrefix(ref, allowedPrefixes) {
		return fmt.Errorf("source.image.ref %q is not allowed by allowed-base-image-prefix policy", ref)
	}
	if err := validateSourceCredentialsRef(
		"image.credentialsSecretRef", img.CredentialsSecretRef, pushSecretRef,
	); err != nil {
		return err
	}
	return nil
}

func stripImageTagAndDigest(imageRef string) string {
	noDigest, _, _ := strings.Cut(imageRef, "@")
	lastSlash := strings.LastIndex(noDigest, "/")
	if colon := strings.Index(noDigest[lastSlash+1:], ":"); colon >= 0 {
		return noDigest[:lastSlash+1+colon]
	}
	return noDigest
}

func hasInvalidImageRefPath(imageRef string) bool {
	repo := stripImageTagAndDigest(strings.TrimSpace(imageRef))
	if repo == "" || strings.HasPrefix(repo, "/") || strings.HasSuffix(repo, "/") || strings.Contains(repo, "//") {
		return true
	}
	for seg := range strings.SplitSeq(repo, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

func matchesAllowedBasePrefix(imageRef string, prefixes []string) bool {
	img := strings.ToLower(strings.TrimSpace(imageRef))
	if hasInvalidImageRefPath(img) {
		return false
	}
	imgNoTag := stripImageTagAndDigest(img)
	for _, raw := range prefixes {
		p := strings.ToLower(strings.TrimSpace(raw))
		if p == "" {
			continue
		}
		trimmed := strings.TrimSuffix(p, "/")
		if imgNoTag == trimmed || strings.HasPrefix(imgNoTag, trimmed+"/") {
			return true
		}
	}
	return false
}

func validatePackages(pkgs *v1.ImageBuildPackages) error {
	if len(pkgs.Apt) == 0 && len(pkgs.Pip) == 0 && len(pkgs.Conda) == 0 {
		return fmt.Errorf("source.packages must specify at least one apt, pip, or conda package")
	}
	for _, group := range []struct {
		name  string
		items []string
	}{
		{"source.packages.apt", pkgs.Apt},
		{"source.packages.pip", pkgs.Pip},
		{"source.packages.conda", pkgs.Conda},
	} {
		if len(group.items) > 128 {
			return fmt.Errorf("%s exceeds maximum of 128 packages", group.name)
		}
		for _, item := range group.items {
			if !pkgSpecPattern.MatchString(item) {
				return fmt.Errorf("%s entry %q contains invalid characters", group.name, item)
			}
		}
	}
	return nil
}

func validateBuildOptions(b *v1.ImageBuildOptions, pushSecretRef string) error {
	if b == nil {
		return nil
	}
	for _, kv := range []struct {
		name string
		m    map[string]string
	}{
		{"build.args", b.Args},
		{"build.labels", b.Labels},
		{"build.annotations", b.Annotations},
	} {
		if len(kv.m) > 64 {
			return fmt.Errorf("%s exceeds maximum of 64 entries", kv.name)
		}
		for k, v := range kv.m {
			if k == "" || len(k) > maxKVKeyBytes || hasControlOrSpace(k) || strings.Contains(k, "=") {
				return fmt.Errorf("%s key %q is invalid", kv.name, k)
			}
			if len(v) > maxKVValueBytes {
				return fmt.Errorf("%s value for key %q exceeds %d bytes", kv.name, k, maxKVValueBytes)
			}
		}
	}
	if t := strings.TrimSpace(b.Target); t != "" && !tagPattern.MatchString(t) {
		return fmt.Errorf("build.target %q is invalid", b.Target)
	}
	pushName := strings.TrimSpace(pushSecretRef)
	if pushName == "" {
		pushName = naming.DefaultPushSecretName
	}
	seenIDs := make(map[string]bool, len(b.Secrets))
	for _, s := range b.Secrets {
		if !secretIDPattern.MatchString(s.ID) {
			return fmt.Errorf("build.secrets id %q is invalid", s.ID)
		}
		if seenIDs[s.ID] {
			return fmt.Errorf("duplicate build secret id %q", s.ID)
		}
		seenIDs[s.ID] = true
		if errs := validation.IsDNS1123Subdomain(s.SecretName); len(errs) > 0 {
			return fmt.Errorf("build.secrets secretName %q is invalid: %s", s.SecretName, strings.Join(errs, "; "))
		}
		if s.SecretName == pushName || s.SecretName == naming.DefaultPushSecretName ||
			strings.HasPrefix(s.SecretName, naming.JobAuthSecretPrefix) {
			return fmt.Errorf("build.secrets cannot mount push Secret %q", s.SecretName)
		}
	}
	return nil
}

func validateCacheOptions(c *v1.ImageBuildCache, allowedPrefixes []string) error {
	if c == nil {
		return nil
	}
	if t := strings.TrimSpace(c.Tag); t != "" && !tagPattern.MatchString(t) {
		return fmt.Errorf("cache.tag %q is invalid", c.Tag)
	}
	if len(c.ExtraSources) > 4 {
		return fmt.Errorf("cache.extraSources exceeds maximum of 4 items")
	}
	for _, src := range c.ExtraSources {
		trimmed := strings.TrimSpace(src)
		if trimmed == "" || hasControlOrSpace(trimmed) || strings.Contains(trimmed, "://") ||
			strings.HasPrefix(trimmed, "-") || hasInvalidImageRefPath(trimmed) {
			return fmt.Errorf("cache.extraSources entry %q is invalid", src)
		}
		first, _, hasSlash := strings.Cut(trimmed, "/")
		if hasSlash && (strings.ContainsAny(first, ".:") || strings.EqualFold(first, "localhost")) {
			if netguard.IsBlockedHostname(first) {
				return fmt.Errorf("cache.extraSources host %q is not allowed", first)
			}
		}
		if len(allowedPrefixes) > 0 && !matchesAllowedBasePrefix(trimmed, allowedPrefixes) {
			return fmt.Errorf("cache.extraSources %q is not allowed by allowed-base-image-prefix policy", src)
		}
	}
	return nil
}

func validatePlatform(p v1.ImageBuildPlatform) error {
	if p == "" {
		return nil
	}
	if !platformPattern.MatchString(string(p)) {
		return fmt.Errorf("platform %q is not supported (want linux/amd64 or linux/arm64)", p)
	}
	return nil
}

func validateResourceCaps(spec v1.ImageBuildSpec, cfg Config) error {
	if spec.Timeout != nil {
		if spec.Timeout.Duration < time.Second {
			return fmt.Errorf("spec.timeout must be at least 1s")
		}
		if maxT := cfg.EffectiveMaxBuildTimeout(); spec.Timeout.Duration > maxT {
			return fmt.Errorf("spec.timeout %s exceeds operator maximum %s", spec.Timeout.Duration, maxT)
		}
		if cfg.EffectivePushAuthMode() == PushAuthModeTokenExchange && cfg.TokenExchangeMaxTTL > 0 &&
			strings.TrimSpace(spec.Destination.CredentialsSecretRef) == "" &&
			strings.TrimSpace(spec.Destination.Registry) == "" &&
			spec.Timeout.Duration > cfg.TokenExchangeMaxTTL {
			return fmt.Errorf(
				"spec.timeout %s exceeds token-exchange max TTL %s "+
					"(reduce spec.timeout or set spec.destination.credentialsSecretRef)",
				spec.Timeout.Duration, cfg.TokenExchangeMaxTTL,
			)
		}
	}
	if spec.Resources != nil {
		if err := validateAllowedResourceKeys("spec.resources.limits", spec.Resources.Limits); err != nil {
			return err
		}
		if err := validateAllowedResourceKeys("spec.resources.requests", spec.Resources.Requests); err != nil {
			return err
		}
		if err := checkResourceCap("cpu", spec.Resources.Limits.Cpu(), cfg.MaxBuildCPULimit); err != nil {
			return err
		}
		if err := checkResourceCap("cpu request", spec.Resources.Requests.Cpu(), cfg.MaxBuildCPULimit); err != nil {
			return err
		}
		if err := checkResourceCap("memory", spec.Resources.Limits.Memory(), cfg.MaxBuildMemoryLimit); err != nil {
			return err
		}
		if err := checkResourceCap("memory request", spec.Resources.Requests.Memory(), cfg.MaxBuildMemoryLimit); err != nil {
			return err
		}
		// Ensure merged requests never exceed merged limits so Kubernetes Job creation never fails with 422.
		eff := effectiveBuildResources(cfg, spec.Resources)
		for _, k := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			req, hasReq := eff.Requests[k]
			lim, hasLim := eff.Limits[k]
			if hasReq && hasLim && !lim.IsZero() && req.Cmp(lim) > 0 {
				return fmt.Errorf("effective %s request (%s) exceeds limit (%s)", k, req.String(), lim.String())
			}
		}
	}
	if spec.StorageLimit != nil {
		if spec.StorageLimit.Sign() <= 0 {
			return fmt.Errorf("spec.storageLimit must be positive")
		}
		if err := checkResourceCap("storageLimit", spec.StorageLimit, cfg.MaxBuildStorageLimit); err != nil {
			return err
		}
	}
	return nil
}

func validateAllowedResourceKeys(field string, list corev1.ResourceList) error {
	for k, v := range list {
		if k != corev1.ResourceCPU && k != corev1.ResourceMemory {
			return fmt.Errorf("%s: resource %q is not allowed (only cpu and memory may be set)", field, k)
		}
		if v.Sign() < 0 {
			return fmt.Errorf("%s: resource %q must not be negative", field, k)
		}
	}
	return nil
}

func checkResourceCap(name string, requested *resource.Quantity, capLimit resource.Quantity) error {
	if requested == nil || requested.IsZero() {
		return nil
	}
	if requested.Sign() < 0 {
		return fmt.Errorf("spec.resources %s must not be negative", name)
	}
	if !capLimit.IsZero() && requested.Cmp(capLimit) > 0 {
		return fmt.Errorf("%s %s exceeds operator maximum %s", name, requested.String(), capLimit.String())
	}
	return nil
}
