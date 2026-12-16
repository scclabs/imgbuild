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
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	"github.com/moby/buildkit/frontend/dockerfile/parser"
	"github.com/moby/buildkit/frontend/dockerfile/shell"
)

// Executor orchestrates multi-stage Dockerfile builds in zero-privilege userspace.
type Executor struct {
	opts   Options
	reg    *RegistryClient
	runner PRootRunner
}

// New constructs an Executor using the default RegistryClient and PRootRunner.
func New(opts Options) (*Executor, error) {
	return NewWithDeps(opts, nil, nil)
}

// NewWithDeps constructs an Executor with explicit RegistryClient and PRootRunner dependencies.
func NewWithDeps(opts Options, reg *RegistryClient, runner PRootRunner) (*Executor, error) {
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	if reg == nil {
		var err error
		if reg, err = NewRegistryClient(opts.RegistryOptions); err != nil {
			return nil, err
		}
	}
	if runner == nil {
		runner = DefaultPRootRunner{}
	}
	return &Executor{opts: opts, reg: reg, runner: runner}, nil
}

// Build parses the Dockerfile, executes every stage and writes the final image
// to the OCI layout directory. It never pushes.
func (e *Executor) Build(ctx context.Context) (*BuildResult, error) {
	for _, sub := range []string{"stages", "tmp"} {
		if err := os.MkdirAll(filepath.Join(e.opts.WorkDir, sub), defaultDirPerm); err != nil {
			return nil, fmt.Errorf("create workdir subdirectory %q: %w", sub, err)
		}
	}
	blobs := blobDir(e.opts.OCILayout)
	if err := os.MkdirAll(blobs, defaultDirPerm); err != nil {
		return nil, fmt.Errorf("create oci layout %q: %w", e.opts.OCILayout, err)
	}

	plan, err := PlanDockerfileWithOptions(
		e.opts.DockerfilePath,
		e.opts.ContextDir,
		e.opts.Platform,
		e.opts.BuildArgs,
		PlanOptions{
			Target:                   e.opts.Target,
			AllowedBaseImagePrefixes: e.opts.AllowedBaseImagePrefixes,
		},
	)
	if err != nil {
		return nil, err
	}

	remoteCache := loadRemoteCaches(ctx, e.reg, e.opts.CacheFrom, e.opts.AllowedBaseImagePrefixes)
	sess := &buildSession{
		exec:                e,
		plan:                plan,
		shlex:               shell.NewLex(plan.EscapeToken),
		blobDir:             blobs,
		stageImages:         make(map[int]v1.Image, len(plan.Stages)),
		stageByName:         make(map[string]int, len(plan.Stages)),
		stageRootfs:         make(map[int]string),
		stageMeta:           make(map[int]*MetaStore),
		stageExplicitLabels: make(map[int]map[string]bool),
		extRootfs:           make(map[string]string),
		extMeta:             make(map[string]*MetaStore),
		remoteCache:         remoteCache,
		cacheRecords:        make(map[string]CachedStageRecord),
		stepCacheRecords:    make(map[string]CachedStageRecord),
		secretDigests:       computeSecretFileDigests(e.opts.SecretFiles),
		now:                 time.Now().UTC(),
	}
	defer sess.cleanupExternalStages()

	allFast := true
	var finalImg v1.Image
	var finalStage PlannedStage
	for _, ps := range plan.Stages {
		if ps.Mode != ModeFast {
			allFast = false
		}
		img, serr := sess.runStage(ctx, ps)
		if serr != nil {
			return nil, fmt.Errorf("stage %d (%s): %w", ps.Index, ps.BaseImage, serr)
		}
		sess.stageImages[ps.Index] = img
		if ps.Name != "" {
			sess.stageByName[strings.ToLower(ps.Name)] = ps.Index
		}
		// Immediately reclaim unpacked rootfs of earlier stages that no remaining
		// downstream stage will copy from, slashing multi-stage peak scratch disk.
		sess.reclaimFinishedStages(ps.Index, len(plan.Stages)-1)
		finalImg = img
		finalStage = ps
	}

	finalBaseName := ""
	if !finalStage.IsScratch && finalStage.BaseStageIndex < 0 {
		finalBaseName = finalStage.BaseImage
	}
	finalImg, err = applyFinalMetadata(
		finalImg, e.opts, finalBaseName, sess.stageExplicitLabels[finalStage.Index], sess.now,
	)
	if err != nil {
		return nil, fmt.Errorf("apply final image metadata: %w", err)
	}

	written, err := writeLayout(e.opts.OCILayout, finalImg, e.reg.Sources())
	if err != nil {
		return nil, fmt.Errorf("write oci layout %q: %w", e.opts.OCILayout, err)
	}
	if warnings := detectImageWarnings(sess.stageMeta[finalStage.Index]); len(warnings) > 0 {
		if werr := writeJSONFile(filepath.Join(e.opts.OCILayout, WarningsFile), warnings); werr != nil {
			return nil, fmt.Errorf("write build warnings: %w", werr)
		}
		for _, w := range warnings {
			e.opts.Logger("Build warning: %s", w)
		}
	}
	if e.opts.WriteCacheMetadata && (len(sess.cacheRecords) > 0 || len(sess.stepCacheRecords) > 0) {
		cacheMeta := CacheMetadata{
			Version: 2,
			Stages:  sess.cacheRecords,
			Steps:   sess.stepCacheRecords,
		}
		if cerr := writeJSONFile(filepath.Join(e.opts.OCILayout, CacheMetadataFile), cacheMeta); cerr != nil {
			return nil, fmt.Errorf("write cache metadata: %w", cerr)
		}
	}
	pruneCacheDir(e.opts.CacheDir, e.opts.CacheMaxBytes, e.opts.Logger)

	res := &BuildResult{
		Digest:       written.digest.String(),
		FastPath:     allFast,
		LocalLayers:  written.localLayers,
		RemoteLayers: written.remoteLayers,
	}
	e.opts.Logger("Built image digest=%s fastPath=%t localLayers=%d remoteLayers=%d layout=%s",
		res.Digest, res.FastPath, res.LocalLayers, res.RemoteLayers, e.opts.OCILayout)
	return res, nil
}

// Push validates the OCI layout written by Build, pushes it once and tags the
// other destinations, and writes a structured TerminationResult to the termination log.
func Push(ctx context.Context, opts PushOptions) (string, error) {
	if err := opts.Validate(); err != nil {
		return "", err
	}
	pushReg, err := NewRegistryClient(opts.RegistryOptions)
	if err != nil {
		return "", err
	}
	pullOpts := opts.RegistryOptions
	pullOpts.AuthDirs = opts.PullAuthDirs
	if len(opts.PullAuthDirs) == 0 && len(opts.AuthDirs) > 0 {
		// Never let remote layer fetches fall back to push credentials or the default keychain.
		pullOpts.Keychain = &dirKeychain{}
	}
	pullReg, err := NewRegistryClient(pullOpts)
	if err != nil {
		return "", err
	}
	img, err := loadLayout(ctx, opts.OCILayout, opts.MaxLayoutBytes, pullReg.RemoteLayer)
	if err != nil {
		return "", fmt.Errorf("load oci layout %q: %w", opts.OCILayout, err)
	}
	defer func() { _ = img.Close() }()

	sizeBytes, layerCount, err := imageSizeAndLayerCount(img.rawManifest, img.manifest)
	if err != nil {
		return "", fmt.Errorf("inspect image size in %q: %w", opts.OCILayout, err)
	}
	if opts.MaxImageBytes > 0 && sizeBytes > opts.MaxImageBytes {
		return "", fmt.Errorf("image size %d bytes exceeds maximum allowed size %d bytes", sizeBytes, opts.MaxImageBytes)
	}
	warnings := readLayoutWarnings(img.root)

	digest, err := pushReg.Push(ctx, img, opts.Destinations)
	if err != nil {
		return "", err
	}
	if digest != img.digest.String() {
		return "", fmt.Errorf("pushed digest %s does not match oci layout digest %s", digest, img.digest)
	}
	if strings.TrimSpace(opts.CacheTo) != "" {
		if cerr := pushCacheManifest(ctx, pushReg, img, opts.CacheTo); cerr != nil {
			opts.Logger("Warning: failed to push cache manifest cacheTo=%s err=%v", opts.CacheTo, cerr)
		} else {
			opts.Logger("Pushed layer cache manifest cacheTo=%s", opts.CacheTo)
		}
	}
	if err := WriteTerminationResult(opts.TerminationLog, TerminationResult{
		Digest:     digest,
		SizeBytes:  sizeBytes,
		LayerCount: layerCount,
		Warnings:   warnings,
	}); err != nil {
		return "", err
	}
	opts.Logger("Pushed image digest=%s sizeBytes=%d layers=%d destinations=%s",
		digest, sizeBytes, layerCount, strings.Join(opts.Destinations, ","))
	return digest, nil
}

func imageSizeAndLayerCount(rawManifest []byte, manifest *v1.Manifest) (int64, int32, error) {
	if manifest == nil {
		return int64(len(rawManifest)), 0, nil
	}
	total, err := addBoundedInt64(int64(len(rawManifest)), manifest.Config.Size)
	if err != nil {
		return 0, 0, err
	}
	for _, l := range manifest.Layers {
		if total, err = addBoundedInt64(total, l.Size); err != nil {
			return 0, 0, err
		}
	}
	return total, int32(len(manifest.Layers)), nil
}

func readLayoutWarnings(root *os.Root) []string {
	if root == nil {
		return nil
	}
	var warnings []string
	if err := readJSONInRoot(root, WarningsFile, 64*1024, &warnings); err != nil {
		return nil
	}
	return warnings
}

func detectImageWarnings(ms *MetaStore) []string {
	if ms == nil {
		return nil
	}
	var warnings []string
	hasBundledDriver := ms.HasMatchingPath(func(rel string) bool {
		if strings.Contains("/"+rel+"/", "/stubs/") {
			return false
		}
		base := path.Base(rel)
		return base == "libcuda.so" || strings.HasPrefix(base, "libcuda.so.") ||
			base == "libnvidia-ml.so" || strings.HasPrefix(base, "libnvidia-ml.so.")
	})
	if hasBundledDriver {
		warnings = append(warnings,
			"image contains bundled NVIDIA driver libraries (libcuda.so / libnvidia-ml.so) outside /stubs; "+
				"host GPU drivers are injected at runtime and bundled copies may cause CUDA driver conflicts")
	}
	return warnings
}

type buildSession struct {
	exec                *Executor
	plan                *PlannedDockerfile
	shlex               *shell.Lex
	blobDir             string
	stageImages         map[int]v1.Image
	stageByName         map[string]int
	stageRootfs         map[int]string
	stageMeta           map[int]*MetaStore
	stageExplicitLabels map[int]map[string]bool
	extRootfs           map[string]string
	extMeta             map[string]*MetaStore
	remoteCache         map[string]CachedStageRecord
	cacheRecords        map[string]CachedStageRecord
	stepCacheRecords    map[string]CachedStageRecord
	secretDigests       map[string]string
	contextHashDone     bool
	contextHash         string
	stickyNoSeccomp     bool
	now                 time.Time
}

func (s *buildSession) cleanupExternalStages() {
	for key, rootfs := range s.extRootfs {
		_ = os.RemoveAll(filepath.Dir(rootfs))
		delete(s.extRootfs, key)
		delete(s.extMeta, key)
	}
}

func (s *buildSession) reclaimFinishedStages(completedIdx, finalIdx int) {
	for idx, rootfs := range s.stageRootfs {
		if idx == finalIdx || idx > completedIdx {
			continue
		}
		lastUse, needed := s.plan.LastConsumerStage[idx]
		if !needed || lastUse <= completedIdx {
			_ = os.RemoveAll(filepath.Dir(rootfs))
			delete(s.stageRootfs, idx)
			delete(s.stageMeta, idx)
		}
	}
}

type stageState struct {
	index          int
	mode           StageExecMode
	img            v1.Image
	cfg            *v1.ConfigFile
	env            []string
	args           map[string]string
	explicitLabels map[string]bool
	shellCmd       []string
	rootfs         string
	ms             *MetaStore
	fastBuilder    *fastLayerBuilder
	emptyHistories []v1.History
	layerMT        types.MediaType
	// snap is the rootfs snapshot after the last step, reused as the next RUN
	// pre-snapshot; nil when it must be taken again.
	snap map[string]SnapshotEntry
}

func (s *buildSession) runStage(ctx context.Context, ps PlannedStage) (v1.Image, error) {
	baseImg, err := s.resolveBaseImage(ctx, ps)
	if err != nil {
		return nil, err
	}

	origCF, err := baseImg.ConfigFile()
	if err != nil {
		return nil, fmt.Errorf("read base image config: %w", err)
	}
	origBaseUser := origCF.Config.User
	parentOnBuild := slices.Clone(origCF.Config.OnBuild)
	onBuildCmds, err := parseOnBuildTriggers(parentOnBuild)
	if err != nil {
		return nil, fmt.Errorf("parse base image ONBUILD triggers: %w", err)
	}
	allCommands := ps.Commands
	effectiveMode := ps.Mode
	if len(onBuildCmds) > 0 {
		allCommands = append(onBuildCmds, ps.Commands...)
		if m := determineStageMode(allCommands, s.exec.opts.ContextDir); m > effectiveMode {
			effectiveMode = m
		}
	}

	isFinalStage := ps.Index == len(s.plan.Stages)-1
	stepKeys, stageKey := s.computeStageStepKeys(ps, baseImg, allCommands, parentOnBuild, isFinalStage)
	if cachedImg, hit := s.tryStageCacheHit(ctx, ps, stageKey); hit {
		s.stageExplicitLabels[ps.Index] = collectCommandLabelKeys(allCommands)
		return cachedImg, nil
	}

	// Check for a partial per-step prefix cache hit so expensive early RUN steps
	// (e.g. apt/pip/conda) are skipped when only trailing COPY/RUN steps changed.
	stageBaseImg, origCF, startIdx, effectiveMode := s.tryStepPrefixCacheHit(
		ctx, ps, baseImg, origCF, allCommands, stepKeys, isFinalStage, effectiveMode,
	)

	cf := cloneConfigFile(origCF, s.exec.opts.Platform, ps.IsScratch && startIdx == 0, s.now)
	cf.Config.OnBuild = nil

	shellCmd := slices.Clone(cf.Config.Shell)
	if len(shellCmd) == 0 {
		shellCmd = []string{"/bin/sh", "-c"}
	}

	if s.exec.opts.LayerCompression == LayerCompressionZstd {
		// OCI 1.1 zstd layers require an OCI image manifest and OCI config media type.
		stageBaseImg = mutate.ConfigMediaType(
			mutate.MediaType(stageBaseImg, types.OCIManifestSchema1),
			types.OCIConfigJSON,
		)
	}
	st := &stageState{
		index:          ps.Index,
		mode:           effectiveMode,
		img:            stageBaseImg,
		cfg:            cf,
		env:            slices.Clone(cf.Config.Env),
		args:           make(map[string]string),
		explicitLabels: collectCommandLabelKeys(allCommands[:startIdx]),
		shellCmd:       shellCmd,
		layerMT:        layerMediaType(stageBaseImg, s.exec.opts.LayerCompression),
	}

	if err := s.replayPrefixArgs(st, allCommands[:startIdx]); err != nil {
		return nil, err
	}
	if err := s.initStageExecutionState(st, ps, stageBaseImg, cf.Config.WorkingDir, startIdx); err != nil {
		return nil, err
	}
	if st.fastBuilder != nil {
		defer st.fastBuilder.cleanupTempFiles()
	}

	for cmdIdx := startIdx; cmdIdx < len(allCommands); cmdIdx++ {
		rawCmd := allCommands[cmdIdx]
		if err := s.applyCommand(ctx, st, rawCmd); err != nil {
			return nil, err
		}
		s.maybeRecordStepPrefixCache(st, rawCmd, cmdIdx, len(allCommands), stepKeys, isFinalStage)
	}

	if st.mode == ModeFast {
		if _, err := s.appendLayer(st, st.fastBuilder.WriteTar, "imgbuild fast layer"); err != nil {
			return nil, err
		}
	}

	if s.exec.opts.PreserveBaseUser && isFinalStage {
		st.cfg.Config.User = origBaseUser
	}

	finalImg, err := applyStageConfig(st.img, st.cfg, st.env, st.emptyHistories, s.now)
	if err != nil {
		return nil, fmt.Errorf("update stage config: %w", err)
	}
	st.img = finalImg
	s.stageExplicitLabels[ps.Index] = st.explicitLabels

	// Only record cache metadata for the final stage whose layers are actually
	// pushed to cacheTo; intermediate stage layers are not published in cacheTo.
	if isFinalStage {
		s.recordStageCache(stageKey, st.img)
	}

	if s.plan.NeedCopyFrom[ps.Index] {
		if st.mode == ModeFast {
			rootfs := filepath.Join(s.exec.opts.WorkDir, "stages", strconv.Itoa(ps.Index), "rootfs")
			ms := NewMetaStore()
			if err := UnpackImageToDir(st.img, rootfs, ms, s.exec.opts.Limits); err != nil {
				return nil, fmt.Errorf("materialize stage %d for COPY --from: %w", ps.Index, err)
			}
			st.rootfs = rootfs
			st.ms = ms
		}
		s.stageRootfs[ps.Index] = st.rootfs
		s.stageMeta[ps.Index] = st.ms
	} else if st.mode != ModeFast && st.rootfs != "" {
		s.stageRootfs[ps.Index] = st.rootfs
		s.stageMeta[ps.Index] = st.ms
	}

	return st.img, nil
}

func (s *buildSession) tryStepPrefixCacheHit(
	ctx context.Context,
	ps PlannedStage,
	baseImg v1.Image,
	origCF *v1.ConfigFile,
	allCommands []instructions.Command,
	stepKeys []string,
	isFinalStage bool,
	effectiveMode StageExecMode,
) (v1.Image, *v1.ConfigFile, int, StageExecMode) {
	if len(s.remoteCache) == 0 || len(stepKeys) <= 1 {
		return baseImg, origCF, 0, effectiveMode
	}
	for idx := len(stepKeys) - 2; idx >= 0; idx-- {
		rec, ok := s.remoteCache[stepKeys[idx]]
		if !ok {
			continue
		}
		prefixImg, rerr := reconstructCachedImage(ctx, s.exec.reg, rec)
		if rerr != nil {
			continue
		}
		prefixCF, cerr := prefixImg.ConfigFile()
		if cerr != nil {
			continue
		}
		startIdx := idx + 1
		if s.exec.opts.WriteCacheMetadata && isFinalStage && len(s.stepCacheRecords) < maxCacheRecords {
			s.stepCacheRecords[stepKeys[idx]] = rec
		}
		mode := determineStageMode(allCommands[startIdx:], s.exec.opts.ContextDir)
		s.exec.opts.Logger("Step prefix cache hit stage=%d step=%d/%d key=%s",
			ps.Index, startIdx, len(allCommands), stepKeys[idx][:12])
		return prefixImg, prefixCF, startIdx, mode
	}
	return baseImg, origCF, 0, effectiveMode
}

func (s *buildSession) replayPrefixArgs(st *stageState, skipped []instructions.Command) error {
	if len(skipped) == 0 {
		return nil
	}
	for _, prevCmd := range skipped {
		if argCmd, ok := prevCmd.(*instructions.ArgCommand); ok {
			exp := newWordExpander(s.shlex, mergeEnvAndArgs(st.env, st.args))
			if err := s.applyArgCommand(st, argCmd, exp); err != nil {
				return err
			}
		}
	}
	st.emptyHistories = nil
	return nil
}

func (s *buildSession) initStageExecutionState(
	st *stageState,
	ps PlannedStage,
	stageBaseImg v1.Image,
	workDir string,
	startIdx int,
) error {
	if st.mode == ModeFast {
		st.fastBuilder = newFastLayerBuilder(s.now, stageBaseImg, ps.IsScratch && startIdx == 0, s.exec.opts.Limits)
		return nil
	}
	rootfs := filepath.Join(s.exec.opts.WorkDir, "stages", strconv.Itoa(ps.Index), "rootfs")
	ms := NewMetaStore()
	if !ps.IsScratch || startIdx > 0 {
		if err := UnpackImageToDir(stageBaseImg, rootfs, ms, s.exec.opts.Limits); err != nil {
			return fmt.Errorf("unpack base image: %w", err)
		}
	} else if err := os.MkdirAll(rootfs, defaultDirPerm); err != nil {
		return fmt.Errorf("create scratch rootfs: %w", err)
	}
	if err := ensureInitialRootfsDirs(rootfs, workDir, ms, s.now); err != nil {
		return err
	}
	st.rootfs = rootfs
	st.ms = ms
	return nil
}

func (s *buildSession) maybeRecordStepPrefixCache(
	st *stageState,
	rawCmd instructions.Command,
	cmdIdx, totalCmds int,
	stepKeys []string,
	isFinalStage bool,
) {
	if !isFinalStage || !s.exec.opts.WriteCacheMetadata || st.mode == ModeFast ||
		cmdIdx >= totalCmds-1 || cmdIdx >= len(stepKeys) || len(s.stepCacheRecords) >= maxCacheRecords {
		return
	}
	switch rawCmd.(type) {
	case *instructions.RunCommand, *instructions.CopyCommand, *instructions.AddCommand:
		if snapImg, cerr := applyStageConfig(st.img, st.cfg, st.env, st.emptyHistories, s.now); cerr == nil {
			s.recordStepCache(stepKeys[cmdIdx], snapImg)
		}
	}
}

func (s *buildSession) computeStageStepKeys(
	ps PlannedStage,
	baseImg v1.Image,
	allCommands []instructions.Command,
	parentOnBuild []string,
	isFinalStage bool,
) ([]string, string) {
	if len(s.remoteCache) == 0 && !s.exec.opts.WriteCacheMetadata {
		return nil, ""
	}
	baseDigest := "scratch"
	if !ps.IsScratch {
		if d, err := baseImg.Digest(); err == nil {
			baseDigest = d.String()
		}
	}
	upstreamDigests := make(map[int]string, len(s.stageImages))
	for idx, img := range s.stageImages {
		if d, err := img.Digest(); err == nil {
			upstreamDigests[idx] = d.String()
		}
	}
	getCtxHash := func() (string, error) {
		if s.contextHashDone {
			return s.contextHash, nil
		}
		h, err := computeContextDirHash(s.exec.opts.ContextDir, s.plan)
		if err != nil {
			return "", err
		}
		s.contextHash = h
		s.contextHashDone = true
		return h, nil
	}
	in := stageCacheInputs{
		baseDigest:       baseDigest,
		platform:         s.exec.opts.Platform,
		globalArgs:       s.plan.GlobalArgs,
		buildArgs:        s.plan.BuildArgs,
		upstreamDigests:  upstreamDigests,
		labels:           s.exec.opts.Labels,
		annotations:      s.exec.opts.Annotations,
		runEnv:           s.exec.opts.RunEnv,
		secretDigests:    s.secretDigests,
		layerCompression: s.exec.opts.LayerCompression,
		preserveBaseUser: s.exec.opts.PreserveBaseUser && isFinalStage,
		onBuildTriggers:  parentOnBuild,
		isFinalStage:     isFinalStage,
	}
	stepKeys, stageKey, err := computeStepCacheKeys(in, allCommands, s.exec.opts.ContextDir, s.plan, getCtxHash)
	if err != nil {
		return nil, ""
	}
	return stepKeys, stageKey
}

func (s *buildSession) recordStepCache(stepKey string, img v1.Image) {
	if stepKey == "" || !s.exec.opts.WriteCacheMetadata {
		return
	}
	m, err := img.Manifest()
	if err != nil {
		return
	}
	rawCF, err := img.RawConfigFile()
	if err != nil {
		return
	}
	mt, _ := img.MediaType()
	s.stepCacheRecords[stepKey] = CachedStageRecord{
		Key:        stepKey,
		MediaType:  mt,
		Layers:     slices.Clone(m.Layers),
		ConfigJSON: rawCF,
	}
}

func (s *buildSession) tryStageCacheHit(ctx context.Context, ps PlannedStage, cacheKey string) (v1.Image, bool) {
	if cacheKey == "" || len(s.remoteCache) == 0 {
		return nil, false
	}
	rec, ok := s.remoteCache[cacheKey]
	if !ok {
		return nil, false
	}
	cachedImg, err := reconstructCachedImage(ctx, s.exec.reg, rec)
	if err != nil {
		return nil, false
	}
	if s.plan.NeedCopyFrom[ps.Index] {
		rootfs := filepath.Join(s.exec.opts.WorkDir, "stages", strconv.Itoa(ps.Index), "rootfs")
		ms := NewMetaStore()
		if uerr := UnpackImageToDir(cachedImg, rootfs, ms, s.exec.opts.Limits); uerr != nil {
			// Clean up partial unpack and fall back to cache miss instead of failing the build.
			_ = os.RemoveAll(rootfs)
			s.exec.opts.Logger("Stage cache unpack failed, falling back to miss stage=%d err=%v", ps.Index, uerr)
			return nil, false
		}
		s.stageRootfs[ps.Index] = rootfs
		s.stageMeta[ps.Index] = ms
	}
	s.exec.opts.Logger("Stage cache hit stage=%d key=%s", ps.Index, cacheKey[:12])
	if s.exec.opts.WriteCacheMetadata && ps.Index == len(s.plan.Stages)-1 {
		s.cacheRecords[cacheKey] = rec
	}
	return cachedImg, true
}

func (s *buildSession) recordStageCache(cacheKey string, img v1.Image) {
	if cacheKey == "" || !s.exec.opts.WriteCacheMetadata {
		return
	}
	m, err := img.Manifest()
	if err != nil {
		return
	}
	rawCF, err := img.RawConfigFile()
	if err != nil {
		return
	}
	mt, _ := img.MediaType()
	s.cacheRecords[cacheKey] = CachedStageRecord{
		Key:        cacheKey,
		MediaType:  mt,
		Layers:     slices.Clone(m.Layers),
		ConfigJSON: rawCF,
	}
}

func (s *buildSession) resolveBaseImage(ctx context.Context, ps PlannedStage) (v1.Image, error) {
	if ps.BaseStageIndex >= 0 {
		img, ok := s.stageImages[ps.BaseStageIndex]
		if !ok {
			return nil, fmt.Errorf("missing prior stage %d image", ps.BaseStageIndex)
		}
		return img, nil
	}
	if ps.IsScratch {
		return empty.Image, nil
	}
	return s.exec.reg.Pull(ctx, ps.BaseImage)
}

func ensureInitialRootfsDirs(rootfs, workingDir string, ms *MetaStore, now time.Time) error {
	if err := os.MkdirAll(filepath.Join(rootfs, "tmp"), 0o777); err != nil {
		return fmt.Errorf("ensure /tmp in rootfs: %w", err)
	}
	if _, ok := ms.Get("tmp"); !ok {
		ms.Set("tmp", FileMeta{Mode: 0o1777, Type: tar.TypeDir, ModTime: now})
	}
	if workingDir != "" && workingDir != "/" {
		sink := &rootfsCopySink{rootfs: rootfs, ms: ms, now: now}
		return sink.EnsureDir(strings.TrimPrefix(workingDir, "/"), 0, 0, defaultDirPerm, false)
	}
	return nil
}

func (s *buildSession) applyCommand(ctx context.Context, st *stageState, rawCmd instructions.Command) error {
	expansionEnv := mergeEnvAndArgs(st.env, st.args)
	expander := newWordExpander(s.shlex, expansionEnv)

	switch cmd := rawCmd.(type) {
	case *instructions.ArgCommand:
		return s.applyArgCommand(st, cmd, expander)
	case *instructions.EnvCommand:
		return s.applyEnvCommand(st, cmd, expander)
	case *instructions.LabelCommand:
		return s.applyLabelCommand(st, cmd, expander)
	case *instructions.ExposeCommand:
		return s.applyExposeCommand(st, cmd, expander)
	case *instructions.VolumeCommand:
		return s.applyVolumeCommand(st, cmd, expander)
	case *instructions.StopSignalCommand:
		if err := cmd.Expand(expander); err != nil {
			return err
		}
		st.cfg.Config.StopSignal = cmd.Signal
		st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, "STOPSIGNAL "+cmd.Signal))
		return nil
	case *instructions.UserCommand:
		if err := cmd.Expand(expander); err != nil {
			return err
		}
		st.cfg.Config.User = cmd.User
		st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, "USER "+cmd.User))
		return nil
	case *instructions.ShellCommand:
		st.shellCmd = slices.Clone(cmd.Shell)
		st.cfg.Config.Shell = slices.Clone(cmd.Shell)
		st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, "SHELL "+strings.Join(cmd.Shell, " ")))
		return nil
	case *instructions.EntrypointCommand:
		st.cfg.Config.Entrypoint = resolveCmdLine(st.shellCmd, cmd.ShellDependantCmdLine)
		// Docker semantics: setting ENTRYPOINT resets any inherited or prior CMD.
		st.cfg.Config.Cmd = nil
		st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, "ENTRYPOINT"))
		return nil
	case *instructions.CmdCommand:
		st.cfg.Config.Cmd = resolveCmdLine(st.shellCmd, cmd.ShellDependantCmdLine)
		st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, "CMD"))
		return nil
	case *instructions.HealthCheckCommand:
		return s.applyHealthCheckCommand(st, cmd)
	case *instructions.OnbuildCommand:
		st.cfg.Config.OnBuild = append(st.cfg.Config.OnBuild, cmd.Expression)
		st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, "ONBUILD "+cmd.Expression))
		return nil
	case *instructions.MaintainerCommand:
		st.cfg.Author = cmd.Maintainer
		st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, "MAINTAINER "+cmd.Maintainer))
		return nil
	case *instructions.WorkdirCommand:
		return s.applyWorkdirCommand(st, cmd, expander)
	case *instructions.CopyCommand:
		return s.applyCopyCommand(ctx, st, cmd, expander)
	case *instructions.AddCommand:
		return s.applyAddCommand(ctx, st, cmd, expander)
	case *instructions.RunCommand:
		return s.applyRunCommand(ctx, st, cmd, expander)
	default:
		return fmt.Errorf("unsupported Dockerfile instruction %q", rawCmd.Name())
	}
}

func (s *buildSession) applyHealthCheckCommand(st *stageState, cmd *instructions.HealthCheckCommand) error {
	if cmd.Health == nil {
		st.cfg.Config.Healthcheck = nil
	} else {
		st.cfg.Config.Healthcheck = &v1.HealthConfig{
			Test:        slices.Clone(cmd.Health.Test),
			Interval:    cmd.Health.Interval,
			Timeout:     cmd.Health.Timeout,
			StartPeriod: cmd.Health.StartPeriod,
			Retries:     cmd.Health.Retries,
		}
	}
	st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, cmd.String()))
	return nil
}

func parseOnBuildTriggers(triggers []string) ([]instructions.Command, error) {
	if len(triggers) == 0 {
		return nil, nil
	}
	out := make([]instructions.Command, 0, len(triggers))
	for _, expr := range triggers {
		expr = strings.TrimSpace(expr)
		if expr == "" {
			continue
		}
		parsed, err := parser.Parse(strings.NewReader(expr + "\n"))
		if err != nil {
			return nil, fmt.Errorf("parse ONBUILD %q: %w", expr, err)
		}
		for _, child := range parsed.AST.Children {
			cmd, cerr := instructions.ParseCommand(child)
			if cerr != nil {
				return nil, fmt.Errorf("parse ONBUILD command %q: %w", expr, cerr)
			}
			switch cmd.Name() {
			case "from", "onbuild":
				return nil, fmt.Errorf("ONBUILD trigger %q cannot contain %s", expr, cmd.Name())
			}
			out = append(out, cmd)
		}
	}
	return out, nil
}

func collectCommandLabelKeys(cmds []instructions.Command) map[string]bool {
	keys := make(map[string]bool)
	for _, rawCmd := range cmds {
		if lc, ok := rawCmd.(*instructions.LabelCommand); ok {
			for _, kv := range lc.Labels {
				keys[kv.Key] = true
			}
		}
	}
	return keys
}

func applyFinalMetadata(
	img v1.Image,
	opts Options,
	baseImageName string,
	dockerfileLabels map[string]bool,
	now time.Time,
) (v1.Image, error) {
	labels := make(map[string]string, len(opts.Labels)+4)
	// Seed standard OCI provenance labels when available (user labels take precedence).
	labels["org.opencontainers.image.created"] = now.UTC().Format(time.RFC3339)
	if strings.TrimSpace(baseImageName) != "" {
		labels["org.opencontainers.image.base.name"] = strings.TrimSpace(baseImageName)
	}
	if metaDir := strings.TrimSpace(opts.MetaDir); metaDir != "" {
		if src := strings.TrimSpace(readOptionalFile(filepath.Join(metaDir, MetaSourceFile))); src != "" {
			labels["org.opencontainers.image.source"] = src
		}
		if sha := strings.TrimSpace(readOptionalFile(filepath.Join(metaDir, MetaCommitFile))); sha != "" {
			labels["org.opencontainers.image.revision"] = sha
		}
	}
	maps.Copy(labels, opts.Labels)

	cf, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	cf = cf.DeepCopy()
	if cf.Config.Labels == nil {
		cf.Config.Labels = make(map[string]string, len(labels))
	}
	for k, v := range labels {
		// Preserve explicit Dockerfile LABEL from the current build for auto-populated
		// OCI keys unless overridden by opts.Labels; always refresh stale inherited
		// provenance keys copied from a parent base image.
		if _, explicit := opts.Labels[k]; !explicit {
			if dockerfileLabels[k] {
				continue
			}
		}
		cf.Config.Labels[k] = v
	}
	img, err = mutate.ConfigFile(img, cf)
	if err != nil {
		return nil, err
	}
	if len(opts.Annotations) > 0 {
		img = mutate.Annotations(img, opts.Annotations).(v1.Image)
	}
	return img, nil
}

func (s *buildSession) applyArgCommand(
	st *stageState,
	cmd *instructions.ArgCommand,
	expander instructions.SingleWordExpander,
) error {
	for _, kv := range cmd.Args {
		if v, ok := s.plan.BuildArgs[kv.Key]; ok {
			st.args[kv.Key] = v
		} else if kv.Value != nil {
			expanded, err := expander(*kv.Value)
			if err != nil {
				return fmt.Errorf("expand ARG %s: %w", kv.Key, err)
			}
			st.args[kv.Key] = expanded
		} else if val, ok := s.plan.GlobalArgs[kv.Key]; ok {
			st.args[kv.Key] = val
		}
		st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, "ARG "+kv.Key))
	}
	return nil
}

func (s *buildSession) applyEnvCommand(
	st *stageState,
	cmd *instructions.EnvCommand,
	expander instructions.SingleWordExpander,
) error {
	if err := cmd.Expand(expander); err != nil {
		return fmt.Errorf("expand ENV: %w", err)
	}
	for _, kv := range cmd.Env {
		setEnvVar(&st.env, kv.Key, kv.Value)
	}
	st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, "ENV"))
	return nil
}

func (s *buildSession) applyLabelCommand(
	st *stageState,
	cmd *instructions.LabelCommand,
	expander instructions.SingleWordExpander,
) error {
	if err := cmd.Expand(expander); err != nil {
		return fmt.Errorf("expand LABEL: %w", err)
	}
	if st.cfg.Config.Labels == nil {
		st.cfg.Config.Labels = make(map[string]string, len(cmd.Labels))
	}
	for _, kv := range cmd.Labels {
		st.cfg.Config.Labels[kv.Key] = kv.Value
		if st.explicitLabels != nil {
			st.explicitLabels[kv.Key] = true
		}
	}
	st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, "LABEL"))
	return nil
}

func (s *buildSession) applyExposeCommand(
	st *stageState,
	cmd *instructions.ExposeCommand,
	expander instructions.SingleWordExpander,
) error {
	if st.cfg.Config.ExposedPorts == nil {
		st.cfg.Config.ExposedPorts = make(map[string]struct{}, len(cmd.Ports))
	}
	for _, rawPort := range cmd.Ports {
		expanded, err := expander(rawPort)
		if err != nil {
			return fmt.Errorf("expand EXPOSE %q: %w", rawPort, err)
		}
		for p := range strings.FieldsSeq(expanded) {
			if !strings.Contains(p, "/") {
				p += "/tcp"
			}
			st.cfg.Config.ExposedPorts[p] = struct{}{}
		}
	}
	st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, "EXPOSE"))
	return nil
}

func (s *buildSession) applyVolumeCommand(
	st *stageState,
	cmd *instructions.VolumeCommand,
	expander instructions.SingleWordExpander,
) error {
	if err := cmd.Expand(expander); err != nil {
		return fmt.Errorf("expand VOLUME: %w", err)
	}
	if st.cfg.Config.Volumes == nil {
		st.cfg.Config.Volumes = make(map[string]struct{}, len(cmd.Volumes))
	}
	ensuredInRootfs := false
	for _, rawVol := range cmd.Volumes {
		vol := path.Clean(rawVol)
		if vol == "" || vol == "." {
			continue
		}
		st.cfg.Config.Volumes[vol] = struct{}{}
		rel := strings.TrimPrefix(vol, "/")
		if rel != "" && st.mode != ModeFast {
			ensuredInRootfs = true
			if err := s.ensureDirWithDiff(st, rel, 0, 0, false, "VOLUME "+vol); err != nil {
				return err
			}
		}
	}
	if !ensuredInRootfs {
		st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, "VOLUME"))
	}
	return nil
}

func (s *buildSession) applyWorkdirCommand(
	st *stageState,
	cmd *instructions.WorkdirCommand,
	expander instructions.SingleWordExpander,
) error {
	if err := cmd.Expand(expander); err != nil {
		return fmt.Errorf("expand WORKDIR: %w", err)
	}
	nextWD := resolveWorkdirPath(st.cfg.Config.WorkingDir, cmd.Path)
	st.cfg.Config.WorkingDir = nextWD
	rel := strings.TrimPrefix(nextWD, "/")
	workUID, workGID := 0, 0
	if userSpec := strings.TrimSpace(st.cfg.Config.User); userSpec != "" {
		if u, g, _, uerr := s.resolveChown(st, userSpec); uerr == nil {
			workUID, workGID = u, g
		}
	}
	explicit := workUID != 0 || workGID != 0
	if st.mode == ModeFast {
		if err := st.fastBuilder.EnsureDir(rel, workUID, workGID, defaultDirPerm, explicit); err != nil {
			return err
		}
		st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, "WORKDIR "+nextWD))
		return nil
	}
	return s.ensureDirWithDiff(st, rel, workUID, workGID, explicit, "WORKDIR "+nextWD)
}

func (s *buildSession) ensureDirWithDiff(
	st *stageState,
	rel string,
	uid, gid int,
	explicitOwner bool,
	createdBy string,
) error {
	if rel == "" {
		st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, createdBy))
		return nil
	}
	sink := &rootfsCopySink{rootfs: st.rootfs, ms: st.ms, now: s.now}
	return s.trackedStep(st, uid, gid, createdBy, func() error {
		return sink.EnsureDir(rel, uid, gid, defaultDirPerm, explicitOwner)
	})
}

func (s *buildSession) applyCopyCommand(
	ctx context.Context,
	st *stageState,
	cmd *instructions.CopyCommand,
	expander instructions.SingleWordExpander,
) error {
	if len(cmd.ExcludePatterns) > 0 {
		return fmt.Errorf("COPY --exclude is not supported")
	}
	if cmd.Parents {
		return fmt.Errorf("COPY --parents is not supported")
	}
	fromSpec := cmd.From
	if fromSpec != "" {
		expandedFrom, err := expander(fromSpec)
		if err != nil {
			return fmt.Errorf("expand COPY --from: %w", err)
		}
		fromSpec = expandedFrom
	}
	if err := cmd.Expand(expander); err != nil {
		return fmt.Errorf("expand COPY: %w", err)
	}
	if len(cmd.SourceContents) > 0 {
		rawExp := newRawWordExpander(mergeEnvAndArgs(st.env, st.args))
		if err := cmd.ExpandRaw(rawExp); err != nil {
			return fmt.Errorf("expand COPY heredoc: %w", err)
		}
	}

	uid, gid, explicitOwner, err := s.resolveChown(st, cmd.Chown)
	if err != nil {
		return err
	}
	chmodMode, err := parseChmodMode(cmd.Chmod)
	if err != nil {
		return err
	}

	srcRoot := s.exec.opts.ContextDir
	var srcMeta *MetaStore
	respectIgnore := true
	if fromSpec != "" {
		if len(cmd.SourceContents) > 0 {
			return fmt.Errorf("COPY --from cannot be combined with inline heredoc sources")
		}
		var ferr error
		srcRoot, srcMeta, ferr = s.resolveCopyFromSource(ctx, fromSpec, st.index)
		if ferr != nil {
			return ferr
		}
		respectIgnore = false
	}

	totalSources := len(cmd.SourcePaths) + len(cmd.SourceContents)
	tmpDir := filepath.Join(s.exec.opts.WorkDir, "tmp")
	apply := func(sink copySink) error {
		if len(cmd.SourcePaths) > 0 {
			dest := cmd.DestPath
			if totalSources > 1 && len(cmd.SourcePaths) == 1 && !strings.HasSuffix(dest, "/") {
				dest += "/"
			}
			if err := copySourcesToSink(
				cmd.SourcePaths, dest, st.cfg.Config.WorkingDir,
				srcRoot, srcMeta, s.plan, respectIgnore,
				sink, uid, gid, explicitOwner, chmodMode,
			); err != nil {
				return err
			}
		}
		return copyInlineSourcesToSink(
			cmd.SourceContents, totalSources, cmd.DestPath, st.cfg.Config.WorkingDir, tmpDir,
			sink, uid, gid, explicitOwner, chmodMode, s.now,
		)
	}

	if st.mode == ModeFast {
		return apply(st.fastBuilder)
	}

	sink := &rootfsCopySink{rootfs: st.rootfs, ms: st.ms, now: s.now}
	return s.trackedStep(st, uid, gid, "COPY", func() error {
		return apply(sink)
	})
}

func (s *buildSession) applyAddCommand(
	ctx context.Context,
	st *stageState,
	cmd *instructions.AddCommand,
	expander instructions.SingleWordExpander,
) error {
	if len(cmd.ExcludePatterns) > 0 {
		return fmt.Errorf("ADD --exclude is not supported")
	}
	if err := cmd.Expand(expander); err != nil {
		return fmt.Errorf("expand ADD: %w", err)
	}
	if len(cmd.SourceContents) > 0 {
		rawExp := newRawWordExpander(mergeEnvAndArgs(st.env, st.args))
		if err := cmd.ExpandRaw(rawExp); err != nil {
			return fmt.Errorf("expand ADD heredoc: %w", err)
		}
	}
	expectedChecksum := ""
	if strings.TrimSpace(cmd.Checksum) != "" {
		expandedCS, cerr := expander(cmd.Checksum)
		if cerr != nil {
			return fmt.Errorf("expand ADD --checksum: %w", cerr)
		}
		expectedChecksum, cerr = parseAddChecksum(expandedCS)
		if cerr != nil {
			return cerr
		}
		if len(cmd.SourcePaths)+len(cmd.SourceContents) != 1 {
			return fmt.Errorf("ADD --checksum requires exactly one source")
		}
	}
	uid, gid, explicitOwner, err := s.resolveChown(st, cmd.Chown)
	if err != nil {
		return err
	}
	chmodMode, err := parseChmodMode(cmd.Chmod)
	if err != nil {
		return err
	}

	var localPaths []string
	var urlSources []string
	for _, src := range cmd.SourcePaths {
		if isHTTPURL(src) {
			urlSources = append(urlSources, src)
		} else {
			localPaths = append(localPaths, src)
		}
	}

	totalSources := len(cmd.SourcePaths) + len(cmd.SourceContents)
	tmpDir := filepath.Join(s.exec.opts.WorkDir, "tmp")
	apply := func(sink copySink) error {
		if len(urlSources) > 0 {
			if err := s.applyAddURLs(ctx, st, urlSources, cmd, sink, uid, gid, chmodMode, expectedChecksum); err != nil {
				return err
			}
		}
		if len(localPaths) > 0 {
			if err := s.applyAddLocal(
				st, localPaths, cmd, sink, uid, gid, explicitOwner, chmodMode, expectedChecksum,
			); err != nil {
				return err
			}
		}
		if len(cmd.SourceContents) > 0 {
			if expectedChecksum != "" {
				sum := sha256.Sum256([]byte(cmd.SourceContents[0].Data))
				if actual := hex.EncodeToString(sum[:]); actual != expectedChecksum {
					return fmt.Errorf("ADD --checksum mismatch: got sha256:%s, want sha256:%s", actual, expectedChecksum)
				}
			}
			return copyInlineSourcesToSink(
				cmd.SourceContents, totalSources, cmd.DestPath, st.cfg.Config.WorkingDir, tmpDir,
				sink, uid, gid, explicitOwner, chmodMode, s.now,
			)
		}
		return nil
	}
	if st.mode == ModeFast {
		return apply(st.fastBuilder)
	}
	sink := &rootfsCopySink{rootfs: st.rootfs, ms: st.ms, now: s.now}
	return s.trackedStep(st, uid, gid, "ADD", func() error { return apply(sink) })
}

func (s *buildSession) applyAddURLs(
	ctx context.Context,
	st *stageState,
	urlSources []string,
	cmd *instructions.AddCommand,
	sink copySink,
	uid, gid int,
	chmodMode *int64,
	expectedChecksum string,
) error {
	destRel, trailingSlash := resolveDestPath(st.cfg.Config.WorkingDir, cmd.DestPath)
	destIsDir := trailingSlash || (len(cmd.SourcePaths)+len(cmd.SourceContents)) > 1 || sink.IsDir(destRel)
	tmpDir := filepath.Join(s.exec.opts.WorkDir, "tmp")

	for _, rawURL := range urlSources {
		tmpPath, fileName, size, err := downloadURLToTemp(
			ctx, s.exec.opts.HTTPClient, rawURL, tmpDir, s.exec.opts.MaxDownloadBytes, s.exec.opts.DownloadTimeout,
		)
		if err != nil {
			return err
		}
		if err := verifySourceChecksum(sourceFile{temp: tmpPath}, expectedChecksum); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
		if st.mode != ModeFast && cmd.Unpack != nil && *cmd.Unpack && isTarArchiveFile(tmpPath) {
			var uPtr, gPtr *int
			if strings.TrimSpace(cmd.Chown) != "" {
				uPtr, gPtr = &uid, &gid
			}
			err = extractArchiveToRootfs(
				sourceFile{temp: tmpPath}, destRel, st.rootfs, st.ms, uPtr, gPtr, chmodMode, s.exec.opts.Limits,
			)
			_ = os.Remove(tmpPath)
			if err != nil {
				return err
			}
			continue
		}

		targetRel := destRel
		if destIsDir {
			targetRel = joinRel(destRel, fileName)
		}
		mode := int64(0o600)
		if chmodMode != nil {
			mode = *chmodMode
		}
		if err := sink.WriteFile(targetRel, sourceFile{temp: tmpPath}, size, uid, gid, mode, s.now); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
	}
	return nil
}

func (s *buildSession) applyAddLocal(
	st *stageState,
	localPaths []string,
	cmd *instructions.AddCommand,
	sink copySink,
	uid, gid int,
	explicitOwner bool,
	chmodMode *int64,
	expectedChecksum string,
) error {
	unpack := cmd.Unpack == nil || *cmd.Unpack
	var plainMatches []matchedSource

	for _, rawSrc := range localPaths {
		matches, err := matchSourcePattern(s.exec.opts.ContextDir, rawSrc, s.plan, true)
		if err != nil {
			return err
		}
		if len(matches) == 0 {
			return fmt.Errorf("ADD source %q matched no files", rawSrc)
		}
		if expectedChecksum != "" {
			if len(matches) != 1 || !matches[0].info.Mode().IsRegular() {
				return fmt.Errorf("ADD --checksum requires a single regular file source")
			}
			if cerr := verifySourceChecksum(
				sourceFile{root: s.exec.opts.ContextDir, rel: matches[0].rootRel}, expectedChecksum,
			); cerr != nil {
				return cerr
			}
		}

		ctxDir := s.exec.opts.ContextDir
		isArchive := func(m matchedSource) bool {
			return m.info.Mode().IsRegular() && isTarArchive(sourceFile{root: ctxDir, rel: m.rootRel})
		}
		allPlain := !unpack || st.mode == ModeFast || !slices.ContainsFunc(matches, isArchive)
		if allPlain {
			plainMatches = append(plainMatches, matches...)
			continue
		}

		destRel, _ := resolveDestPath(st.cfg.Config.WorkingDir, cmd.DestPath)
		var uPtr, gPtr *int
		if explicitOwner {
			uPtr, gPtr = &uid, &gid
		}
		destForSingle := cmd.DestPath
		if (len(matches) > 1 || len(cmd.SourcePaths)+len(cmd.SourceContents) > 1) &&
			!strings.HasSuffix(destForSingle, "/") {
			destForSingle += "/"
		}
		for _, m := range matches {
			if isArchive(m) {
				err := extractArchiveToRootfs(
					sourceFile{root: ctxDir, rel: m.rootRel}, destRel, st.rootfs, st.ms, uPtr, gPtr, chmodMode,
					s.exec.opts.Limits,
				)
				if err != nil {
					return err
				}
				continue
			}
			if err := copyMatchedSourcesToSink(
				[]matchedSource{m}, destForSingle, st.cfg.Config.WorkingDir,
				s.exec.opts.ContextDir, nil, s.plan, true,
				sink, uid, gid, explicitOwner, chmodMode,
			); err != nil {
				return err
			}
		}
	}

	if len(plainMatches) > 0 {
		dest := cmd.DestPath
		if (len(cmd.SourcePaths)+len(cmd.SourceContents)) > 1 && len(plainMatches) == 1 && !strings.HasSuffix(dest, "/") {
			dest += "/"
		}
		return copyMatchedSourcesToSink(
			plainMatches, dest, st.cfg.Config.WorkingDir,
			s.exec.opts.ContextDir, nil, s.plan, true,
			sink, uid, gid, explicitOwner, chmodMode,
		)
	}
	return nil
}

func (s *buildSession) applyRunCommand(
	ctx context.Context,
	st *stageState,
	cmd *instructions.RunCommand,
	expander instructions.SingleWordExpander,
) error {
	if err := cmd.Expand(expander); err != nil {
		return fmt.Errorf("expand RUN mounts: %w", err)
	}
	uid, gid, homeDir, err := ResolveUser(st.cfg.Config.User, st.rootfs)
	if err != nil {
		return fmt.Errorf("resolve USER %q for RUN: %w", st.cfg.Config.User, err)
	}
	workDir := st.cfg.Config.WorkingDir
	if workDir == "" {
		workDir = "/"
	}
	// Directories made for the RUN itself are not part of its layer: they only
	// refresh the cached snapshot.
	st.ms.BeginTrack()
	err = ensureInitialRootfsDirs(st.rootfs, workDir, st.ms, s.now)
	paths, removed := st.ms.EndTrack()
	if err != nil {
		return err
	}
	s.refreshStageSnapshot(st, append(paths, "tmp"), removed)

	preSnap := st.snap
	st.snap = nil
	if preSnap == nil {
		if preSnap, err = TakeSnapshot(st.rootfs); err != nil {
			return err
		}
	}
	restore, excludeUnchanged, err := PrepareBindTargets(st.rootfs)
	if err != nil {
		return err
	}
	runMounts, err := s.prepareRunMounts(ctx, st, cmd)
	if err != nil {
		restore()
		return err
	}
	maps.Copy(excludeUnchanged, runMounts.exclude)

	runCmd, heredocCleanup, err := s.prepareRunCommandLine(st, cmd, &runMounts.binds, excludeUnchanged)
	if err != nil {
		runMounts.cleanup()
		restore()
		return err
	}
	spec := PRootExecSpec{
		PRootBin:   s.exec.opts.PRootBin,
		Rootfs:     st.rootfs,
		UID:        uid,
		GID:        gid,
		WorkDir:    workDir,
		Command:    runCmd,
		ExtraBinds: runMounts.binds,
		ExtraEnv:   runMounts.env,
		Stdout:     s.exec.opts.Stdout,
		Stderr:     s.exec.opts.Stderr,
	}
	runErr := executePRootWithFallback(
		ctx,
		s.exec.runner,
		spec,
		st.env,
		st.args,
		homeDir,
		s.exec.opts.PRootNoSeccomp,
		&s.stickyNoSeccomp,
		s.exec.opts.Logger,
	)
	heredocCleanup()
	runMounts.cleanup()
	restore()
	if runErr != nil {
		return fmt.Errorf("RUN %s: %w", strings.Join(runCmd, " "), runErr)
	}

	createdBy := "RUN " + strings.Join(runCmd, " ")
	postSnap, normalized, err := snapshotAndNormalize(st.rootfs)
	if err != nil {
		return err
	}
	has, err := s.appendLayer(st, func(w io.Writer) (bool, error) {
		return BuildDiffLayer(st.rootfs, preSnap, postSnap, st.ms, uid, gid, excludeUnchanged, w)
	}, createdBy)
	if err != nil {
		return err
	}
	if !has {
		st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, createdBy))
	}
	refreshSnapshot(st.rootfs, postSnap, normalized)
	st.snap = postSnap
	return nil
}

// trackedStep runs a non-RUN step on an unpacked rootfs and commits the paths
// it changed, without walking the whole rootfs.
func (s *buildSession) trackedStep(st *stageState, uid, gid int, createdBy string, fn func() error) error {
	st.ms.BeginTrack()
	err := fn()
	paths, removed := st.ms.EndTrack()
	if err != nil {
		st.snap = nil
		return err
	}
	s.refreshStageSnapshot(st, paths, removed)
	has, err := s.appendLayer(st, func(w io.Writer) (bool, error) {
		return writeTrackedLayer(st.rootfs, st.ms, paths, uid, gid, w)
	}, createdBy)
	if err != nil {
		return err
	}
	if !has {
		st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, createdBy))
	}
	return nil
}

// refreshStageSnapshot keeps the cached snapshot in sync with changed paths,
// dropping it when something was removed.
func (s *buildSession) refreshStageSnapshot(st *stageState, paths []string, removed bool) {
	if st.snap == nil {
		return
	}
	if removed {
		st.snap = nil
		return
	}
	refreshSnapshot(st.rootfs, st.snap, paths)
}

// flushEmptyHistories records the pending empty-layer history entries before
// the next layer so the image history keeps the Dockerfile order.
func (s *buildSession) flushEmptyHistories(st *stageState) error {
	if len(st.emptyHistories) == 0 {
		return nil
	}
	cf, err := st.img.ConfigFile()
	if err != nil {
		return err
	}
	cf = cf.DeepCopy()
	cf.History = append(cf.History, st.emptyHistories...)
	img, err := mutate.ConfigFile(st.img, cf)
	if err != nil {
		return err
	}
	st.img = img
	st.emptyHistories = nil
	return nil
}

// appendLayer streams one layer through write into the OCI layout blobs and
// appends it to the stage image. It returns false, appending nothing, when
// write produced no entry.
func (s *buildSession) appendLayer(
	st *stageState,
	write func(io.Writer) (bool, error),
	createdBy string,
) (bool, error) {
	lw, err := newLayerWriter(s.blobDir, s.exec.opts.LayerCompression)
	if err != nil {
		return false, err
	}
	has, err := write(lw)
	if err != nil || !has {
		lw.Abort()
		return false, err
	}
	layer, err := lw.Commit(st.layerMT)
	if err != nil {
		return false, err
	}
	if err := s.flushEmptyHistories(st); err != nil {
		return false, err
	}
	nextImg, err := mutate.Append(st.img, mutate.Addendum{
		Layer: layer,
		History: v1.History{
			Created:   v1.Time{Time: s.now},
			CreatedBy: createdBy,
		},
		MediaType: st.layerMT,
	})
	if err != nil {
		return false, fmt.Errorf("append layer %s: %w", layer.digest, err)
	}
	st.img = nextImg
	return true, nil
}

func (s *buildSession) resolveChown(st *stageState, spec string) (uid, gid int, explicit bool, err error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return 0, 0, false, nil
	}
	if st.mode == ModeFast {
		uid, gid, err = resolveChownFromImageBounded(trimmed, st.img, s.exec.opts.Limits)
	} else {
		uid, gid, err = ResolveChown(trimmed, st.rootfs)
	}
	if err != nil {
		return 0, 0, false, fmt.Errorf("resolve --chown %q: %w", spec, err)
	}
	return uid, gid, true, nil
}

func (s *buildSession) resolveCopyFromSource(
	ctx context.Context,
	fromSpec string,
	curStageIdx int,
) (string, *MetaStore, error) {
	if idx, ok := resolveStageRefMapped(fromSpec, curStageIdx, s.stageByName, s.plan.StageIndexMap); ok {
		rootfs, ok := s.stageRootfs[idx]
		if !ok {
			return "", nil, fmt.Errorf("COPY --from=%q stage %d rootfs was not materialized", fromSpec, idx)
		}
		return rootfs, s.stageMeta[idx], nil
	}

	if rootfs, ok := s.extRootfs[fromSpec]; ok {
		return rootfs, s.extMeta[fromSpec], nil
	}

	if len(s.exec.opts.AllowedBaseImagePrefixes) > 0 &&
		!matchesAllowedBaseImage(fromSpec, s.exec.opts.AllowedBaseImagePrefixes) {
		return "", nil, fmt.Errorf("COPY --from=%q is not allowed by allowed-base-image-prefix policy", fromSpec)
	}

	extImg, err := s.exec.reg.Pull(ctx, fromSpec)
	if err != nil {
		return "", nil, fmt.Errorf("pull COPY --from=%q image: %w", fromSpec, err)
	}
	extDir := filepath.Join(s.exec.opts.WorkDir, "external", strconv.Itoa(len(s.extRootfs)), "rootfs")
	extMS := NewMetaStore()
	if err := UnpackImageToDir(extImg, extDir, extMS, s.exec.opts.Limits); err != nil {
		return "", nil, fmt.Errorf("unpack COPY --from=%q image: %w", fromSpec, err)
	}
	s.extRootfs[fromSpec] = extDir
	s.extMeta[fromSpec] = extMS
	return extDir, extMS, nil
}

func resolveCmdLine(shellCmd []string, line instructions.ShellDependantCmdLine) []string {
	if line.PrependShell {
		out := make([]string, 0, len(shellCmd)+len(line.CmdLine))
		out = append(out, shellCmd...)
		out = append(out, line.CmdLine...)
		return out
	}
	return slices.Clone(line.CmdLine)
}

func newRawWordExpander(envSlice []string) instructions.SingleWordExpander {
	lex := shell.NewLex('\\')
	lex.SkipProcessQuotes = true
	envs := shell.EnvsFromSlice(envSlice)
	return func(word string) (string, error) {
		res, err := lex.ProcessWordWithMatches(word, envs)
		if err != nil {
			return "", err
		}
		return res.Result, nil
	}
}

func (s *buildSession) prepareRunCommandLine(
	st *stageState,
	cmd *instructions.RunCommand,
	extraBinds *[]string,
	exclude map[string]bool,
) ([]string, func(), error) {
	noop := func() {}
	if len(cmd.Files) == 0 {
		return resolveCmdLine(st.shellCmd, cmd.ShellDependantCmdLine), noop, nil
	}
	args := slices.Clone(cmd.CmdLine)
	if len(args) != 1 || !cmd.PrependShell {
		return nil, noop, fmt.Errorf("invalid RUN heredoc command: %v", args)
	}
	if heredoc := parser.MustParseHeredoc(args[0]); heredoc != nil {
		data := cmd.Files[0].Data
		if cmd.Files[0].Chomp {
			data = parser.ChompHeredocContent(data)
		}
		if strings.HasPrefix(data, "#!") {
			tmpDir := filepath.Join(s.exec.opts.WorkDir, "tmp")
			if err := os.MkdirAll(tmpDir, defaultDirPerm); err != nil {
				return nil, noop, err
			}
			tmpFile, err := os.CreateTemp(tmpDir, "run-heredoc-*")
			if err != nil {
				return nil, noop, err
			}
			if _, werr := io.WriteString(tmpFile, data); werr != nil {
				_ = tmpFile.Close()
				_ = os.Remove(tmpFile.Name())
				return nil, noop, werr
			}
			if cerr := tmpFile.Close(); cerr != nil {
				_ = os.Remove(tmpFile.Name())
				return nil, noop, cerr
			}
			if merr := os.Chmod(tmpFile.Name(), 0o755); merr != nil {
				_ = os.Remove(tmpFile.Name())
				return nil, noop, merr
			}
			name := path.Base(strings.TrimSpace(cmd.Files[0].Name))
			if name == "" || name == "." || name == "/" {
				name = "script"
			}
			target := "/dev/pipes/" + name
			rel, restoreTarget, err := ensureBindFileTarget(st.rootfs, target)
			if err != nil {
				_ = os.Remove(tmpFile.Name())
				return nil, noop, fmt.Errorf("prepare RUN heredoc script target %q: %w", target, err)
			}
			exclude[rel] = true
			*extraBinds = append(*extraBinds, tmpFile.Name()+":"+target)
			cleanup := func() {
				if restoreTarget != nil {
					restoreTarget()
				}
				_ = os.Remove(tmpFile.Name())
			}
			return []string{target}, cleanup, nil
		}
		out := make([]string, 0, len(st.shellCmd)+1)
		out = append(out, st.shellCmd...)
		out = append(out, data)
		return out, noop, nil
	}
	var b strings.Builder
	b.WriteString(args[0])
	for _, file := range cmd.Files {
		b.WriteByte('\n')
		b.WriteString(file.Data)
		b.WriteString(file.Name)
	}
	out := make([]string, 0, len(st.shellCmd)+1)
	out = append(out, st.shellCmd...)
	out = append(out, b.String())
	return out, noop, nil
}

func mergeEnvAndArgs(env []string, args map[string]string) []string {
	out := make([]string, 0, len(args)+len(env))
	for _, k := range slices.Sorted(maps.Keys(args)) {
		out = append(out, k+"="+args[k])
	}
	out = append(out, env...)
	return out
}

func setEnvVar(env *[]string, key, value string) {
	prefix := key + "="
	for i, kv := range *env {
		if strings.HasPrefix(kv, prefix) {
			(*env)[i] = prefix + value
			return
		}
	}
	*env = append(*env, prefix+value)
}

func emptyHistory(now time.Time, createdBy string) v1.History {
	return v1.History{
		Created:    v1.Time{Time: now},
		CreatedBy:  createdBy,
		EmptyLayer: true,
	}
}

func cloneConfigFile(orig *v1.ConfigFile, platform v1.Platform, isScratch bool, now time.Time) *v1.ConfigFile {
	if orig == nil {
		orig = &v1.ConfigFile{}
	}
	cp := *orig
	cp.History = slices.Clone(orig.History)
	cp.RootFS.DiffIDs = slices.Clone(orig.RootFS.DiffIDs)
	cp.OSFeatures = slices.Clone(orig.OSFeatures)
	cp.Config.Env = slices.Clone(orig.Config.Env)
	cp.Config.Cmd = slices.Clone(orig.Config.Cmd)
	cp.Config.Entrypoint = slices.Clone(orig.Config.Entrypoint)
	cp.Config.Shell = slices.Clone(orig.Config.Shell)
	cp.Config.OnBuild = slices.Clone(orig.Config.OnBuild)
	cp.Config.Labels = maps.Clone(orig.Config.Labels)
	cp.Config.ExposedPorts = maps.Clone(orig.Config.ExposedPorts)
	cp.Config.Volumes = maps.Clone(orig.Config.Volumes)

	if isScratch {
		cp.OS = platform.OS
		cp.Architecture = platform.Architecture
		cp.Variant = platform.Variant
		cp.RootFS.Type = "layers"
		cp.Created = v1.Time{Time: now}
	}
	return &cp
}

func applyStageConfig(
	img v1.Image,
	desired *v1.ConfigFile,
	env []string,
	extraHist []v1.History,
	now time.Time,
) (v1.Image, error) {
	latest, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	updated := cloneConfigFile(latest, v1.Platform{}, false, now)
	updated.OS = desired.OS
	updated.Architecture = desired.Architecture
	updated.Variant = desired.Variant
	updated.Created = v1.Time{Time: now}
	updated.Config = desired.Config
	updated.Config.Env = slices.Clone(env)
	updated.Config.Cmd = slices.Clone(desired.Config.Cmd)
	updated.Config.Entrypoint = slices.Clone(desired.Config.Entrypoint)
	updated.Config.Shell = slices.Clone(desired.Config.Shell)
	updated.Config.Labels = maps.Clone(desired.Config.Labels)
	updated.Config.ExposedPorts = maps.Clone(desired.Config.ExposedPorts)
	updated.Config.Volumes = maps.Clone(desired.Config.Volumes)
	updated.History = append(updated.History, extraHist...)
	return mutate.ConfigFile(img, updated)
}
