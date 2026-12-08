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
//
// It has three subcommands that run as separate containers of one build pod:
//
//	clone  fetches the git build context without credentials
//	build  executes the Dockerfile and writes an OCI image layout, never pushing
//	push   validates the OCI image layout and pushes it to every destination
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/scclabs/imgbuild/pkg/executor"
	"github.com/scclabs/imgbuild/pkg/netguard"
)

const usage = `Usage: imgbuild-executor <clone|build|push> [flags]

  clone  Shallow-clone one revision of an https git repository
  build  Build a Dockerfile into an OCI image layout
  push   Push an OCI image layout to registries

Run "imgbuild-executor <command> -h" for the flags of a command.
`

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

// networkFlags are the network policy flags shared by every subcommand.
type networkFlags struct {
	allowHosts stringList
	allowCIDRs stringList
}

func (n *networkFlags) register(fs *flag.FlagSet) {
	fs.Var(&n.allowHosts, "allow-host", "Host that may resolve to a private address (repeatable)")
	fs.Var(&n.allowCIDRs, "allow-cidr", "CIDR that is always reachable (repeatable)")
}

// registryFlags are the registry flags shared by build and push.
type registryFlags struct {
	networkFlags
	insecure stringList
	mirrors  stringList
	authDirs stringList
}

func (r *registryFlags) register(fs *flag.FlagSet) {
	r.networkFlags.register(fs)
	fs.Var(&r.insecure, "insecure-registry",
		"Registry host[:port] reached over HTTP or unverified TLS (repeatable)")
	fs.Var(&r.mirrors, "registry-mirror",
		"Pull-only registry mirror as <host>=<mirror> with upstream fallback (repeatable)")
	fs.Var(&r.authDirs, "auth-dir",
		"Directory with dockerconfigjson files; later directories override earlier ones (repeatable)")
}

func (r *registryFlags) options() (executor.RegistryOptions, error) {
	cidrs, err := netguard.ParseCIDRs(r.allowCIDRs)
	if err != nil {
		return executor.RegistryOptions{}, err
	}
	mirrors := make(map[string]string, len(r.mirrors))
	for _, entry := range r.mirrors {
		host, mirror, ok := strings.Cut(entry, "=")
		host = strings.TrimSpace(host)
		mirror = strings.TrimSpace(mirror)
		if !ok || host == "" || mirror == "" {
			return executor.RegistryOptions{}, fmt.Errorf("invalid --registry-mirror %q: expected <host>=<mirror>", entry)
		}
		mirrors[host] = mirror
	}
	return executor.RegistryOptions{
		InsecureRegistries: r.insecure,
		RegistryMirrors:    mirrors,
		AuthDirs:           r.authDirs,
		AllowedHosts:       r.allowHosts,
		AllowedCIDRs:       cidrs,
	}, nil
}

func newFlagSet(name string) *flag.FlagSet {
	return flag.NewFlagSet("imgbuild-executor "+name, flag.ContinueOnError)
}

func parseClone(args []string) (executor.CloneOptions, error) {
	fs := newFlagSet("clone")
	var (
		o   executor.CloneOptions
		net networkFlags
	)
	fs.StringVar(&o.URL, "url", "", "https git repository URL (required)")
	fs.StringVar(&o.Revision, "revision", "HEAD", "Branch, tag or commit to fetch")
	fs.StringVar(&o.Dest, "dest", "", "Directory to clone into (required)")
	net.register(fs)
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if strings.TrimSpace(o.URL) == "" || strings.TrimSpace(o.Dest) == "" {
		return o, errors.New("--url and --dest are required")
	}
	cidrs, err := netguard.ParseCIDRs(net.allowCIDRs)
	if err != nil {
		return o, err
	}
	o.AllowedHosts = net.allowHosts
	o.AllowedCIDRs = cidrs
	return o, nil
}

func parseBuild(args []string) (executor.Options, error) {
	fs := newFlagSet("build")
	var (
		o              executor.Options
		reg            registryFlags
		buildArgs      stringList
		prootNoSeccomp = prootNoSeccompFlag(executor.PRootNoSeccompAuto)
	)
	fs.StringVar(&o.ContextDir, "context", "", "Build context directory (required)")
	fs.StringVar(&o.DockerfilePath, "dockerfile", "", "Full path to Dockerfile (required)")
	fs.StringVar(&o.OCILayout, "oci-layout", executor.DefaultOCILayout, "OCI image layout directory to write")
	fs.StringVar(&o.WorkDir, "workdir", executor.DefaultWorkDir,
		"Scratch directory for unpacking rootfs and layers")
	reg.register(fs)
	fs.Var(&buildArgs, "build-arg", "Build argument K=V; a bare K reads the environment (repeatable)")
	fs.StringVar(&o.CacheDir, "cache-dir", "", "Directory caching pulled layers")
	fs.Int64Var(&o.MaxDownloadBytes, "max-download-bytes", executor.DefaultMaxDownloadBytes,
		"Maximum size of one ADD <url> download")
	fs.DurationVar(&o.DownloadTimeout, "download-timeout", executor.DefaultDownloadTimeout,
		"Timeout of one ADD <url> download")
	fs.Int64Var(&o.Limits.MaxFileBytes, "max-file-bytes", executor.DefaultMaxFileBytes,
		"Maximum size of one file extracted from a layer or archive")
	fs.Int64Var(&o.Limits.MaxLayerBytes, "max-layer-bytes", executor.DefaultMaxLayerBytes,
		"Maximum bytes extracted from one layer or archive")
	fs.IntVar(&o.Limits.MaxLayerEntries, "max-layer-entries", executor.DefaultMaxLayerEntries,
		"Maximum entries extracted from one layer or archive")
	fs.StringVar(&o.PRootBin, "proot-bin", executor.DefaultPRootBin, "Path or name of proot binary")
	fs.Var(&prootNoSeccomp, "proot-no-seccomp", "Control PROOT_NO_SECCOMP fallback: auto, true, or false")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	ro, err := reg.options()
	if err != nil {
		return o, err
	}
	ro.CacheDir = o.CacheDir
	o.RegistryOptions = ro
	o.PRootNoSeccomp = string(prootNoSeccomp)
	if len(buildArgs) > 0 {
		o.BuildArgs = make(map[string]string, len(buildArgs))
		for _, kv := range buildArgs {
			k, v, ok := strings.Cut(kv, "=")
			k = strings.TrimSpace(k)
			if k == "" {
				return o, fmt.Errorf("invalid --build-arg %q: expected K=V or K", kv)
			}
			if !ok {
				env, set := os.LookupEnv(k)
				if !set {
					continue
				}
				v = env
			}
			o.BuildArgs[k] = v
		}
	}
	if err := o.Validate(); err != nil {
		return o, err
	}
	return o, nil
}

func parsePush(args []string) (executor.PushOptions, error) {
	fs := newFlagSet("push")
	var (
		o         executor.PushOptions
		reg       registryFlags
		dst       stringList
		pullAuths stringList
	)
	fs.StringVar(&o.OCILayout, "oci-layout", executor.DefaultOCILayout, "OCI image layout directory to push")
	fs.Var(&dst, "destination", "Full OCI image reference to push (repeatable, >=1 required)")
	fs.StringVar(&o.TerminationLog, "termination-log", executor.DefaultTerminationLog,
		"Path to write the pushed manifest digest on success")
	fs.Var(&pullAuths, "pull-auth-dir",
		"Directory with pull-only dockerconfigjson files for remote base layers (repeatable)")
	reg.register(fs)
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	ro, err := reg.options()
	if err != nil {
		return o, err
	}
	o.RegistryOptions = ro
	o.PullAuthDirs = pullAuths
	o.Destinations = dst
	if err := o.Validate(); err != nil {
		return o, err
	}
	return o, nil
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("missing subcommand; %s", strings.TrimSpace(usage))
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "clone":
		o, err := parseClone(rest)
		if err != nil {
			return err
		}
		if err := executor.Clone(ctx, o); err != nil {
			return err
		}
		log.Printf("Cloned repository url=%s revision=%s dest=%s", o.URL, o.Revision, o.Dest)
		return nil
	case "build":
		o, err := parseBuild(rest)
		if err != nil {
			return err
		}
		e, err := executor.New(o)
		if err != nil {
			return err
		}
		_, err = e.Build(ctx)
		return err
	case "push":
		o, err := parsePush(rest)
		if err != nil {
			return err
		}
		_, err = executor.Push(ctx, o)
		return err
	case "-h", "--help", "help":
		fmt.Fprint(os.Stderr, usage)
		return nil
	default:
		return fmt.Errorf("unknown subcommand %q; %s", cmd, strings.TrimSpace(usage))
	}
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
