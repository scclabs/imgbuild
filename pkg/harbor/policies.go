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

package harbor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/scclabs/imgbuild/pkg/registry"
)

const (
	defaultRetentionSchedule = "0 0 2 * * *"
	harborSelectorKind       = "doublestar"
)

type projectMetadataUpdate struct {
	Metadata map[string]string `json:"metadata"`
}

type immutableSelector struct {
	Kind       string `json:"kind"`
	Decoration string `json:"decoration"`
	Pattern    string `json:"pattern"`
}

type immutableTagRule struct {
	ID             int64                          `json:"id,omitempty"`
	Disabled       bool                           `json:"disabled"`
	Action         string                         `json:"action"`
	Template       string                         `json:"template"`
	TagSelectors   []immutableSelector            `json:"tag_selectors"`
	ScopeSelectors map[string][]immutableSelector `json:"scope_selectors"`
}

type retentionRule struct {
	Priority       int                            `json:"priority,omitempty"`
	Disabled       bool                           `json:"disabled"`
	Action         string                         `json:"action"`
	Template       string                         `json:"template"`
	Params         map[string]any                 `json:"params,omitempty"`
	TagSelectors   []immutableSelector            `json:"tag_selectors"`
	ScopeSelectors map[string][]immutableSelector `json:"scope_selectors"`
}

type retentionTrigger struct {
	Kind     string            `json:"kind"`
	Settings map[string]string `json:"settings,omitempty"`
}

type retentionScope struct {
	Level string `json:"level"`
	Ref   int64  `json:"ref"`
}

type retentionPolicy struct {
	ID        int64            `json:"id,omitempty"`
	Algorithm string           `json:"algorithm"`
	Rules     []retentionRule  `json:"rules"`
	Trigger   retentionTrigger `json:"trigger"`
	Scope     retentionScope   `json:"scope"`
}

type projectDetail struct {
	ProjectID int64             `json:"project_id"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

// SyncProjectPolicies reconciles optional Harbor project policies: auto_scan,
// immutable tag rules, and tag retention policy.
func (c *Client) SyncProjectPolicies(
	ctx context.Context,
	projectID int64,
	projectName string,
	policies registry.ProjectPolicies,
) error {
	if policies.AutoScan != nil {
		if err := c.syncAutoScan(ctx, projectName, *policies.AutoScan); err != nil {
			return err
		}
	}
	if policies.ImmutableTagPatterns != nil {
		if err := c.syncImmutableTags(ctx, projectName, policies.ImmutableTagPatterns); err != nil {
			return err
		}
	}
	if policies.TagRetention != nil {
		if err := c.syncTagRetention(ctx, projectID, projectName, policies.TagRetention); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) syncAutoScan(ctx context.Context, projectName string, enabled bool) error {
	want := "false"
	if enabled {
		want = "true"
	}
	path := "/api/v2.0/projects/" + url.PathEscape(projectName)
	status, body, err := c.doJSON(ctx, http.MethodPut, path, projectMetadataUpdate{
		Metadata: map[string]string{"auto_scan": want},
	})
	if err != nil {
		return fmt.Errorf("sync harbor auto_scan for %s: %w", projectName, err)
	}
	if status != http.StatusOK && status != http.StatusNoContent {
		return fmt.Errorf("sync harbor auto_scan for %s: status %d: %s", projectName, status, sanitizeErrorBody(body))
	}
	return nil
}

func (c *Client) syncImmutableTags(ctx context.Context, projectName string, patterns []string) error {
	basePath := "/api/v2.0/projects/" + url.PathEscape(projectName) + "/immutabletagrules"
	var existing []immutableTagRule
	for page := 1; page <= 100; page++ {
		pagePath := fmt.Sprintf("%s?page=%d&page_size=100", basePath, page)
		status, body, err := c.doJSON(ctx, http.MethodGet, pagePath, nil)
		if err != nil {
			return fmt.Errorf("list harbor immutable tag rules for %s: %w", projectName, err)
		}
		if status != http.StatusOK {
			return fmt.Errorf("list harbor immutable tag rules for %s: status %d: %s",
				projectName, status, sanitizeErrorBody(body))
		}
		var pageItems []immutableTagRule
		if err := json.Unmarshal(body, &pageItems); err != nil {
			return fmt.Errorf("decode harbor immutable tag rules: %w", err)
		}
		existing = append(existing, pageItems...)
		if len(pageItems) < 100 {
			break
		}
	}
	want := make([]string, 0, len(patterns))
	wantSet := make(map[string]bool, len(patterns))
	for _, raw := range patterns {
		p := strings.TrimSpace(raw)
		if p != "" && !wantSet[p] {
			want = append(want, p)
			wantSet[p] = true
		}
	}
	have := make(map[string]bool, len(existing))
	for _, r := range existing {
		if r.Disabled || len(r.TagSelectors) != 1 {
			continue
		}
		pat := r.TagSelectors[0].Pattern
		if !wantSet[pat] && r.ID > 0 {
			delPath := fmt.Sprintf("%s/%d", basePath, r.ID)
			st, rb, derr := c.doJSON(ctx, http.MethodDelete, delPath, nil)
			if derr != nil {
				return fmt.Errorf("delete harbor immutable tag rule %d for %s: %w", r.ID, projectName, derr)
			}
			if st != http.StatusOK && st != http.StatusNoContent && st != http.StatusNotFound {
				return fmt.Errorf("delete harbor immutable tag rule %d for %s: status %d: %s",
					r.ID, projectName, st, sanitizeErrorBody(rb))
			}
			continue
		}
		have[pat] = true
	}
	for _, pat := range want {
		if have[pat] {
			continue
		}
		rule := immutableTagRule{
			Action:   "immutable",
			Template: "immutable_template",
			TagSelectors: []immutableSelector{{
				Kind:       harborSelectorKind,
				Decoration: "matches",
				Pattern:    pat,
			}},
			ScopeSelectors: map[string][]immutableSelector{
				"repository": {{
					Kind:       harborSelectorKind,
					Decoration: "repoMatches",
					Pattern:    "**",
				}},
			},
		}
		st, rb, rerr := c.doJSON(ctx, http.MethodPost, basePath, rule)
		if rerr != nil {
			return fmt.Errorf("create harbor immutable tag rule %q for %s: %w", pat, projectName, rerr)
		}
		if st != http.StatusCreated && st != http.StatusOK && st != http.StatusConflict {
			return fmt.Errorf("create harbor immutable tag rule %q for %s: status %d: %s",
				pat, projectName, st, sanitizeErrorBody(rb))
		}
	}
	return nil
}

func (c *Client) syncTagRetention(
	ctx context.Context,
	projectID int64,
	projectName string,
	pol *registry.TagRetentionPolicy,
) error {
	var rules []retentionRule
	tagSelector := immutableSelector{
		Kind:       harborSelectorKind,
		Decoration: "matches",
		Pattern:    "**",
	}
	if excl := strings.TrimSpace(pol.ExcludeTagPattern); excl != "" {
		tagSelector = immutableSelector{
			Kind:       harborSelectorKind,
			Decoration: "excludes",
			Pattern:    excl,
		}
	}
	repoScope := map[string][]immutableSelector{
		"repository": {{
			Kind:       harborSelectorKind,
			Decoration: "repoMatches",
			Pattern:    "**",
		}},
	}
	if pol.KeepLastCount != nil && *pol.KeepLastCount > 0 {
		rules = append(rules, retentionRule{
			Action:         "retain",
			Template:       "latestPushedK",
			Params:         map[string]any{"latestPushedK": *pol.KeepLastCount},
			TagSelectors:   []immutableSelector{tagSelector},
			ScopeSelectors: repoScope,
		})
	}
	if pol.KeepDays != nil && *pol.KeepDays > 0 {
		rules = append(rules, retentionRule{
			Action:         "retain",
			Template:       "nDaysSinceLastPush",
			Params:         map[string]any{"nDaysSinceLastPush": *pol.KeepDays},
			TagSelectors:   []immutableSelector{tagSelector},
			ScopeSelectors: repoScope,
		})
	}
	if len(rules) == 0 {
		return nil
	}
	schedule := strings.TrimSpace(pol.Schedule)
	if schedule == "" {
		schedule = defaultRetentionSchedule
	}
	payload := retentionPolicy{
		Algorithm: "or",
		Rules:     rules,
		Trigger: retentionTrigger{
			Kind:     "Schedule",
			Settings: map[string]string{"cron": schedule},
		},
		Scope: retentionScope{
			Level: "project",
			Ref:   projectID,
		},
	}

	retentionID, err := c.projectRetentionID(ctx, projectName)
	if err != nil {
		return err
	}
	if retentionID > 0 {
		payload.ID = retentionID
		st, body, perr := c.doJSON(ctx, http.MethodPut, fmt.Sprintf("/api/v2.0/retentions/%d", retentionID), payload)
		if perr != nil {
			return fmt.Errorf("update harbor retention policy %d for %s: %w", retentionID, projectName, perr)
		}
		if st != http.StatusOK && st != http.StatusNoContent {
			return fmt.Errorf("update harbor retention policy %d for %s: status %d: %s",
				retentionID, projectName, st, sanitizeErrorBody(body))
		}
		return nil
	}
	st, body, perr := c.doJSON(ctx, http.MethodPost, "/api/v2.0/retentions", payload)
	if perr != nil {
		return fmt.Errorf("create harbor retention policy for %s: %w", projectName, perr)
	}
	if st != http.StatusCreated && st != http.StatusOK {
		return fmt.Errorf("create harbor retention policy for %s: status %d: %s",
			projectName, st, sanitizeErrorBody(body))
	}
	return nil
}

func (c *Client) projectRetentionID(ctx context.Context, projectName string) (int64, error) {
	status, body, err := c.doJSON(ctx, http.MethodGet, "/api/v2.0/projects/"+url.PathEscape(projectName), nil)
	if err != nil {
		return 0, fmt.Errorf("get harbor project %s metadata: %w", projectName, err)
	}
	if status != http.StatusOK {
		return 0, fmt.Errorf("get harbor project %s metadata: status %d: %s",
			projectName, status, sanitizeErrorBody(body))
	}
	var detail projectDetail
	if err := json.Unmarshal(body, &detail); err != nil {
		return 0, fmt.Errorf("decode harbor project %s metadata: %w", projectName, err)
	}
	rawID := strings.TrimSpace(detail.Metadata["retention_id"])
	if rawID == "" {
		return 0, nil
	}
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil {
		return 0, nil
	}
	return id, nil
}
