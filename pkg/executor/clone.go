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
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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

	// GitAuthDirEnv passes the read-only git credential directory to the git-askpass helper.
	GitAuthDirEnv = "IMGBUILD_GIT_AUTH_DIR"

	// MetaCommitFile stores the resolved Git commit SHA in MetaDir.
	MetaCommitFile = "commit.txt"
	// MetaSourceFile stores the sanitized source URL in MetaDir.
	MetaSourceFile = "source.txt"
)

// CloneOptions configures a clone of one revision of a git repository.
type CloneOptions struct {
	// URL is the https repository URL; credentials in the URL are rejected.
	URL string
	// Revision is a branch, tag or commit; empty means HEAD.
	Revision string
	// Dest is the directory to clone into.
	Dest string
	// AuthDir optionally points to a read-only directory containing git credentials
	// (username + password or token). Never mounted into build or push containers.
	AuthDir string
	// Depth controls shallow fetch depth; 0 uses default depth 1 unless FullHistory is true.
	Depth int
	// FullHistory fetches complete git history without --depth.
	FullHistory bool
	// Submodules enables recursive HTTPS-only submodule checkout validated by netguard.
	Submodules bool
	// CAFile optionally points to a PEM CA bundle trusted by git.
	CAFile string
	// HTTPProxy, HTTPSProxy, and NoProxy optionally configure git's HTTPS proxy.
	HTTPProxy      string
	HTTPSProxy     string
	NoProxy        string
	StrictProxyDNS bool
	// MetaDir optionally receives commit.txt and source.txt metadata after checkout.
	MetaDir string
	// TerminationLog optionally receives the resolved 40-char commit SHA on success.
	TerminationLog string
	// SelfBin overrides the executor binary used for GIT_ASKPASS (defaults to os.Executable).
	SelfBin string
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
	url      *url.URL
	host     string
	port     string
	ip       netip.Addr
	proxyURL string
}

func (o CloneOptions) policy() *netguard.Policy {
	return &netguard.Policy{
		AllowedHosts:   o.AllowedHosts,
		AllowedCIDRs:   o.AllowedCIDRs,
		AllowLoopback:  o.AllowLoopback,
		Resolver:       o.Resolver,
		HTTPProxy:      o.HTTPProxy,
		HTTPSProxy:     o.HTTPSProxy,
		NoProxy:        o.NoProxy,
		StrictProxyDNS: o.StrictProxyDNS,
	}
}

// resolveCloneTarget validates the URL and pins its host to one address the
// network policy allows, so a DNS answer cannot change between the check and
// the connection made by git.
func resolveCloneTarget(ctx context.Context, o CloneOptions) (*cloneTarget, error) {
	return resolveHTTPSURL(ctx, o.URL, o.policy())
}

func hasURLControlOrSpace(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func resolveHTTPSURL(ctx context.Context, rawURL string, policy *netguard.Policy) (*cloneTarget, error) {
	trimmed := strings.TrimSpace(rawURL)
	if hasURLControlOrSpace(trimmed) {
		return nil, fmt.Errorf("git url must not contain whitespace or control characters")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("parse git url: %w", err)
	}
	if u.Scheme != schemeHTTPS {
		return nil, fmt.Errorf("git url must use https, got scheme %q", u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("git url must not contain credentials")
	}
	safeURL := netguard.SanitizeSourceURL(u.String())
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("git url %q has no host", safeURL)
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	if err := policy.CheckHost(host); err != nil {
		return nil, fmt.Errorf("git url %q is not reachable under the network policy: %w", safeURL, err)
	}
	if proxyURL, useProxy, perr := resolveProxyForURL(ctx, policy, u); perr != nil {
		return nil, perr
	} else if useProxy {
		return &cloneTarget{url: u, host: host, port: port, proxyURL: proxyURL}, nil
	}
	ip, err := policy.Resolve(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("git url %q is not reachable under the network policy: %w", safeURL, err)
	}
	return &cloneTarget{url: u, host: host, port: port, ip: ip}, nil
}

func resolveProxyForURL(ctx context.Context, policy *netguard.Policy, u *url.URL) (string, bool, error) {
	if strings.TrimSpace(policy.HTTPProxy) == "" && strings.TrimSpace(policy.HTTPSProxy) == "" {
		return "", false, nil
	}
	tr := policy.Transport(false)
	if tr.Proxy == nil {
		return "", false, nil
	}
	req := (&http.Request{URL: u}).WithContext(ctx)
	pu, err := tr.Proxy(req)
	if err != nil {
		return "", false, err
	}
	if pu == nil {
		return "", false, nil
	}
	return pu.String(), true, nil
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
func (t *cloneTarget) gitConfigArgs(caFile string) []string {
	var args []string
	if t.proxyURL != "" {
		args = append(args, "-c", "http.proxy="+t.proxyURL)
	} else if t.ip.IsValid() {
		args = append(args, "-c", "http.curloptResolve="+t.curlResolve())
	}
	args = append(args,
		"-c", "http.followRedirects=false",
		"-c", "protocol.allow=never",
		"-c", "protocol.https.allow=always",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "credential.helper=",
		"-c", "submodule.recurse=false",
		"-c", "safe.directory=*",
	)
	if ca := strings.TrimSpace(caFile); ca != "" {
		if _, err := os.Stat(ca); err == nil {
			args = append(args, "-c", "http.sslCAInfo="+ca)
		}
	}
	return args
}

// ReadGitCredentials loads username and password/token from a read-only secret directory.
func ReadGitCredentials(authDir string) (username, secret string, err error) {
	dir := strings.TrimSpace(authDir)
	if dir == "" {
		return "", "", nil
	}
	readOpt := func(name string) (string, bool, error) {
		data, rerr := os.ReadFile(filepath.Join(dir, name))
		if os.IsNotExist(rerr) {
			return "", false, nil
		}
		if rerr != nil {
			return "", false, rerr
		}
		return strings.TrimRight(string(data), "\r\n"), true, nil
	}
	user, _, err := readOpt("username")
	if err != nil {
		return "", "", fmt.Errorf("read git username: %w", err)
	}
	pass, hasPass, err := readOpt("password")
	if err != nil {
		return "", "", fmt.Errorf("read git password: %w", err)
	}
	if !hasPass || pass == "" {
		tok, hasTok, terr := readOpt("token")
		if terr != nil {
			return "", "", fmt.Errorf("read git token: %w", terr)
		}
		if hasTok && tok != "" {
			pass = tok
		}
	}
	if pass == "" {
		return "", "", fmt.Errorf("git auth directory %q contains neither password nor token", dir)
	}
	if user == "" {
		user = "oauth2"
	}
	return user, pass, nil
}

// GitAuthHostEnv restricts RunGitAskPass to only emit credentials for the
// primary repository host, preventing credential leaks to third-party submodules.
const GitAuthHostEnv = "IMGBUILD_GIT_AUTH_HOST"

// RunGitAskPass answers git's GIT_ASKPASS prompt by reading credentials from IMGBUILD_GIT_AUTH_DIR.
// When IMGBUILD_GIT_AUTH_HOST is set, it fails closed if the prompt host is missing or does not match.
func RunGitAskPass(prompt string, out io.Writer) error {
	if expectedHost := strings.TrimSpace(os.Getenv(GitAuthHostEnv)); expectedHost != "" {
		promptHost := extractHostFromAskPassPrompt(prompt)
		if promptHost == "" || !strings.EqualFold(promptHost, expectedHost) {
			return fmt.Errorf("refusing git credentials for host %q (expected %q)", promptHost, expectedHost)
		}
	}
	authDir := os.Getenv(GitAuthDirEnv)
	user, secret, err := ReadGitCredentials(authDir)
	if err != nil {
		return err
	}
	if strings.Contains(strings.ToLower(prompt), "username") {
		_, err = fmt.Fprintln(out, user)
		return err
	}
	_, err = fmt.Fprintln(out, secret)
	return err
}

func extractHostFromAskPassPrompt(prompt string) string {
	// Git prompts look like: `Username for 'https://github.com': ` or `Password for 'https://user@host:443/repo': `
	for _, quote := range []string{"'", "\""} {
		_, rest, ok := strings.Cut(prompt, quote)
		if !ok {
			continue
		}
		rawURL, _, ok := strings.Cut(rest, quote)
		if !ok {
			continue
		}
		if u, err := url.Parse(rawURL); err == nil && u.Hostname() != "" {
			return u.Hostname()
		}
	}
	return ""
}

func prepareGitAskPass(home, selfBin string) (scriptPath string, cleanup func(), err error) {
	bin := strings.TrimSpace(selfBin)
	if bin == "" {
		bin, err = os.Executable()
		if err != nil {
			return "", nil, fmt.Errorf("locate executor binary for git-askpass: %w", err)
		}
	}
	if err := os.MkdirAll(home, defaultDirPerm); err != nil {
		return "", nil, fmt.Errorf("prepare tmp dir for git-askpass: %w", err)
	}
	f, err := os.CreateTemp(home, "imgbuild-askpass-*")
	if err != nil {
		return "", nil, fmt.Errorf("create git-askpass helper: %w", err)
	}
	scriptPath = f.Name()
	// Wrapper passes no credentials on disk or argv; executor reads IMGBUILD_GIT_AUTH_DIR directly.
	body := fmt.Sprintf("#!/bin/sh\nexec %q git-askpass \"$1\"\n", bin)
	if _, err := f.WriteString(body); err != nil {
		_ = f.Close()
		_ = os.Remove(scriptPath)
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(scriptPath)
		return "", nil, err
	}
	if err := os.Chmod(scriptPath, 0o700); err != nil {
		_ = os.Remove(scriptPath)
		return "", nil, err
	}
	return scriptPath, func() { _ = os.Remove(scriptPath) }, nil
}

// redactionMarker replaces every occurrence of a secret in emitted build output.
// It is a single definition so that the tests asserting the redaction hold for
// every input and chunking cannot drift from what the writer emits.
const redactionMarker = "[REDACTED]"

type redactingWriter struct {
	w      io.Writer
	secret []byte
	tail   []byte
}

func newRedactingWriter(w io.Writer, secret string) *redactingWriter {
	return &redactingWriter{w: w, secret: []byte(secret)}
}

func (r *redactingWriter) Write(p []byte) (int, error) {
	if len(r.secret) == 0 {
		return r.w.Write(p)
	}
	buf := make([]byte, 0, len(r.tail)+len(p))
	buf = append(buf, r.tail...)
	buf = append(buf, p...)
	buf = bytes.ReplaceAll(buf, r.secret, []byte(redactionMarker))
	keep := min(len(r.secret)-1, len(buf))
	emit := buf[:len(buf)-keep]
	r.tail = append(r.tail[:0], buf[len(buf)-keep:]...)
	if len(emit) > 0 {
		if _, err := r.w.Write(emit); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (r *redactingWriter) Flush() {
	if len(r.tail) == 0 {
		return
	}
	redacted := bytes.ReplaceAll(r.tail, r.secret, []byte(redactionMarker))
	_, _ = r.w.Write(redacted)
	r.tail = nil
}

func redactSecret(err error, secret string) error {
	if err == nil || secret == "" {
		return err
	}
	msg := err.Error()
	if !strings.Contains(msg, secret) {
		return err
	}
	return fmt.Errorf("%s", strings.ReplaceAll(msg, secret, redactionMarker))
}

// Clone fetches one revision of a git repository into Dest. Git runs without a
// shell, only over https, without redirects, and connects only to addresses the
// network policy approved.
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
	var secretVal string
	stdout, stderr := o.Stdout, o.Stderr
	if strings.TrimSpace(o.AuthDir) != "" {
		_, secretVal, err = ReadGitCredentials(o.AuthDir)
		if err != nil {
			return err
		}
		askPassPath, cleanup, perr := prepareGitAskPass(home, o.SelfBin)
		if perr != nil {
			return perr
		}
		defer cleanup()
		env = append(env,
			"GIT_ASKPASS="+askPassPath,
			GitAuthDirEnv+"="+o.AuthDir,
			GitAuthHostEnv+"="+target.host,
		)
		rwOut := newRedactingWriter(o.Stdout, secretVal)
		rwErr := newRedactingWriter(o.Stderr, secretVal)
		defer rwOut.Flush()
		defer rwErr.Flush()
		stdout = rwOut
		stderr = rwErr
	}

	effectiveCA, cleanupCA, err := prepareCloneCABundle(o.CAFile, home)
	if err != nil {
		return err
	}
	if cleanupCA != nil {
		defer cleanupCA()
	}

	cfg := target.gitConfigArgs(effectiveCA)
	run := func(name string, extraCfg []string, args ...string) error {
		allArgs := make([]string, 0, len(cfg)+len(extraCfg)+len(args))
		allArgs = append(allArgs, cfg...)
		allArgs = append(allArgs, extraCfg...)
		allArgs = append(allArgs, args...)
		cmd := exec.CommandContext(ctx, gitBin, allArgs...)
		cmd.Env = env
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		if rerr := cmd.Run(); rerr != nil {
			return redactSecret(fmt.Errorf("git %s: %w", name, rerr), secretVal)
		}
		return nil
	}
	if err := run("init", nil, "init", "-q", o.Dest); err != nil {
		return err
	}
	if err := runGitFetchWithRetry(ctx, o, target.url.String(), rev, secretVal, stderr, run); err != nil {
		return err
	}
	if err := run("checkout", nil, "-C", o.Dest, "checkout", "-q", "FETCH_HEAD"); err != nil {
		return err
	}

	if o.Submodules {
		if err := checkoutSubmodules(ctx, gitBin, o, env, o.Dest, 0, run); err != nil {
			return redactSecret(err, secretVal)
		}
	}

	if strings.TrimSpace(o.MetaDir) != "" || strings.TrimSpace(o.TerminationLog) != "" {
		if err := writeCloneMetadata(ctx, gitBin, o.Dest, target.url.String(), o.MetaDir, o.TerminationLog, env); err != nil {
			return err
		}
	}
	return nil
}

func prepareCloneCABundle(caFile, home string) (string, func(), error) {
	effectiveCA := strings.TrimSpace(caFile)
	if effectiveCA == "" {
		return "", nil, nil
	}
	info, serr := os.Stat(effectiveCA)
	if serr != nil || !info.Mode().IsRegular() {
		return effectiveCA, nil, nil
	}
	combinedCA, cleanupCA, cerr := buildCombinedCABundle("", effectiveCA, home)
	if cerr != nil {
		return "", nil, fmt.Errorf("prepare combined CA bundle for git: %w", cerr)
	}
	return combinedCA, cleanupCA, nil
}

func runGitFetchWithRetry(
	ctx context.Context,
	o CloneOptions,
	repoURL, rev, secretVal string,
	stderr io.Writer,
	run func(name string, extraCfg []string, args ...string) error,
) error {
	attempts, delay := o.FetchAttempts, o.FetchRetryDelay
	if attempts <= 0 {
		attempts = DefaultFetchAttempts
	}
	if delay <= 0 {
		delay = DefaultFetchRetryDelay
	}
	fetchArgs := []string{"-C", o.Dest, "fetch", "-q"}
	if !o.FullHistory {
		depth := o.Depth
		if depth <= 0 {
			depth = 1
		}
		fetchArgs = append(fetchArgs, "--depth", strconv.Itoa(depth))
	}
	fetchArgs = append(fetchArgs, "--no-recurse-submodules", "--", repoURL, rev)

	for attempt := 1; ; attempt++ {
		err := run("fetch", nil, fetchArgs...)
		if err == nil {
			return nil
		}
		if attempt >= attempts {
			return redactSecret(fmt.Errorf("%w (after %d attempts)", err, attempts), secretVal)
		}
		_, _ = fmt.Fprintf(stderr, "Retrying the git fetch in %s, attempt %d of %d failed: %v\n",
			delay, attempt, attempts, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay *= 2
	}
}

const maxSubmoduleDepth = 8

func checkoutSubmodules(
	ctx context.Context,
	gitBin string,
	o CloneOptions,
	env []string,
	repoDir string,
	depth int,
	run func(name string, extraCfg []string, args ...string) error,
) error {
	if depth > maxSubmoduleDepth {
		return fmt.Errorf("submodule nesting exceeds maximum depth (%d)", maxSubmoduleDepth)
	}
	root, rerr := os.OpenRoot(repoDir)
	if rerr != nil {
		return fmt.Errorf("open submodule root %q: %w", repoDir, rerr)
	}
	defer func() { _ = root.Close() }()

	gmInfo, err := root.Lstat(".gitmodules")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("stat .gitmodules: %w", err)
	}
	if !gmInfo.Mode().IsRegular() {
		return fmt.Errorf(".gitmodules must be a regular file")
	}
	gitmodulesPath := filepath.Join(repoDir, ".gitmodules")

	// Use git config --null to parse .gitmodules accurately even when submodule names contain spaces.
	urlsOut, err := gitConfigRegexp(ctx, gitBin, gitmodulesPath, env, `^submodule\..*\.url$`)
	if err != nil {
		return err
	}
	if len(urlsOut) == 0 {
		return nil
	}
	pathsOut, err := gitConfigRegexp(ctx, gitBin, gitmodulesPath, env, `^submodule\..*\.path$`)
	if err != nil {
		return err
	}

	// Validate every submodule path BEFORE running `git submodule update --init` so
	// git never writes through a parent symlink or outside repoDir.
	cleanPaths := make([]string, 0, len(pathsOut))
	for _, subPath := range pathsOut {
		cleanSub, ok, cerr := cleanArchiveRelPath(subPath, 0)
		if cerr != nil {
			return fmt.Errorf("submodule path %q rejected: %w", subPath, cerr)
		}
		if !ok {
			continue
		}
		if err := ensureNoParentSymlinkInRoot(root, cleanSub); err != nil {
			return fmt.Errorf("submodule path %q rejected: %w", subPath, err)
		}
		if info, lerr := root.Lstat(filepath.FromSlash(cleanSub)); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("submodule path %q must not be a symlink", subPath)
		}
		childDir := filepath.Join(repoDir, filepath.FromSlash(cleanSub))
		if !isWithinRoot(repoDir, childDir) {
			return fmt.Errorf("submodule path %q escapes repository root", subPath)
		}
		cleanPaths = append(cleanPaths, cleanSub)
	}

	policy := o.policy()
	var extraCfg []string
	for _, subURL := range urlsOut {
		subTarget, rerr := resolveHTTPSURL(ctx, subURL, policy)
		if rerr != nil {
			return fmt.Errorf("submodule url %q rejected: %w", netguard.SanitizeSourceURL(subURL), rerr)
		}
		origin := subTarget.url.Scheme + "://" + subTarget.url.Host
		extraCfg = append(extraCfg, "-c", "http."+origin+".proxy="+subTarget.proxyURL)
		if subTarget.proxyURL == "" && subTarget.ip.IsValid() {
			extraCfg = append(extraCfg, "-c", "http.curloptResolve="+subTarget.curlResolve())
		}
	}

	// Never pass --recursive: update only this level, then validate nested .gitmodules
	// at each child submodule before recursing so nested submodules cannot bypass netguard.
	args := []string{"-C", repoDir, "submodule", "update", "--init"}
	if !o.FullHistory {
		d := o.Depth
		if d <= 0 {
			d = 1
		}
		args = append(args, "--depth", strconv.Itoa(d))
	}
	if err := run("submodule", extraCfg, args...); err != nil {
		return err
	}

	for _, cleanSub := range cleanPaths {
		if err := ensureNoParentSymlinkInRoot(root, cleanSub); err != nil {
			return fmt.Errorf("submodule path %q rejected: %w", cleanSub, err)
		}
		if info, lerr := root.Lstat(filepath.FromSlash(cleanSub)); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("submodule path %q must not be a symlink", cleanSub)
		}
		childDir := filepath.Join(repoDir, filepath.FromSlash(cleanSub))
		if err := checkoutSubmodules(ctx, gitBin, o, env, childDir, depth+1, run); err != nil {
			return err
		}
	}
	return nil
}

func gitConfigRegexp(ctx context.Context, gitBin, file string, env []string, pattern string) ([]string, error) {
	cmd := exec.CommandContext(ctx, gitBin, "config", "--file", file, "--null", "--get-regexp", pattern)
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return nil, nil
		}
		return nil, fmt.Errorf("parse .gitmodules (%s): %w", pattern, err)
	}
	var vals []string
	for rec := range bytes.SplitSeq(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		// With --null, git config --get-regexp emits "<key>\n<value>\x00".
		_, valBytes, ok := bytes.Cut(rec, []byte{'\n'})
		if !ok {
			continue
		}
		if v := strings.TrimSpace(string(valBytes)); v != "" {
			vals = append(vals, v)
		}
	}
	return vals, nil
}

func writeCloneMetadata(ctx context.Context, gitBin, dest, repoURL, metaDir, termLog string, env []string) error {
	cmd := exec.CommandContext(ctx, gitBin, "-c", "safe.directory=*", "-C", dest, "rev-parse", "HEAD")
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("resolve git commit SHA: %w", err)
	}
	sha := strings.TrimSpace(string(out))
	if strings.TrimSpace(metaDir) != "" {
		if err := os.MkdirAll(metaDir, defaultDirPerm); err != nil {
			return fmt.Errorf("create meta dir %q: %w", metaDir, err)
		}
		if err := os.WriteFile(filepath.Join(metaDir, MetaCommitFile), []byte(sha+"\n"), defaultRegPerm); err != nil {
			return fmt.Errorf("write commit metadata: %w", err)
		}
		if sanitized := netguard.SanitizeSourceURL(repoURL); sanitized != "" {
			if err := os.WriteFile(filepath.Join(metaDir, MetaSourceFile), []byte(sanitized+"\n"), defaultRegPerm); err != nil {
				return fmt.Errorf("write source metadata: %w", err)
			}
		}
	}
	if strings.TrimSpace(termLog) != "" {
		if err := WriteTerminationLog(termLog, sha); err != nil {
			return err
		}
	}
	return nil
}
