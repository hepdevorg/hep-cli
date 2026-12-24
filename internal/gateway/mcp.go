package gateway

import "path/filepath"

// MCPServer is a remote hepos MCP server that harnesses reach through
// `hep mcp serve`, a local stdio server that adds hep's credential: no
// configuration file holds a key or a token.
type MCPServer struct {
	// ID is the `hep mcp serve --server` value (hepm).
	ID string
	// Name is the server's name in each harness's configuration: ID for
	// prod, ID-<env> otherwise (hepm-qa), as the Gateway's provider is named.
	Name string
}

// ServerFor names server id for profile.
func ServerFor(profile Profile, id string) MCPServer {
	name := id
	if profile.Name != "prod" {
		name += "-" + profile.Name
	}

	return MCPServer{ID: id, Name: name}
}

// claudeState is Claude Code's user state file, which holds its user-scope
// MCP servers: $CLAUDE_CONFIG_DIR/.claude.json, else ~/.claude.json.
func claudeState(in PlanInput) (string, error) {
	dir, err := dirVar(in.Source, "CLAUDE_CONFIG_DIR")
	if err != nil || dir != "" {
		return filepath.Join(dir, ".claude.json"), err
	}

	return filepath.Join(in.Home, ".claude.json"), nil
}
