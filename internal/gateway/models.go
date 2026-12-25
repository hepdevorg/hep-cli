package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Model is one entry of the harness model listing: a model slug, or a row
// that belongs to no slug (owner decision D6).
type Model struct {
	ID   string
	Name string
	// OwnedBy is the maker the gateway names ("anthropic"), when it does.
	OwnedBy         string
	ContextLength   int64
	EndpointTypes   []string
	ReasoningLevels []string
	DefaultLevel    string
	// Credential is what serves the person's requests for the model.
	Credential Credential
}

// Credential is a listed model's provider and who pays it. With several
// connections it is the first one's, and ConnectionID is "".
type Credential struct {
	Provider     string `json:"provider"`
	ConnectionID string `json:"connection_id"`
	Billing      string `json:"billing"`
}

// listedModel is the subset of a /v1/models entry hep reads. Slug entries
// carry members; row entries carry model_slug (null when the row belongs to
// no slug) and the row facts.
type listedModel struct {
	ModelSlug       *string    `json:"model_slug"`
	ID              string     `json:"id"`
	Name            string     `json:"name"`
	OwnedBy         string     `json:"owned_by"`
	DisplayName     string     `json:"display_name"`
	DefaultLevel    string     `json:"default_reasoning_level"`
	Members         []string   `json:"members"`
	Protocols       []string   `json:"protocols"`
	EndpointTypes   []string   `json:"supported_endpoint_types"`
	Credential      Credential `json:"hep_credential"`
	ReasoningLevels []string   `json:"supported_reasoning_levels"`
	ContextLength   int64      `json:"context_length"`
}

const maxModelList = 8 << 20

// credentialRefused is a model listing the Gateway answered 401: the
// credential itself, not a grant, was refused.
type credentialRefused string

func (e credentialRefused) Error() string { return string(e) }

// IsCredentialRefused reports a FetchModels error for a refused credential
// (401), as opposed to a missing grant or workspace access (403).
func IsCredentialRefused(err error) bool {
	_, refused := errors.AsType[credentialRefused](err)

	return refused
}

// FetchModels reads the harness model listing with key. It asks for
// view=harness (hepg#333); until the gateway serves that view it keeps the
// same entries itself: slugs, plus rows that belong to no slug, leaving out
// rows that serve no chat protocol (rerank, embeddings). A slug takes its
// facts from its first listed member row. IDs a harness configuration
// cannot hold safely are left out and returned as skipped.
func FetchModels(
	ctx context.Context,
	client *http.Client,
	profile Profile,
	key []byte,
	harness string,
) (models []Model, skipped []string, err error) {
	body, err := fetchListing(ctx, client, profile, key, harness, "/models?view=harness")
	if err != nil {
		return nil, nil, err
	}

	var list struct {
		Data []listedModel `json:"data"`
	}

	if err = sonic.Unmarshal(body, &list); err != nil {
		return nil, nil, fmt.Errorf("list models at %s: invalid response", profile.Gateway)
	}

	models, skipped = harnessView(list.Data)

	return models, skipped, nil
}

// fetchListing reads one of the gateway's model listings, at path below its
// API, with key.
func fetchListing(
	ctx context.Context,
	client *http.Client,
	profile Profile,
	key []byte,
	harness, path string,
) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, profile.API()+path, nil)
	if err != nil {
		return nil, err
	}

	request.Header.Set("Authorization", "Bearer "+string(key))
	request.Header.Set("Accept", "application/json")
	request.Header.Set("X-Harness-ID", harness)

	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("list models at %s: %w", profile.Gateway, err)
	}

	body, readErr := io.ReadAll(io.LimitReader(response.Body, maxModelList))
	if err = errors.Join(readErr, response.Body.Close()); err != nil {
		return nil, fmt.Errorf("list models at %s: %w", profile.Gateway, err)
	}

	switch {
	case response.StatusCode == http.StatusUnauthorized:
		return nil, exit.With(exit.Auth, credentialRefused(fmt.Sprintf(
			"%s refused the gateway key (HTTP 401): it is unknown, expired or revoked; create a %s key in %s",
			profile.Gateway, ScopedKeyPrefix, profile.KeysPage())))
	case response.StatusCode == http.StatusForbidden:
		if grant := RequiredGrant(body); grant != "" {
			return nil, exit.New(exit.Auth, fmt.Sprintf(
				"%s refused the gateway key (HTTP 403): it lacks the %s grant; create a key with it in %s",
				profile.Gateway, grant, profile.KeysPage()))
		}

		return nil, exit.New(exit.Auth, fmt.Sprintf(
			"%s refused the gateway key (HTTP 403): it lacks a grant or workspace access; check it in %s",
			profile.Gateway, profile.KeysPage()))
	case response.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("list models at %s: HTTP %d", profile.Gateway, response.StatusCode)
	}

	return body, nil
}

// chats reports whether a listed row serves a protocol a harness chats
// through. A row without protocols (a gateway before they were listed) does.
func (m *listedModel) chats() bool {
	if len(m.Protocols) == 0 {
		return true
	}

	for _, protocol := range m.Protocols {
		switch protocol {
		case "chat", "responses", "messages":
			return true
		}
	}

	return false
}

// harnessView keeps slugs and slug-less rows that a harness can chat with.
func harnessView(entries []listedModel) ([]Model, []string) {
	rows := make(map[string]listedModel, len(entries))

	for _, entry := range entries {
		if entry.Members == nil {
			rows[entry.ID] = entry
		}
	}

	models := make([]Model, 0, len(entries))

	for _, entry := range entries {
		switch {
		case entry.ID == "":
			continue
		case entry.Members != nil:
			model := Model{ID: entry.ID, Name: entry.DisplayName}
			if len(entry.Members) > 0 {
				if row, ok := rows[entry.Members[0]]; ok {
					if !row.chats() {
						continue
					}

					model.OwnedBy = row.OwnedBy
					model.ContextLength = row.ContextLength
					model.EndpointTypes = row.EndpointTypes
					model.ReasoningLevels = row.ReasoningLevels
					model.DefaultLevel = row.DefaultLevel
					model.Credential = row.Credential
				}
			}

			models = append(models, model)
		case entry.ModelSlug == nil && entry.chats():
			name := entry.DisplayName
			if name == "" {
				name = entry.Name
			}

			models = append(models, Model{
				ID: entry.ID, Name: name, OwnedBy: entry.OwnedBy, ContextLength: entry.ContextLength,
				EndpointTypes:   entry.EndpointTypes,
				ReasoningLevels: entry.ReasoningLevels, DefaultLevel: entry.DefaultLevel, Credential: entry.Credential,
			})
		}
	}

	sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })

	kept := models[:0]

	var skipped []string

	for _, model := range models {
		if !validModelID.MatchString(model.ID) {
			skipped = append(skipped, model.ID)

			continue
		}

		if model.Name == "" {
			model.Name = model.ID
		}

		kept = append(kept, model)
	}

	return kept, skipped
}

// validModelID is what a model ID may hold: harness configurations embed it
// verbatim (OpenCode expands {env:…} and {file:…} in its raw text).
var validModelID = regexp.MustCompile(`^[A-Za-z0-9._:/@+-]{1,128}$`)
