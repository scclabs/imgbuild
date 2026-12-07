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

// Command imgbuild-executor executes OCI Dockerfile builds in zero-privilege userspace.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/scclabs/imgbuild/pkg/executor"
)

type stringList []string

func (l *stringList) String() string {
	return strings.Join(*l, ",")
}

func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
}

type prootNoSeccompFlag string

func (f *prootNoSeccompFlag) String() string {
	return string(*f)
}

func (f *prootNoSeccompFlag) Set(v string) error {
	*f = prootNoSeccompFlag(v)
	return nil
}

func (f *prootNoSeccompFlag) IsBoolFlag() bool {
	return true
}

func parseArgs(args []string) (executor.Options, error) {
	fs := flag.NewFlagSet("imgbuild-executor", flag.ContinueOnError)

	var (
		contextDir       string
		dockerfilePath   string
		destinations     stringList
		workDir          string
		terminationLog   string
		registryInsecure bool
		registryMirrors  stringList
		prootBin         string
		prootNoSeccomp   = prootNoSeccompFlag(executor.PRootNoSeccompAuto)
	)

	fs.StringVar(&contextDir, "context", "", "Build context directory (required)")
	fs.StringVar(&dockerfilePath, "dockerfile", "", "Full path to Dockerfile (required)")
	fs.Var(&destinations, "destination", "Full OCI image reference to push (repeatable, >=1 required)")
	fs.StringVar(&workDir, "workdir", executor.DefaultWorkDir,
		"Scratch directory for unpacking rootfs and layers")
	fs.StringVar(&terminationLog, "termination-log", executor.DefaultTerminationLog,
		"Path to write the pushed manifest digest on success")
	fs.BoolVar(&registryInsecure, "registry-insecure", false,
		"Allow HTTP or insecure TLS when communicating with destination registry")
	fs.Var(&registryMirrors, "registry-mirror",
		"Pull-only registry mirror as <host>=<mirror> with upstream fallback (repeatable)")
	fs.StringVar(&prootBin, "proot-bin", executor.DefaultPRootBin, "Path or name of proot binary")
	fs.Var(&prootNoSeccomp, "proot-no-seccomp",
		"Control PROOT_NO_SECCOMP fallback: auto, true, or false")

	if err := fs.Parse(args); err != nil {
		return executor.Options{}, err
	}

	mirrors := make(map[string]string, len(registryMirrors))
	for _, entry := range registryMirrors {
		host, mirror, ok := strings.Cut(entry, "=")
		host = strings.TrimSpace(host)
		mirror = strings.TrimSpace(mirror)
		if !ok || host == "" || mirror == "" {
			return executor.Options{}, fmt.Errorf("invalid --registry-mirror %q: expected <host>=<mirror>", entry)
		}
		mirrors[host] = mirror
	}

	opts := executor.Options{
		ContextDir:       contextDir,
		DockerfilePath:   dockerfilePath,
		Destinations:     destinations,
		WorkDir:          workDir,
		TerminationLog:   terminationLog,
		RegistryInsecure: registryInsecure,
		RegistryMirrors:  mirrors,
		PRootBin:         prootBin,
		PRootNoSeccomp:   string(prootNoSeccomp),
	}
	if err := opts.Validate(); err != nil {
		return executor.Options{}, err
	}
	return opts, nil
}

func run(ctx context.Context, args []string) error {
	opts, err := parseArgs(args)
	if err != nil {
		return err
	}
	exec, err := executor.New(opts)
	if err != nil {
		return err
	}
	res, err := exec.Run(ctx)
	if err != nil {
		return err
	}
	log.Printf("Build succeeded digest=%s fastPath=%t destinations=%s",
		res.Digest, res.FastPath, strings.Join(res.Destinations, ","))
	return nil
}

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	if err := run(ctx, os.Args[1:]); err != nil {
		log.Printf("Executor failed: %v", err)
		os.Exit(1)
	}
}
