package imagebuild

import (
	"encoding/json"
	"fmt"
	"maps"
)

// MergeDockerConfigJSON merges one or more pull dockerconfigjson payloads with a
// push dockerconfigjson payload. Pull credentials are applied first and push
// credentials overlay them so push auth always wins on registry host collisions.
// Non-auth top-level fields from pushCfg (such as credHelpers) are preserved.
// Error messages intentionally omit secret payload bytes to prevent credential leakage.
func MergeDockerConfigJSON(pushCfg []byte, pullCfgs ...[]byte) ([]byte, error) {
	root, pushAuths, err := parseDockerConfig(pushCfg)
	if err != nil {
		return nil, fmt.Errorf("parse push dockerconfigjson: %w", err)
	}
	if len(pullCfgs) == 0 {
		return pushCfg, nil
	}

	mergedAuths := make(map[string]any, len(pushAuths))
	for i, raw := range pullCfgs {
		if len(raw) == 0 {
			continue
		}
		_, auths, err := parseDockerConfig(raw)
		if err != nil {
			return nil, fmt.Errorf("parse pull dockerconfigjson[%d]: %w", i, err)
		}
		maps.Copy(mergedAuths, auths)
	}
	maps.Copy(mergedAuths, pushAuths)
	root["auths"] = mergedAuths

	out, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("marshal merged dockerconfigjson: %w", err)
	}
	return out, nil
}

func parseDockerConfig(raw []byte) (map[string]any, map[string]any, error) {
	if len(raw) == 0 {
		return nil, nil, fmt.Errorf("empty dockerconfigjson")
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, nil, fmt.Errorf("invalid JSON payload")
	}
	if root == nil {
		root = map[string]any{}
	}
	auths := map[string]any{}
	if v, ok := root["auths"]; ok && v != nil {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, nil, fmt.Errorf("field \"auths\" is not a JSON object")
		}
		auths = m
	}
	return root, auths, nil
}
