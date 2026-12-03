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
	// Suite is the Suite MCP router's origin, which is also its audience,
	// the suite resource (accounts ADR 0011): https and the host, no
	// trailing slash.
	Suite string
	// Registry is hepos Registry's API origin (approved agents and skills).
	Registry string
	// RegistryGit is the Registry's git origin, which serves approved
	// sources: <RegistryGit>/<host>/<owner>/<repo>.git.
	RegistryGit string
	// RegistryConsole is the Registry's console origin, where agents and
	// skills are approved.
	RegistryConsole string
	// TodoAPI is the Todo API origin.
	TodoAPI string
	// AccountsConsole is the Accounts console origin, where scoped workspace
	// keys (hep_) are made.
	AccountsConsole string
	// FlowsAPI is the Flows API origin, FlowsConsole its console origin and
	// FlowsHooks the origin of its webhook gateway, where a webhook
	// trigger's path is delivered.
	FlowsAPI, FlowsConsole, FlowsHooks string
	// PublishAPI is the hepos Publish (hepf) API origin.
	PublishAPI string
	// product selects a separate, single-audience device grant when set.
	product *deviceProduct
}

var profiles = map[string]Profile{
	"qa": {
		Name:            "qa",
		Provider:        "hep-qa",
		Display:         "hepos Gateway (QA)",
		Gateway:         "https://gw.llm.qa.hep.dev",
		Issuer:          "https://id.qa.hep.dev",
		TodoAPI:         "https://api.todo.qa.hep.dev",
		PublishAPI:      "https://api.hepf.qa.hep.dev",
		FlowsAPI:        "https://api.flows.qa.hep.dev",
		FlowsConsole:    "https://app.flows.qa.hep.dev",
		FlowsHooks:      "https://gw.flows.qa.hep.dev",
		Console:         "https://app.llm.qa.hep.dev",
		Hepm:            "https://gw.mcp.qa.hep.dev",
		Registry:        "https://api.registry.qa.hep.dev",
		RegistryGit:     "https://git.registry.qa.hep.dev",
		RegistryConsole: "https://app.registry.qa.hep.dev",
		AccountsConsole: "https://app.accounts.qa.hep.dev",
		Suite:           "https://mcp.os.qa.hep.dev",
	},
	"prod": {
		Name:            "prod",
		Provider:        "hep",
		Display:         "hepos Gateway",
		Gateway:         "https://gw.llm.hep.dev",
		Issuer:          "https://id.hep.dev",
		TodoAPI:         "https://api.todo.hep.dev",
		PublishAPI:      "https://api.hepf.hep.dev",
		FlowsAPI:        "https://api.flows.hep.dev",
		FlowsConsole:    "https://app.flows.hep.dev",
		FlowsHooks:      "https://gw.flows.hep.dev",
		Console:         "https://app.llm.hep.dev",
		Hepm:            "https://gw.mcp.hep.dev",
		Registry:        "https://api.registry.hep.dev",
		RegistryGit:     "https://git.registry.hep.dev",
		RegistryConsole: "https://app.registry.hep.dev",
		AccountsConsole: "https://app.accounts.hep.dev",
		Suite:           "https://mcp.os.hep.dev",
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

// Audience is a product hep's sign-in mints access tokens for (accounts ADR
// 0014): one token per audience, never one for several.
type Audience struct {
	// ID is the product ID, which also names the audience's cached token.
	ID string
	// Name is the product as people read it.
	Name string
	// Resource is the audience as the issuer registers it, the RFC 8707
	// resource every redemption and refresh names.
	Resource string
}

// The products hep's sign-in serves, by audience ID.
const (
	AudienceGateway  = ProductGateway
	AudienceSuite    = "suite"
	AudienceHepm     = "hepm"
	AudienceRegistry = "registry"
	AudienceFlows    = "flows"
)

// audienceCount is how many audiences hep's sign-in has.
const audienceCount = 5

// Audiences are the audiences of hep's sign-in in the issuer's registry
// order, the order a new sign-in tries them in.
func (p Profile) Audiences() [audienceCount]Audience {
	return [audienceCount]Audience{
		{ID: AudienceGateway, Name: "hepos Gateway", Resource: GatewayResource},
		{ID: AudienceSuite, Name: "hepos Suite MCP", Resource: p.Suite},
		{ID: AudienceHepm, Name: "hepos MCP Gateway", Resource: "hepm-data"},
		{ID: AudienceRegistry, Name: "hepos Registry", Resource: "heps-api"},
		{ID: AudienceFlows, Name: "hepos Flows", Resource: "hepw-api"},
	}
}

const (
	// AudienceApprovals identifies Approvals' dedicated device sign-in audience.
	AudienceApprovals = "approvals"
	// AudiencePublish identifies Publish's dedicated device sign-in audience.
	AudiencePublish = "publish"
	// AudienceTodo identifies Todo's dedicated device sign-in audience.
	AudienceTodo = "todo"
	// AudienceChat identifies Chat's dedicated device sign-in audience.
	AudienceChat = "chat"
	// AudienceChatDevice identifies the separate Chat device seat credential.
	AudienceChatDevice = "chat-device"
)

type deviceProduct struct {
	audiences [1]Audience
	clientID  string
	name      string
}

var (
	todoDevice = deviceProduct{
		audiences: [1]Audience{{ID: AudienceTodo, Name: "hepos Todo", Resource: "hept-api"}},
		clientID:  "hept-cli",
		name:      "Todo",
	}
	approvalsDevice = deviceProduct{
		audiences: [1]Audience{{ID: AudienceApprovals, Name: "hepos Approvals", Resource: "hepa-api"}},
		clientID:  "hepa-cli",
		name:      "Approvals",
	}
	publishDevice = deviceProduct{
		audiences: [1]Audience{{ID: AudiencePublish, Name: "hepos Publish", Resource: "hepf-api"}},
		clientID:  "hepf-cli",
		name:      "Publish",
	}
	chatDevice = deviceProduct{
		audiences: [1]Audience{{ID: AudienceChat, Name: "hepos Chat", Resource: "hepy-api"}},
		clientID:  "hepy-cli",
		name:      "Chat",
	}
	chatSeatDevice = deviceProduct{
		audiences: [1]Audience{{ID: AudienceChatDevice, Name: "hepos Chat device", Resource: "hepy-api"}},
		clientID:  "hepy-device",
		name:      "Chat device",
	}
)

func (p Profile) keyEnvironment() string {
	return "HEP_" + strings.ToUpper(p.product.audiences[0].ID) + "_API_KEY"
}

// ForApprovals selects Approvals' own device sign-in instead of hep's aggregate one.
func (p Profile) ForApprovals() Profile {
	p.product = &approvalsDevice

	return p
}

// ForPublish selects Publish's own device sign-in instead of hep's aggregate one.
func (p Profile) ForPublish() Profile {
	p.product = &publishDevice

	return p
}

// ForTodo selects Todo's own device sign-in instead of hep's aggregate one.
func (p Profile) ForTodo() Profile {
	p.product = &todoDevice

	return p
}

// ForChat selects Chat's own device sign-in instead of hep's aggregate one.
func (p Profile) ForChat() Profile {
	p.product = &chatDevice
	return p
}

// ForChatDevice selects the public client for a single enrolled Chat device.
func (p Profile) ForChatDevice() Profile {
	p.product = &chatSeatDevice
	return p
}

func (p Profile) deviceClient() string {
	if p.product != nil {
		return p.product.clientID
	}

	return HepClient
}

func (p Profile) sessionAudiences() []Audience {
	if p.product != nil {
		return p.product.audiences[:]
	}

	audiences := p.Audiences()

	return audiences[:]
}

func (p Profile) loginCommand() string {
	if p.product == &chatDevice {
		return "hep chat login --env " + p.Name + " --workspace UUID"
	}

	if p.product == &chatSeatDevice {
		return "hep chat device join --env " + p.Name + " --workspace UUID --name LABEL"
	}

	command := "hep login"
	if p.product != nil {
		command += " --product " + p.product.audiences[0].ID
	}

	return command + " --env " + p.Name
}

// Audience is the audience id of hep's sign-in.
func (p Profile) Audience(id string) (Audience, bool) {
	for _, audience := range p.sessionAudiences() {
		if audience.ID == id {
			return audience, true
		}
	}

	return Audience{}, false
}
