package brain

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/pkg/brain/internal/contribution"
)

// Selector filters the candidates considered by the server before resolution.
type Selector struct {
	Scope       string     `json:"scope,omitempty"       yaml:"scope,omitempty"`
	Subject     string     `json:"subject,omitempty"     yaml:"subject,omitempty"`
	Path        string     `json:"path,omitempty"        yaml:"path,omitempty"`
	Tags        []string   `json:"tags,omitempty"        yaml:"tags,omitempty"`
	Kinds       []string   `json:"kinds,omitempty"       yaml:"kinds,omitempty"`
	Enforcement []string   `json:"enforcement,omitempty" yaml:"enforcement,omitempty"`
	Status      []string   `json:"status,omitempty"      yaml:"status,omitempty"`
	IDs         []string   `json:"ids,omitempty"         yaml:"ids,omitempty"`
	AppliesTo   *AppliesTo `json:"applies_to,omitempty"  yaml:"applies_to,omitempty"`
}

// AppliesTo restricts selectors by path patterns and languages.
type AppliesTo struct {
	Paths     []string `json:"paths,omitempty"     yaml:"paths,omitempty"`
	Languages []string `json:"languages,omitempty" yaml:"languages,omitempty"`
}

// Selection sets the include and exclude filters for rendering.
type Selection struct {
	Include []Selector `json:"include,omitempty" yaml:"include,omitempty"`
	Exclude []Selector `json:"exclude,omitempty" yaml:"exclude,omitempty"`
}

// RenderRequest requests one visibility tier and an optional upfront token budget.
type RenderRequest struct {
	Project            string     `json:"project"`
	Mode               string     `json:"mode"`
	Selection          Selection  `json:"selection"`
	CommittedSelection *Selection `json:"committed_selection,omitempty"`
	BudgetTokens       int        `json:"budget_tokens"`
	Check              bool       `json:"check,omitempty"`
}

// Rule is one path-scoped Markdown instruction file.
type Rule struct {
	Name    string `json:"name"`
	Content string `json:"content"`
}

// IgnoredExclude identifies a zero-based exclude in the submitted selection.
// Item IDs and other server-supplied detail are not part of CLI diagnostics.
type IgnoredExclude struct {
	SelectorIndex int    `json:"selector_index"`
	Reason        string `json:"reason"`
}

type Contribution struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// AGENTS.md has its own response field and configurable checkout path.
func ValidContributionPath(path string) bool {
	return path != "AGENTS.md" && contribution.ValidPath(path)
}

func IsReferenceAsset(path string) bool {
	return contribution.IsAsset(path)
}

func (c Contribution) AssetBytes() ([]byte, error) {
	return contribution.AssetBytes(c.Path, c.Content)
}

// Rendered holds the server-rendered files, without local management markers.
type Rendered struct {
	ETag            string           `json:"resolution_etag"`
	Agents          string           `json:"agents_md"`
	Files           []Contribution   `json:"files"`
	Rules           []Rule           `json:"rules"`
	Personal        string           `json:"personal_md"`
	IgnoredExcludes []IgnoredExclude `json:"ignored_excludes,omitempty"`
}

// Render obtains current Markdown for a project and visibility tier.
func (c *Client) Render(ctx context.Context, bearer string, input RenderRequest) (Rendered, error) {
	if !ValidProjectSlug(input.Project) {
		return Rendered{}, ErrResponse
	}

	if input.BudgetTokens == 0 {
		input.BudgetTokens = 4000
	}

	body, err := sonic.Marshal(input)
	if err != nil {
		return Rendered{}, ErrResponse
	}

	headers := http.Header{"Accept": {jsonType}, "Content-Type": {jsonType}}

	data, _, err := c.request(ctx, http.MethodPost, "/v1/render", bearer, body, headers)
	if err != nil {
		return Rendered{}, err
	}

	var result struct {
		ETag            string           `json:"resolution_etag"`
		Agents          *string          `json:"agents_md"`
		Files           []Contribution   `json:"files"`
		Rules           json.RawMessage  `json:"rules"`
		Personal        string           `json:"personal_md"`
		IgnoredExcludes []IgnoredExclude `json:"ignored_excludes"`
	}
	if sonic.Unmarshal(data, &result) != nil || result.ETag == "" || result.Agents == nil || len(result.Rules) == 0 {
		return Rendered{}, ErrResponse
	}

	if result.Files == nil || input.Mode == "personal" && len(result.Files) != 0 {
		return Rendered{}, ErrResponse
	}

	seen := make(map[string]bool, len(result.Files))
	for _, file := range result.Files {
		if !ValidContributionPath(file.Path) || seen[file.Path] || strings.TrimSpace(file.Content) == "" {
			return Rendered{}, ErrResponse
		}

		seen[file.Path] = true
	}

	for _, ignored := range result.IgnoredExcludes {
		if ignored.SelectorIndex < 0 || ignored.SelectorIndex >= len(input.Selection.Exclude) ||
			ignored.Reason != "mandatory_learning" && ignored.Reason != "accepted_decision" {
			return Rendered{}, ErrResponse
		}
	}

	out := Rendered{
		ETag:            result.ETag,
		Agents:          *result.Agents,
		Files:           result.Files,
		Personal:        result.Personal,
		IgnoredExcludes: result.IgnoredExcludes,
	}

	var rules []struct {
		Name    string  `json:"name"`
		Content *string `json:"content"`
	}

	if sonic.Unmarshal(result.Rules, &rules) != nil {
		return Rendered{}, ErrResponse
	}

	if len(rules) > 0 {
		out.Rules = make([]Rule, len(rules))
	}

	for i, rule := range rules {
		if rule.Name == "" || rule.Content == nil {
			return Rendered{}, ErrResponse
		}

		out.Rules[i] = Rule{Name: rule.Name, Content: *rule.Content}
	}

	return out, nil
}

// ResolveChain returns the vault scope paths for a project, or the default chain if omitted.
func (c *Client) ResolveChain(ctx context.Context, bearer, project string) ([]string, error) {
	headers := http.Header{"Accept": {jsonType}}

	path := "/v1/resolve"

	if project != "" {
		if !ValidProjectSlug(project) {
			return nil, ErrResponse
		}

		path += "?project=" + project
	}

	data, _, err := c.request(ctx, http.MethodGet, path, bearer, nil, headers)
	if err != nil {
		return nil, err
	}

	var result struct {
		Chain []string `json:"chain"`
		ETag  string   `json:"resolution_etag"`
	}
	if sonic.Unmarshal(data, &result) != nil || result.Chain == nil || result.ETag == "" {
		return nil, ErrResponse
	}

	return result.Chain, nil
}
