// Package harbor provides a minimal Harbor v2 REST client for provisioning
// namespace projects and dual-slot pull/push robot accounts.
package harbor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/scclabs/imgbuild/pkg/httpclient"
	"github.com/scclabs/imgbuild/pkg/netguard"
	"github.com/scclabs/imgbuild/pkg/registry"
)

// Compile-time checks that *Client implements registry.Provider and registry.ProjectPolicyProvider.
var (
	_ registry.Provider              = (*Client)(nil)
	_ registry.ProjectPolicyProvider = (*Client)(nil)
)

const (
	// DefaultProjectPrefix prefixes Harbor projects created for namespaces.
	// Empty means 1:1 with the Kubernetes namespace name.
	DefaultProjectPrefix = ""
	// DefaultPublicProject is the Harbor project holding platform public images.
	DefaultPublicProject = "public"
	// DefaultRobotTTL is the default lifetime of provisioned robot accounts (30d).
	DefaultRobotTTL = 30 * 24 * time.Hour
	// DefaultRotationGracePeriod is how long an old robot slot stays active after Secret switch.
	DefaultRotationGracePeriod = 10 * time.Minute
	// DefaultRotationThreshold triggers rotation when remaining TTL falls below 20%.
	DefaultRotationThreshold = 0.2
	// OwnerLabelName is the Harbor project-scoped label recording ownership.
	OwnerLabelName = "scclabs.dev/owner"

	maxErrorBodyBytes  = 512
	robotListPageSize  = 100
	maxRobotListPages  = 100
	defaultIdleConns   = 100
	defaultHostConns   = 64
	defaultHTTPTimeout = 30 * time.Second
)

// Type aliases expose backend-agnostic registry types directly from pkg/harbor.
type (
	Config               = registry.Config
	Project              = registry.Project
	ProjectInfo          = registry.ProjectInfo
	RobotAccount         = registry.RobotAccount
	Robot                = registry.Robot
	RobotAccess          = registry.RobotAccess
	Access               = registry.Access
	RobotPermission      = registry.RobotPermission
	Permission           = registry.Permission
	CreateRobotRequest   = registry.CreateRobotRequest
	EnsureProjectRequest = registry.EnsureProjectRequest
)

// Sentinel errors returned by Client methods.
var (
	// ErrProjectConflict is returned when an existing Harbor project is not owned
	// by the requesting namespace and adoption is not explicitly allowed.
	ErrProjectConflict = registry.ErrProjectConflict
	// ErrProjectNotEmpty is returned when Harbor refuses to delete a project that
	// still holds repositories or Helm charts.
	ErrProjectNotEmpty = registry.ErrProjectNotEmpty
	// ErrRedirectDisallowed is returned when an upstream Harbor endpoint replies
	// with an HTTP redirect, preventing BasicAuth credential leaks or downgrades.
	ErrRedirectDisallowed = errors.New("harbor client refuses HTTP redirects")
)

// Options configures optional Harbor client behaviors beyond registry.Config.
type Options struct {
	// AllowInsecureHTTP permits plain http:// Harbor URLs (intended for local tests only).
	AllowInsecureHTTP bool
}

// Client talks to Harbor's /api/v2.0 endpoints.
type Client struct {
	cfg          Config
	baseURL      string
	registryHost string
	httpClient   *http.Client
}

func refuseRedirect(*http.Request, []*http.Request) error {
	return ErrRedirectDisallowed
}

// NewClient creates a Harbor v2 client with defaults applied.
// Plain http:// URLs are rejected unless cfg.AllowInsecureHTTP is true.
func NewClient(cfg Config) (*Client, error) {
	return NewClientWithOptions(cfg, Options{AllowInsecureHTTP: cfg.AllowInsecureHTTP})
}

// NewClientWithOptions creates a Harbor v2 client with explicit Options.
func NewClientWithOptions(cfg Config, opts Options) (*Client, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	if base == "" {
		return nil, errors.New("harbor URL is required")
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid harbor URL %q", base)
	}
	allowHTTP := opts.AllowInsecureHTTP || cfg.AllowInsecureHTTP
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if !allowHTTP {
			return nil, fmt.Errorf("harbor URL %q uses insecure http:// scheme (requires https://)", base)
		}
	default:
		return nil, fmt.Errorf("harbor URL %q must use https:// scheme", base)
	}
	cfg.AllowInsecureHTTP = allowHTTP
	cfg.PublicProject = strings.TrimSpace(cfg.PublicProject)
	if cfg.RobotTTL <= 0 {
		cfg.RobotTTL = DefaultRobotTTL
	}
	if cfg.RotationGracePeriod <= 0 {
		cfg.RotationGracePeriod = DefaultRotationGracePeriod
	}
	if cfg.RotationThreshold <= 0 || cfg.RotationThreshold >= 1 {
		cfg.RotationThreshold = DefaultRotationThreshold
	}
	var hc *http.Client
	if cfg.HTTPClient != nil {
		cp := *cfg.HTTPClient
		cp.CheckRedirect = refuseRedirect
		hc = &cp
	} else {
		rootCAs, cerr := netguard.LoadRootCAs(cfg.CAFile)
		if cerr != nil {
			return nil, fmt.Errorf("load harbor CA file: %w", cerr)
		}
		hc = httpclient.NewSafeClient(httpclient.Options{
			Timeout:               defaultHTTPTimeout,
			MaxIdleConns:          defaultIdleConns,
			MaxIdleConnsPerHost:   defaultHostConns,
			MaxConnsPerHost:       defaultHostConns,
			MaxResponseBytes:      httpclient.DefaultMaxResponseBytes,
			InsecureSkipTLSVerify: cfg.Insecure,
			RootCAs:               rootCAs,
		})
		// Harbor surfaces a typed error instead of the generic 3xx response so
		// callers can distinguish a redirect attempt from an upstream failure.
		hc.CheckRedirect = refuseRedirect
	}
	return &Client{
		cfg:          cfg,
		baseURL:      base,
		registryHost: u.Host,
		httpClient:   hc,
	}, nil
}

// Config returns the normalized Harbor configuration.
func (c *Client) Config() Config { return c.cfg }

// BaseURL returns the normalized Harbor base URL without a trailing slash.
func (c *Client) BaseURL() string { return c.baseURL }

// RegistryHost returns the cached registry host[:port] used as the auth key in dockerconfigjson.
func (c *Client) RegistryHost() string { return c.registryHost }

// ProjectName returns the Harbor project name for a Kubernetes namespace.
func (c *Client) ProjectName(namespace string) string {
	return strings.ToLower(c.cfg.ProjectPrefix + namespace)
}

// OCIPrefix returns the OCI image prefix for a project (host/project).
func (c *Client) OCIPrefix(project string) string {
	return c.registryHost + "/" + project
}

// PublicOCIPrefix returns the OCI image prefix for the configured public project.
func (c *Client) PublicOCIPrefix() string {
	if c.cfg.PublicProject == "" {
		return ""
	}
	return c.registryHost + "/" + c.cfg.PublicProject
}

// ConsoleURL returns the Harbor Web UI URL for a numeric project ID.
func (c *Client) ConsoleURL(projectID int64) string {
	if projectID <= 0 {
		return c.baseURL + "/harbor/projects"
	}
	return fmt.Sprintf("%s/harbor/projects/%d/repositories", c.baseURL, projectID)
}

// ProjectAPIURL returns the Harbor v2 REST API URL for a project.
func (c *Client) ProjectAPIURL(project string) string {
	return c.baseURL + "/api/v2.0/projects/" + url.PathEscape(project)
}

type harborProject struct {
	ProjectID int64  `json:"project_id"`
	Name      string `json:"name"`
}

type createProjectRequest struct {
	ProjectName  string `json:"project_name"`
	Public       bool   `json:"public"`
	StorageLimit *int64 `json:"storage_limit,omitempty"`
}

type harborLabel struct {
	ID          int64  `json:"id,omitempty"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Scope       string `json:"scope"`
	ProjectID   int64  `json:"project_id"`
}

type harborQuota struct {
	ID   int64            `json:"id"`
	Hard map[string]int64 `json:"hard"`
	Used map[string]int64 `json:"used,omitempty"`
}

// EnsureProject creates a private Harbor project if it does not already exist,
// enforces ownership via Harbor project-scoped labels, and syncs storage quota.
func (c *Client) EnsureProject(ctx context.Context, req EnsureProjectRequest) (*Project, error) {
	p, found, err := c.getProject(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	if !found {
		created, err := c.createProject(ctx, req)
		if err != nil {
			return nil, err
		}
		if created {
			p, found, err = c.getProject(ctx, req.Name)
			if err != nil {
				return nil, err
			}
			if !found {
				return nil, fmt.Errorf("harbor project %q not found after creation", req.Name)
			}
			if req.Owner != "" {
				var labelErr error
				for attempt := range 3 {
					if labelErr = c.setProjectOwnerLabel(ctx, p.ProjectID, req.Owner); labelErr == nil {
						break
					}
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(time.Duration(attempt+1) * 100 * time.Millisecond):
					}
				}
				if labelErr != nil {
					return nil, labelErr
				}
			}
			return &Project{ProjectID: p.ProjectID, Name: p.Name, Owner: req.Owner, Created: true}, nil
		}
		// Someone else created it between our lookup and POST: fall through to
		// the ownership check instead of stamping our label on their project.
		p, found, err = c.getProject(ctx, req.Name)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("harbor project %q reported as existing but not found", req.Name)
		}
	}

	owner, err := c.getProjectOwnerLabel(ctx, p.ProjectID)
	if err != nil {
		return nil, err
	}
	if req.Owner != "" && owner != req.Owner {
		// Only unlabeled projects may be claimed (by KnownProjectID or explicit AllowAdopt).
		// Projects owned by another tenant/cluster must NEVER be adopted or shared via tenant spec.
		claim := owner == "" && (req.ClaimUnlabeled ||
			(req.KnownProjectID > 0 && req.KnownProjectID == p.ProjectID) ||
			req.AllowAdopt)
		if claim {
			if err := c.setProjectOwnerLabel(ctx, p.ProjectID, req.Owner); err != nil {
				return nil, err
			}
			owner = req.Owner
		} else {
			holder := owner
			if holder == "" {
				holder = "unmanaged"
			}
			return nil, fmt.Errorf(
				"%w: harbor project %q is owned by %s (expected %s)",
				ErrProjectConflict, req.Name, holder, req.Owner,
			)
		}
	}
	var usedBytes *int64
	if req.StorageQuotaBytes != 0 && (req.Owner == "" || owner == req.Owner) {
		// Only the owner sets the quota so sharing clusters do not fight over it.
		usedBytes, err = c.syncProjectQuota(ctx, p.ProjectID, req.StorageQuotaBytes)
		if err != nil {
			return nil, err
		}
	}
	return &Project{
		ProjectID:        p.ProjectID,
		Name:             p.Name,
		Owner:            owner,
		StorageUsedBytes: usedBytes,
	}, nil
}

// createProject POSTs a private project; it reports false when the project
// already exists (409).
func (c *Client) createProject(ctx context.Context, req EnsureProjectRequest) (bool, error) {
	reqBody := createProjectRequest{ProjectName: req.Name, Public: false}
	if req.StorageQuotaBytes != 0 {
		reqBody.StorageLimit = &req.StorageQuotaBytes
	}
	status, body, err := c.doJSON(ctx, http.MethodPost, "/api/v2.0/projects", reqBody)
	if err != nil {
		return false, err
	}
	switch status {
	case http.StatusCreated:
		return true, nil
	case http.StatusConflict:
		return false, nil
	default:
		return false, fmt.Errorf("create harbor project %q: status %d: %s", req.Name, status, sanitizeErrorBody(body))
	}
}

// ProjectOwner returns the ownership marker of an existing project ("" when
// unlabelled) and whether the project exists.
func (c *Client) ProjectOwner(ctx context.Context, name string) (string, bool, error) {
	p, found, err := c.getProject(ctx, name)
	if err != nil || !found {
		return "", found, err
	}
	owner, err := c.getProjectOwnerLabel(ctx, p.ProjectID)
	return owner, true, err
}

func (c *Client) getProjectOwnerLabel(ctx context.Context, projectID int64) (string, error) {
	path := fmt.Sprintf(
		"/api/v2.0/labels?scope=p&project_id=%d&page_size=100&name=%s",
		projectID, url.QueryEscape(OwnerLabelName),
	)
	status, body, err := c.doJSON(ctx, http.MethodGet, path, nil)
	if err != nil {
		return "", err
	}
	if status == http.StatusNotFound {
		return "", nil
	}
	if status != http.StatusOK {
		return "", fmt.Errorf(
			"list harbor project %d labels: status %d: %s",
			projectID, status, sanitizeErrorBody(body),
		)
	}
	var labels []harborLabel
	if err := json.Unmarshal(body, &labels); err != nil {
		return "", fmt.Errorf("decode harbor project %d labels: %w", projectID, err)
	}
	for _, l := range labels {
		if l.Name == OwnerLabelName {
			return strings.TrimSpace(l.Description), nil
		}
	}
	return "", nil
}

func (c *Client) setProjectOwnerLabel(ctx context.Context, projectID int64, owner string) error {
	payload := harborLabel{
		Name:        OwnerLabelName,
		Description: owner,
		Scope:       "p",
		ProjectID:   projectID,
	}
	status, body, err := c.doJSON(ctx, http.MethodPost, "/api/v2.0/labels", payload)
	if err != nil {
		return err
	}
	if status == http.StatusCreated || status == http.StatusOK || status == http.StatusConflict {
		return nil
	}
	return fmt.Errorf(
		"create harbor owner label on project %d: status %d: %s",
		projectID, status, sanitizeErrorBody(body),
	)
}

func (c *Client) syncProjectQuota(ctx context.Context, projectID, storageBytes int64) (*int64, error) {
	path := fmt.Sprintf("/api/v2.0/quotas?reference=project&reference_id=%d", projectID)
	status, body, err := c.doJSON(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, nil
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("list harbor project %d quotas: status %d: %s", projectID, status, sanitizeErrorBody(body))
	}
	var quotas []harborQuota
	if err := json.Unmarshal(body, &quotas); err != nil {
		return nil, fmt.Errorf("decode harbor project %d quotas: %w", projectID, err)
	}
	if len(quotas) == 0 {
		return nil, nil
	}
	q := quotas[0]
	var used *int64
	if v, ok := q.Used["storage"]; ok {
		vCopy := v
		used = &vCopy
	}
	if cur, ok := q.Hard["storage"]; ok && cur == storageBytes {
		return used, nil
	}
	update := map[string]any{"hard": map[string]int64{"storage": storageBytes}}
	uStatus, uBody, err := c.doJSON(ctx, http.MethodPut, fmt.Sprintf("/api/v2.0/quotas/%d", q.ID), update)
	if err != nil {
		return used, err
	}
	if uStatus != http.StatusOK && uStatus != http.StatusNoContent {
		return used, fmt.Errorf("update harbor quota %d: status %d: %s", q.ID, uStatus, sanitizeErrorBody(uBody))
	}
	return used, nil
}

// EnsureOIDCGroupMember binds an OIDC user group as ProjectAdmin (role_id=1) on a project.
func (c *Client) EnsureOIDCGroupMember(ctx context.Context, projectName, groupName string) error {
	groupName = strings.TrimSpace(groupName)
	if groupName == "" {
		return nil
	}
	payload := map[string]any{
		"role_id": 1,
		"member_group": map[string]any{
			"group_name": groupName,
			"group_type": 3, // OIDC group in Harbor v2
		},
	}
	membersPath := "/api/v2.0/projects/" + url.PathEscape(projectName) + "/members"
	status, body, err := c.doJSON(ctx, http.MethodPost, membersPath, payload)
	if err != nil {
		return err
	}
	if status == http.StatusCreated || status == http.StatusOK || status == http.StatusConflict {
		return nil
	}
	return fmt.Errorf(
		"bind harbor oidc group %q on project %q: status %d: %s",
		groupName, projectName, status, sanitizeErrorBody(body),
	)
}

// DeleteProject deletes an empty Harbor project by name. Missing projects (404) are ignored.
func (c *Client) DeleteProject(ctx context.Context, name string) error {
	if strings.TrimSpace(name) == "" {
		return nil
	}
	status, body, err := c.doJSON(ctx, http.MethodDelete, "/api/v2.0/projects/"+url.PathEscape(name), nil)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK, http.StatusNoContent, http.StatusNotFound:
		return nil
	case http.StatusPreconditionFailed:
		return fmt.Errorf("%w: %q: %s", ErrProjectNotEmpty, name, sanitizeErrorBody(body))
	}
	return fmt.Errorf("delete harbor project %q: status %d: %s", name, status, sanitizeErrorBody(body))
}

func (c *Client) getProject(ctx context.Context, name string) (*harborProject, bool, error) {
	status, body, err := c.doJSON(ctx, http.MethodGet, "/api/v2.0/projects/"+url.PathEscape(name), nil)
	if err != nil {
		return nil, false, err
	}
	if status == http.StatusNotFound {
		return nil, false, nil
	}
	if status == http.StatusForbidden {
		// Harbor answers 403 instead of 404 to non-admin principals (system
		// robots) reading a missing project. HEAD /projects?project_name= tells
		// the two apart without project-scoped permissions.
		exists, headErr := c.projectExists(ctx, name)
		if headErr == nil && !exists {
			return nil, false, nil
		}
	}
	if status != http.StatusOK {
		return nil, false, fmt.Errorf("get harbor project %q: status %d: %s", name, status, sanitizeErrorBody(body))
	}
	var p harborProject
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, false, fmt.Errorf("decode harbor project %q: %w", name, err)
	}
	return &p, true, nil
}

// projectExists checks a project name via HEAD /projects?project_name=, which
// returns 200 or 404 for any authenticated principal.
func (c *Client) projectExists(ctx context.Context, name string) (bool, error) {
	status, body, err := c.doJSON(ctx, http.MethodHead, "/api/v2.0/projects?project_name="+url.QueryEscape(name), nil)
	if err != nil {
		return false, err
	}
	switch status {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	}
	return false, fmt.Errorf("check harbor project %q: status %d: %s", name, status, sanitizeErrorBody(body))
}

type rawRobot struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Level     string `json:"level,omitempty"`
	Secret    string `json:"secret,omitempty"`
	ExpiresAt int64  `json:"expires_at"`
}

// CreateRobot creates a Harbor system-level robot account. If a robot with the
// same short name already exists (409 Conflict), it deletes the stale robot and
// recreates it so the caller always receives a valid secret.
func (c *Client) CreateRobot(ctx context.Context, req CreateRobotRequest) (*RobotAccount, error) {
	if req.Level == "" {
		req.Level = "system"
	}
	if req.Duration == 0 {
		days := max(int64(c.cfg.RobotTTL.Hours()/24), 1)
		req.Duration = days
	}

	status, body, err := c.doJSON(ctx, http.MethodPost, "/api/v2.0/robots", req)
	if err != nil {
		return nil, err
	}
	if status == http.StatusConflict {
		if err := c.deleteRobotByName(ctx, req.Name, req.Level); err != nil {
			return nil, err
		}
		status, body, err = c.doJSON(ctx, http.MethodPost, "/api/v2.0/robots", req)
		if err != nil {
			return nil, err
		}
	}
	if status != http.StatusCreated && status != http.StatusOK {
		return nil, fmt.Errorf("create harbor robot %q: status %d: %s", req.Name, status, sanitizeErrorBody(body))
	}
	var rr rawRobot
	if err := json.Unmarshal(body, &rr); err != nil {
		return nil, fmt.Errorf("decode harbor robot %q: %w", req.Name, err)
	}
	exp := time.Now().UTC().Add(time.Duration(req.Duration) * 24 * time.Hour)
	if rr.ExpiresAt > 0 {
		exp = time.Unix(rr.ExpiresAt, 0).UTC()
	}
	return &RobotAccount{
		ID:        rr.ID,
		Name:      rr.Name,
		Secret:    rr.Secret,
		ExpiresAt: exp,
	}, nil
}

func matchesExactRobotName(fullName, shortName string) bool {
	if shortName == "" {
		return false
	}
	if fullName == shortName {
		return true
	}
	if idx := strings.LastIndexAny(fullName, "$+"); idx >= 0 {
		return fullName[idx+1:] == shortName
	}
	return false
}

func (c *Client) deleteRobotByName(ctx context.Context, shortName, level string) error {
	q := url.QueryEscape("name=~" + shortName)
	for page := 1; page <= maxRobotListPages; page++ {
		path := fmt.Sprintf("/api/v2.0/robots?page=%d&page_size=%d&q=%s", page, robotListPageSize, q)
		status, body, err := c.doJSON(ctx, http.MethodGet, path, nil)
		if err != nil {
			return err
		}
		if status != http.StatusOK {
			return fmt.Errorf("list harbor robots for %q: status %d: %s", shortName, status, sanitizeErrorBody(body))
		}
		var list []rawRobot
		if err := json.Unmarshal(body, &list); err != nil {
			return fmt.Errorf("decode harbor robot list: %w", err)
		}
		if len(list) == 0 {
			return nil
		}
		for _, r := range list {
			if level != "" && r.Level != "" && r.Level != level {
				continue
			}
			if matchesExactRobotName(r.Name, shortName) {
				return c.DeleteRobot(ctx, r.ID)
			}
		}
		if len(list) < robotListPageSize {
			return nil
		}
	}
	return fmt.Errorf("harbor robot %q not found within %d pages", shortName, maxRobotListPages)
}

// DeleteRobot deletes a Harbor robot by ID. Missing robots (404) are ignored.
func (c *Client) DeleteRobot(ctx context.Context, id int64) error {
	if id <= 0 {
		return nil
	}
	status, body, err := c.doJSON(ctx, http.MethodDelete, fmt.Sprintf("/api/v2.0/robots/%d", id), nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound || status == http.StatusOK || status == http.StatusNoContent {
		return nil
	}
	return fmt.Errorf("delete harbor robot %d: status %d: %s", id, status, sanitizeErrorBody(body))
}

func (c *Client) doJSON(ctx context.Context, method, path string, payload any) (int, []byte, error) {
	var bodyReader io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.cfg.Username != "" {
		req.SetBasicAuth(c.cfg.Username, c.cfg.Password)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := httpclient.ReadLimited(resp.Body, httpclient.DefaultMaxResponseBytes)
	if err != nil {
		// An oversized body is rejected instead of buffered; the truncated
		// prefix is dropped because Harbor API payloads must be complete JSON.
		return resp.StatusCode, nil, fmt.Errorf("read harbor response: %w", err)
	}
	return resp.StatusCode, data, nil
}

// sanitizeErrorBody strips control characters, collapses newlines/tabs into single
// spaces, and truncates upstream HTTP error payloads to at most 512 bytes.
func sanitizeErrorBody(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(trimmed), maxErrorBodyBytes))
	truncated := false
	prevSpace := false
	for _, r := range string(trimmed) {
		var add string
		var single byte
		switch {
		case r == '\r' || r == '\n' || r == '\t':
			if prevSpace {
				continue
			}
			single = ' '
			prevSpace = true
		case r < 0x20 || r == 0x7f:
			continue
		case r < 0x80:
			single = byte(r)
			prevSpace = r == ' '
		default:
			if unicode.IsControl(r) {
				continue
			}
			add = string(r)
			prevSpace = false
		}
		need := 1
		if add != "" {
			need = len(add)
		}
		if b.Len()+need > maxErrorBodyBytes {
			truncated = true
			break
		}
		if add != "" {
			b.WriteString(add)
		} else {
			b.WriteByte(single)
		}
	}
	res := strings.TrimSpace(b.String())
	if truncated {
		const suffix = "..."
		if len(res) > maxErrorBodyBytes-len(suffix) {
			cut := maxErrorBodyBytes - len(suffix)
			for cut > 0 && !utf8.RuneStart(res[cut]) {
				cut--
			}
			res = res[:cut]
		}
		res += suffix
	}
	return res
}

// DockerConfigJSON builds a kubernetes.io/dockerconfigjson payload for a single registry host.
func DockerConfigJSON(host, username, secret string) ([]byte, error) {
	return registry.DockerConfigJSON(host, username, secret)
}
