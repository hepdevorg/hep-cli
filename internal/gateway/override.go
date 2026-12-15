package gateway

import (
	"crypto/sha256"
	"encoding/base32"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// An Override is a HEP_<SERVICE>_URL variable that replaced one origin of a
// profile.
type Override struct {
	Variable string
	// Service is the origin as people read it.
	Service string
	// Origin is the variable's value, an origin: it holds no secret.
	Origin string
}

// origins maps every HEP_<SERVICE>_URL variable to the profile origin it
// replaces (ADR 0001 §5), in the order hep checks and announces them.
var origins = [...]struct {
	variable, service string
	field             func(*Profile) *string
}{
	{"HEP_ISSUER_URL", "the hepos issuer", func(p *Profile) *string { return &p.Issuer }},
	{"HEP_ACCOUNTS_API_URL", "hepos Accounts API", func(p *Profile) *string { return &p.AccountsAPI }},
	{"HEP_ACCOUNTS_CONSOLE_URL", "hepos Accounts console", func(p *Profile) *string { return &p.AccountsConsole }},
	{"HEP_GATEWAY_URL", "hepos Gateway", func(p *Profile) *string { return &p.Gateway }},
	{"HEP_GATEWAY_CONTROL_URL", "hepos Gateway API", func(p *Profile) *string { return &p.GatewayControl }},
	{"HEP_GATEWAY_CONSOLE_URL", "hepos Gateway console", func(p *Profile) *string { return &p.Console }},
	{"HEP_TODO_API_URL", "hepos Todo API", func(p *Profile) *string { return &p.TodoAPI }},
	{"HEP_TODO_CONSOLE_URL", "hepos Todo console", func(p *Profile) *string { return &p.TodoConsole }},
	{"HEP_APPROVALS_API_URL", "hepos Approvals API", func(p *Profile) *string { return &p.ApprovalsAPI }},
	{"HEP_APPROVALS_CONSOLE_URL", "hepos Approvals console", func(p *Profile) *string { return &p.ApprovalsConsole }},
	{"HEP_PUBLISH_API_URL", "hepos Publish API", func(p *Profile) *string { return &p.PublishAPI }},
	{"HEP_FLOWS_API_URL", "hepos Flows API", func(p *Profile) *string { return &p.FlowsAPI }},
	{"HEP_FLOWS_CONSOLE_URL", "hepos Flows console", func(p *Profile) *string { return &p.FlowsConsole }},
	{"HEP_FLOWS_HOOKS_URL", "hepos Flows webhooks", func(p *Profile) *string { return &p.FlowsHooks }},
	{"HEP_MCP_URL", "hepos MCP Gateway", func(p *Profile) *string { return &p.Hepm }},
	{"HEP_REGISTRY_API_URL", "hepos Registry API", func(p *Profile) *string { return &p.Registry }},
	{"HEP_REGISTRY_GIT_URL", "hepos Registry git", func(p *Profile) *string { return &p.RegistryGit }},
	{"HEP_REGISTRY_CONSOLE_URL", "hepos Registry console", func(p *Profile) *string { return &p.RegistryConsole }},
	{"HEP_SUITE_MCP_URL", "hepos Suite MCP", func(p *Profile) *string { return &p.Suite }},
	{"HEP_CHAT_API_URL", "hepos Chat API", func(p *Profile) *string { return &p.ChatAPI }},
	{"HEP_CHAT_CONSOLE_URL", "hepos Chat console", func(p *Profile) *string { return &p.ChatConsole }},
	{"HEP_BRAIN_API_URL", "hepos Brain API", func(p *Profile) *string { return &p.BrainAPI }},
}

// Override replaces p's origins with the HEP_<SERVICE>_URL variables set in
// source. A set value that is not an origin refuses the command before any
// request, naming the variable but never repeating the value (it could be a
// pasted secret). An overridden profile has its own credentials (StoreName).
func (p Profile) Override(source config.Source) (Profile, []Override, error) {
	var applied []Override

	for _, o := range origins {
		value, set := source[o.variable]
		if !set {
			continue
		}

		if !isOrigin(value) {
			return Profile{}, nil, exit.New(exit.Usage, o.variable+" must be an origin: https://host[:port], "+
				"or http:// for a loopback host, with no user, path, query or fragment")
		}

		*o.field(&p) = value
		applied = append(applied, Override{Variable: o.variable, Service: o.service, Origin: value})
	}

	if len(applied) != 0 {
		digest := sha256.New()
		// A partial override still uses the other compiled origins. Never
		// reuse its credentials after the environment changes realms.
		if p.realm != "" {
			digest.Write([]byte(p.realm + "\n"))
		}

		for _, o := range applied {
			digest.Write([]byte(o.Variable + "=" + o.Origin + "\n"))
		}

		p.hosts = strings.ToLower(hostsEncoding.EncodeToString(digest.Sum(nil)[:16]))
	}

	return p, applied, nil
}

// OverrideVariables names the HEP_<SERVICE>_URL variables set in source.
func OverrideVariables(source config.Source) []string {
	var set []string

	for _, o := range origins {
		if _, ok := source[o.variable]; ok {
			set = append(set, o.variable)
		}
	}

	return set
}

// Overridden reports whether a HEP_<SERVICE>_URL variable replaced one of
// p's origins.
func (p Profile) Overridden() bool { return p.hosts != "" }

// StoreName scopes keys and sign-ins to the compiled environment's realm.
// Overrides use a 128-bit hash of the realm and overrides (26 base32
// letters, short enough for the longest credential name).
func (p Profile) StoreName() string {
	if p.hosts != "" {
		return p.Name + "-" + p.hosts
	}

	return first(p.realm, p.Name)
}

// hostsEncoding spells the hash of overridden origins in a credential name.
var hostsEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// isOrigin reports whether value is exactly scheme://host[:port] in ASCII (no
// look-alike or bidirectional host the announcement could disguise): https,
// or http for a loopback host, as the product clients allow.
func isOrigin(value string) bool {
	u, err := url.Parse(value)
	if err != nil || u.Host == "" || u.Scheme+"://"+u.Host != value {
		return false
	}

	for i := range len(u.Host) {
		if u.Host[i] >= 0x80 {
			return false
		}
	}

	if port := u.Port(); port != "" || u.Host[len(u.Host)-1] == ':' {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return false
		}
	}

	switch u.Scheme {
	case "https":
		return true
	case "http":
		return loopbackHost(u.Hostname())
	default:
		return false
	}
}

// loopbackHost reports whether host (no port, no brackets) is localhost or a
// loopback address (127.0.0.0/8, ::1): the only hosts hep reaches over http.
func loopbackHost(host string) bool {
	ip := net.ParseIP(host)

	return host == "localhost" || ip != nil && ip.IsLoopback()
}
