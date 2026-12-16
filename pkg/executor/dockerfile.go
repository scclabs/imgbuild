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

package executor

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	"github.com/moby/buildkit/frontend/dockerfile/parser"
	"github.com/moby/buildkit/frontend/dockerfile/shell"
	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
)

// StageExecMode determines how a build stage executes.
type StageExecMode int

const (
	// ModeFast executes without unpacking base image layers to disk.
	ModeFast StageExecMode = iota
	// ModeUnpack unpacks base layers (e.g. for local ADD tar extraction) without PRoot.
	ModeUnpack
	// ModePRoot unpacks base layers and executes RUN commands inside PRoot.
	ModePRoot
)

// PlannedStage describes one parsed Dockerfile stage and its execution plan.
type PlannedStage struct {
	Index          int
	Name           string
	BaseImage      string
	BaseStageIndex int // -1 if pulling remote image or scratch
	IsScratch      bool
	Mode           StageExecMode
	Commands       []instructions.Command
}

// PlannedDockerfile holds parsed stages, global ARGs, and .dockerignore rules.
type PlannedDockerfile struct {
	EscapeToken rune
	GlobalArgs  map[string]string
	// BuildArgs are the --build-arg values that override ARG defaults.
	BuildArgs           map[string]string
	Stages              []PlannedStage
	IgnoreMatcher       *patternmatcher.PatternMatcher
	HasIgnoreExceptions bool
	NeedCopyFrom        map[int]bool
	// LastConsumerStage records, for each stage index, the highest stage index
	// that consumes it via COPY --from or RUN --mount=type=bind,from= so its
	// unpacked rootfs can be reclaimed immediately once no later stage needs it.
	LastConsumerStage map[int]int
	// StageIndexMap maps original pre-pruned stage indices to pruned stage indices
	// when --target removes unused stages.
	StageIndexMap map[int]int
}

// maxDockerfileBytes bounds the Dockerfile read by PlanDockerfile.
const maxDockerfileBytes = 4 << 20

// PlanOptions configures optional target pruning and base image policy checks.
type PlanOptions struct {
	Target                   string
	AllowedBaseImagePrefixes []string
}

// PlanDockerfile parses dockerfilePath, loads .dockerignore from contextDir,
// expands global ARGs (overridden by buildArgs) in FROM statements, and plans
// Fast Path vs PRoot/Unpack per stage.
func PlanDockerfile(
	dockerfilePath, contextDir string,
	platform v1.Platform,
	buildArgs map[string]string,
) (*PlannedDockerfile, error) {
	return PlanDockerfileWithOptions(dockerfilePath, contextDir, platform, buildArgs, PlanOptions{})
}

// PlanDockerfileWithOptions parses dockerfilePath with optional target stage pruning
// and allowed base image prefix validation.
func PlanDockerfileWithOptions(
	dockerfilePath, contextDir string,
	platform v1.Platform,
	buildArgs map[string]string,
	opts PlanOptions,
) (*PlannedDockerfile, error) {
	dfFile, err := openSandboxedDockerfile(dockerfilePath, contextDir)
	if err != nil {
		return nil, fmt.Errorf("open dockerfile %q: %w", dockerfilePath, err)
	}
	defer func() { _ = dfFile.Close() }()
	return planDockerfile(
		io.LimitReader(dfFile, maxDockerfileBytes), dockerfilePath, contextDir, platform, buildArgs, opts,
	)
}

func openSandboxedDockerfile(dockerfilePath, contextDir string) (*os.File, error) {
	absDF, err1 := filepath.Abs(dockerfilePath)
	absCtx, err2 := filepath.Abs(contextDir)
	if err1 == nil && err2 == nil && isWithinRoot(absCtx, absDF) {
		rel, rerr := filepath.Rel(absCtx, absDF)
		if rerr != nil {
			return nil, rerr
		}
		f, oerr := os.OpenInRoot(absCtx, rel)
		if oerr != nil {
			return nil, oerr
		}
		info, serr := f.Stat()
		if serr != nil {
			_ = f.Close()
			return nil, serr
		}
		if !info.Mode().IsRegular() {
			_ = f.Close()
			return nil, fmt.Errorf("dockerfile %q is not a regular file", dockerfilePath)
		}
		return f, nil
	}
	f, err := os.Open(dockerfilePath)
	if err != nil {
		return nil, err
	}
	info, serr := f.Stat()
	if serr != nil {
		_ = f.Close()
		return nil, serr
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("dockerfile %q is not a regular file", dockerfilePath)
	}
	return f, nil
}

func planDockerfile(
	r io.Reader,
	dockerfilePath, contextDir string,
	platform v1.Platform,
	buildArgs map[string]string,
	opts PlanOptions,
) (*PlannedDockerfile, error) {
	parsed, err := parser.Parse(r)
	if err != nil {
		return nil, fmt.Errorf("parse dockerfile %q: %w", dockerfilePath, err)
	}

	rawStages, metaArgs, err := instructions.Parse(parsed.AST, nil)
	if err != nil {
		return nil, fmt.Errorf("parse dockerfile instructions %q: %w", dockerfilePath, err)
	}
	if len(rawStages) == 0 {
		return nil, fmt.Errorf("dockerfile %q contains no FROM instruction", dockerfilePath)
	}

	ignoreMatcher, hasIgnoreExceptions, err := loadDockerIgnore(contextDir)
	if err != nil {
		return nil, err
	}

	shlex := shell.NewLex(parsed.EscapeToken)
	globalArgs := seedBuiltinPlatformArgs(platform)
	for _, argCmd := range metaArgs {
		for _, kv := range argCmd.Args {
			if v, ok := buildArgs[kv.Key]; ok {
				globalArgs[kv.Key] = v
				continue
			}
			if kv.Value != nil {
				expanded, xerr := expandWord(shlex, *kv.Value, mapToEnvSlice(globalArgs))
				if xerr != nil {
					return nil, fmt.Errorf("expand global ARG %s: %w", kv.Key, xerr)
				}
				globalArgs[kv.Key] = expanded
			}
		}
	}

	stageByName := make(map[string]int, len(rawStages))
	needCopyFrom := make(map[int]bool)
	copyFromDeps := make(map[int][]int, len(rawStages))
	planned := make([]PlannedStage, 0, len(rawStages))
	globalSlice := mapToEnvSlice(globalArgs)

	for idx, st := range rawStages {
		baseName, berr := expandWord(shlex, st.BaseName, globalSlice)
		if berr != nil {
			return nil, fmt.Errorf("expand FROM base image %q in stage %d: %w", st.BaseName, idx, berr)
		}
		baseName = strings.TrimSpace(baseName)
		if baseName == "" {
			return nil, fmt.Errorf("stage %d has empty base image", idx)
		}

		baseStageIdx := -1
		if priorIdx, ok := stageByName[strings.ToLower(baseName)]; ok {
			baseStageIdx = priorIdx
		}

		mode := determineStageMode(st.Commands, contextDir)
		ps := PlannedStage{
			Index:          idx,
			Name:           st.Name,
			BaseImage:      baseName,
			BaseStageIndex: baseStageIdx,
			IsScratch:      strings.EqualFold(baseName, "scratch") && baseStageIdx < 0,
			Mode:           mode,
			Commands:       st.Commands,
		}
		planned = append(planned, ps)

		if st.Name != "" {
			stageByName[strings.ToLower(st.Name)] = idx
		}
		deps := markCopyFromReferences(shlex, st.Commands, idx, globalArgs, buildArgs, stageByName, needCopyFrom)
		copyFromDeps[idx] = deps
	}

	var stageIndexMap map[int]int
	if target := strings.TrimSpace(opts.Target); target != "" {
		var perr error
		planned, needCopyFrom, copyFromDeps, stageIndexMap, perr = pruneStagesForTarget(
			planned, stageByName, copyFromDeps, target,
		)
		if perr != nil {
			return nil, perr
		}
	}

	lastConsumer := computeLastConsumerStages(planned, copyFromDeps)

	if len(opts.AllowedBaseImagePrefixes) > 0 {
		for _, ps := range planned {
			if ps.IsScratch || ps.BaseStageIndex >= 0 {
				continue
			}
			if !matchesAllowedBaseImage(ps.BaseImage, opts.AllowedBaseImagePrefixes) {
				return nil, fmt.Errorf("base image %q in stage %d is not allowed by allowed-base-image-prefix policy",
					ps.BaseImage, ps.Index)
			}
		}
	}

	return &PlannedDockerfile{
		EscapeToken:         parsed.EscapeToken,
		GlobalArgs:          globalArgs,
		BuildArgs:           buildArgs,
		Stages:              planned,
		IgnoreMatcher:       ignoreMatcher,
		HasIgnoreExceptions: hasIgnoreExceptions,
		NeedCopyFrom:        needCopyFrom,
		LastConsumerStage:   lastConsumer,
		StageIndexMap:       stageIndexMap,
	}, nil
}

func computeLastConsumerStages(stages []PlannedStage, copyFromDeps map[int][]int) map[int]int {
	last := make(map[int]int, len(stages))
	for _, st := range stages {
		for _, dep := range copyFromDeps[st.Index] {
			if cur, ok := last[dep]; !ok || st.Index > cur {
				last[dep] = st.Index
			}
		}
	}
	return last
}

func pruneStagesForTarget(
	stages []PlannedStage,
	stageByName map[string]int,
	copyFromDeps map[int][]int,
	target string,
) ([]PlannedStage, map[int]bool, map[int][]int, map[int]int, error) {
	targetIdx, ok := stageByName[strings.ToLower(target)]
	if !ok {
		return nil, nil, nil, nil, fmt.Errorf("target stage %q not found in Dockerfile", target)
	}
	reachable := map[int]bool{targetIdx: true}
	queue := []int{targetIdx}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if baseIdx := stages[cur].BaseStageIndex; baseIdx >= 0 && !reachable[baseIdx] {
			reachable[baseIdx] = true
			queue = append(queue, baseIdx)
		}
		for _, dep := range copyFromDeps[cur] {
			if dep >= 0 && dep < len(stages) && !reachable[dep] {
				reachable[dep] = true
				queue = append(queue, dep)
			}
		}
	}

	oldToNew := make(map[int]int, len(reachable))
	out := make([]PlannedStage, 0, len(reachable))
	for _, st := range stages {
		if !reachable[st.Index] {
			continue
		}
		newIdx := len(out)
		oldToNew[st.Index] = newIdx
		cp := st
		cp.Index = newIdx
		if cp.BaseStageIndex >= 0 {
			cp.BaseStageIndex = oldToNew[cp.BaseStageIndex]
		}
		out = append(out, cp)
	}
	newNeedCopy := make(map[int]bool)
	newCopyDeps := make(map[int][]int, len(out))
	for oldIdx := range reachable {
		newOwner := oldToNew[oldIdx]
		for _, dep := range copyFromDeps[oldIdx] {
			if newDep, ok := oldToNew[dep]; ok {
				newNeedCopy[newDep] = true
				newCopyDeps[newOwner] = append(newCopyDeps[newOwner], newDep)
			}
		}
	}
	return out, newNeedCopy, newCopyDeps, oldToNew, nil
}

func stripExecutorImageTagAndDigest(imageRef string) string {
	noDigest, _, _ := strings.Cut(imageRef, "@")
	lastSlash := strings.LastIndex(noDigest, "/")
	if colon := strings.Index(noDigest[lastSlash+1:], ":"); colon >= 0 {
		return noDigest[:lastSlash+1+colon]
	}
	return noDigest
}

func hasInvalidExecutorImagePath(imageRef string) bool {
	repo := stripExecutorImageTagAndDigest(strings.TrimSpace(imageRef))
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

func matchesAllowedBaseImage(baseImage string, prefixes []string) bool {
	img := strings.ToLower(strings.TrimSpace(baseImage))
	if hasInvalidExecutorImagePath(img) {
		return false
	}
	imgNoTag := stripExecutorImageTagAndDigest(img)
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

func seedBuiltinPlatformArgs(platform v1.Platform) map[string]string {
	osName := platform.OS
	if osName == "" {
		osName = "linux"
	}
	arch := platform.Architecture
	if arch == "" {
		arch = "amd64"
	}
	targetPlatform := osName + "/" + arch
	if platform.Variant != "" {
		targetPlatform += "/" + platform.Variant
	}
	buildOS := runtime.GOOS
	buildArch := runtime.GOARCH
	buildPlatform := buildOS + "/" + buildArch
	return map[string]string{
		"TARGETOS":       osName,
		"TARGETARCH":     arch,
		"TARGETVARIANT":  platform.Variant,
		"TARGETPLATFORM": targetPlatform,
		"BUILDOS":        buildOS,
		"BUILDARCH":      buildArch,
		"BUILDVARIANT":   "",
		"BUILDPLATFORM":  buildPlatform,
	}
}

func loadDockerIgnore(contextDir string) (*patternmatcher.PatternMatcher, bool, error) {
	if strings.TrimSpace(contextDir) == "" {
		return nil, false, nil
	}
	f, err := os.OpenInRoot(contextDir, ".dockerignore")
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("open .dockerignore: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, serr := f.Stat()
	if serr != nil {
		return nil, false, fmt.Errorf("stat .dockerignore: %w", serr)
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf(".dockerignore must be a regular file")
	}

	patterns, err := ignorefile.ReadAll(io.LimitReader(f, maxDockerfileBytes))
	if err != nil {
		return nil, false, fmt.Errorf("parse .dockerignore: %w", err)
	}
	if len(patterns) == 0 {
		return nil, false, nil
	}
	hasExceptions := slices.ContainsFunc(patterns, func(p string) bool {
		return strings.HasPrefix(p, "!")
	})
	pm, err := patternmatcher.New(patterns)
	if err != nil {
		return nil, false, fmt.Errorf("compile .dockerignore patterns: %w", err)
	}
	return pm, hasExceptions, nil
}

// IsIgnored reports whether relPath inside the build context is excluded by .dockerignore.
func (d *PlannedDockerfile) IsIgnored(relPath string) (bool, error) {
	if d.IgnoreMatcher == nil {
		return false, nil
	}
	cleaned := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(relPath)), "/")
	if cleaned == "" {
		return false, nil
	}
	return d.IgnoreMatcher.MatchesOrParentMatches(cleaned)
}

func determineStageMode(cmds []instructions.Command, contextDir string) StageExecMode {
	mode := ModeFast
	for _, cmd := range cmds {
		switch typed := cmd.(type) {
		case *instructions.RunCommand:
			return ModePRoot
		case *instructions.AddCommand:
			if addNeedsUnpack(typed, contextDir) {
				mode = ModeUnpack
			}
		}
	}
	return mode
}

func addNeedsUnpack(cmd *instructions.AddCommand, contextDir string) bool {
	if cmd.Unpack != nil && !*cmd.Unpack {
		return false
	}
	for _, src := range cmd.SourcePaths {
		if isHTTPURL(src) {
			// Remote archives are only extracted with an explicit --unpack=true.
			if cmd.Unpack != nil && *cmd.Unpack {
				return true
			}
			continue
		}
		if strings.Contains(src, "$") {
			return true
		}
		matches, err := sandboxGlob(contextDir, src)
		if err != nil {
			continue
		}
		for _, m := range matches {
			info, err := os.Lstat(hostPath(contextDir, m.rootRel))
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			if isTarArchive(sourceFile{root: contextDir, rel: m.rootRel}) {
				return true
			}
		}
	}
	return false
}

// markCopyFromReferences records the prior stages a stage copies from. The
// --from value is expanded with the global ARGs and the stage ARGs declared
// before it; when it cannot be resolved statically every prior stage is kept.
func markCopyFromReferences(
	shlex *shell.Lex,
	cmds []instructions.Command,
	curStage int,
	globalArgs, buildArgs map[string]string,
	stageByName map[string]int,
	needCopyFrom map[int]bool,
) []int {
	env := maps.Clone(globalArgs)
	var deps []int
	addDep := func(idx int) {
		needCopyFrom[idx] = true
		if !slices.Contains(deps, idx) {
			deps = append(deps, idx)
		}
	}
	for _, cmd := range cmds {
		switch c := cmd.(type) {
		case *instructions.ArgCommand:
			for _, kv := range c.Args {
				switch v, ok := buildArgs[kv.Key]; {
				case ok:
					env[kv.Key] = v
				case kv.Value != nil:
					if x, err := expandWord(shlex, *kv.Value, mapToEnvSlice(env)); err == nil {
						env[kv.Key] = x
					}
				}
			}
		case *instructions.CopyCommand:
			if c.From == "" {
				continue
			}
			from := c.From
			if strings.Contains(from, "$") {
				res, err := shlex.ProcessWordWithMatches(from, shell.EnvsFromSlice(mapToEnvSlice(env)))
				if err != nil || len(res.Unmatched) > 0 || strings.Contains(res.Result, "$") {
					for i := range curStage {
						addDep(i)
					}
					continue
				}
				from = res.Result
			}
			if idx, found := resolveStageRef(from, curStage, stageByName); found {
				addDep(idx)
			}
		case *instructions.RunCommand:
			for _, m := range instructions.GetMounts(c) {
				if m.Type != instructions.MountTypeBind || strings.TrimSpace(m.From) == "" {
					continue
				}
				from := m.From
				if strings.Contains(from, "$") {
					res, err := shlex.ProcessWordWithMatches(from, shell.EnvsFromSlice(mapToEnvSlice(env)))
					if err != nil || len(res.Unmatched) > 0 || strings.Contains(res.Result, "$") {
						for i := range curStage {
							addDep(i)
						}
						continue
					}
					from = res.Result
				}
				if idx, found := resolveStageRef(from, curStage, stageByName); found {
					addDep(idx)
				}
			}
		}
	}
	return deps
}

func resolveStageRef(from string, curStage int, stageByName map[string]int) (int, bool) {
	return resolveStageRefMapped(from, curStage, stageByName, nil)
}

func resolveStageRefMapped(from string, curStage int, stageByName map[string]int, indexMap map[int]int) (int, bool) {
	if idx, err := strconv.Atoi(from); err == nil {
		if indexMap != nil {
			mapped, ok := indexMap[idx]
			if !ok || mapped < 0 || mapped >= curStage {
				return 0, false
			}
			return mapped, true
		}
		if idx >= 0 && idx < curStage {
			return idx, true
		}
		return 0, false
	}
	if idx, ok := stageByName[strings.ToLower(from)]; ok && idx < curStage {
		return idx, true
	}
	return 0, false
}

func isHTTPURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

func newGzipReader(r io.Reader) (io.ReadCloser, error) {
	return gzip.NewReader(r)
}

func looksLikeTarHeader(buf []byte) bool {
	// POSIX ustar magic at offset 257 ("ustar\x00" or "ustar ")
	if len(buf) >= 263 && bytes.Equal(buf[257:262], []byte("ustar")) {
		return true
	}
	return false
}

func expandWord(shlex *shell.Lex, word string, envSlice []string) (string, error) {
	envs := shell.EnvsFromSlice(envSlice)
	res, err := shlex.ProcessWordWithMatches(word, envs)
	if err != nil {
		return "", err
	}
	return res.Result, nil
}

func newWordExpander(shlex *shell.Lex, envSlice []string) instructions.SingleWordExpander {
	envs := shell.EnvsFromSlice(envSlice)
	return func(word string) (string, error) {
		res, err := shlex.ProcessWordWithMatches(word, envs)
		if err != nil {
			return "", err
		}
		return res.Result, nil
	}
}

func mapToEnvSlice(m map[string]string) []string {
	keys := slices.Sorted(maps.Keys(m))
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out
}
