package registry_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/scclabs/imgbuild/pkg/harbor"
	"github.com/scclabs/imgbuild/pkg/registry"
)

// Compile-time check that *harbor.Client satisfies registry.Provider directly.
var _ registry.Provider = (*harbor.Client)(nil)

type fakeProvider struct {
	cfg        registry.Config
	projects   map[string]registry.Project
	robots     map[int64]registry.RobotAccount
	nextID     int64
	oidcGroups map[string][]string
}

func (f *fakeProvider) Config() registry.Config         { return f.cfg }
func (f *fakeProvider) RegistryHost() string            { return "registry.example.com" }
func (f *fakeProvider) ProjectName(ns string) string    { return f.cfg.ProjectPrefix + ns }
func (f *fakeProvider) OCIPrefix(project string) string { return f.RegistryHost() + "/" + project }
func (f *fakeProvider) PublicOCIPrefix() string         { return f.RegistryHost() + "/" + f.cfg.PublicProject }
func (f *fakeProvider) ConsoleURL(_ int64) string {
	return "https://registry.example.com/harbor/projects"
}
func (f *fakeProvider) ProjectAPIURL(project string) string {
	return "https://registry.example.com/api/v2.0/projects/" + project
}

func (f *fakeProvider) EnsureProject(_ context.Context, req registry.EnsureProjectRequest) (*registry.Project, error) {
	if p, ok := f.projects[req.Name]; ok {
		if req.Owner != "" && p.Owner != req.Owner && !req.AllowAdopt {
			return nil, registry.ErrProjectConflict
		}
		return &p, nil
	}
	f.nextID++
	p := registry.Project{ProjectID: f.nextID, Name: req.Name, Owner: req.Owner, Created: true}
	f.projects[req.Name] = p
	return &p, nil
}

func (f *fakeProvider) ProjectOwner(_ context.Context, name string) (string, bool, error) {
	p, ok := f.projects[name]
	if !ok {
		return "", false, nil
	}
	return p.Owner, true, nil
}

func (f *fakeProvider) EnsureOIDCGroupMember(_ context.Context, projectName, groupName string) error {
	f.oidcGroups[projectName] = append(f.oidcGroups[projectName], groupName)
	return nil
}

func (f *fakeProvider) DeleteProject(_ context.Context, name string) error {
	delete(f.projects, name)
	return nil
}

func (f *fakeProvider) CreateRobot(_ context.Context, req registry.CreateRobotRequest) (*registry.RobotAccount, error) {
	f.nextID++
	r := registry.RobotAccount{
		ID:        f.nextID,
		Name:      "robot$" + req.Name,
		Secret:    "s3cr3t",
		ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
	}
	f.robots[r.ID] = r
	return &r, nil
}

func (f *fakeProvider) DeleteRobot(_ context.Context, id int64) error {
	delete(f.robots, id)
	return nil
}

func TestRegistryProviderInterfaceAndDockerConfigJSON(t *testing.T) {
	var p registry.Provider = &fakeProvider{
		cfg:        registry.Config{PublicProject: "public"},
		projects:   map[string]registry.Project{},
		robots:     map[int64]registry.RobotAccount{},
		oidcGroups: map[string][]string{},
	}

	ctx := context.Background()
	proj, err := p.EnsureProject(ctx, registry.EnsureProjectRequest{Name: "team-a", Owner: "cluster/ns-a"})
	if err != nil || !proj.Created || proj.ProjectID <= 0 {
		t.Fatalf("EnsureProject = (%+v, %v), want created project", proj, err)
	}
	if _, err := p.EnsureProject(ctx, registry.EnsureProjectRequest{Name: "team-a", Owner: "cluster/ns-b"}); err != registry.ErrProjectConflict {
		t.Fatalf("expected ErrProjectConflict, got %v", err)
	}
	owner, found, err := p.ProjectOwner(ctx, "team-a")
	if err != nil || !found || owner != "cluster/ns-a" {
		t.Fatalf("ProjectOwner = (%q, %v, %v)", owner, found, err)
	}
	robot, err := p.CreateRobot(ctx, registry.CreateRobotRequest{
		Name: "team-a-pull-a",
		Permissions: []registry.RobotPermission{{
			Kind:      "project",
			Namespace: "team-a",
			Access:    []registry.RobotAccess{{Resource: "repository", Action: "pull"}},
		}},
	})
	if err != nil || robot.ID <= 0 || robot.Secret == "" {
		t.Fatalf("CreateRobot = (%+v, %v)", robot, err)
	}
	raw, err := registry.DockerConfigJSON(p.RegistryHost(), robot.Name, robot.Secret)
	if err != nil {
		t.Fatalf("DockerConfigJSON: %v", err)
	}
	var parsed map[string]map[string]map[string]string
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal dockerconfigjson: %v", err)
	}
	if parsed["auths"]["registry.example.com"]["username"] != robot.Name {
		t.Fatalf("unexpected dockerconfigjson: %s", string(raw))
	}
	if err := p.DeleteRobot(ctx, robot.ID); err != nil {
		t.Fatalf("DeleteRobot: %v", err)
	}
	if err := p.DeleteProject(ctx, "team-a"); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}

	hc, err := harbor.NewClient(registry.Config{URL: "https://harbor.example.com"})
	if err != nil {
		t.Fatalf("harbor.NewClient: %v", err)
	}
	var provider registry.Provider = hc
	if got := provider.OCIPrefix("team-a"); got != "harbor.example.com/team-a" {
		t.Fatalf("OCIPrefix = %q, want harbor.example.com/team-a", got)
	}
}

func TestIsNil(t *testing.T) {
	if !registry.IsNil(nil) {
		t.Fatal("expected IsNil(nil) == true")
	}
	var typedNilHarbor *harbor.Client
	if !registry.IsNil(typedNilHarbor) {
		t.Fatal("expected IsNil((*harbor.Client)(nil)) == true")
	}
	var typedNilFake *fakeProvider
	if !registry.IsNil(typedNilFake) {
		t.Fatal("expected IsNil((*fakeProvider)(nil)) == true")
	}
	hc, err := harbor.NewClient(registry.Config{URL: "https://harbor.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if registry.IsNil(hc) {
		t.Fatal("expected IsNil(non-nil *harbor.Client) == false")
	}
}
