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
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
)

// maxAuthFileBytes bounds one dockerconfigjson file.
const maxAuthFileBytes = 1 << 20

// dirKeychain resolves credentials from dockerconfigjson files.
type dirKeychain struct {
	auths map[string]authn.AuthConfig
}

// LoadKeychain merges every *.json dockerconfigjson file in dirs, in order and
// sorted by name within a dir, later entries overriding earlier ones for the
// same registry. Missing dirs are skipped. With no dirs it returns an empty
// anonymous keychain so executor containers never fall back to host Docker config.
func LoadKeychain(dirs []string) (authn.Keychain, error) {
	kc := &dirKeychain{auths: map[string]authn.AuthConfig{}}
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
	for key, ac := range cfg.Auths {
		k.auths[normalizeAuthKey(key)] = ac
	}
	return nil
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
	ac, ok := k.auths[normalizeAuthKey(target.RegistryStr())]
	if !ok {
		return authn.Anonymous, nil
	}
	if ac == (authn.AuthConfig{}) {
		return authn.Anonymous, nil
	}
	return authn.FromConfig(ac), nil
}
