// Package registry defines the backend-agnostic OCI registry DTOs and Provider
// interface used by ImageRegistryReconciler, allowing Harbor and alternative
// registry backends or in-memory test doubles to be plugged in interchangeably
// without coupling controllers to a concrete backend package.
package registry

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"time"
)

// RedactedValue replaces credential material in String and GoString output so
// fmt verbs (%v, %+v, %#v, %s) never leak secrets into logs, Events, or status.
const RedactedValue = "[REDACTED]"

// redacted reports value verbatim unless it is non-empty credential material.
func redacted(value string) string {
	if value == "" {
		return ""
	}
	return RedactedValue
}

// ErrProjectConflict is returned when an existing registry project is not owned
// by the requesting namespace and adoption is not explicitly allowed.
var ErrProjectConflict = errors.New("registry project ownership conflict")

// ErrProjectNotEmpty is returned when the registry refuses to delete a project
// that still holds repositories or artifacts.
var ErrProjectNotEmpty = errors.New("registry project is not empty")

// Config configures container registry project and robot orchestration.
type Config struct {
	URL                 string
	Username            string
	Password            string
	Insecure            bool
	AllowInsecureHTTP   bool
	CAFile              string
	ClusterName         string
	ProjectPrefix       string
	PublicProject       string
	StorageQuotaBytes   int64
	RobotTTL            time.Duration
	RotationGracePeriod time.Duration
	RotationThreshold   float64
	HTTPClient          *http.Client
}

// String renders Config for logs with the Password field redacted. It
// implements fmt.Stringer so %v and %+v never leak registry credentials.
func (c Config) String() string {
	return fmt.Sprintf("registry.Config{URL:%q Username:%q Password:%q Insecure:%t AllowInsecureHTTP:%t "+
		"ClusterName:%q ProjectPrefix:%q PublicProject:%q StorageQuotaBytes:%d RobotTTL:%s "+
		"RotationGracePeriod:%s RotationThreshold:%v}",
		c.URL, c.Username, redacted(c.Password), c.Insecure, c.AllowInsecureHTTP,
		c.ClusterName, c.ProjectPrefix, c.PublicProject, c.StorageQuotaBytes, c.RobotTTL,
		c.RotationGracePeriod, c.RotationThreshold)
}

// GoString renders Config for %#v with the Password field redacted.
func (c Config) GoString() string {
	return fmt.Sprintf("registry.Config{URL:%q, Username:%q, Password:%q, Insecure:%t, "+
		"AllowInsecureHTTP:%t, ClusterName:%q, ProjectPrefix:%q, PublicProject:%q, "+
		"StorageQuotaBytes:%d, RobotTTL:%d, RotationGracePeriod:%d, RotationThreshold:%v}",
		c.URL, c.Username, redacted(c.Password), c.Insecure, c.AllowInsecureHTTP,
		c.ClusterName, c.ProjectPrefix, c.PublicProject, c.StorageQuotaBytes,
		int64(c.RobotTTL), int64(c.RotationGracePeriod), c.RotationThreshold)
}

// Project describes a reconciled OCI registry project.
type Project struct {
	ProjectID        int64
	Name             string
	Owner            string
	Created          bool
	StorageUsedBytes *int64
}

// ProjectInfo is an alias for Project preserved for caller compatibility.
type ProjectInfo = Project

// RobotAccount represents a registry robot credential.
type RobotAccount struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Secret    string    `json:"secret,omitempty"`
	ExpiresAt time.Time `json:"-"`
}

// String renders RobotAccount for logs with the Secret redacted.
func (r RobotAccount) String() string {
	return fmt.Sprintf("registry.RobotAccount{ID:%d Name:%q Secret:%q ExpiresAt:%s}",
		r.ID, r.Name, redacted(r.Secret), r.ExpiresAt.UTC().Format(time.RFC3339))
}

// GoString renders RobotAccount for %#v with the Secret redacted.
func (r RobotAccount) GoString() string {
	return fmt.Sprintf("registry.RobotAccount{ID:%d, Name:%q, Secret:%q, ExpiresAt:%d}",
		r.ID, r.Name, redacted(r.Secret), r.ExpiresAt.Unix())
}

// Robot is an alias for RobotAccount preserved for caller compatibility.
type Robot = RobotAccount

// RobotAccess describes one registry permission action on a resource.
type RobotAccess struct {
	Resource string `json:"resource"`
	Action   string `json:"action"`
}

// Access is an alias for RobotAccess preserved for caller compatibility.
type Access = RobotAccess

// RobotPermission scopes a set of RobotAccess rules to one registry project namespace.
type RobotPermission struct {
	Kind      string        `json:"kind"`
	Namespace string        `json:"namespace"`
	Access    []RobotAccess `json:"access"`
}

// Permission is an alias for RobotPermission preserved for caller compatibility.
type Permission = RobotPermission

// CreateRobotRequest describes a system-level robot scoped to specific projects.
type CreateRobotRequest struct {
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Level       string            `json:"level"`
	Duration    int64             `json:"duration"`
	Permissions []RobotPermission `json:"permissions"`
}

// EnsureProjectRequest configures registry project creation, ownership checks, and quota sync.
type EnsureProjectRequest struct {
	Name              string
	StorageQuotaBytes int64
	// Owner is the ownership marker stamped on projects this caller creates.
	Owner string
	// AllowAdopt binds to an existing project regardless of its owner marker.
	AllowAdopt bool
	// KnownProjectID is the project ID this caller previously reconciled. An
	// unlabelled project with this ID is re-labelled instead of reported as a
	// conflict (the label was lost or never written after creation).
	KnownProjectID int64
	// ClaimUnlabeled lets the caller claim an unlabelled project it already
	// provably uses (e.g. robots provisioned by an earlier operator release).
	ClaimUnlabeled bool
}

// Provider is the minimal backend-agnostic container-registry interface required
// by ImageRegistryReconciler.
type Provider interface {
	Config() Config
	RegistryHost() string
	ProjectName(namespace string) string
	OCIPrefix(project string) string
	PublicOCIPrefix() string
	ConsoleURL(projectID int64) string
	ProjectAPIURL(project string) string
	EnsureProject(ctx context.Context, req EnsureProjectRequest) (*Project, error)
	ProjectOwner(ctx context.Context, name string) (owner string, found bool, err error)
	EnsureOIDCGroupMember(ctx context.Context, projectName, groupName string) error
	DeleteProject(ctx context.Context, name string) error
	CreateRobot(ctx context.Context, req CreateRobotRequest) (*RobotAccount, error)
	DeleteRobot(ctx context.Context, id int64) error
}

// TagRetentionPolicy configures registry tag retention cleanup rules.
type TagRetentionPolicy struct {
	KeepLastCount     *int32
	KeepDays          *int32
	ExcludeTagPattern string
	Schedule          string
}

// ProjectPolicies describes optional declarative governance policies for a project.
type ProjectPolicies struct {
	AutoScan             *bool
	ImmutableTagPatterns []string
	TagRetention         *TagRetentionPolicy
}

// ProjectPolicyProvider is an optional Provider extension for syncing project-level
// Harbor policies (auto-scan, immutable tags, and tag retention rules).
type ProjectPolicyProvider interface {
	SyncProjectPolicies(ctx context.Context, projectID int64, projectName string, policies ProjectPolicies) error
}

// IsNil reports whether p is nil or a typed-nil interface value (e.g. (*harbor.Client)(nil)).
func IsNil(p Provider) bool {
	if p == nil {
		return true
	}
	v := reflect.ValueOf(p)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return v.IsNil()
	default:
		return false
	}
}

// DockerConfigJSON builds a kubernetes.io/dockerconfigjson payload for a single registry host.
func DockerConfigJSON(host, username, secret string) ([]byte, error) {
	auth := base64.StdEncoding.EncodeToString([]byte(username + ":" + secret))
	doc := map[string]any{
		"auths": map[string]any{
			host: map[string]string{
				"username": username,
				"password": secret,
				"auth":     auth,
			},
		},
	}
	return json.Marshal(doc)
}
