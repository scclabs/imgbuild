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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/scclabs/imgbuild/pkg/httpclient"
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
	// (for example, because the target Harbor project does not exist or the robot lacks access).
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
	Insecure bool
	// AllowedHosts lists extra hosts permitted to resolve to private addresses (in addition to Registry).
	AllowedHosts []string
	// AllowedCIDRs lists address ranges always permitted by netguard.
	AllowedCIDRs []string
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
	client          *http.Client
	policy          *netguard.Policy

	credMu   sync.Mutex
	credInfo os.FileInfo
	credUser string
	credPass string

	chalMu    sync.Mutex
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
		AllowedHosts:  allowedHosts,
		AllowedCIDRs:  cidrs,
		AllowLoopback: cfg.AllowLoopback,
		RootCAs:       rootCAs,
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	httpClient := &http.Client{
		Transport:     policy.Transport(cfg.Insecure),
		Timeout:       timeout,
		CheckRedirect: httpclient.RefuseRedirect,
	}
	e := &Exchanger{
		registryHost:    host,
		credentialsFile: credFile,
		insecure:        cfg.Insecure,
		client:          httpClient,
		policy:          policy,
	}
	// Fail fast on startup if credentials file is unreadable or malformed.
	if _, _, err := e.loadCredentials(); err != nil {
		return nil, err
	}
	return e, nil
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
	realm, service, err := e.getChallenge(ctx, false)
	if err != nil {
		return nil, err
	}
	tok, err := e.requestToken(ctx, realm, service, normScopes, user, pass)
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

func (e *Exchanger) getChallenge(ctx context.Context, forceRefresh bool) (string, string, error) {
	e.chalMu.Lock()
	if !forceRefresh && e.challenge.realm != "" && time.Since(e.challenge.fetchedAt) < challengeCacheTTL {
		realm, service := e.challenge.realm, e.challenge.service
		e.chalMu.Unlock()
		return realm, service, nil
	}
	e.chalMu.Unlock()

	realm, service, err := e.fetchChallenge(ctx)
	if err != nil {
		return "", "", err
	}

	e.chalMu.Lock()
	e.challenge = cachedChallenge{realm: realm, service: service, fetchedAt: time.Now()}
	e.chalMu.Unlock()
	return realm, service, nil
}

func (e *Exchanger) fetchChallenge(ctx context.Context) (string, string, error) {
	schemes := []string{"https"}
	if e.insecure {
		schemes = append(schemes, "http")
	}
	var lastErr error
	for _, scheme := range schemes {
		pingURL := scheme + "://" + e.registryHost + "/v2/"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, pingURL, nil)
		if err != nil {
			return "", "", fmt.Errorf("build /v2/ challenge request: %w", err)
		}
		resp, err := e.client.Do(req)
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

	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token exchange request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, rerr := httpclient.ReadLimited(resp.Body, maxTokenResponseBytes)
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

// verifyGrantedScopes inspects the JWT "access" claim when present (Harbor and
// Docker Distribution always emit it) and ensures every requested push scope was
// actually granted. When a Harbor project does not exist, Harbor returns HTTP 200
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
// additionally applies pull-only RegistryMirrors to external FROM references so
// builds pulling upstream public images through a same-registry Harbor Proxy
// Cache receive read-only ":pull" scopes for both pulling and cross-repo blob
// mounting.
func ExtractAllowedBaseReposWithMirrors(
	registry, tenantPrefix, publicPrefix, dockerfile string,
	buildArgs map[string]string,
	mirrors map[string]string,
) []string {
	if strings.TrimSpace(dockerfile) == "" {
		return nil
	}
	args := map[string]string{}
	maps.Copy(args, buildArgs)
	stages := map[string]bool{}
	var refs []string
	for _, line := range joinDockerfileLines(dockerfile) {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		kw := strings.ToUpper(fields[0])
		switch kw {
		case "ARG":
			for _, tok := range fields[1:] {
				k, def, hasDef := strings.Cut(tok, "=")
				if k == "" {
					continue
				}
				if _, already := args[k]; !already && hasDef {
					args[k] = strings.Trim(def, `"'`)
				}
			}
		case "FROM":
			idx := 1
			for idx < len(fields) && strings.HasPrefix(fields[idx], "--") {
				idx++
			}
			if idx >= len(fields) {
				continue
			}
			imgRef := expandDockerfileArgs(fields[idx], args)
			if idx+2 < len(fields) && strings.EqualFold(fields[idx+1], "AS") {
				stages[strings.ToLower(fields[idx+2])] = true
			}
			lower := strings.ToLower(imgRef)
			if lower == "scratch" || stages[lower] {
				continue
			}
			refs = append(refs, imgRef)
			if mirrored, ok := rewriteMirroredImageRef(imgRef, mirrors); ok {
				refs = append(refs, mirrored)
			}
		}
	}
	return FilterAllowedRepos(registry, tenantPrefix, publicPrefix, refs)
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
	cleanMirror = strings.TrimPrefix(strings.TrimPrefix(cleanMirror, "https://"), "http://")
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

func joinDockerfileLines(src string) []string {
	rawLines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	var out []string
	var cur strings.Builder
	for _, raw := range rawLines {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if before, ok := strings.CutSuffix(trimmed, `\`); ok {
			cur.WriteString(before)
			cur.WriteByte(' ')
			continue
		}
		cur.WriteString(trimmed)
		out = append(out, strings.TrimSpace(cur.String()))
		cur.Reset()
	}
	if cur.Len() > 0 {
		out = append(out, strings.TrimSpace(cur.String()))
	}
	return out
}

func expandDockerfileArgs(s string, args map[string]string) string {
	if !strings.Contains(s, "$") {
		return s
	}
	return os.Expand(s, func(key string) string {
		if v, ok := args[key]; ok {
			return v
		}
		return ""
	})
}
