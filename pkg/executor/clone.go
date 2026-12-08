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
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/scclabs/imgbuild/pkg/netguard"
)

const (
	// DefaultGitBin is the git binary resolved via PATH.
	DefaultGitBin = "git"
	// DefaultFetchAttempts is how many times a fetch is tried, since networks
	// on the way to public Git hosts often drop connections.
	DefaultFetchAttempts = 3
	// DefaultFetchRetryDelay is the wait before the second fetch, doubled for
	// every further attempt.
	DefaultFetchRetryDelay = 2 * time.Second
)

// CloneOptions configures a shallow clone of one revision of a git repository.
type CloneOptions struct {
	// URL is the https repository URL; credentials in the URL are rejected.
	URL string
	// Revision is a branch, tag or commit; empty means HEAD.
	Revision string
	// Dest is the directory to clone into.
	Dest string
	// AllowedHosts may resolve to private addresses.
	AllowedHosts []string
	// AllowedCIDRs are always reachable.
	AllowedCIDRs []netip.Prefix
	// AllowLoopback permits loopback destinations. Only tests set it.
	AllowLoopback bool
	// Resolver overrides DNS resolution. Only tests set it.
	Resolver *net.Resolver
	// GitBin is the git binary; empty uses DefaultGitBin.
	GitBin string
	// FetchAttempts is how many times the fetch is tried; 0 uses DefaultFetchAttempts.
	FetchAttempts int
	// FetchRetryDelay is the first wait between fetches; 0 uses DefaultFetchRetryDelay.
	FetchRetryDelay time.Duration
	Stdout          io.Writer
	Stderr          io.Writer
}

// cloneTarget is a validated clone URL with the address git must connect to.
type cloneTarget struct {
	url  *url.URL
	host string
	port string
	ip   netip.Addr
}

// resolveCloneTarget validates the URL and pins its host to one address the
// network policy allows, so a DNS answer cannot change between the check and
// the connection made by git.
func resolveCloneTarget(ctx context.Context, o CloneOptions) (*cloneTarget, error) {
	u, err := url.Parse(strings.TrimSpace(o.URL))
	if err != nil {
		return nil, fmt.Errorf("parse git url: %w", err)
	}
	if u.Scheme != "https" {
		return nil, fmt.Errorf("git url must use https, got scheme %q", u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("git url must not contain credentials")
	}
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("git url %q has no host", o.URL)
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	policy := &netguard.Policy{
		AllowedHosts:  o.AllowedHosts,
		AllowedCIDRs:  o.AllowedCIDRs,
		AllowLoopback: o.AllowLoopback,
		Resolver:      o.Resolver,
	}
	ip, err := policy.Resolve(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("git url %q is not reachable under the network policy: %w", o.URL, err)
	}
	return &cloneTarget{url: u, host: host, port: port, ip: ip}, nil
}

// curlResolve is the http.curloptResolve value pinning host:port to the address.
func (t *cloneTarget) curlResolve() string {
	ip := t.ip.String()
	if t.ip.Is6() {
		ip = "[" + ip + "]"
	}
	return t.host + ":" + t.port + ":" + ip
}

// gitConfigArgs are the -c options of every git invocation of a clone.
func (t *cloneTarget) gitConfigArgs() []string {
	return []string{
		"-c", "http.curloptResolve=" + t.curlResolve(),
		"-c", "http.followRedirects=false",
		"-c", "protocol.allow=never",
		"-c", "protocol.https.allow=always",
		"-c", "safe.directory=*",
	}
}

// Clone fetches one revision of a git repository with depth 1 into Dest. Git
// runs without a shell, only over https, without redirects or submodules, and
// connects only to the address the network policy approved.
func Clone(ctx context.Context, o CloneOptions) error {
	if strings.TrimSpace(o.Dest) == "" {
		return fmt.Errorf("clone destination is required")
	}
	rev := strings.TrimSpace(o.Revision)
	if rev == "" {
		rev = "HEAD"
	}
	if strings.HasPrefix(rev, "-") {
		return fmt.Errorf("invalid git revision %q", rev)
	}
	gitBin := o.GitBin
	if gitBin == "" {
		gitBin = DefaultGitBin
	}
	if o.Stdout == nil {
		o.Stdout = os.Stdout
	}
	if o.Stderr == nil {
		o.Stderr = os.Stderr
	}
	target, err := resolveCloneTarget(ctx, o)
	if err != nil {
		return err
	}

	home := os.Getenv("TMPDIR")
	if home == "" {
		home = "/tmp"
	}
	env := []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=https",
		"GIT_CONFIG_NOSYSTEM=1",
		"HOME=" + home,
		"PATH=" + os.Getenv("PATH"),
	}
	cfg := target.gitConfigArgs()
	run := func(name string, args ...string) error {
		cmd := exec.CommandContext(ctx, gitBin, append(append([]string{}, cfg...), args...)...)
		cmd.Env = env
		cmd.Stdout = o.Stdout
		cmd.Stderr = o.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("git %s: %w", name, err)
		}
		return nil
	}
	if err := run("init", "init", "-q", o.Dest); err != nil {
		return err
	}
	attempts, delay := o.FetchAttempts, o.FetchRetryDelay
	if attempts <= 0 {
		attempts = DefaultFetchAttempts
	}
	if delay <= 0 {
		delay = DefaultFetchRetryDelay
	}
	for attempt := 1; ; attempt++ {
		err = run("fetch", "-C", o.Dest, "fetch", "-q", "--depth", "1", "--no-recurse-submodules", "--",
			target.url.String(), rev)
		if err == nil {
			break
		}
		if attempt >= attempts {
			return fmt.Errorf("%w (after %d attempts)", err, attempts)
		}
		_, _ = fmt.Fprintf(o.Stderr, "Retrying the git fetch in %s, attempt %d of %d failed: %v\n",
			delay, attempt, attempts, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay *= 2
	}
	if err := run("checkout", "-C", o.Dest, "checkout", "-q", "FETCH_HEAD"); err != nil {
		return err
	}
	return nil
}
