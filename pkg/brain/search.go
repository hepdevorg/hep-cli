package brain

import (
	"encoding/json"

	"github.com/bytedance/sonic"
)

// ContextRequest selects memory for context assembly or recall.
type ContextRequest struct {
	Project   string   `json:"project,omitempty"`
	Paths     []string `json:"paths,omitempty"`
	Languages []string `json:"languages,omitempty"`
	Query     string   `json:"query,omitempty"`
	Kinds     []string `json:"kinds,omitempty"`
	AsOf      string   `json:"as_of,omitempty"`
	Budget    int      `json:"budget_tokens"`
}

// SearchRequest selects one page of matches. Search uses Query; related uses
// exactly one of ItemID or Draft instead.
type SearchRequest struct {
	ContextRequest
	ItemID       string   `json:"item_id,omitempty"`
	Draft        string   `json:"draft,omitempty"`
	Scopes       []string `json:"scopes,omitempty"`
	States       []string `json:"states,omitempty"`
	Enforcement  string   `json:"enforcement,omitempty"`
	Origin       string   `json:"origin,omitempty"`
	Author       string   `json:"author,omitempty"`
	Session      string   `json:"session,omitempty"`
	ChangedSince string   `json:"changed_since,omitempty"`
	History      bool     `json:"history,omitempty"`
	Limit        int      `json:"limit,omitempty"`
	Cursor       string   `json:"cursor,omitempty"`
	// Match is "hybrid" (server default) or "keyword", which skips the embedding.
	Match string `json:"match,omitempty"`
	// Within is "chain" (server default) or "readable", every scope the caller can read.
	Within string `json:"within,omitempty"`
}

// SearchItem describes a matched revision, which may be an alternative rather
// than effective guidance.
type SearchItem struct {
	ID           string      `json:"id"`
	Path         string      `json:"path"`
	Kind         string      `json:"kind"`
	Title        string      `json:"title"`
	State        string      `json:"state"`
	Revision     int64       `json:"revision"`
	Origin       string      `json:"origin"`
	Enforcement  string      `json:"enforcement"`
	Effective    *bool       `json:"effective"`
	Reason       string      `json:"reason"`
	MatchBasis   string      `json:"match_basis,omitempty"`
	NextAction   string      `json:"next_action,omitempty"`
	OverriddenBy string      `json:"overridden_by,omitempty"`
	SupersededBy string      `json:"superseded_by,omitempty"`
	Supersedes   []string    `json:"supersedes"`
	Overrides    []string    `json:"overrides"`
	ValidFrom    string      `json:"valid_from"`
	ValidTo      string      `json:"valid_to,omitempty"`
	Untrusted    bool        `json:"untrusted"`
	Warning      string      `json:"warning,omitempty"`
	Objections   []Objection `json:"objections,omitempty"`
	Scope        struct {
		ID   string `json:"id"`
		Path string `json:"path"`
		Kind string `json:"kind"`
	} `json:"scope"`
	Provenance struct {
		User    string `json:"user"`
		Client  string `json:"client"`
		Session string `json:"session"`
		Key     string `json:"key"`
		Agent   string `json:"agent"`
	} `json:"provenance"`
	Score SearchScore `json:"score"`
}

// Objection is an open objection to a revision that this reader may see.
type Objection struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Revision int64  `json:"revision"`
	At       string `json:"at"`
}

// SearchScore exposes only the ranking signals available for this match.
type SearchScore struct {
	KeywordRank *int     `json:"keyword_rank,omitempty"`
	VectorRank  *int     `json:"vector_rank,omitempty"`
	Cosine      *float64 `json:"cosine,omitempty"`
	RRF         *float64 `json:"rrf,omitempty"`
}

// SearchResponse is one page of search or related results.
type SearchResponse struct {
	Text            *string         `json:"text"`
	Items           []SearchItem    `json:"items"`
	EstimatedTokens int             `json:"estimated_tokens"`
	ResolutionETag  string          `json:"resolution_etag"`
	Trace           json.RawMessage `json:"trace"`
	NextCursor      string          `json:"next_cursor,omitempty"`
}

// ParseSearchResponse rejects partial results rather than treating missing
// effectiveness or score fields as meaningful zero values.
func ParseSearchResponse(data []byte) (*SearchResponse, error) {
	var page SearchResponse
	if sonic.Unmarshal(data, &page) != nil || page.Text == nil || page.Items == nil {
		return nil, ErrResponse
	}

	for i := range page.Items {
		item := &page.Items[i]
		if !ValidID(item.ID) || item.Revision < 1 || item.Effective == nil || item.Score.RRF == nil ||
			(item.SupersededBy != "" && !ValidID(item.SupersededBy)) ||
			(item.OverriddenBy != "" && !ValidID(item.OverriddenBy)) {
			return nil, ErrResponse
		}
	}

	return &page, nil
}
