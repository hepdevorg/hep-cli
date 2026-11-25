// Package gateway installs hepos Gateway into coding harnesses as a model
// provider, keeps track of what it wrote, and removes it again.
package gateway

import (
	"errors"
	"sort"
	"strings"
)

// Profile is one hepos environment, compiled into the binary: hosts never
// come from a downloaded file (spec Step 1, "Environment").
type Profile struct {
	// Name is the --env value.
	Name string
	// Provider is the provider ID every harness registers (hep, hep-qa).
	Provider string
	// Display is the provider's human name in pickers.
	Display string
	// Gateway is the data plane origin (no trailing slash, no /v1).
	Gateway string
	// Issuer is the hepaccount customer issuer.
	Issuer string
	// Console is the Gateway console origin.
	Console string
	// Hepm is hepos MCP Gateway's data origin (third-party MCP servers),
	// whose MCP endpoint is its root.
	Hepm string
	// HepmConsole is hepm's console origin, where its keys are made.
	HepmConsole string
}

var profiles = map[string]Profile{
	"qa": {
		Name:        "qa",
		Provider:    "hep-qa",
		Display:     "hepos Gateway (QA)",
		Gateway:     "https://gw.llm.qa.hep.dev",
		Issuer:      "https://id.qa.hep.dev",
		Console:     "https://app.llm.qa.hep.dev",
		Hepm:        "https://gw.mcp.qa.hep.dev",
		HepmConsole: "https://app.mcp.qa.hep.dev",
	},
	"prod": {
		Name:        "prod",
		Provider:    "hep",
		Display:     "hepos Gateway",
		Gateway:     "https://gw.llm.hep.dev",
		Issuer:      "https://id.hep.dev",
		Console:     "https://app.llm.hep.dev",
		Hepm:        "https://gw.mcp.hep.dev",
		HepmConsole: "https://app.mcp.hep.dev",
	},
}

// DefaultEnv is the environment of this internal QA build (owner decision D7).
const DefaultEnv = "qa"

// LookupProfile returns the compiled-in profile for name.
func LookupProfile(name string) (Profile, error) {
	profile, ok := profiles[name]
	if !ok {
		// The rejected value is not repeated: it may be a pasted key.
		return Profile{}, errors.New("unknown --env; choose " + strings.Join(EnvNames(), " or "))
	}

	return profile, nil
}

// EnvNames lists the --env values.
func EnvNames() []string {
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		names = append(names, name)
	}

	sort.Strings(names)

	return names
}

// API is the gateway's OpenAI-style base URL.
func (p Profile) API() string { return p.Gateway + "/v1" }

// CredentialName is the credential store name of this environment's key.
func (p Profile) CredentialName() string { return "gateway-" + p.Name }
