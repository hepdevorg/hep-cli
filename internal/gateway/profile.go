// Package gateway installs hepos Gateway into coding harnesses as a model
// provider, keeps track of what it wrote, and removes it again.
package gateway

import (
	"errors"
	"sort"
	"strings"

	"github.com/hepdevorg/accounts/client/accountapi"
)

// Profile is one hepos environment, compiled into the binary: hosts never
// come from a downloaded file (spec Step 1, "Environment"). A person may
// replace any origin with its HEP_<SERVICE>_URL variable (Override, ADR 0001
// §5).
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
	// TodoAPI is the Todo API origin, TodoConsole its console's origin,
	// where people answer decisions.
	TodoAPI, TodoConsole string
	// ApprovalsAPI is the Approvals api plane's origin (no /v1),
	// ApprovalsConsole its console's origin, where people decide.
	ApprovalsAPI, ApprovalsConsole string
	// ChatAPI is the Chat API origin, ChatConsole its console's origin.
	ChatAPI, ChatConsole string
	// BrainAPI is the hepos Brain API origin.
	BrainAPI string
	// AccountsConsole is the Accounts console origin, where scoped workspace
	// keys (hep_) are made.
	AccountsConsole string
	// AccountsAPI is the Accounts account API origin, which lists the
	// signed-in person's workspaces (client/accountapi Person).
	AccountsAPI string
	// FlowsAPI is the Flows API origin, FlowsConsole its console origin and
	// FlowsHooks the origin of its webhook gateway, where a webhook
	// trigger's path is delivered.
	FlowsAPI, FlowsConsole, FlowsHooks string
	// PublishAPI is the hepos Publish (hepf) API origin.
	PublishAPI string
	// chatDevice selects the isolated Chat device seat credential.
	chatDevice bool
	// brainCLI selects Brain's standalone public device client.
	brainCLI    bool
	brainIssuer string
	// hosts names the overridden origins (Override): "" for the compiled
	// ones.
	hosts string
}

var profiles = map[string]Profile{
	"qa": {
		Name:             "qa",
		Provider:         "hep-qa",
		Display:          "hepos Gateway (QA)",
		Gateway:          "https://gw.llm.qa.hep.dev",
		Issuer:           "https://id.qa.hep.dev",
		AccountsAPI:      "https://api.accounts.qa.hep.dev",
		TodoAPI:          "https://api.todo.qa.hep.dev",
		TodoConsole:      "https://app.todo.qa.hep.dev",
		ApprovalsAPI:     "https://api.approvals.qa.hep.dev",
		ApprovalsConsole: "https://app.approvals.qa.hep.dev",
		ChatAPI:          "https://api.chat.qa.hep.dev",
		BrainAPI:         "https://api.brain.qa.hepinfra.dev",
		brainIssuer:      "https://id.qa.hepinfra.dev",
		ChatConsole:      "https://app.chat.qa.hep.dev",
		PublishAPI:       "https://api.hepf.qa.hep.dev",
		FlowsAPI:         "https://api.flows.qa.hep.dev",
		FlowsConsole:     "https://app.flows.qa.hep.dev",
		FlowsHooks:       "https://gw.flows.qa.hep.dev",
		Console:          "https://app.llm.qa.hep.dev",
		Hepm:             "https://gw.mcp.qa.hep.dev",
		Registry:         "https://api.registry.qa.hep.dev",
		RegistryGit:      "https://git.registry.qa.hep.dev",
		RegistryConsole:  "https://app.registry.qa.hep.dev",
		AccountsConsole:  "https://app.accounts.qa.hep.dev",
		Suite:            "https://mcp.os.qa.hep.dev",
	},
	"prod": {
		Name:             "prod",
		Provider:         "hep",
		Display:          "hepos Gateway",
		Gateway:          "https://gw.llm.hep.dev",
		Issuer:           "https://id.hep.dev",
		AccountsAPI:      "https://api.accounts.hep.dev",
		TodoAPI:          "https://api.todo.hep.dev",
		TodoConsole:      "https://app.todo.hep.dev",
		ApprovalsAPI:     "https://api.approvals.hep.dev",
		ApprovalsConsole: "https://app.approvals.hep.dev",
		ChatAPI:          "https://api.chat.hep.dev",
		BrainAPI:         "https://api.brain.hep.dev",
		ChatConsole:      "https://app.chat.hep.dev",
		PublishAPI:       "https://api.hepf.hep.dev",
		FlowsAPI:         "https://api.flows.hep.dev",
		FlowsConsole:     "https://app.flows.hep.dev",
		FlowsHooks:       "https://gw.flows.hep.dev",
		Console:          "https://app.llm.hep.dev",
		Hepm:             "https://gw.mcp.hep.dev",
		Registry:         "https://api.registry.hep.dev",
		RegistryGit:      "https://git.registry.hep.dev",
		RegistryConsole:  "https://app.registry.hep.dev",
		AccountsConsole:  "https://app.accounts.hep.dev",
		Suite:            "https://mcp.os.hep.dev",
	},
}

// DefaultEnv is the environment used when the command selects none.
const DefaultEnv = "prod"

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
func (p Profile) CredentialName() string { return "gateway-" + p.StoreName() }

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
	AudienceGateway   = ProductGateway
	AudienceSuite     = "suite"
	AudienceHepm      = "hepm"
	AudienceRegistry  = "registry"
	AudienceFlows     = "flows"
	AudienceTodo      = "todo"
	AudienceApprovals = "approvals"
	AudiencePublish   = "publish"
	AudienceChat      = "chat"
	AudienceBrain     = "brain"
	// AudienceChatDevice identifies the separate Chat device seat credential.
	AudienceChatDevice = "chat-device"
	// AudienceAccounts is the account API's own audience (accounts ADR 0022):
	// it grants no product, so it is none of Audiences, is never offered at
	// sign-in and never redeems a code; every sign-in mints it on refresh to
	// read the person's workspaces.
	AudienceAccounts = "accounts"
)

// accountsAudience is hep's sign-in's audience for the account API.
var accountsAudience = Audience{ID: AudienceAccounts, Name: "hepos Accounts", Resource: accountapi.AccountAudience}

// audienceCount is how many audiences hep's sign-in has.
const audienceCount = 9

// Audiences are the audiences of hep's sign-in in the issuer's registry
// order, the order a new sign-in tries them in.
func (p Profile) Audiences() [audienceCount]Audience {
	return [audienceCount]Audience{
		{ID: AudienceGateway, Name: "hepos Gateway", Resource: GatewayResource},
		{ID: AudienceSuite, Name: "hepos Suite MCP", Resource: p.Suite},
		{ID: AudienceHepm, Name: "hepos MCP Gateway", Resource: "hepm-data"},
		{ID: AudienceRegistry, Name: "hepos Registry", Resource: "heps-api"},
		{ID: AudienceFlows, Name: "hepos Flows", Resource: "hepw-api"},
		{ID: AudienceTodo, Name: "hepos Todo", Resource: "hept-api"},
		{ID: AudienceApprovals, Name: "hepos Approvals", Resource: "hepa-api"},
		{ID: AudiencePublish, Name: "hepos Publish", Resource: "hepf-api"},
		{ID: AudienceChat, Name: "hepos Chat", Resource: "hepy-api"},
	}
}

const chatSeatClient = "hepy-device"

var chatSeatAudiences = [...]Audience{{ID: AudienceChatDevice, Name: "hepos Chat device", Resource: "hepy-api"}}

// ForChatDevice selects the public client for a single enrolled Chat device.
func (p Profile) ForChatDevice() Profile {
	p.chatDevice = true
	return p
}

const brainCLIClient = "brains-cli"

var brainCLIAudiences = [...]Audience{{ID: AudienceBrain, Name: "hepos Brain", Resource: "brains-api"}}

// ForBrainCLI selects Brain's device-code sign-in, separate from hep's shared sign-in.
func (p Profile) ForBrainCLI() Profile {
	p.brainCLI = true
	if p.brainIssuer != "" {
		p.Issuer = p.brainIssuer
	}

	return p
}

func (p Profile) deviceClient() string {
	if p.chatDevice {
		return chatSeatClient
	}

	if p.brainCLI {
		return brainCLIClient
	}

	return HepClient
}

func (p Profile) sessionAudiences() []Audience {
	if p.chatDevice {
		return chatSeatAudiences[:]
	}

	if p.brainCLI {
		return brainCLIAudiences[:]
	}

	audiences := p.Audiences()

	return audiences[:]
}

func (p Profile) loginCommand() string {
	if p.chatDevice {
		return "hep chat device join --env " + p.Name
	}

	if p.brainCLI {
		return "hep brain login --env " + p.Name
	}

	return "hep login --env " + p.Name
}

func (p Profile) signInName() string {
	if p.chatDevice {
		return "Chat device"
	}

	if p.brainCLI {
		return "Brain"
	}

	return "hepos"
}

// Audience is the audience id of hep's sign-in: one of its products' or, for
// hep's own sign-in, AudienceAccounts.
func (p Profile) Audience(id string) (Audience, bool) {
	for _, audience := range p.sessionAudiences() {
		if audience.ID == id {
			return audience, true
		}
	}

	if id == AudienceAccounts && !p.chatDevice && !p.brainCLI {
		return accountsAudience, true
	}

	return Audience{}, false
}

// approved reports whether an approval decides the audience: every product
// audience. The account API's is granted to every live sign-in by the
// registry alone, so a refusal of it is never remembered.
func (a Audience) approved() bool { return a.ID != AudienceAccounts }
