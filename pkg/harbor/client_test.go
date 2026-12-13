package harbor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHarborClientEnsureProjectOwnershipAndRobots(t *testing.T) {
	var mu sync.Mutex
	projects := map[string]int64{}
	labels := map[int64][]harborLabel{}
	quotas := map[int64]int64{}
	used := map[int64]int64{}
	robots := map[int64]rawRobot{}
	nextProjID := int64(10)
	nextRobotID := int64(100)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "admin" || pass != "secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v2.0/projects/"):
			name := strings.TrimPrefix(r.URL.Path, "/api/v2.0/projects/")
			id, exists := projects[name]
			if !exists {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(harborProject{ProjectID: id, Name: name})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2.0/projects":
			var req createProjectRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if _, exists := projects[req.ProjectName]; exists {
				w.WriteHeader(http.StatusConflict)
				return
			}
			nextProjID++
			projects[req.ProjectName] = nextProjID
			if req.StorageLimit != nil {
				quotas[nextProjID] = *req.StorageLimit
			}
			used[nextProjID] = 512
			w.WriteHeader(http.StatusCreated)

		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v2.0/projects/"):
			name := strings.TrimPrefix(r.URL.Path, "/api/v2.0/projects/")
			delete(projects, name)
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodGet && r.URL.Path == "/api/v2.0/labels":
			pid, _ := strconv.ParseInt(r.URL.Query().Get("project_id"), 10, 64)
			name := r.URL.Query().Get("name")
			var out []harborLabel
			for _, l := range labels[pid] {
				if name == "" || l.Name == name {
					out = append(out, l)
				}
			}
			_ = json.NewEncoder(w).Encode(out)

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2.0/labels":
			var l harborLabel
			_ = json.NewDecoder(r.Body).Decode(&l)
			labels[l.ProjectID] = append(labels[l.ProjectID], l)
			w.WriteHeader(http.StatusCreated)

		case r.Method == http.MethodGet && r.URL.Path == "/api/v2.0/quotas":
			pid, _ := strconv.ParseInt(r.URL.Query().Get("reference_id"), 10, 64)
			q, ok := quotas[pid]
			if !ok {
				_ = json.NewEncoder(w).Encode([]harborQuota{})
				return
			}
			_ = json.NewEncoder(w).Encode([]harborQuota{{
				ID:   pid,
				Hard: map[string]int64{"storage": q},
				Used: map[string]int64{"storage": used[pid]},
			}})

		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2.0/quotas/"):
			qid, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/api/v2.0/quotas/"), 10, 64)
			var body struct {
				Hard map[string]int64 `json:"hard"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			quotas[qid] = body.Hard["storage"]
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2.0/robots":
			var req CreateRobotRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			fullName := "robot$" + req.Name
			for _, existing := range robots {
				if existing.Name == fullName {
					w.WriteHeader(http.StatusConflict)
					return
				}
			}
			nextRobotID++
			rb := rawRobot{
				ID:        nextRobotID,
				Name:      fullName,
				Secret:    "sec-" + req.Name,
				ExpiresAt: time.Now().Add(30 * 24 * time.Hour).Unix(),
			}
			robots[rb.ID] = rb
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(rb)

		case r.Method == http.MethodGet && r.URL.Path == "/api/v2.0/robots":
			list := make([]rawRobot, 0, len(robots))
			for _, rb := range robots {
				list = append(list, rb)
			}
			_ = json.NewEncoder(w).Encode(list)

		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v2.0/robots/"):
			id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/api/v2.0/robots/"), 10, 64)
			delete(robots, id)
			w.WriteHeader(http.StatusOK)

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClientWithOptions(Config{
		URL:           srv.URL,
		Username:      "admin",
		Password:      "secret",
		PublicProject: "library",
	}, Options{AllowInsecureHTTP: true})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if got := c.ProjectName("team-a"); got != "team-a" {
		t.Fatalf("ProjectName default = %q, want team-a", got)
	}

	ctx := context.Background()
	p1, err := c.EnsureProject(ctx, EnsureProjectRequest{
		Name:              "team-a",
		StorageQuotaBytes: 1024,
		Owner:             "bz1-dev1/uid-1",
	})
	if err != nil || p1.ProjectID <= 0 || !p1.Created {
		t.Fatalf("EnsureProject create: p=%+v err=%v", p1, err)
	}

	// Idempotent reconcile with same owner and updated quota.
	p2, err := c.EnsureProject(ctx, EnsureProjectRequest{
		Name:              "team-a",
		StorageQuotaBytes: 2048,
		Owner:             "bz1-dev1/uid-1",
	})
	if err != nil || p2.ProjectID != p1.ProjectID || p2.Created {
		t.Fatalf("EnsureProject idempotent: p=%+v err=%v", p2, err)
	}
	if p2.StorageUsedBytes == nil || *p2.StorageUsedBytes != 512 {
		t.Fatalf("StorageUsedBytes = %v, want 512", p2.StorageUsedBytes)
	}
	mu.Lock()
	gotQuota := quotas[p1.ProjectID]
	mu.Unlock()
	if gotQuota != 2048 {
		t.Fatalf("quota not synced: got %d want 2048", gotQuota)
	}

	// Different cluster/namespace owner without AllowAdopt must conflict.
	if _, err := c.EnsureProject(ctx, EnsureProjectRequest{
		Name:  "team-a",
		Owner: "other-cluster/uid-2",
	}); !errors.Is(err, ErrProjectConflict) {
		t.Fatalf("expected ErrProjectConflict, got %v", err)
	}

	// Even with AllowAdopt=true, stealing a project owned by another tenant/cluster must conflict.
	if _, err := c.EnsureProject(ctx, EnsureProjectRequest{
		Name:       "team-a",
		Owner:      "other-cluster/uid-2",
		AllowAdopt: true,
	}); !errors.Is(err, ErrProjectConflict) {
		t.Fatalf("cross-owner AllowAdopt must fail with ErrProjectConflict, got %v", err)
	}

	rb1, err := c.CreateRobot(ctx, CreateRobotRequest{Name: "team-a-pull-a"})
	if err != nil || rb1.Secret == "" {
		t.Fatalf("CreateRobot: rb=%+v err=%v", rb1, err)
	}
	rb2, err := c.CreateRobot(ctx, CreateRobotRequest{Name: "team-a-pull-a"})
	if err != nil || rb2.ID == rb1.ID {
		t.Fatalf("CreateRobot conflict recreate: rb1=%+v rb2=%+v err=%v", rb1, rb2, err)
	}

	cfgBytes, err := DockerConfigJSON("cr.example.com:7443", rb2.Name, rb2.Secret)
	if err != nil {
		t.Fatalf("DockerConfigJSON: %v", err)
	}
	var parsed struct {
		Auths map[string]map[string]string `json:"auths"`
	}
	if err := json.Unmarshal(cfgBytes, &parsed); err != nil {
		t.Fatalf("unmarshal dockerconfigjson: %v", err)
	}
	wantAuth := base64.StdEncoding.EncodeToString([]byte(rb2.Name + ":" + rb2.Secret))
	if parsed.Auths["cr.example.com:7443"]["auth"] != wantAuth {
		t.Fatalf("unexpected auth %q", parsed.Auths["cr.example.com:7443"]["auth"])
	}
}

func TestEnsureProjectTreatsRobotForbiddenAsMissing(t *testing.T) {
	var mu sync.Mutex
	projects := map[string]int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/api/v2.0/projects":
			if _, ok := projects[r.URL.Query().Get("project_name")]; ok {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v2.0/projects/"):
			name := strings.TrimPrefix(r.URL.Path, "/api/v2.0/projects/")
			id, ok := projects[name]
			if !ok {
				http.Error(w, `{"errors":[{"code":"FORBIDDEN"}]}`, http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(harborProject{ProjectID: id, Name: name})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2.0/projects":
			var req createProjectRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			projects[req.ProjectName] = 7
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2.0/labels":
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2.0/labels":
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClientWithOptions(
		Config{URL: srv.URL, Username: "robot$imgbuild", Password: "pw", ClusterName: "c1"},
		Options{AllowInsecureHTTP: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	p, err := c.EnsureProject(context.Background(), EnsureProjectRequest{Name: "team-a", Owner: "c1/uid"})
	if err != nil {
		t.Fatalf("EnsureProject: %v", err)
	}
	if !p.Created || p.ProjectID != 7 {
		t.Fatalf("project not created: %+v", p)
	}
}

func TestHarborClientSecurityHardeningAndTransportTuning(t *testing.T) {
	if _, err := NewClient(Config{URL: "http://harbor.local"}); err == nil {
		t.Fatal("expected plain http:// URL to be rejected without AllowInsecureHTTP")
	}
	if _, err := NewClient(Config{URL: "ftp://harbor.local"}); err == nil {
		t.Fatal("expected non-http(s) URL to be rejected")
	}
	if _, err := NewClient(Config{URL: "https://"}); err == nil {
		t.Fatal("expected empty host URL to be rejected")
	}

	hc, err := NewClient(Config{URL: "https://cr.example.com:8443/"})
	if err != nil {
		t.Fatalf("NewClient https: %v", err)
	}
	if got := hc.RegistryHost(); got != "cr.example.com:8443" {
		t.Fatalf("RegistryHost = %q, want cr.example.com:8443", got)
	}
	tr, ok := hc.httpClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", hc.httpClient.Transport)
	}
	if tr.MaxIdleConns != 100 || tr.MaxIdleConnsPerHost != 64 || tr.MaxConnsPerHost != 64 {
		t.Fatalf("unexpected transport pool limits: idle=%d idlePerHost=%d maxPerHost=%d",
			tr.MaxIdleConns, tr.MaxIdleConnsPerHost, tr.MaxConnsPerHost)
	}

	targetHit := false
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/steal", http.StatusFound)
	}))
	defer redirSrv.Close()

	redirClient, err := NewClientWithOptions(
		Config{URL: redirSrv.URL, Username: "admin", Password: "secret"},
		Options{AllowInsecureHTTP: true},
	)
	if err != nil {
		t.Fatalf("NewClientWithOptions: %v", err)
	}
	if _, _, err := redirClient.ProjectOwner(context.Background(), "team-a"); !errors.Is(err, ErrRedirectDisallowed) {
		t.Fatalf("expected ErrRedirectDisallowed, got %v", err)
	}
	if targetHit {
		t.Fatal("redirect target was contacted; BasicAuth could have leaked")
	}

	dirtyBody := "line1\r\nline2\x00\x1b[31m\t" + strings.Repeat("X", 1200)
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(dirtyBody))
	}))
	defer errSrv.Close()

	errClient, err := NewClientWithOptions(Config{URL: errSrv.URL}, Options{AllowInsecureHTTP: true})
	if err != nil {
		t.Fatalf("NewClientWithOptions: %v", err)
	}
	_, _, callErr := errClient.ProjectOwner(context.Background(), "team-a")
	if callErr == nil {
		t.Fatal("expected error on 500 response")
	}
	msg := callErr.Error()
	if strings.ContainsAny(msg, "\r\n\x00\x1b") {
		t.Fatalf("error message contains unsanitized control characters: %q", msg)
	}
	_, after, ok := strings.Cut(msg, "status 500: ")
	if !ok {
		t.Fatalf("unexpected error format: %q", msg)
	}
	if len(after) > maxErrorBodyBytes {
		t.Fatalf("sanitized error body len = %d > %d", len(after), maxErrorBodyBytes)
	}
	if !strings.HasSuffix(after, "...") {
		t.Fatalf("expected truncated error body to end with '...', got %q", after)
	}
}

func TestDeleteRobotByNamePaginationAndExactMatch(t *testing.T) {
	var mu sync.Mutex
	var deletedIDs []int64
	var pagesRequested []int
	deletedTarget := false
	nextID := int64(500)

	allRobots := make([]rawRobot, 0, 105)
	for i := 1; i <= 100; i++ {
		allRobots = append(allRobots, rawRobot{
			ID:    int64(i),
			Name:  "robot$team-a-pull-a-extra-" + strconv.Itoa(i),
			Level: "system",
		})
	}
	allRobots = append(allRobots,
		rawRobot{ID: 201, Name: "robot$other+team-a-pull-a", Level: "project"},
		rawRobot{ID: 202, Name: "robot$team-a-pull-a", Level: "system"},
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2.0/robots":
			var req CreateRobotRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if !deletedTarget {
				w.WriteHeader(http.StatusConflict)
				return
			}
			nextID++
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(rawRobot{
				ID:        nextID,
				Name:      "robot$" + req.Name,
				Secret:    "fresh-secret",
				ExpiresAt: time.Now().Add(24 * time.Hour).Unix(),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2.0/robots":
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			pageSize, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
			if page < 1 {
				page = 1
			}
			if pageSize <= 0 {
				pageSize = 50
			}
			pagesRequested = append(pagesRequested, page)
			start := (page - 1) * pageSize
			if start >= len(allRobots) {
				_ = json.NewEncoder(w).Encode([]rawRobot{})
				return
			}
			end := min(start+pageSize, len(allRobots))
			_ = json.NewEncoder(w).Encode(allRobots[start:end])
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v2.0/robots/"):
			id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/api/v2.0/robots/"), 10, 64)
			deletedIDs = append(deletedIDs, id)
			if id == 202 {
				deletedTarget = true
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClientWithOptions(Config{URL: srv.URL}, Options{AllowInsecureHTTP: true})
	if err != nil {
		t.Fatalf("NewClientWithOptions: %v", err)
	}
	rb, err := c.CreateRobot(context.Background(), CreateRobotRequest{Name: "team-a-pull-a"})
	if err != nil {
		t.Fatalf("CreateRobot across paginated conflict: %v", err)
	}
	if rb.ID != 501 || rb.Secret != "fresh-secret" {
		t.Fatalf("unexpected recreated robot: %+v", rb)
	}
	if len(pagesRequested) != 2 || pagesRequested[0] != 1 || pagesRequested[1] != 2 {
		t.Fatalf("expected pages [1 2] requested, got %v", pagesRequested)
	}
	if len(deletedIDs) != 1 || deletedIDs[0] != 202 {
		t.Fatalf("expected ONLY exact system robot ID 202 deleted, got %v", deletedIDs)
	}
}

func TestNewClientAllowsEmptyPublicProject(t *testing.T) {
	c, err := NewClientWithOptions(Config{
		URL:           "https://harbor.example.com",
		PublicProject: "",
	}, Options{})
	if err != nil {
		t.Fatalf("NewClientWithOptions: %v", err)
	}
	if got := c.Config().PublicProject; got != "" {
		t.Fatalf("PublicProject = %q, want empty", got)
	}
	if got := c.PublicOCIPrefix(); got != "" {
		t.Fatalf("PublicOCIPrefix = %q, want empty", got)
	}
}
