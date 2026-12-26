package gateway

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/edit"
)

// OtherServer is an MCP server of a tool's configuration.
type OtherServer struct{ File, Name string }

// OtherHepm finds the MCP servers in the configuration d reads that reach hepos
// MCP Gateway for profile, besides the one the hepos plugin brings and the one
// of receipt (hep's record of its own; nil for none).
func (s *Service) OtherHepm(profile Profile, d Detected, receipt *Install) ([]OtherServer, error) {
	home, err := s.Source.Home()
	if err != nil {
		return nil, err
	}

	in := PlanInput{Source: s.Source, Home: home, HarnessProfile: d.Profile}

	file, err := mcpFile(in, d.ID)
	if err != nil || file == "" {
		return nil, err
	}

	others, err := otherHepmIn(file, d.ID, profile, receipt)
	if err != nil || d.ID != "grok" {
		return others, err
	}

	// Grok Build reads Claude Code's too, unless the person turned that off.
	loads, err := grokLoadsClaudeServers(file)
	if err == nil && loads {
		var claude []OtherServer

		if file, err = claudeState(in); err == nil {
			claude, err = otherHepmIn(file, "claude-code", profile, receipt)
			others = append(others, claude...)
		}
	}

	// A server with the plugin's name takes its place there: it is no second one.
	return slices.DeleteFunc(others, func(o OtherServer) bool {
		return o.Name == ServerFor(profile, AudienceHepm).Name
	}), err
}

// otherHepmIn is OtherHepm for one file, which has the servers as harness id
// writes them.
func otherHepmIn(file, id string, profile Profile, receipt *Install) ([]OtherServer, error) {
	content, exists, _, err := readFile(file)
	if err != nil || !exists {
		return nil, err
	}

	var raw []byte

	switch id {
	case "codex", "grok":
		raw, _, err = edit.TOMLGetTable(content, "mcp_servers")
	case "opencode":
		raw, _, err = edit.JSONGet(content, "mcp")
	default:
		raw, _, err = edit.JSONGet(content, "mcpServers")
	}

	if err != nil || len(raw) == 0 {
		return nil, err
	}

	var servers map[string]map[string]any
	if err = sonic.Unmarshal(raw, &servers); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}

	var others []OtherServer

	for _, name := range slices.Sorted(maps.Keys(servers)) {
		if reachesHepm(servers[name], profile) && !recordsServer(receipt, name) {
			others = append(others, OtherServer{File: file, Name: name})
		}
	}

	return others, nil
}

// mcpFile is where harness id keeps the MCP servers a person adds; "" for a
// harness hep installs no plugin into.
func mcpFile(in PlanInput, id string) (string, error) {
	var (
		dir string
		err error
	)

	switch id {
	case "claude-code":
		return claudeState(in)
	case "omp":
		dir, err = ompAgentDir(in)

		return filepath.Join(dir, "mcp.json"), err
	case "pi":
		dir, err = piAgentDir(in)

		return filepath.Join(dir, "mcp.json"), err
	case "opencode":
		return openCodeConfig(in)
	case "copilot":
		dir, err = copilotDir(in.Source, in.Home)

		return filepath.Join(dir, "mcp-config.json"), err
	case "codex":
		dir, err = codexHome(in)

		return filepath.Join(dir, codexConfigFile), err
	case "grok":
		return grokConfig(in)
	case "kiro":
		if dir, err = dirVar(in.Source, "KIRO_HOME"); dir == "" {
			dir = filepath.Join(in.Home, ".kiro")
		}

		return filepath.Join(dir, "settings", "mcp.json"), err
	case "antigravity":
		return filepath.Join(in.Home, ".gemini", "config", "mcp_config.json"), nil
	}

	return "", nil
}

// reachesHepm reports whether server is hepos MCP Gateway for profile: its
// address, or a `hep mcp serve` for that environment.
func reachesHepm(server map[string]any, profile Profile) bool {
	for _, key := range []string{"url", "serverUrl", "httpUrl"} {
		if url, ok := server[key].(string); ok && strings.TrimRight(url, "/") == strings.TrimRight(profile.Hepm, "/") {
			return true
		}
	}

	// OpenCode has the program and its arguments in one list.
	line, inOne := server["command"].([]any)
	if !inOne {
		rest, _ := server["args"].([]any) //nolint:errcheck // Another type is no list of arguments.
		line = append([]any{server["command"]}, rest...)
	}

	args := make([]string, len(line))
	for i, arg := range line {
		args[i] = fmt.Sprint(arg)
	}

	if len(args) == 0 || filepath.Base(args[0]) != "hep" || !slices.Contains(args, "mcp") ||
		!slices.Contains(args, "serve") {
		return false
	}

	env := DefaultEnv

	for i, arg := range args {
		if value, ok := strings.CutPrefix(arg, "--env="); ok {
			env = value
		} else if arg == "--env" && i+1 < len(args) {
			env = args[i+1]
		} else if arg == "--qa" {
			env = "qa"
		}
	}

	return env == profile.Name
}

// recordsServer reports whether install is hep's record of the server name.
func recordsServer(install *Install, name string) bool {
	if install == nil {
		return false
	}

	for _, record := range install.Files {
		if slices.ContainsFunc(record.Values, func(v ValueRecord) bool { return slices.Contains(v.Path, name) }) {
			return true
		}
	}

	return false
}
