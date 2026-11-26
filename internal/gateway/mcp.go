package gateway

import (
	"path/filepath"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// MCPServer is a remote hepos MCP server that harnesses reach through
// `hep mcp serve`, a local stdio server that adds hep's credential: no
// configuration file holds a key or a token.
type MCPServer struct {
	// ID is the `hep mcp serve --server` value (hepm, suite).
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

// mcpArgs are the arguments of the stdio server the harness starts. They
// name the credential (--auth): the server never infers it from the
// manifest.
func mcpArgs(in PlanInput, server MCPServer) []string {
	return []string{"mcp", "serve", "--env", in.Profile.Name, "--server", server.ID, "--auth", in.Auth}
}

// PlanMCPServer is the configuration that adds server to harness id: one
// stdio server running hep by its absolute path.
func PlanMCPServer(in PlanInput, id string, server MCPServer) ([]Item, error) {
	args := mcpArgs(in, server)

	switch id {
	case "omp":
		dir, err := ompAgentDir(in)
		if err != nil {
			return nil, err
		}

		// cwd: one process serves every project (omp shares a stdio server
		// between sessions with the same command, arguments and cwd).
		value, err := item(filepath.Join(dir, "mcp.json"), KindJSON, map[string]any{
			"type": "stdio", "command": in.HepPath, "args": args, "cwd": in.Home,
		}, "mcpServers", server.Name)

		return []Item{value}, err
	case "claude-code":
		file, err := claudeState(in)
		if err != nil {
			return nil, err
		}

		value, err := item(file, KindJSON, map[string]any{
			"type": "stdio", "command": in.HepPath, "args": args, "env": map[string]any{},
		}, "mcpServers", server.Name)

		return []Item{value}, err
	case "codex":
		home, err := codexHome(in)
		if err != nil {
			return nil, err
		}

		value, err := item(filepath.Join(home, "config.toml"), KindTOMLTable, map[string]any{
			"command": in.HepPath, "args": args,
		}, "mcp_servers", server.Name)

		return []Item{value}, err
	case "opencode":
		file, err := openCodeConfig(in)
		if err != nil {
			return nil, err
		}

		value, err := item(file, KindJSON, map[string]any{
			"type": "local", "command": append([]string{in.HepPath}, args...), "enabled": true,
		}, "mcp", server.Name)

		return []Item{value}, err
	case "pi":
		dir, err := piAgentDir(in)
		if err != nil {
			return nil, err
		}

		// Pi 1.5.2's own `pi mcp add … --cwd … -- <command>` writes this entry.
		value, err := item(filepath.Join(dir, "mcp.json"), KindJSON, map[string]any{
			"command": in.HepPath, "args": args, "cwd": in.Home,
		}, "mcpServers", server.Name)

		return []Item{value}, err
	default:
		return nil, exit.New(exit.Usage, "unknown harness "+id)
	}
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
