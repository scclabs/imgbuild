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
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/moby/buildkit/frontend/dockerfile/instructions"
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
		reg = NewRegistryClient(opts)
	}
	if runner == nil {
		runner = DefaultPRootRunner{}
	}
	return &Executor{opts: opts, reg: reg, runner: runner}, nil
}

// Run parses the Dockerfile, executes every stage, pushes all destination tags,
// and writes the resulting manifest digest to the termination log.
func (e *Executor) Run(ctx context.Context) (*BuildResult, error) {
	for _, sub := range []string{"stages", "layers", "tmp"} {
		if err := os.MkdirAll(filepath.Join(e.opts.WorkDir, sub), defaultDirPerm); err != nil {
			return nil, fmt.Errorf("create workdir subdirectory %q: %w", sub, err)
		}
	}

	plan, err := PlanDockerfile(e.opts.DockerfilePath, e.opts.ContextDir, e.opts.Platform)
	if err != nil {
		return nil, err
	}

	sess := &buildSession{
		exec:        e,
		plan:        plan,
		shlex:       shell.NewLex(plan.EscapeToken),
		stageImages: make(map[int]v1.Image, len(plan.Stages)),
		stageByName: make(map[string]int, len(plan.Stages)),
		stageRootfs: make(map[int]string),
		stageMeta:   make(map[int]*MetaStore),
		extRootfs:   make(map[string]string),
		extMeta:     make(map[string]*MetaStore),
		now:         time.Now().UTC(),
	}

	allFast := true
	var finalImg v1.Image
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
		finalImg = img
	}

	digest, err := e.reg.Push(ctx, finalImg, e.opts.Destinations)
	if err != nil {
		return nil, err
	}
	if err := WriteTerminationLog(e.opts.TerminationLog, digest); err != nil {
		return nil, err
	}

	return &BuildResult{
		Digest:       digest,
		Destinations: slices.Clone(e.opts.Destinations),
		FastPath:     allFast,
	}, nil
}

type buildSession struct {
	exec            *Executor
	plan            *PlannedDockerfile
	shlex           *shell.Lex
	stageImages     map[int]v1.Image
	stageByName     map[string]int
	stageRootfs     map[int]string
	stageMeta       map[int]*MetaStore
	extRootfs       map[string]string
	extMeta         map[string]*MetaStore
	layerSeq        int
	stickyNoSeccomp bool
	now             time.Time
}

func (s *buildSession) nextLayerPath(prefix string) string {
	s.layerSeq++
	return filepath.Join(s.exec.opts.WorkDir, "layers", fmt.Sprintf("%s-%04d.tar", prefix, s.layerSeq))
}

type stageState struct {
	index          int
	mode           StageExecMode
	img            v1.Image
	cfg            *v1.ConfigFile
	env            []string
	args           map[string]string
	shellCmd       []string
	rootfs         string
	ms             *MetaStore
	fastBuilder    *fastLayerBuilder
	emptyHistories []v1.History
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
	cf := cloneConfigFile(origCF, s.exec.opts.Platform, ps.IsScratch, s.now)

	shellCmd := slices.Clone(cf.Config.Shell)
	if len(shellCmd) == 0 {
		shellCmd = []string{"/bin/sh", "-c"}
	}

	st := &stageState{
		index:    ps.Index,
		mode:     ps.Mode,
		img:      baseImg,
		cfg:      cf,
		env:      slices.Clone(cf.Config.Env),
		args:     make(map[string]string),
		shellCmd: shellCmd,
	}

	if ps.Mode == ModeFast {
		st.fastBuilder = newFastLayerBuilder(s.now)
	} else {
		rootfs := filepath.Join(s.exec.opts.WorkDir, "stages", strconv.Itoa(ps.Index), "rootfs")
		ms := NewMetaStore()
		if !ps.IsScratch {
			if err := UnpackImageToDir(baseImg, rootfs, ms); err != nil {
				return nil, fmt.Errorf("unpack base image: %w", err)
			}
		} else if err := os.MkdirAll(rootfs, defaultDirPerm); err != nil {
			return nil, fmt.Errorf("create scratch rootfs: %w", err)
		}
		if err := ensureInitialRootfsDirs(rootfs, cf.Config.WorkingDir, ms, s.now); err != nil {
			return nil, err
		}
		st.rootfs = rootfs
		st.ms = ms
	}

	for _, rawCmd := range ps.Commands {
		if err := s.applyCommand(ctx, st, rawCmd); err != nil {
			return nil, err
		}
	}

	if st.mode == ModeFast {
		layerPath := s.nextLayerPath(fmt.Sprintf("fast-stage-%d", ps.Index))
		hasLayer, err := st.fastBuilder.WriteTar(layerPath)
		if err != nil {
			return nil, err
		}
		if hasLayer {
			if err := s.appendTarLayer(st, layerPath, "imgbuild fast layer"); err != nil {
				return nil, err
			}
		}
	}

	finalImg, err := applyStageConfig(st.img, st.cfg, st.env, st.emptyHistories, s.now)
	if err != nil {
		return nil, fmt.Errorf("update stage config: %w", err)
	}
	st.img = finalImg

	if s.plan.NeedCopyFrom[ps.Index] {
		if st.mode == ModeFast {
			rootfs := filepath.Join(s.exec.opts.WorkDir, "stages", strconv.Itoa(ps.Index), "rootfs")
			ms := NewMetaStore()
			if err := UnpackImageToDir(st.img, rootfs, ms); err != nil {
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
	case *instructions.WorkdirCommand:
		return s.applyWorkdirCommand(st, cmd, expander)
	case *instructions.CopyCommand:
		return s.applyCopyCommand(ctx, st, cmd, expander)
	case *instructions.AddCommand:
		return s.applyAddCommand(ctx, st, cmd, expander)
	case *instructions.RunCommand:
		return s.applyRunCommand(ctx, st, cmd)
	default:
		return fmt.Errorf("unsupported Dockerfile instruction %q", rawCmd.Name())
	}
}

func (s *buildSession) applyArgCommand(
	st *stageState,
	cmd *instructions.ArgCommand,
	expander instructions.SingleWordExpander,
) error {
	for _, kv := range cmd.Args {
		if kv.Value != nil {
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
	for _, rawVol := range cmd.Volumes {
		vol := path.Clean(rawVol)
		if vol == "" || vol == "." {
			continue
		}
		st.cfg.Config.Volumes[vol] = struct{}{}
		rel := strings.TrimPrefix(vol, "/")
		if rel != "" {
			if st.mode == ModeFast {
				if err := st.fastBuilder.EnsureDir(rel, 0, 0, defaultDirPerm, false); err != nil {
					return err
				}
			} else {
				if err := s.ensureDirWithDiff(st, rel, "VOLUME "+vol); err != nil {
					return err
				}
			}
		}
	}
	st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, "VOLUME"))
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
	if st.mode == ModeFast {
		if err := st.fastBuilder.EnsureDir(rel, 0, 0, defaultDirPerm, false); err != nil {
			return err
		}
		st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, "WORKDIR "+nextWD))
		return nil
	}
	return s.ensureDirWithDiff(st, rel, "WORKDIR "+nextWD)
}

func (s *buildSession) ensureDirWithDiff(st *stageState, rel, createdBy string) error {
	if rel == "" {
		st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, createdBy))
		return nil
	}
	preSnap, err := TakeSnapshot(st.rootfs)
	if err != nil {
		return err
	}
	sink := &rootfsCopySink{rootfs: st.rootfs, ms: st.ms, now: s.now}
	if err := sink.EnsureDir(rel, 0, 0, defaultDirPerm, false); err != nil {
		return err
	}
	return s.commitRootfsDiff(st, preSnap, 0, 0, nil, createdBy)
}

func (s *buildSession) applyCopyCommand(
	ctx context.Context,
	st *stageState,
	cmd *instructions.CopyCommand,
	expander instructions.SingleWordExpander,
) error {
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
		var ferr error
		srcRoot, srcMeta, ferr = s.resolveCopyFromSource(ctx, fromSpec, st.index)
		if ferr != nil {
			return ferr
		}
		respectIgnore = false
	}

	if st.mode == ModeFast {
		return copySourcesToSink(
			cmd.SourcePaths, cmd.DestPath, st.cfg.Config.WorkingDir,
			srcRoot, srcMeta, s.plan, respectIgnore,
			st.fastBuilder, uid, gid, explicitOwner, chmodMode,
		)
	}

	preSnap, err := TakeSnapshot(st.rootfs)
	if err != nil {
		return err
	}
	sink := &rootfsCopySink{rootfs: st.rootfs, ms: st.ms, now: s.now}
	if err := copySourcesToSink(
		cmd.SourcePaths, cmd.DestPath, st.cfg.Config.WorkingDir,
		srcRoot, srcMeta, s.plan, respectIgnore,
		sink, uid, gid, explicitOwner, chmodMode,
	); err != nil {
		return err
	}
	return s.commitRootfsDiff(st, preSnap, uid, gid, nil, "COPY")
}

func (s *buildSession) applyAddCommand(
	ctx context.Context,
	st *stageState,
	cmd *instructions.AddCommand,
	expander instructions.SingleWordExpander,
) error {
	if err := cmd.Expand(expander); err != nil {
		return fmt.Errorf("expand ADD: %w", err)
	}
	uid, gid, explicitOwner, err := s.resolveChown(st, cmd.Chown)
	if err != nil {
		return err
	}
	chmodMode, err := parseChmodMode(cmd.Chmod)
	if err != nil {
		return err
	}

	var sink copySink
	var preSnap map[string]SnapshotEntry
	if st.mode == ModeFast {
		sink = st.fastBuilder
	} else {
		preSnap, err = TakeSnapshot(st.rootfs)
		if err != nil {
			return err
		}
		sink = &rootfsCopySink{rootfs: st.rootfs, ms: st.ms, now: s.now}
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

	if len(urlSources) > 0 {
		if err := s.applyAddURLs(ctx, st, urlSources, cmd, sink, uid, gid, chmodMode); err != nil {
			return err
		}
	}
	if len(localPaths) > 0 {
		if err := s.applyAddLocal(st, localPaths, cmd, sink, uid, gid, explicitOwner, chmodMode); err != nil {
			return err
		}
	}

	if st.mode == ModeFast {
		return nil
	}
	return s.commitRootfsDiff(st, preSnap, uid, gid, nil, "ADD")
}

func (s *buildSession) applyAddURLs(
	ctx context.Context,
	st *stageState,
	urlSources []string,
	cmd *instructions.AddCommand,
	sink copySink,
	uid, gid int,
	chmodMode *int64,
) error {
	destRel, trailingSlash := resolveDestPath(st.cfg.Config.WorkingDir, cmd.DestPath)
	destIsDir := trailingSlash || len(cmd.SourcePaths) > 1 || sink.IsDir(destRel)
	tmpDir := filepath.Join(s.exec.opts.WorkDir, "tmp")

	for _, rawURL := range urlSources {
		tmpPath, fileName, size, err := downloadURLToTemp(ctx, s.exec.opts.HTTPClient, rawURL, tmpDir)
		if err != nil {
			return err
		}
		if st.mode != ModeFast && cmd.Unpack != nil && *cmd.Unpack && isTarArchiveFile(tmpPath) {
			var uPtr, gPtr *int
			if strings.TrimSpace(cmd.Chown) != "" {
				uPtr, gPtr = &uid, &gid
			}
			err = extractArchiveToRootfs(tmpPath, destRel, st.rootfs, st.ms, uPtr, gPtr, chmodMode)
			_ = os.Remove(tmpPath)
			if err != nil {
				return err
			}
			continue
		}

		targetRel := destRel
		if destIsDir {
			if destRel == "" {
				targetRel = fileName
			} else {
				targetRel = destRel + "/" + fileName
			}
		}
		mode := int64(0o600)
		if chmodMode != nil {
			mode = *chmodMode
		}
		if err := sink.WriteFile(targetRel, tmpPath, size, uid, gid, mode, s.now, true); err != nil {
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
) error {
	unpack := cmd.Unpack == nil || *cmd.Unpack
	var plainSrcs []string

	for _, rawSrc := range localPaths {
		matches, err := matchSourcePattern(s.exec.opts.ContextDir, rawSrc, s.plan, true)
		if err != nil {
			return err
		}
		if len(matches) == 0 {
			return fmt.Errorf("ADD source %q matched no files", rawSrc)
		}

		allPlain := true
		if unpack && st.mode != ModeFast {
			for _, m := range matches {
				if !m.info.IsDir() && isTarArchiveFile(m.hostPath) {
					allPlain = false
					break
				}
			}
		}
		if allPlain {
			plainSrcs = append(plainSrcs, rawSrc)
			continue
		}

		destRel, _ := resolveDestPath(st.cfg.Config.WorkingDir, cmd.DestPath)
		var uPtr, gPtr *int
		if explicitOwner {
			uPtr, gPtr = &uid, &gid
		}
		for _, m := range matches {
			if !m.info.IsDir() && isTarArchiveFile(m.hostPath) {
				err := extractArchiveToRootfs(
					m.hostPath, destRel, st.rootfs, st.ms, uPtr, gPtr, chmodMode,
				)
				if err != nil {
					return err
				}
				continue
			}
			if err := copySourcesToSink(
				[]string{m.relPath}, cmd.DestPath, st.cfg.Config.WorkingDir,
				s.exec.opts.ContextDir, nil, s.plan, true,
				sink, uid, gid, explicitOwner, chmodMode,
			); err != nil {
				return err
			}
		}
	}

	if len(plainSrcs) > 0 {
		return copySourcesToSink(
			plainSrcs, cmd.DestPath, st.cfg.Config.WorkingDir,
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
) error {
	uid, gid, homeDir, err := ResolveUser(st.cfg.Config.User, st.rootfs)
	if err != nil {
		return fmt.Errorf("resolve USER %q for RUN: %w", st.cfg.Config.User, err)
	}
	workDir := st.cfg.Config.WorkingDir
	if workDir == "" {
		workDir = "/"
	}
	if err := ensureInitialRootfsDirs(st.rootfs, workDir, st.ms, s.now); err != nil {
		return err
	}

	preSnap, err := TakeSnapshot(st.rootfs)
	if err != nil {
		return err
	}
	restore, excludeUnchanged, err := PrepareBindTargets(st.rootfs)
	if err != nil {
		return err
	}

	runCmd := resolveCmdLine(st.shellCmd, cmd.ShellDependantCmdLine)
	spec := PRootExecSpec{
		PRootBin: s.exec.opts.PRootBin,
		Rootfs:   st.rootfs,
		UID:      uid,
		GID:      gid,
		WorkDir:  workDir,
		Command:  runCmd,
		Stdout:   s.exec.opts.Stdout,
		Stderr:   s.exec.opts.Stderr,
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
	restore()
	if runErr != nil {
		return fmt.Errorf("RUN %s: %w", strings.Join(runCmd, " "), runErr)
	}

	return s.commitRootfsDiff(st, preSnap, uid, gid, excludeUnchanged, "RUN "+strings.Join(runCmd, " "))
}

func (s *buildSession) commitRootfsDiff(
	st *stageState,
	preSnap map[string]SnapshotEntry,
	uid, gid int,
	excludeUnchanged map[string]bool,
	createdBy string,
) error {
	postSnap, err := TakeSnapshot(st.rootfs)
	if err != nil {
		return err
	}
	layerPath := s.nextLayerPath(fmt.Sprintf("stage-%d", st.index))
	hasChanges, err := BuildDiffLayer(st.rootfs, preSnap, postSnap, st.ms, uid, gid, excludeUnchanged, layerPath)
	if err != nil {
		return err
	}
	if err := NormalizeRootfsPerms(st.rootfs); err != nil {
		return fmt.Errorf("normalize rootfs permissions: %w", err)
	}
	if !hasChanges {
		st.emptyHistories = append(st.emptyHistories, emptyHistory(s.now, createdBy))
		return nil
	}
	return s.appendTarLayer(st, layerPath, createdBy)
}

func (s *buildSession) appendTarLayer(st *stageState, layerPath, createdBy string) error {
	opener := func() (io.ReadCloser, error) {
		return os.Open(layerPath)
	}
	layer, err := tarball.LayerFromOpener(opener, tarball.WithCompressedCaching)
	if err != nil {
		return fmt.Errorf("create layer from %q: %w", layerPath, err)
	}
	nextImg, err := mutate.Append(st.img, mutate.Addendum{
		Layer: layer,
		History: v1.History{
			Created:   v1.Time{Time: s.now},
			CreatedBy: createdBy,
		},
	})
	if err != nil {
		return fmt.Errorf("append layer %q: %w", layerPath, err)
	}
	st.img = nextImg
	return nil
}

func (s *buildSession) resolveChown(st *stageState, spec string) (uid, gid int, explicit bool, err error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return 0, 0, false, nil
	}
	if st.mode == ModeFast {
		uid, gid, err = ResolveChownFromImage(trimmed, st.img)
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
	if idx, ok := resolveStageRef(fromSpec, curStageIdx, s.stageByName); ok {
		rootfs, ok := s.stageRootfs[idx]
		if !ok {
			return "", nil, fmt.Errorf("COPY --from=%q stage %d rootfs was not materialized", fromSpec, idx)
		}
		return rootfs, s.stageMeta[idx], nil
	}

	if rootfs, ok := s.extRootfs[fromSpec]; ok {
		return rootfs, s.extMeta[fromSpec], nil
	}

	extImg, err := s.exec.reg.Pull(ctx, fromSpec)
	if err != nil {
		return "", nil, fmt.Errorf("pull COPY --from=%q image: %w", fromSpec, err)
	}
	extDir := filepath.Join(s.exec.opts.WorkDir, "external", strconv.Itoa(len(s.extRootfs)), "rootfs")
	extMS := NewMetaStore()
	if err := UnpackImageToDir(extImg, extDir, extMS); err != nil {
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
