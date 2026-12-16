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
// It has isolated subcommands that run as separate containers of one build pod:
//
//	clone          fetches the git build context (optionally with git-only credentials)
//	fetch-archive  downloads and extracts a SHA-256 verified HTTPS tar/tar.gz/zip context
//	build          executes the Dockerfile and writes an OCI image layout, never pushing
//	push           validates the OCI image layout and pushes it to every destination
//	copy           imports an existing OCI image (or index) directly across registries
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

const usage = `Usage: imgbuild-executor <clone|fetch-archive|build|push|copy> [flags]

  clone          Clone one revision of an https git repository
  fetch-archive  Download and extract a SHA-256 verified https archive (tar/tar.gz/zip)
  build          Build a Dockerfile into an OCI image layout
  push           Push an OCI image layout to registries
  copy           Import an existing OCI image or index directly across registries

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
	allowHosts     stringList
	allowCIDRs     stringList
	caFile         string
	httpProxy      string
	httpsProxy     string
	noProxy        string
	proxyStrictDNS bool
}

func (n *networkFlags) register(fs *flag.FlagSet) {
	fs.Var(&n.allowHosts, "allow-host", "Host that may resolve to a private address (repeatable)")
	fs.Var(&n.allowCIDRs, "allow-cidr", "CIDR that is always reachable (repeatable)")
	fs.StringVar(&n.caFile, "ca-file", "", "Optional PEM CA certificate bundle path")
	fs.StringVar(&n.httpProxy, "http-proxy", "", "Optional HTTP proxy URL")
	fs.StringVar(&n.httpsProxy, "https-proxy", "", "Optional HTTPS proxy URL")
	fs.StringVar(&n.noProxy, "no-proxy", "", "Optional comma-separated NO_PROXY list")
	fs.BoolVar(&n.proxyStrictDNS, "proxy-strict-dns", false,
		"Fail closed if target DNS resolution fails before forwarding through an outbound proxy")
}

// registryFlags are the registry flags shared by build, push, and copy.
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
		CAFile:             r.caFile,
		HTTPProxy:          r.httpProxy,
		HTTPSProxy:         r.httpsProxy,
		NoProxy:            r.noProxy,
		StrictProxyDNS:     r.proxyStrictDNS,
	}, nil
}

func newFlagSet(name string) *flag.FlagSet {
	return flag.NewFlagSet("imgbuild-executor "+name, flag.ContinueOnError)
}

func parseKVList(flagName string, raw []string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(raw))
	for _, kv := range raw {
		k, v, ok := strings.Cut(kv, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid --%s %q: expected K=V", flagName, kv)
		}
		out[k] = v
	}
	return out, nil
}

func parseClone(args []string) (executor.CloneOptions, error) {
	fs := newFlagSet("clone")
	var (
		o     executor.CloneOptions
		net   networkFlags
		depth = 1
	)
	fs.StringVar(&o.URL, "url", "", "https git repository URL (required)")
	fs.StringVar(&o.Revision, "revision", "HEAD", "Branch, tag or commit to fetch")
	fs.StringVar(&o.Dest, "dest", "", "Directory to clone into (required)")
	fs.StringVar(&o.AuthDir, "auth-dir", "", "Optional read-only directory containing git credentials")
	fs.IntVar(&depth, "depth", 1, "Shallow clone depth (0 fetches full history)")
	fs.BoolVar(&o.Submodules, "submodules", false, "Checkout HTTPS git submodules validated by netguard")
	fs.StringVar(&o.MetaDir, "meta-dir", "", "Optional directory to write commit.txt and source.txt")
	fs.StringVar(&o.TerminationLog, "termination-log", "", "Optional file to write resolved commit SHA")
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
	if depth < 0 {
		return o, fmt.Errorf("invalid --depth %d: must be >= 0", depth)
	}
	if depth == 0 {
		o.FullHistory = true
	} else {
		o.Depth = depth
	}
	cidrs, err := netguard.ParseCIDRs(net.allowCIDRs)
	if err != nil {
		return o, err
	}
	o.AllowedHosts = net.allowHosts
	o.AllowedCIDRs = cidrs
	o.CAFile = net.caFile
	o.HTTPProxy = net.httpProxy
	o.HTTPSProxy = net.httpsProxy
	o.NoProxy = net.noProxy
	o.StrictProxyDNS = net.proxyStrictDNS
	return o, nil
}

func parseFetchArchive(args []string) (executor.ArchiveOptions, error) {
	fs := newFlagSet("fetch-archive")
	var (
		o   executor.ArchiveOptions
		net networkFlags
	)
	fs.StringVar(&o.URL, "url", "", "https tar/tar.gz/zip archive URL (required)")
	fs.StringVar(&o.SHA256, "sha256", "", "Expected lowercase hex SHA-256 digest (required)")
	fs.StringVar(&o.Dest, "dest", "", "Directory to extract into (required)")
	fs.StringVar(&o.AuthDir, "auth-dir", "", "Optional read-only directory containing archive auth credentials")
	fs.IntVar(&o.StripComponents, "strip-components", 0, "Leading path components to strip on extraction")
	fs.StringVar(&o.MetaDir, "meta-dir", "", "Optional directory to write source.txt")
	fs.Int64Var(&o.MaxDownloadBytes, "max-download-bytes", executor.DefaultMaxDownloadBytes,
		"Maximum size of archive download")
	fs.DurationVar(&o.DownloadTimeout, "download-timeout", executor.DefaultDownloadTimeout,
		"Timeout of archive download")
	fs.Int64Var(&o.Limits.MaxFileBytes, "max-file-bytes", executor.DefaultMaxFileBytes,
		"Maximum size of one extracted file")
	fs.Int64Var(&o.Limits.MaxLayerBytes, "max-layer-bytes", executor.DefaultMaxLayerBytes,
		"Maximum total bytes extracted from archive")
	fs.IntVar(&o.Limits.MaxLayerEntries, "max-layer-entries", executor.DefaultMaxLayerEntries,
		"Maximum entries extracted from archive")
	net.register(fs)
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if strings.TrimSpace(o.URL) == "" || strings.TrimSpace(o.SHA256) == "" || strings.TrimSpace(o.Dest) == "" {
		return o, errors.New("--url, --sha256 and --dest are required")
	}
	cidrs, err := netguard.ParseCIDRs(net.allowCIDRs)
	if err != nil {
		return o, err
	}
	o.AllowedHosts = net.allowHosts
	o.AllowedCIDRs = cidrs
	o.CAFile = net.caFile
	o.HTTPProxy = net.httpProxy
	o.HTTPSProxy = net.httpsProxy
	o.NoProxy = net.noProxy
	o.StrictProxyDNS = net.proxyStrictDNS
	return o, nil
}

func parseBuild(args []string) (executor.Options, error) {
	fs := newFlagSet("build")
	var (
		o                 executor.Options
		reg               registryFlags
		buildArgs         stringList
		labels            stringList
		annotations       stringList
		allowedBasePrefix stringList
		secrets           stringList
		runEnvs           stringList
		cacheFrom         stringList
		platformStr       string
		cacheMaxBytes     int64
		prootNoSeccomp    = prootNoSeccompFlag(executor.PRootNoSeccompAuto)
	)
	fs.StringVar(&o.ContextDir, "context", "", "Build context directory (required)")
	fs.StringVar(&o.ContextRoot, "context-root", "", "Optional workspace root bounding --context and --dockerfile")
	fs.StringVar(&o.DockerfilePath, "dockerfile", "", "Full path to Dockerfile (required)")
	fs.StringVar(&o.OCILayout, "oci-layout", executor.DefaultOCILayout, "OCI image layout directory to write")
	fs.StringVar(&o.WorkDir, "workdir", executor.DefaultWorkDir,
		"Scratch directory for unpacking rootfs and layers")
	reg.register(fs)
	fs.Var(&buildArgs, "build-arg", "Build argument K=V; a bare K reads the environment (repeatable)")
	fs.StringVar(&o.Target, "target", "", "Optional multi-stage Dockerfile target stage")
	fs.Var(&labels, "label", "OCI image config label K=V (repeatable)")
	fs.Var(&annotations, "annotation", "OCI image manifest annotation K=V (repeatable)")
	fs.StringVar(&platformStr, "platform", "", "Target OCI platform such as linux/amd64 or linux/arm64")
	fs.Var(&allowedBasePrefix, "allowed-base-image-prefix", "Allowed FROM base image prefix (repeatable)")
	fs.Var(&secrets, "secret", "Read-only build secret binding id=path for RUN --mount=type=secret (repeatable)")
	fs.Var(&runEnvs, "run-env", "Build-time-only RUN environment variable K=V (repeatable)")
	fs.StringVar(&o.LayerCompression, "layer-compression", executor.LayerCompressionGzip,
		"Compression format for built layers: gzip or zstd")
	fs.BoolVar(&o.PreserveBaseUser, "preserve-base-user", false,
		"Restore the final stage's base image USER after stage execution")
	fs.Var(&cacheFrom, "cache-from", "Remote OCI layer cache reference to consult (repeatable)")
	fs.BoolVar(&o.WriteCacheMetadata, "write-cache-metadata", false,
		"Write imgbuild-cache.json into OCI layout for push --cache-to")
	fs.StringVar(&o.MetaDir, "meta-dir", "", "Optional metadata directory written by clone")
	fs.StringVar(&o.CacheDir, "cache-dir", "", "Directory caching pulled layers")
	fs.Int64Var(&cacheMaxBytes, "cache-max-bytes", 0, "Maximum bytes for --cache-dir LRU eviction (0 disables)")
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
	ro.CacheMaxBytes = cacheMaxBytes
	if strings.TrimSpace(platformStr) != "" {
		plat, perr := executor.ParsePlatform(platformStr)
		if perr != nil {
			return o, perr
		}
		ro.Platform = plat
	}
	o.RegistryOptions = ro
	o.PRootNoSeccomp = string(prootNoSeccomp)
	o.AllowedBaseImagePrefixes = allowedBasePrefix
	o.CacheFrom = cacheFrom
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
	if o.Labels, err = parseKVList("label", labels); err != nil {
		return o, err
	}
	if o.Annotations, err = parseKVList("annotation", annotations); err != nil {
		return o, err
	}
	if o.SecretFiles, err = parseKVList("secret", secrets); err != nil {
		return o, err
	}
	if o.RunEnv, err = parseKVList("run-env", runEnvs); err != nil {
		return o, err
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
		"Path to write the pushed manifest result on success")
	fs.StringVar(&o.CacheTo, "cache-to", "", "Optional OCI reference to push layer cache metadata to")
	fs.Int64Var(&o.MaxImageBytes, "max-image-bytes", 0,
		"Optional maximum total compressed image size in bytes (0 disables)")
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

func parseCopy(args []string) (executor.CopyOptions, error) {
	fs := newFlagSet("copy")
	var (
		o                 executor.CopyOptions
		reg               registryFlags
		dst               stringList
		pullAuths         stringList
		allowedBasePrefix stringList
		platformStr       string
	)
	fs.StringVar(&o.Source, "source", "", "Source OCI image reference to import (required)")
	fs.Var(&dst, "destination", "Full OCI image reference to push (repeatable, >=1 required)")
	fs.BoolVar(&o.PreserveAllPlatforms, "preserve-all-platforms", false,
		"Copy a multi-platform OCI Image Index verbatim instead of selecting one platform")
	fs.StringVar(&platformStr, "platform", "", "Target OCI platform such as linux/amd64 or linux/arm64")
	fs.Var(&allowedBasePrefix, "allowed-base-image-prefix", "Allowed source image prefix (repeatable)")
	fs.Int64Var(&o.MaxImageBytes, "max-image-bytes", 0,
		"Optional maximum total compressed image size in bytes (0 disables)")
	fs.StringVar(&o.TerminationLog, "termination-log", executor.DefaultTerminationLog,
		"Path to write the copied image result on success")
	fs.Var(&pullAuths, "pull-auth-dir",
		"Directory with pull-only dockerconfigjson files for Source (repeatable)")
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
	if strings.TrimSpace(platformStr) != "" {
		plat, perr := executor.ParsePlatform(platformStr)
		if perr != nil {
			return o, perr
		}
		ro.Platform = plat
	}
	o.RegistryOptions = ro
	o.PullAuthDirs = pullAuths
	o.Destinations = dst
	o.AllowedBaseImagePrefixes = allowedBasePrefix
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
		log.Printf("Cloned repository url=%s revision=%s dest=%s", netguard.SanitizeSourceURL(o.URL), o.Revision, o.Dest)
		return nil
	case "git-askpass":
		prompt := ""
		if len(rest) > 0 {
			prompt = rest[0]
		}
		return executor.RunGitAskPass(prompt, os.Stdout)
	case "fetch-archive":
		o, err := parseFetchArchive(rest)
		if err != nil {
			return err
		}
		if err := executor.FetchArchive(ctx, o); err != nil {
			return err
		}
		log.Printf("Fetched archive url=%s dest=%s", netguard.SanitizeSourceURL(o.URL), o.Dest)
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
	case "copy":
		o, err := parseCopy(rest)
		if err != nil {
			return err
		}
		_, err = executor.Copy(ctx, o)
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
