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

// Package ocitoken implements standard OCI Distribution v2 Bearer Token
// Exchange using a platform System Robot credential stored in the operator
// namespace, minting short-lived single-repository Bearer JWTs so long-lived
// System Robot passwords never leave the operator namespace.
package ocitoken

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	"github.com/moby/buildkit/frontend/dockerfile/parser"
	"github.com/moby/buildkit/frontend/dockerfile/shell"
	"golang.org/x/sync/singleflight"

	"github.com/scclabs/imgbuild/pkg/netguard"
)

const (
	// ActionPull grants read-only access to a repository.
	ActionPull = "pull"
	// ActionPush grants push access to a repository.
	ActionPush = "push"

	defaultTimeout          = 15 * time.Second
	challengeCacheTTL       = 5 * time.Minute
	maxTokenResponseBytes   = 256 * 1024
	maxCredentialsFileBytes = 1 << 20
	maxChallengeBodyBytes   = 64 * 1024
)

var (
	// ErrUnauthorized indicates the registry rejected the System Robot credentials.
	ErrUnauthorized = errors.New("registry rejected system robot credentials")
	// ErrProjectNotFound indicates the target registry project or repository path does not exist.
	ErrProjectNotFound = errors.New("registry project or repository not found")
	// ErrScopeDenied indicates the token service issued a token without the requested push scope
	// (for example, because the target registry project does not exist or the robot lacks access).
	ErrScopeDenied = errors.New("registry token service denied requested push scope")
)

// Config configures an OCI Distribution v2 Bearer Token Exchanger.
type Config struct {
	// Registry is the configured platform registry (host[:port][/path]).
	Registry string
	// CredentialsFile is the path to a dockerconfigjson file holding System Robot credentials.
	CredentialsFile string
	// CAFile is an optional PEM CA bundle path for verifying TLS to the registry and token realm.
	CAFile string
	// Insecure permits unverified TLS or HTTP fallback to the configured Registry host only.
	// External Bearer token realms on different hosts always verify TLS.
	Insecure bool
	// AllowedHosts lists extra hosts permitted to resolve to private addresses (in addition to Registry).
	AllowedHosts []string
	// AllowedCIDRs lists address ranges always permitted by netguard.
	AllowedCIDRs []string
	// HTTPProxy, HTTPSProxy, and NoProxy optionally route token exchange through an HTTP proxy.
	HTTPProxy  string
	HTTPSProxy string
	NoProxy    string
	// StrictProxyDNS fails closed when proxy target hostnames cannot be resolved locally.
	StrictProxyDNS bool
	// AllowLoopback permits loopback destinations (intended for unit tests only).
	AllowLoopback bool
	// Timeout bounds each HTTP round trip. Defaults to 15s.
	Timeout time.Duration
}

// Scope represents one OCI Bearer token repository scope.
type Scope struct {
	Repository string
	Actions    []string
}

// Token is a short-lived OCI Bearer token returned by Exchange.
type Token struct {
	Value     string
	ExpiresIn time.Duration
	ExpiresAt time.Time
}

type cachedChallenge struct {
	realm     string
	service   string
	fetchedAt time.Time
}

// Exchanger mints scoped OCI Bearer tokens via standard /v2/ challenge and token exchange.
type Exchanger struct {
	registryHost    string
	credentialsFile string
	insecure        bool
	secureClient    *http.Client
	insecureClient  *http.Client
	policy          *netguard.Policy

	credMu   sync.Mutex
	credInfo os.FileInfo
	credUser string
	credPass string

	chalMu    sync.Mutex
	chalSF    singleflight.Group
	challenge cachedChallenge
}

// NewExchanger constructs a validated Exchanger from cfg.
func NewExchanger(cfg Config) (*Exchanger, error) {
	host := RegistryHost(cfg.Registry)
	if host == "" {
		return nil, fmt.Errorf("registry host is required for token exchange")
	}
	credFile := strings.TrimSpace(cfg.CredentialsFile)
	if credFile == "" {
		return nil, fmt.Errorf("system push credentials file is required for token exchange")
	}
	if !cfg.AllowLoopback {
		if err := netguard.ValidateProxyURL(cfg.HTTPProxy); err != nil {
			return nil, err
		}
		if err := netguard.ValidateProxyURL(cfg.HTTPSProxy); err != nil {
			return nil, err
		}
	}
	var (
		rootCAs *x509.CertPool
		err     error
	)
	if strings.TrimSpace(cfg.CAFile) != "" {
		rootCAs, err = netguard.LoadRootCAs(cfg.CAFile)
		if err != nil {
			return nil, err
		}
	}
	cidrs, err := netguard.ParseCIDRs(cfg.AllowedCIDRs)
	if err != nil {
		return nil, err
	}
	allowedHosts := make([]string, 0, len(cfg.AllowedHosts)+1)
	allowedHosts = append(allowedHosts, netguard.NormalizeHost(host))
	for _, h := range cfg.AllowedHosts {
		if nh := netguard.NormalizeHost(h); nh != "" {
			allowedHosts = append(allowedHosts, nh)
		}
	}
	policy := &netguard.Policy{
		AllowedHosts:   allowedHosts,
		AllowedCIDRs:   cidrs,
		AllowLoopback:  cfg.AllowLoopback,
		RootCAs:        rootCAs,
		HTTPProxy:      cfg.HTTPProxy,
		HTTPSProxy:     cfg.HTTPSProxy,
		NoProxy:        cfg.NoProxy,
		StrictProxyDNS: cfg.StrictProxyDNS,
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	secureClient := &http.Client{
		Transport:     policy.Transport(false),
		Timeout:       timeout,
		CheckRedirect: netguard.RefuseRedirect,
	}
	var insecureClient *http.Client
	if cfg.Insecure {
		insecureClient = &http.Client{
			Transport:     policy.Transport(true),
			Timeout:       timeout,
			CheckRedirect: netguard.RefuseRedirect,
		}
	}
	e := &Exchanger{
		registryHost:    host,
		credentialsFile: credFile,
		insecure:        cfg.Insecure,
		secureClient:    secureClient,
		insecureClient:  insecureClient,
		policy:          policy,
	}
	// Fail fast on startup if credentials file is unreadable or malformed.
	if _, _, err := e.loadCredentials(); err != nil {
		return nil, err
	}
	return e, nil
}

// clientForHost returns the insecure HTTP client ONLY for the explicitly
// configured registry host when cfg.Insecure is true; every external token
// realm host always uses verified TLS.
func (e *Exchanger) clientForHost(host string) *http.Client {
	if e.insecure && e.insecureClient != nil && strings.EqualFold(host, e.registryHost) {
		return e.insecureClient
	}
	return e.secureClient
}

// RegistryHost returns the lowercase host[:port] of a registry reference.
func RegistryHost(ref string) string {
	s := strings.TrimSpace(ref)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://")
	host, _, _ := strings.Cut(s, "/")
	return strings.ToLower(strings.TrimSpace(host))
}

// Exchange mints a short-lived OCI Bearer token for the requested repository scopes.
func (e *Exchanger) Exchange(ctx context.Context, scopes []Scope) (*Token, error) {
	normScopes, err := normalizeScopes(scopes)
	if err != nil {
		return nil, err
	}
	user, pass, err := e.loadCredentials()
	if err != nil {
		return nil, err
	}
	realm, service, fromCache, err := e.getChallenge(ctx, false)
	if err != nil {
		return nil, err
	}
	tok, err := e.requestToken(ctx, realm, service, normScopes, user, pass)
	if err != nil && fromCache && (errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrProjectNotFound)) {
		// Refresh cached /v2/ challenge once in case the registry rotated realm/service.
		if realm2, service2, _, cerr := e.getChallenge(ctx, true); cerr == nil &&
			(realm2 != realm || service2 != service) {
			tok, err = e.requestToken(ctx, realm2, service2, normScopes, user, pass)
		}
	}
	if err != nil {
		return nil, err
	}
	if err := verifyGrantedScopes(tok.Value, normScopes); err != nil {
		return nil, err
	}
	return tok, nil
}

// DockerConfigJSON builds a minimal dockerconfigjson payload carrying a pre-exchanged
// OCI Bearer JWT in the standard go-containerregistry/Docker "registrytoken" field.
func DockerConfigJSON(registryHost, bearerToken string) ([]byte, error) {
	host := RegistryHost(registryHost)
	if host == "" {
		return nil, fmt.Errorf("registry host is required")
	}
	if strings.TrimSpace(bearerToken) == "" {
		return nil, fmt.Errorf("bearer token is empty")
	}
	payload := struct {
		Auths map[string]struct {
			RegistryToken string `json:"registrytoken"`
		} `json:"auths"`
	}{
		Auths: map[string]struct {
			RegistryToken string `json:"registrytoken"`
		}{
			host: {RegistryToken: bearerToken},
		},
	}
	return json.Marshal(payload)
}

func (e *Exchanger) loadCredentials() (string, string, error) {
	info, err := os.Stat(e.credentialsFile)
	if err != nil {
		return "", "", fmt.Errorf("stat system credentials file %q: %w", e.credentialsFile, err)
	}
	if !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("system credentials path %q is not a regular file", e.credentialsFile)
	}
	if info.Size() > maxCredentialsFileBytes {
		return "", "", fmt.Errorf("system credentials file %q exceeds %d bytes", e.credentialsFile, maxCredentialsFileBytes)
	}

	e.credMu.Lock()
	defer e.credMu.Unlock()
	if e.credInfo != nil && os.SameFile(e.credInfo, info) &&
		e.credInfo.ModTime().Equal(info.ModTime()) && e.credInfo.Size() == info.Size() &&
		e.credUser != "" {
		return e.credUser, e.credPass, nil
	}

	raw, err := os.ReadFile(e.credentialsFile)
	if err != nil {
		return "", "", fmt.Errorf("read system credentials file %q: %w", e.credentialsFile, err)
	}
	user, pass, err := parseDockerConfigCredentials(raw, e.registryHost)
	if err != nil {
		return "", "", fmt.Errorf("parse system credentials file %q: %w", e.credentialsFile, err)
	}
	e.credInfo = info
	e.credUser = user
	e.credPass = pass
	return user, pass, nil
}

type dockerConfigFile struct {
	Auths map[string]struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Auth     string `json:"auth"`
	} `json:"auths"`
}

func parseDockerConfigCredentials(raw []byte, registryHost string) (string, string, error) {
	var cfg dockerConfigFile
	// Do not echo raw payload in error messages.
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return "", "", errors.New("invalid dockerconfigjson syntax")
	}
	if len(cfg.Auths) == 0 {
		return "", "", errors.New("dockerconfigjson contains no auth entries")
	}
	target := RegistryHost(registryHost)
	var matched *struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Auth     string `json:"auth"`
	}
	for k, v := range cfg.Auths {
		if RegistryHost(k) == target {
			entry := v
			matched = &entry
			break
		}
	}
	if matched == nil {
		return "", "", fmt.Errorf("no credentials found for registry host %q", target)
	}
	user, pass := matched.Username, matched.Password
	if (user == "" || pass == "") && matched.Auth != "" {
		dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(matched.Auth))
		if err != nil {
			return "", "", errors.New("invalid base64 auth field in dockerconfigjson")
		}
		u, p, ok := strings.Cut(string(dec), ":")
		if !ok {
			return "", "", errors.New("malformed auth field in dockerconfigjson")
		}
		if user == "" {
			user = u
		}
		if pass == "" {
			pass = p
		}
	}
	if user == "" || pass == "" {
		return "", "", fmt.Errorf("incomplete username/password for registry host %q", target)
	}
	return user, pass, nil
}

func (e *Exchanger) getChallenge(
	ctx context.Context,
	forceRefresh bool,
) (realm, service string, fromCache bool, err error) {
	if !forceRefresh {
		e.chalMu.Lock()
		if e.challenge.realm != "" && time.Since(e.challenge.fetchedAt) < challengeCacheTTL {
			realm, service = e.challenge.realm, e.challenge.service
			e.chalMu.Unlock()
			return realm, service, true, nil
		}
		e.chalMu.Unlock()
	}

	sfKey := "challenge"
	if forceRefresh {
		sfKey = "challenge-refresh"
	}
	val, err, _ := e.chalSF.Do(sfKey, func() (any, error) {
		// Detach singleflight probe from a single caller cancellation while still bounding it.
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultTimeout)
		defer cancel()
		r, s, ferr := e.fetchChallenge(probeCtx)
		if ferr != nil {
			return nil, ferr
		}
		c := cachedChallenge{realm: r, service: s, fetchedAt: time.Now()}
		e.chalMu.Lock()
		e.challenge = c
		e.chalMu.Unlock()
		return c, nil
	})
	if err != nil {
		return "", "", false, err
	}
	c := val.(cachedChallenge)
	return c.realm, c.service, false, nil
}

func (e *Exchanger) fetchChallenge(ctx context.Context) (string, string, error) {
	schemes := []string{"https"}
	if e.insecure {
		schemes = append(schemes, "http")
	}
	client := e.clientForHost(e.registryHost)
	var lastErr error
	for _, scheme := range schemes {
		pingURL := scheme + "://" + e.registryHost + "/v2/"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, pingURL, nil)
		if err != nil {
			return "", "", fmt.Errorf("build /v2/ challenge request: %w", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxChallengeBodyBytes))
		_ = resp.Body.Close()

		if resp.StatusCode == http.StatusUnauthorized {
			realm, service, perr := parseBearerChallenge(resp.Header.Values("Www-Authenticate"))
			if perr != nil {
				return "", "", perr
			}
			if verr := e.validateRealmURL(realm); verr != nil {
				return "", "", verr
			}
			return realm, service, nil
		}
		return "", "", fmt.Errorf("registry %s/v2/ returned HTTP %d instead of 401 Bearer challenge",
			e.registryHost, resp.StatusCode)
	}
	return "", "", fmt.Errorf("probe registry %s/v2/: %w", e.registryHost, lastErr)
}

func (e *Exchanger) validateRealmURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid bearer realm URL: %w", err)
	}
	if u.User != nil {
		return errors.New("bearer realm URL must not embed user credentials")
	}
	if u.Host == "" {
		return errors.New("bearer realm URL missing host")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !e.insecure || !strings.EqualFold(u.Host, e.registryHost) {
			return fmt.Errorf("bearer realm URL %q uses insecure http scheme", raw)
		}
	default:
		return fmt.Errorf("bearer realm URL has unsupported scheme %q", u.Scheme)
	}
	if !e.policy.AllowLoopback {
		if err := e.policy.CheckHost(u.Host); err != nil {
			return fmt.Errorf("bearer realm host %q blocked: %w", u.Host, err)
		}
	}
	return nil
}

func (e *Exchanger) requestToken(
	ctx context.Context,
	realm, service string,
	scopes []Scope,
	user, pass string,
) (*Token, error) {
	u, err := url.Parse(realm)
	if err != nil {
		return nil, fmt.Errorf("parse bearer realm: %w", err)
	}
	q := u.Query()
	if service != "" {
		q.Set("service", service)
	}
	for _, s := range scopes {
		q.Add("scope", "repository:"+s.Repository+":"+strings.Join(s.Actions, ","))
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("build token exchange request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(user, pass)

	resp, err := e.clientForHost(u.Host).Do(req)
	if err != nil {
		return nil, fmt.Errorf("token exchange request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, rerr := netguard.ReadLimited(resp.Body, maxTokenResponseBytes)
	if rerr != nil {
		return nil, fmt.Errorf("read token exchange response: %w", rerr)
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, fmt.Errorf("%w (HTTP %d)", ErrUnauthorized, resp.StatusCode)
	case http.StatusNotFound:
		return nil, fmt.Errorf("%w (HTTP 404)", ErrProjectNotFound)
	default:
		return nil, fmt.Errorf("token endpoint returned HTTP %d", resp.StatusCode)
	}

	var tr struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tr); err != nil {
		return nil, errors.New("token endpoint returned malformed JSON")
	}
	val := strings.TrimSpace(tr.Token)
	if val == "" {
		val = strings.TrimSpace(tr.AccessToken)
	}
	if val == "" {
		return nil, errors.New("token endpoint returned an empty bearer token")
	}
	var expIn time.Duration
	var expAt time.Time
	if tr.ExpiresIn > 0 {
		expIn = time.Duration(tr.ExpiresIn) * time.Second
		expAt = time.Now().Add(expIn)
	}
	return &Token{
		Value:     val,
		ExpiresIn: expIn,
		ExpiresAt: expAt,
	}, nil
}

func normalizeScopes(scopes []Scope) ([]Scope, error) {
	if len(scopes) == 0 {
		return nil, errors.New("at least one repository scope is required")
	}
	merged := make(map[string]map[string]bool, len(scopes))
	for _, s := range scopes {
		repo := strings.TrimSpace(s.Repository)
		if repo == "" || strings.ContainsAny(repo, " \t\r\n:,") {
			return nil, fmt.Errorf("invalid repository scope %q", s.Repository)
		}
		if len(s.Actions) == 0 {
			return nil, fmt.Errorf("scope for repository %q requires at least one action", repo)
		}
		if merged[repo] == nil {
			merged[repo] = map[string]bool{}
		}
		for _, a := range s.Actions {
			switch a {
			case ActionPull, ActionPush:
				merged[repo][a] = true
			default:
				return nil, fmt.Errorf("unsupported scope action %q for repository %q", a, repo)
			}
		}
	}
	repos := make([]string, 0, len(merged))
	for r := range merged {
		repos = append(repos, r)
	}
	slices.Sort(repos)
	out := make([]Scope, 0, len(repos))
	for _, r := range repos {
		actions := make([]string, 0, 2)
		if merged[r][ActionPull] {
			actions = append(actions, ActionPull)
		}
		if merged[r][ActionPush] {
			actions = append(actions, ActionPush)
		}
		out = append(out, Scope{Repository: r, Actions: actions})
	}
	return out, nil
}

// verifyGrantedScopes inspects the JWT "access" claim when present (standard OCI
// token services emit it) and ensures every requested push scope was actually
// granted. When a target project does not exist, registries often return HTTP 200
// with an empty "access": [] array; catching that here fails fast with a clear
// message instead of starting a build Pod that can never push.
func verifyGrantedScopes(token string, requested []Scope) error {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims map[string]json.RawMessage
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil
	}
	rawAccess, hasAccess := claims["access"]
	if !hasAccess {
		return nil
	}
	var granted []struct {
		Type    string   `json:"type"`
		Name    string   `json:"name"`
		Actions []string `json:"actions"`
	}
	if err := json.Unmarshal(rawAccess, &granted); err != nil {
		return nil
	}
	for _, req := range requested {
		if !slices.Contains(req.Actions, ActionPush) {
			continue
		}
		ok := false
		for _, g := range granted {
			if g.Type == "repository" && g.Name == req.Repository && slices.Contains(g.Actions, ActionPush) {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf(
				"%w for repository %q (ensure the target registry project exists and the system robot has push permission)",
				ErrScopeDenied, req.Repository,
			)
		}
	}
	return nil
}

// parseBearerChallenge extracts realm and service from WWW-Authenticate headers.
func parseBearerChallenge(headers []string) (realm, service string, err error) {
	for _, h := range headers {
		trimmed := strings.TrimSpace(h)
		if len(trimmed) < len("bearer ") || !strings.EqualFold(trimmed[:len("bearer ")], "bearer ") {
			continue
		}
		params := parseAuthParams(trimmed[len("bearer "):])
		if r := strings.TrimSpace(params["realm"]); r != "" {
			return r, strings.TrimSpace(params["service"]), nil
		}
	}
	return "", "", errors.New("registry did not advertise a Bearer realm in WWW-Authenticate")
}

func parseAuthParams(raw string) map[string]string {
	out := map[string]string{}
	i := 0
	n := len(raw)
	for i < n {
		for i < n && (raw[i] == ' ' || raw[i] == ',' || raw[i] == '\t') {
			i++
		}
		start := i
		for i < n && raw[i] != '=' && raw[i] != ',' {
			i++
		}
		key := strings.ToLower(strings.TrimSpace(raw[start:i]))
		if i >= n || raw[i] != '=' {
			for i < n && raw[i] != ',' {
				i++
			}
			continue
		}
		i++ // skip '='
		for i < n && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		var val string
		if i < n && raw[i] == '"' {
			i++ // skip opening '"'
			var b strings.Builder
			for i < n && raw[i] != '"' {
				if raw[i] == '\\' && i+1 < n {
					i++
				}
				b.WriteByte(raw[i])
				i++
			}
			if i < n && raw[i] == '"' {
				i++
			}
			val = b.String()
		} else {
			vstart := i
			for i < n && raw[i] != ',' {
				i++
			}
			val = strings.TrimSpace(raw[vstart:i])
		}
		if key != "" {
			out[key] = val
		}
	}
	return out
}

// ExtractAllowedBaseRepos statically extracts FROM base image repository paths from
// dockerfile (using buildArgs for pre-FROM ARG expansion) that belong to the
// configured registry AND strictly match either tenantPrefix or publicPrefix
// (which may be a comma-separated list of public prefixes such as "public/,proxy/").
// References to other tenants on the same registry are strictly ignored.
func ExtractAllowedBaseRepos(
	registry, tenantPrefix, publicPrefix, dockerfile string,
	buildArgs map[string]string,
) []string {
	return ExtractAllowedBaseReposWithMirrors(registry, tenantPrefix, publicPrefix, dockerfile, buildArgs, nil)
}

// ExtractAllowedBaseReposWithMirrors behaves like ExtractAllowedBaseRepos and
// additionally applies pull-only RegistryMirrors to external FROM, COPY --from,
// and RUN --mount=type=bind,from=... references so builds pulling upstream public
// images through a same-registry pull-through proxy receive read-only ":pull"
// scopes for both pulling and cross-repo blob mounting.
func ExtractAllowedBaseReposWithMirrors(
	registry, tenantPrefix, publicPrefix, dockerfile string,
	buildArgs map[string]string,
	mirrors map[string]string,
) []string {
	return ExtractAllowedBaseReposForPlatform(registry, tenantPrefix, publicPrefix, "", dockerfile, buildArgs, mirrors)
}

// ExtractAllowedBaseReposForPlatform behaves like ExtractAllowedBaseReposWithMirrors
// while seeding TARGETOS/TARGETARCH/TARGETVARIANT/TARGETPLATFORM from platform
// (e.g. "linux/arm64") when non-empty, and scoping buildArgs strictly to declared ARGs.
func ExtractAllowedBaseReposForPlatform(
	registry, tenantPrefix, publicPrefix, platform, dockerfile string,
	buildArgs map[string]string,
	mirrors map[string]string,
) []string {
	if strings.TrimSpace(dockerfile) == "" {
		return nil
	}
	parsed, err := parser.Parse(strings.NewReader(dockerfile))
	if err != nil {
		return nil
	}
	rawStages, metaArgs, err := instructions.Parse(parsed.AST, nil)
	if err != nil || len(rawStages) == 0 {
		return nil
	}
	shlex := shell.NewLex(parsed.EscapeToken)
	globalArgs := seedPlatformGlobalArgs(platform)
	for _, argCmd := range metaArgs {
		for _, kv := range argCmd.Args {
			if v, ok := buildArgs[kv.Key]; ok {
				globalArgs[kv.Key] = v
				continue
			}
			if kv.Value != nil {
				if expanded, xerr := expandLexWord(shlex, *kv.Value, globalArgs); xerr == nil {
					globalArgs[kv.Key] = expanded
				}
			}
		}
	}

	stages := map[string]bool{}
	var refs []string
	addRef := func(imgRef string) {
		imgRef = strings.TrimSpace(imgRef)
		if imgRef == "" || strings.EqualFold(imgRef, "scratch") {
			return
		}
		refs = append(refs, imgRef)
		if mirrored, ok := rewriteMirroredImageRef(imgRef, mirrors); ok {
			refs = append(refs, mirrored)
		}
	}

	for stageIdx, st := range rawStages {
		collectStageExternalRefs(shlex, st, stageIdx, globalArgs, buildArgs, stages, addRef)
	}
	return FilterAllowedRepos(registry, tenantPrefix, publicPrefix, refs)
}

func seedPlatformGlobalArgs(platform string) map[string]string {
	targetOS := "linux"
	targetArch := runtime.GOARCH
	targetVariant := ""
	if p := strings.TrimSpace(platform); p != "" {
		parts := strings.Split(p, "/")
		if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
			targetOS = parts[0]
			targetArch = parts[1]
			if len(parts) >= 3 {
				targetVariant = parts[2]
			}
		}
	}
	targetPlatform := targetOS + "/" + targetArch
	if targetVariant != "" {
		targetPlatform += "/" + targetVariant
	}
	return map[string]string{
		"TARGETOS":       targetOS,
		"TARGETARCH":     targetArch,
		"TARGETVARIANT":  targetVariant,
		"TARGETPLATFORM": targetPlatform,
		"BUILDOS":        runtime.GOOS,
		"BUILDARCH":      runtime.GOARCH,
		"BUILDVARIANT":   "",
		"BUILDPLATFORM":  runtime.GOOS + "/" + runtime.GOARCH,
	}
}

func collectStageExternalRefs(
	shlex *shell.Lex,
	st instructions.Stage,
	stageIdx int,
	globalArgs, buildArgs map[string]string,
	stages map[string]bool,
	addRef func(string),
) {
	baseName, xerr := expandLexWord(shlex, st.BaseName, globalArgs)
	if xerr != nil {
		baseName = strings.TrimSpace(st.BaseName)
	}
	if baseName != "" && !strings.EqualFold(baseName, "scratch") && !stages[strings.ToLower(baseName)] {
		addRef(baseName)
	}
	if st.Name != "" {
		stages[strings.ToLower(st.Name)] = true
	}

	stageArgs := maps.Clone(globalArgs)
	for _, cmd := range st.Commands {
		switch c := cmd.(type) {
		case *instructions.ArgCommand:
			applyStageArgs(shlex, c.Args, buildArgs, stageArgs)
		case *instructions.CopyCommand:
			if strings.TrimSpace(c.From) != "" {
				if fromRef := expandExternalFrom(shlex, c.From, stageArgs, stages, stageIdx); fromRef != "" {
					addRef(fromRef)
				}
			}
		case *instructions.RunCommand:
			for _, m := range instructions.GetMounts(c) {
				if m.Type == instructions.MountTypeBind && strings.TrimSpace(m.From) != "" {
					if fromRef := expandExternalFrom(shlex, m.From, stageArgs, stages, stageIdx); fromRef != "" {
						addRef(fromRef)
					}
				}
			}
		}
	}
}

func applyStageArgs(
	shlex *shell.Lex,
	kvs []instructions.KeyValuePairOptional,
	buildArgs, stageArgs map[string]string,
) {
	for _, kv := range kvs {
		if v, ok := buildArgs[kv.Key]; ok {
			stageArgs[kv.Key] = v
		} else if kv.Value != nil {
			if expanded, err := expandLexWord(shlex, *kv.Value, stageArgs); err == nil {
				stageArgs[kv.Key] = expanded
			}
		}
	}
}

func expandExternalFrom(
	shlex *shell.Lex,
	rawFrom string,
	args map[string]string,
	stages map[string]bool,
	curStageIdx int,
) string {
	from, err := expandLexWord(shlex, rawFrom, args)
	if err != nil {
		from = strings.TrimSpace(rawFrom)
	}
	from = strings.TrimSpace(from)
	if from == "" || stages[strings.ToLower(from)] {
		return ""
	}
	if idx, err := strconv.Atoi(from); err == nil && idx >= 0 && idx < curStageIdx {
		return ""
	}
	return from
}

func expandLexWord(shlex *shell.Lex, word string, args map[string]string) (string, error) {
	if !strings.Contains(word, "$") {
		return word, nil
	}
	envSlice := make([]string, 0, len(args))
	for _, k := range slices.Sorted(maps.Keys(args)) {
		envSlice = append(envSlice, k+"="+args[k])
	}
	res, err := shlex.ProcessWordWithMatches(word, shell.EnvsFromSlice(envSlice))
	if err != nil {
		return "", err
	}
	return res.Result, nil
}

func rewriteMirroredImageRef(rawRef string, mirrors map[string]string) (string, bool) {
	if len(mirrors) == 0 {
		return "", false
	}
	ref := strings.TrimSpace(rawRef)
	if ref == "" || strings.Contains(ref, "://") {
		return "", false
	}
	// Strip @digest and :tag to extract host + repository path.
	noDigest, _, _ := strings.Cut(ref, "@")
	var host, repoPath string
	first, rest, hasSlash := strings.Cut(noDigest, "/")
	if !hasSlash || (!strings.ContainsAny(first, ".:") && !strings.EqualFold(first, "localhost")) {
		host = "docker.io"
		repoPath = noDigest
		if !hasSlash {
			repoPath = "library/" + repoPath
		}
	} else {
		host = strings.ToLower(first)
		repoPath = rest
	}
	if lastSlash := strings.LastIndex(repoPath, "/"); lastSlash >= 0 {
		if colon := strings.Index(repoPath[lastSlash:], ":"); colon >= 0 {
			repoPath = repoPath[:lastSlash+colon]
		}
	} else {
		repoPath, _, _ = strings.Cut(repoPath, ":")
	}
	repoPath = strings.Trim(repoPath, "/")
	if repoPath == "" {
		return "", false
	}
	mirrorSpec, ok := lookupMirror(mirrors, host)
	if !ok {
		return "", false
	}
	cleanMirror := strings.TrimSpace(mirrorSpec)
	if strings.HasPrefix(strings.ToLower(cleanMirror), "http://") {
		return "", false
	}
	cleanMirror = strings.TrimPrefix(cleanMirror, "https://")
	cleanMirror = strings.TrimRight(cleanMirror, "/")
	if cleanMirror == "" {
		return "", false
	}
	return cleanMirror + "/" + repoPath, true
}

func lookupMirror(mirrors map[string]string, host string) (string, bool) {
	h := normalizeDockerHost(host)
	for rawKey, val := range mirrors {
		if normalizeDockerHost(rawKey) == h {
			return val, true
		}
	}
	return "", false
}

func normalizeDockerHost(host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	switch h {
	case "index.docker.io", "registry-1.docker.io":
		return "docker.io"
	default:
		return h
	}
}

// FilterAllowedReposWithMirrors is like FilterAllowedRepos and also rewrites
// external image refs through configured pull-only registry mirrors so mirrored
// public/proxy repositories receive read-only pull tokens.
func FilterAllowedReposWithMirrors(
	registry, tenantPrefix, publicPrefix string,
	refs []string,
	mirrors map[string]string,
) []string {
	if len(refs) == 0 {
		return nil
	}
	expanded := make([]string, 0, len(refs)*2)
	for _, r := range refs {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		expanded = append(expanded, r)
		if rewritten, ok := rewriteMirroredImageRef(r, mirrors); ok {
			expanded = append(expanded, rewritten)
		}
	}
	return FilterAllowedRepos(registry, tenantPrefix, publicPrefix, expanded)
}

// FilterAllowedRepos extracts repository paths from OCI image references that reside
// on registry's host AND strictly match tenantPrefix or any prefix in publicPrefix
// (which may be comma-separated, always requiring a trailing slash boundary so
// "team-a/" never matches "team-ab/").
func FilterAllowedRepos(registry, tenantPrefix, publicPrefix string, refs []string) []string {
	regHost := RegistryHost(registry)
	if regHost == "" || len(refs) == 0 {
		return nil
	}
	tp := ensureTrailingSlash(tenantPrefix)
	var publicPrefixes []string
	for part := range strings.SplitSeq(publicPrefix, ",") {
		if pp := ensureTrailingSlash(part); pp != "" {
			publicPrefixes = append(publicPrefixes, pp)
		}
	}
	if tp == "" && len(publicPrefixes) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, raw := range refs {
		ref := strings.TrimSpace(raw)
		if ref == "" {
			continue
		}
		host, rest, ok := strings.Cut(ref, "/")
		if !ok || !strings.EqualFold(host, regHost) {
			continue
		}
		// Strip @digest and :tag from the repository path.
		repo, _, _ := strings.Cut(rest, "@")
		if lastSlash := strings.LastIndex(repo, "/"); lastSlash >= 0 {
			if colon := strings.Index(repo[lastSlash:], ":"); colon >= 0 {
				repo = repo[:lastSlash+colon]
			}
		} else {
			repo, _, _ = strings.Cut(repo, ":")
		}
		repo = strings.Trim(repo, "/")
		if repo == "" || strings.Contains(repo, "..") || strings.ContainsAny(repo, " \t\r\n:,") {
			continue
		}
		allowed := tp != "" && strings.HasPrefix(repo, tp)
		if !allowed {
			for _, pp := range publicPrefixes {
				if strings.HasPrefix(repo, pp) {
					allowed = true
					break
				}
			}
		}
		if !allowed || seen[repo] {
			continue
		}
		seen[repo] = true
		out = append(out, repo)
	}
	slices.Sort(out)
	return out
}

func ensureTrailingSlash(p string) string {
	p = strings.TrimLeft(strings.TrimSpace(p), "/")
	if p == "" {
		return ""
	}
	if !strings.HasSuffix(p, "/") {
		return p + "/"
	}
	return p
}
