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
	"encoding/base64"
	"fmt"
	"path"
	"strings"

	v1 "github.com/scclabs/imgbuild/api/v1alpha1"
)

// UsesSynthesizedDockerfile reports whether src generates a Dockerfile from
// baseImage + packages/script rather than using an explicit Dockerfile.
func UsesSynthesizedDockerfile(src v1.ImageBuildSource) bool {
	if src.Dockerfile != "" || src.Image != nil {
		return false
	}
	base := strings.TrimSpace(src.BaseImage)
	if base == "" {
		return false
	}
	return strings.TrimSpace(src.Script) != "" || hasAnyPackages(src.Packages)
}

func hasAnyPackages(pkgs *v1.ImageBuildPackages) bool {
	return pkgs != nil && (len(pkgs.Apt) > 0 || len(pkgs.Pip) > 0 || len(pkgs.Conda) > 0)
}

func quoteShellWords(items []string) string {
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}

// EffectiveDockerfile returns src.Dockerfile when set, or synthesizes one from
// src.BaseImage with src.Packages and/or src.Script.
func EffectiveDockerfile(src v1.ImageBuildSource) string {
	if src.Dockerfile != "" {
		return src.Dockerfile
	}
	base := strings.TrimSpace(src.BaseImage)
	if base == "" || (strings.TrimSpace(src.Script) == "" && !hasAnyPackages(src.Packages)) {
		return ""
	}
	var scriptParts []string
	if pkgs := src.Packages; pkgs != nil {
		if len(pkgs.Apt) > 0 {
			scriptParts = append(scriptParts,
				"export DEBIAN_FRONTEND=noninteractive",
				"apt-get update && apt-get install -y --no-install-recommends "+
					quoteShellWords(pkgs.Apt)+" && rm -rf /var/lib/apt/lists/*",
			)
		}
		if len(pkgs.Pip) > 0 {
			quoted := quoteShellWords(pkgs.Pip)
			scriptParts = append(scriptParts,
				"if command -v pip3 >/dev/null 2>&1; then pip3 install --no-cache-dir "+quoted+
					"; else pip install --no-cache-dir "+quoted+"; fi",
			)
		}
		if len(pkgs.Conda) > 0 {
			scriptParts = append(scriptParts,
				"conda install -y "+quoteShellWords(pkgs.Conda)+" && conda clean -afy",
			)
		}
	}
	if strings.TrimSpace(src.Script) != "" {
		scriptParts = append(scriptParts, src.Script)
	}
	combined := strings.Join(scriptParts, "\n") + "\n"
	encoded := base64.StdEncoding.EncodeToString([]byte(combined))

	var interp string
	switch strings.TrimSpace(src.Shell) {
	case "bash":
		interp = "bash -eu"
	case "sh":
		interp = "sh -eu"
	default:
		// auto: prefer bash when installed in the base image (e.g. conda/CUDA), else POSIX sh.
		interp = `sh -c 'if command -v bash >/dev/null 2>&1; then exec bash -eu; else exec sh -eu; fi'`
	}
	return fmt.Sprintf("FROM %s\nUSER root\nRUN printf '%%s' '%s' | base64 -d | %s\n", base, encoded, interp)
}

// CleanPath returns p relative to the repository root, or an error when p is
// absolute or leaves the root. An empty p is the root.
func CleanPath(p string) (string, error) {
	if p == "" {
		return ".", nil
	}
	if path.IsAbs(p) {
		return "", fmt.Errorf("path %q must be relative to the repository", p)
	}
	c := path.Clean(p)
	if c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("path %q leaves the repository", p)
	}
	return c, nil
}

// layout returns the build context and the Dockerfile path inside the build
// container. An inline Dockerfile or synthesized baseImage+script wins over
// the one in the repository/archive, and without a repo/archive the context is empty.
func layout(src v1.ImageBuildSource) (contextDir, dockerfilePath string, err error) {
	if src.Dockerfile != "" && (strings.TrimSpace(src.BaseImage) != "" ||
		strings.TrimSpace(src.Script) != "" || hasAnyPackages(src.Packages) || strings.TrimSpace(src.Shell) != "") {
		return "", "", fmt.Errorf("source.dockerfile cannot be combined with baseImage, script, packages, or shell")
	}
	if base := strings.TrimSpace(src.BaseImage); base != "" {
		if hasControlOrSpace(base) || strings.HasPrefix(base, "-") || strings.ContainsAny(base, `"'#$\`) ||
			hasInvalidImageRefPath(base) {
			return "", "", fmt.Errorf("baseImage %q contains invalid characters", src.BaseImage)
		}
		if strings.TrimSpace(src.Script) == "" && !hasAnyPackages(src.Packages) {
			return "", "", fmt.Errorf("source.script or source.packages is required when source.baseImage is set")
		}
	}
	if (strings.TrimSpace(src.Script) != "" || hasAnyPackages(src.Packages) || strings.TrimSpace(src.Shell) != "") &&
		src.Dockerfile == "" && strings.TrimSpace(src.BaseImage) == "" {
		return "", "", fmt.Errorf("source.baseImage is required when source.script, source.packages, or source.shell is set")
	}
	inline := path.Join(dockerfileMount, DockerfileName)
	inlineDF := EffectiveDockerfile(src)

	var ctxPath, dfPath string
	hasExternalCtx := false
	switch {
	case src.Git != nil:
		hasExternalCtx = true
		ctxPath = src.Git.ContextPath
		dfPath = src.Git.DockerfilePath
	case src.Archive != nil:
		hasExternalCtx = true
		ctxPath = src.Archive.ContextPath
		dfPath = src.Archive.DockerfilePath
	}

	if !hasExternalCtx {
		if inlineDF == "" {
			return "", "", fmt.Errorf(
				"a git repository, an archive, an image, a Dockerfile, or baseImage with script/packages is required",
			)
		}
		return workspaceSrc, inline, nil
	}
	ctx, err := CleanPath(ctxPath)
	if err != nil {
		return "", "", fmt.Errorf("contextPath: %w", err)
	}
	contextDir = path.Join(workspaceSrc, ctx)
	if inlineDF != "" {
		return contextDir, inline, nil
	}
	df, err := CleanPath(dfPath)
	if err != nil {
		return "", "", fmt.Errorf("dockerfilePath: %w", err)
	}
	if df == "." {
		return "", "", fmt.Errorf("dockerfilePath %q is not a file", dfPath)
	}
	if name := path.Base(df); strings.HasPrefix(name, "-") || hasControlOrSpace(name) {
		return "", "", fmt.Errorf("dockerfilePath %q has an invalid file name", dfPath)
	}
	return contextDir, path.Join(workspaceSrc, df), nil
}
