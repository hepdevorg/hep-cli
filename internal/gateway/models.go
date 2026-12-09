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
	OwnedBy string
	// NativeModelID is the model's ID at its maker's own API
	// ("claude-opus-5-5"), when a maker's own route serves it.
	NativeModelID string
	// Billing is who pays for the model's requests (hep_credential.billing:
	// provider_subscription, provider_account or hepos_credits).
	Billing         string
	DefaultLevel    string
	ContextLength   int64
	MaxOutputTokens int64
	// EndpointTypes are the wires the gateway serves the model on natively,
	// preferred first: anthropic, openai-responses, openai (Chat).
	EndpointTypes   []string
	ReasoningLevels []string
	// InputModalities are text, image and file (documents), when known.
	InputModalities []string
	// ThinkingTypes are Anthropic's thinking types (adaptive, enabled,
	// disabled), when known.
	ThinkingTypes []string
}

// listedCredential is the part of an entry's hep_credential hep reads.
type listedCredential struct {
	Billing string `json:"billing"`
}

// listedModel is the subset of a /v1/models entry hep reads. Slug entries
// carry members; row entries carry model_slug (null when the row belongs to
// no slug) and the row facts.
type listedModel struct {
	ModelSlug       *string           `json:"model_slug"`
	Credential      *listedCredential `json:"hep_credential"`
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	OwnedBy         string            `json:"owned_by"`
	DisplayName     string            `json:"display_name"`
	DefaultLevel    string            `json:"default_reasoning_level"`
	NativeModelID   string            `json:"native_model_id"`
	Members         []string          `json:"members"`
	Protocols       []string          `json:"protocols"`
	EndpointTypes   []string          `json:"supported_endpoint_types"`
	ReasoningLevels []string          `json:"supported_reasoning_levels"`
	InputModalities []string          `json:"input_modalities"`
	ThinkingTypes   []string          `json:"thinking_types"`
	ContextLength   int64             `json:"context_length"`
	MaxOutputTokens int64             `json:"max_output_tokens"`
}

// model is the harness model of a listed row, named name.
func (m *listedModel) model(id, name string) Model {
	model := Model{
		ID: id, Name: name, OwnedBy: m.OwnedBy, NativeModelID: m.NativeModelID, DefaultLevel: m.DefaultLevel,
		ContextLength: m.ContextLength, MaxOutputTokens: m.MaxOutputTokens, EndpointTypes: m.EndpointTypes,
		ReasoningLevels: m.ReasoningLevels, InputModalities: m.InputModalities, ThinkingTypes: m.ThinkingTypes,
	}
	if m.Credential != nil {
		model.Billing = m.Credential.Billing
	}

	return model
}

const maxModelList = 8 << 20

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
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, profile.API()+"/models?view=harness", nil)
	if err != nil {
		return nil, nil, err
	}

	request.Header.Set("Authorization", "Bearer "+string(key))
	request.Header.Set("Accept", "application/json")
	request.Header.Set("X-Harness-ID", harness)

	response, err := client.Do(request)
	if err != nil {
		return nil, nil, fmt.Errorf("list models at %s: %w", profile.Gateway, err)
	}

	body, readErr := io.ReadAll(io.LimitReader(response.Body, maxModelList))
	if err = errors.Join(readErr, response.Body.Close()); err != nil {
		return nil, nil, fmt.Errorf("list models at %s: %w", profile.Gateway, err)
	}

	switch {
	case response.StatusCode == http.StatusUnauthorized:
		return nil, nil, exit.New(exit.Auth, fmt.Sprintf(
			"%s refused the gateway key (HTTP 401): it is unknown, expired or revoked; create a %s key in %s",
			profile.Gateway, ScopedKeyPrefix, profile.KeysPage()))
	case response.StatusCode == http.StatusForbidden:
		if grant := RequiredGrant(body); grant != "" {
			return nil, nil, exit.New(exit.Auth, fmt.Sprintf(
				"%s refused the gateway key (HTTP 403): it lacks the %s grant; create a key with it in %s",
				profile.Gateway, grant, profile.KeysPage()))
		}

		return nil, nil, exit.New(exit.Auth, fmt.Sprintf(
			"%s refused the gateway key (HTTP 403): it lacks a grant or workspace access; check it in %s",
			profile.Gateway, profile.KeysPage()))
	case response.StatusCode != http.StatusOK:
		return nil, nil, fmt.Errorf("list models at %s: HTTP %d", profile.Gateway, response.StatusCode)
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

					model = row.model(entry.ID, entry.DisplayName)
				}
			}

			models = append(models, model)
		case entry.ModelSlug == nil && entry.chats():
			name := entry.DisplayName
			if name == "" {
				name = entry.Name
			}

			models = append(models, entry.model(entry.ID, name))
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
