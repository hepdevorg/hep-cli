// Package gateway installs hepos Gateway into coding harnesses as a model
// provider, keeps track of what it wrote, and removes it again.
package gateway

import (
	"errors"
	"sort"
	"strings"

	accountapi "github.com/hepdevorg/hep-cli/pkg/accounts"
	"github.com/hepdevorg/hep-cli/pkg/byok"
)

// Profile is one hepos environment, compiled into the binary: hosts never
// come from a downloaded file (spec Step 1, "Environment"). A person may
// replace any origin with its HEP_<SERVICE>_URL variable (Override, ADR 0001
// §5).
type Profile struct {
	// Name is the --env value.
	Name string
	// Provider is the provider ID every harness registers. Native harness
	// credentials are keyed by it, so a new trust domain needs a new ID.
	Provider string
	// Display is the provider's human name in pickers.
	Display string
	// Gateway is the data plane origin (no trailing slash, no /v1).
	Gateway string
	// GatewayControl is the tenant API origin.
	GatewayControl string
	// Issuer is the hepaccount customer issuer.
	Issuer string
	// Console is the Gateway console origin.
	Console string
	// Hepm is hepos MCP Gateway's data origin (third-party MCP servers),
	// whose MCP endpoint is its root, and HepmConsole its console's origin,
	// where people connect servers and ask for them.
	Hepm, HepmConsole string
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
	// BrainAPI is the hepos Brain API origin, BrainConsole its console's origin.
	BrainAPI, BrainConsole string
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
	// Arena is the hepos Arena origin, which serves its rooms and its API.
	Arena string
	// chatDevice selects the isolated Chat device seat credential.
	chatDevice bool
	// realm isolates credentials when a compiled environment moves to new
	// hosts. Empty preserves the original environment's store names.
	realm string
	// hosts names the overridden origins (Override): "" for the compiled
	// ones.
	hosts string
}

const qaDomain = "qa.hep.dev"

var profiles = map[string]Profile{
	"qa": {
		Name:             "qa",
		realm:            qaDomain,
		Provider:         "hep-qa-infra",
		Display:          "hepos Gateway (QA)",
		Gateway:          "https://gw.llm." + qaDomain,
		GatewayControl:   "https://api.llm." + qaDomain,
		Issuer:           "https://id." + qaDomain,
		AccountsAPI:      "https://api.accounts." + qaDomain,
		TodoAPI:          "https://api.todo." + qaDomain,
		TodoConsole:      "https://app.todo." + qaDomain,
		ApprovalsAPI:     "https://api.approvals." + qaDomain,
		ApprovalsConsole: "https://app.approvals." + qaDomain,
		ChatAPI:          "https://api.chat." + qaDomain,
		BrainAPI:         "https://api.brain." + qaDomain,
		BrainConsole:     "https://app.brain." + qaDomain,
		ChatConsole:      "https://app.chat." + qaDomain,
		PublishAPI:       "https://api.hepf." + qaDomain,
		Arena:            "https://app.arena." + qaDomain,
		FlowsAPI:         "https://api.flows." + qaDomain,
		FlowsConsole:     "https://app.flows." + qaDomain,
		FlowsHooks:       "https://gw.flows." + qaDomain,
		Console:          "https://app.llm." + qaDomain,
		Hepm:             "https://gw.mcp." + qaDomain,
		HepmConsole:      "https://app.mcp." + qaDomain,
		Registry:         "https://api.registry." + qaDomain,
		RegistryGit:      "https://git.registry." + qaDomain,
		RegistryConsole:  "https://app.registry." + qaDomain,
		AccountsConsole:  "https://app.accounts." + qaDomain,
	},
	"prod": {
		Name:             "prod",
		Provider:         "hep",
		Display:          "hepos Gateway",
		Gateway:          "https://gw.llm.hep.dev",
		GatewayControl:   "https://api.llm.hep.dev",
		Issuer:           "https://id.hep.dev",
		AccountsAPI:      "https://api.accounts.hep.dev",
		TodoAPI:          "https://api.todo.hep.dev",
		TodoConsole:      "https://app.todo.hep.dev",
		ApprovalsAPI:     "https://api.approvals.hep.dev",
		ApprovalsConsole: "https://app.approvals.hep.dev",
		ChatAPI:          "https://api.chat.hep.dev",
		BrainAPI:         "https://api.brain.hep.dev",
		BrainConsole:     "https://app.brain.hep.dev",
		ChatConsole:      "https://app.chat.hep.dev",
		PublishAPI:       "https://api.hepf.hep.dev",
		Arena:            "https://app.arena.hep.dev",
		FlowsAPI:         "https://api.flows.hep.dev",
		FlowsConsole:     "https://app.flows.hep.dev",
		FlowsHooks:       "https://gw.flows.hep.dev",
		Console:          "https://app.llm.hep.dev",
		Hepm:             "https://gw.mcp.hep.dev",
		HepmConsole:      "https://app.mcp.hep.dev",
		Registry:         "https://api.registry.hep.dev",
		RegistryGit:      "https://git.registry.hep.dev",
		RegistryConsole:  "https://app.registry.hep.dev",
		AccountsConsole:  "https://app.accounts.hep.dev",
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
	// AudienceAccounts redeems the human sign-in and reads the workspace directory.
	AudienceAccounts = "accounts"
	// AudienceBYOK is Gateway's credential management audience, minted on demand.
	AudienceBYOK = "byok"
	// AudienceArena joins agent sessions to hepos Arena rooms, minted on demand.
	AudienceArena = "arena"
)

var onDemandAudiences = [...]Audience{
	{ID: AudienceAccounts, Name: "hepos Accounts", Resource: accountapi.AccountAudience},
	{ID: AudienceBYOK, Name: "hepos Gateway BYOK", Resource: byok.Resource},
	{ID: AudienceArena, Name: "hepos Arena", Resource: "arena-api"},
}

// audienceCount is how many audiences hep's sign-in has.
const audienceCount = 9

// Audiences lists products that can request tokens from the shared sign-in.
func (p Profile) Audiences() [audienceCount]Audience {
	return [audienceCount]Audience{
		{ID: AudienceGateway, Name: "hepos Gateway", Resource: GatewayResource},
		{ID: AudienceHepm, Name: "hepos MCP Gateway", Resource: "hepm-data"},
		{ID: AudienceRegistry, Name: "hepos Registry", Resource: "heps-api"},
		{ID: AudienceFlows, Name: "hepos Flows", Resource: "hepw-api"},
		{ID: AudienceTodo, Name: "hepos Todo", Resource: "hept-api"},
		{ID: AudienceApprovals, Name: "hepos Approvals", Resource: "hepa-api"},
		{ID: AudiencePublish, Name: "hepos Publish", Resource: "hepf-api"},
		{ID: AudienceChat, Name: "hepos Chat", Resource: "hepy-api"},
		{ID: AudienceBrain, Name: "hepos Brain", Resource: "brains-api"},
	}
}

const chatSeatClient = "hepy-device"

var chatSeatAudiences = [...]Audience{{ID: AudienceChatDevice, Name: "hepos Chat device", Resource: "hepy-api"}}

// ForChatDevice selects the public client for a single enrolled Chat device.
func (p Profile) ForChatDevice() Profile {
	p.chatDevice = true
	return p
}

func (p Profile) deviceClient() string {
	if p.chatDevice {
		return chatSeatClient
	}

	return HepClient
}

func (p Profile) sessionAudiences() []Audience {
	if p.chatDevice {
		return chatSeatAudiences[:]
	}

	audiences := p.Audiences()

	return audiences[:]
}

func (p Profile) loginCommand() string {
	if p.chatDevice {
		return "hep chat device join --env " + p.Name
	}

	return "hep login --env " + p.Name
}

func (p Profile) signInName() string {
	if p.chatDevice {
		return "Chat device"
	}

	return "hepos"
}

// Audience looks up an audience of the sign-in, including on-demand audiences
// that are not offered separately on the approval screen.
func (p Profile) Audience(id string) (Audience, bool) {
	for _, audience := range p.sessionAudiences() {
		if audience.ID == id {
			return audience, true
		}
	}

	if !p.chatDevice {
		for _, audience := range onDemandAudiences {
			if audience.ID == id {
				return audience, true
			}
		}
	}

	return Audience{}, false
}

// deviceAudience is the only resource used during authorization and redemption.
func (p Profile) deviceAudience() Audience {
	if p.chatDevice {
		return chatSeatAudiences[0]
	}

	audience, _ := p.Audience(AudienceAccounts)

	return audience
}
