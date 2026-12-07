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

// Package executor implements a zero-privilege userspace OCI Dockerfile builder.
package executor

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

const (
	// DefaultWorkDir is the default scratch directory for unpacking layers and stages.
	DefaultWorkDir = "/workspace/work"
	// DefaultTerminationLog is the Kubernetes termination message file path.
	DefaultTerminationLog = "/dev/termination-log"
	// DefaultPRootBin is the default proot binary name resolved via PATH.
	DefaultPRootBin = "proot"
	// DefaultPATH is the default PATH supplied to RUN child processes when unset in image ENV.
	DefaultPATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

	// PRootNoSeccompAuto probes/falls back to PROOT_NO_SECCOMP=1 when seccomp errors occur.
	PRootNoSeccompAuto = "auto"
	// PRootNoSeccompAlways forces PROOT_NO_SECCOMP=1 on every PRoot invocation.
	PRootNoSeccompAlways = "true"
	// PRootNoSeccompNever disables automatic PROOT_NO_SECCOMP=1 fallback.
	PRootNoSeccompNever = "false"
)

// Options configures one Dockerfile build and push execution.
type Options struct {
	ContextDir       string
	DockerfilePath   string
	Destinations     []string
	WorkDir          string
	TerminationLog   string
	RegistryInsecure bool
	RegistryMirrors  map[string]string
	PRootBin         string
	PRootNoSeccomp   string
	Platform         v1.Platform
	HTTPClient       *http.Client
	Logger           func(format string, args ...any)
	Stdout           io.Writer
	Stderr           io.Writer
}

// BuildResult summarizes a completed build and push.
type BuildResult struct {
	Digest       string
	Destinations []string
	FastPath     bool
}

// Validate normalizes defaults and checks required fields.
func (o *Options) Validate() error {
	if strings.TrimSpace(o.ContextDir) == "" {
		return fmt.Errorf("context directory is required")
	}
	absCtx, err := filepath.Abs(o.ContextDir)
	if err != nil {
		return fmt.Errorf("resolve context directory %q: %w", o.ContextDir, err)
	}
	o.ContextDir = absCtx

	if strings.TrimSpace(o.DockerfilePath) == "" {
		return fmt.Errorf("dockerfile path is required")
	}
	absDF, err := filepath.Abs(o.DockerfilePath)
	if err != nil {
		return fmt.Errorf("resolve dockerfile path %q: %w", o.DockerfilePath, err)
	}
	o.DockerfilePath = absDF

	if len(o.Destinations) == 0 {
		return fmt.Errorf("at least one destination reference is required")
	}
	for _, dst := range o.Destinations {
		if strings.TrimSpace(dst) == "" {
			return fmt.Errorf("destination reference must not be empty")
		}
	}

	if strings.TrimSpace(o.WorkDir) == "" {
		o.WorkDir = DefaultWorkDir
	}
	absWork, err := filepath.Abs(o.WorkDir)
	if err != nil {
		return fmt.Errorf("resolve workdir %q: %w", o.WorkDir, err)
	}
	o.WorkDir = absWork

	if strings.TrimSpace(o.TerminationLog) == "" {
		o.TerminationLog = DefaultTerminationLog
	}
	if strings.TrimSpace(o.PRootBin) == "" {
		o.PRootBin = DefaultPRootBin
	}
	switch strings.ToLower(strings.TrimSpace(o.PRootNoSeccomp)) {
	case "", PRootNoSeccompAuto:
		o.PRootNoSeccomp = PRootNoSeccompAuto
	case PRootNoSeccompAlways, "1", "yes":
		o.PRootNoSeccomp = PRootNoSeccompAlways
	case PRootNoSeccompNever, "0", "no":
		o.PRootNoSeccomp = PRootNoSeccompNever
	default:
		return fmt.Errorf("invalid proot-no-seccomp value %q (want auto, true, or false)", o.PRootNoSeccomp)
	}

	if o.Platform.OS == "" {
		o.Platform.OS = runtime.GOOS
	}
	if o.Platform.Architecture == "" {
		o.Platform.Architecture = runtime.GOARCH
	}
	if o.Logger == nil {
		o.Logger = log.Printf
	}
	if o.Stdout == nil {
		o.Stdout = os.Stdout
	}
	if o.Stderr == nil {
		o.Stderr = os.Stderr
	}
	if o.HTTPClient == nil {
		o.HTTPClient = http.DefaultClient
	}
	return nil
}
