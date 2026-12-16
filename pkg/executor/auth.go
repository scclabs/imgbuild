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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
)

// maxAuthFileBytes bounds one dockerconfigjson file.
const maxAuthFileBytes = 1 << 20

// dirKeychain resolves credentials from dockerconfigjson files, retaining
// earlier fallback entries per registry host so repository-scoped bearer tokens
// fall through cleanly to user pull Secrets or anonymous auth for other repos.
type dirKeychain struct {
	auths map[string][]authn.AuthConfig
}

// LoadKeychain merges every *.json dockerconfigjson file in dirs, in order and
// sorted by name within a dir, later entries taking precedence over earlier ones
// for the same registry. Missing dirs are skipped. With no dirs it returns an
// empty anonymous keychain so executor containers never fall back to host Docker config.
func LoadKeychain(dirs []string) (authn.Keychain, error) {
	kc := &dirKeychain{auths: map[string][]authn.AuthConfig{}}
	if len(dirs) == 0 {
		return kc, nil
	}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read auth dir %q: %w", dir, err)
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".json") && !strings.HasPrefix(e.Name(), ".") {
				names = append(names, e.Name())
			}
		}
		slices.Sort(names)
		for _, n := range names {
			if err := kc.loadFile(filepath.Join(dir, n)); err != nil {
				return nil, err
			}
		}
	}
	return kc, nil
}

func (k *dirKeychain) loadFile(p string) error {
	info, err := os.Stat(p)
	if err != nil {
		return fmt.Errorf("stat auth file %q: %w", p, err)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	if info.Size() > maxAuthFileBytes {
		return fmt.Errorf("auth file %q is larger than %d bytes", p, maxAuthFileBytes)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return fmt.Errorf("read auth file %q: %w", p, err)
	}
	var cfg struct {
		Auths map[string]authn.AuthConfig `json:"auths"`
	}
	// The error text omits the payload so credentials never reach logs.
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("auth file %q is not a valid dockerconfigjson", p)
	}
	// Sort keys deterministically and skip empty sub-path token metadata entries
	// (e.g. Docker Desktop's "https://index.docker.io/v1/access-token": {}) when
	// real credentials exist in the same file.
	fileBest := make(map[string]authn.AuthConfig, len(cfg.Auths))
	fileHasNonEmpty := make(map[string]bool, len(cfg.Auths))
	for _, rawKey := range slices.Sorted(maps.Keys(cfg.Auths)) {
		ac := cfg.Auths[rawKey]
		norm := normalizeAuthKey(rawKey)
		if ac == (authn.AuthConfig{}) && isAuxTokenSubpathKey(rawKey) && fileHasNonEmpty[norm] {
			continue
		}
		if ac == (authn.AuthConfig{}) && fileHasNonEmpty[norm] {
			continue
		}
		fileBest[norm] = ac
		if ac != (authn.AuthConfig{}) {
			fileHasNonEmpty[norm] = true
		}
	}
	for _, norm := range slices.Sorted(maps.Keys(fileBest)) {
		if k.auths == nil {
			k.auths = map[string][]authn.AuthConfig{}
		}
		k.auths[norm] = append(k.auths[norm], fileBest[norm])
	}
	return nil
}

func isAuxTokenSubpathKey(rawKey string) bool {
	k := strings.ToLower(strings.TrimSpace(rawKey))
	k = strings.TrimPrefix(strings.TrimPrefix(k, "https://"), "http://")
	_, pathPart, hasSlash := strings.Cut(k, "/")
	if !hasSlash {
		return false
	}
	pathPart = strings.Trim(pathPart, "/")
	return pathPart != "" && pathPart != "v1" && pathPart != "v2"
}

// normalizeAuthKey maps "https://index.docker.io/v1/", "docker.io" and the like
// to the registry host used by name.Registry.RegistryStr.
func normalizeAuthKey(key string) string {
	k := strings.ToLower(strings.TrimSpace(key))
	k = strings.TrimPrefix(strings.TrimPrefix(k, "https://"), "http://")
	k, _, _ = strings.Cut(k, "/")
	switch k {
	case "docker.io", "registry-1.docker.io", "index.docker.io":
		return name.DefaultRegistry
	}
	return k
}

// Resolve implements authn.Keychain.
func (k *dirKeychain) Resolve(target authn.Resource) (authn.Authenticator, error) {
	if k == nil || len(k.auths) == 0 {
		return authn.Anonymous, nil
	}
	candidates := k.auths[normalizeAuthKey(target.RegistryStr())]
	if len(candidates) == 0 {
		return authn.Anonymous, nil
	}
	repoPath := ""
	if repo, ok := target.(interface{ RepositoryStr() string }); ok {
		repoPath = strings.Trim(repo.RepositoryStr(), "/")
	}
	for _, ac := range slices.Backward(candidates) {
		if ac == (authn.AuthConfig{}) {
			return authn.Anonymous, nil
		}
		if ac.RegistryToken != "" && repoPath != "" && !jwtTokenCoversRepo(ac.RegistryToken, repoPath) {
			continue
		}
		return authn.FromConfig(ac), nil
	}
	return authn.Anonymous, nil
}

// jwtTokenCoversRepo reports whether token grants access to repoPath. Non-JWT
// opaque tokens and JWTs without a non-empty OCI "access" array claim return
// true so registries with custom token formats continue to use the configured token.
func jwtTokenCoversRepo(token, repoPath string) bool {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 {
		return true
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return true
	}
	var claims map[string]json.RawMessage
	if err := json.Unmarshal(payload, &claims); err != nil {
		return true
	}
	rawAccess, hasAccess := claims["access"]
	if !hasAccess {
		return true
	}
	var granted []struct {
		Type    string   `json:"type"`
		Name    string   `json:"name"`
		Actions []string `json:"actions"`
	}
	if err := json.Unmarshal(rawAccess, &granted); err != nil || len(granted) == 0 {
		return true
	}
	for _, g := range granted {
		if (g.Type == "repository" || g.Type == "") && (g.Name == repoPath || g.Name == "*") && len(g.Actions) > 0 {
			return true
		}
	}
	return false
}
