package gateway

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/edit"
)

// ProductBrain is hepos Brain's product ID. Its install is only the permission
// to read Brain without asking: its read tools, and one command for agents
// without them.
const ProductBrain = "brain"

// brainReadTools are the hepm tools that only read Brain. A tool that writes
// never joins them.
var brainReadTools = []string{"brain_recall", "brain_search", "brain_related", "brain_get"}

// brainReadCommand is the command that reads Brain where hepm is not signed in.
// Its rule lets Claude Code (checked with 2.1.353) run it with any arguments,
// but nothing joined to it, no variable set before it and no other hep command:
// so no flag of it may ever write or run anything. hep refuses a second --env.
const brainReadCommand = "hep brain recall"

// AccessState is what Claude Code's user settings say of a tool.
type AccessState string

const (
	// AccessAllowed: an allow rule covers it.
	AccessAllowed AccessState = "allowed"
	// AccessAsks and AccessDenied: an ask or deny rule covers it, which
	// outranks every allow rule.
	AccessAsks   AccessState = "asks"
	AccessDenied AccessState = "denied"
	// AccessUnset: no rule covers it, so Claude Code asks.
	AccessUnset AccessState = "not_set"
)

// BrainTool is one of Brain's read tools, or brainReadCommand, in Claude Code's
// user settings.
type BrainTool struct {
	Tool string `json:"tool"`
	// Rule is the permission rule that names it.
	Rule  string      `json:"rule"`
	State AccessState `json:"state"`
	// Managed is whether hep added its allow rule.
	Managed bool `json:"managed"`
	// By is the rule that decides State.
	By string `json:"-"`
	// listed is whether the allow list has Rule itself.
	listed bool
}

// BrainAccess reads what Claude Code's user settings say of the read tools of
// profile's plugin and of the read command, given hep's install of them (nil:
// none).
func (s *Service) BrainAccess(profile Profile, install *Install) (file string, tools []BrainTool, err error) {
	home, err := s.Source.Home()
	if err != nil {
		return "", nil, err
	}

	if file, err = ClaudeUserSettings(s.Source, home); err != nil {
		return "", nil, err
	}

	content, _, _, err := readFile(file)
	if err != nil {
		return "", nil, err
	}

	record, _, err := previousRecord(install, file)
	if err != nil {
		return "", nil, err
	}

	rules := map[AccessState][]string{}

	for state, list := range map[AccessState]string{AccessAllowed: "allow", AccessAsks: "ask", AccessDenied: "deny"} {
		if rules[state], err = permissionRules(content, list); err != nil {
			return "", nil, layoutError(file, err)
		}
	}

	plugin, _, _ := strings.Cut(ClaudePlugin(profile), "@")
	server := "mcp__plugin_" + plugin + "_hepm"

	for _, name := range brainReadTools {
		tools = append(tools, BrainTool{Tool: name, Rule: server + "__" + name, State: AccessUnset})
	}

	command := brainReadCommand + " --env " + profile.Name
	tools = append(tools, BrainTool{Tool: brainReadCommand, Rule: "Bash(" + command + " *)", State: AccessUnset})

	for i := range tools {
		tool := &tools[i]

		// Claude Code's order: deny, ask, allow.
		for _, state := range []AccessState{AccessDenied, AccessAsks, AccessAllowed} {
			by := slices.IndexFunc(rules[state], func(rule string) bool {
				if tool.Tool == brainReadCommand {
					return coversCommand(rule, command, state == AccessAllowed)
				}

				return coversTool(rule, server, tool.Rule, state == AccessAllowed)
			})
			if by >= 0 {
				tool.State, tool.By = state, rules[state][by]

				break
			}
		}

		tool.listed = slices.Contains(rules[AccessAllowed], tool.Rule)
		tool.Managed = record != nil && slices.ContainsFunc(record.Values, func(v ValueRecord) bool {
			return v.key() == brainRule(tool.Rule).key()
		})
	}

	return file, tools, nil
}

// PlanBrainAccess allows the tools no rule of the person's covers yet, keeping
// the rules hep added before. A tool the person denies or is asked for gets none.
func PlanBrainAccess(file string, tools []BrainTool) []Item {
	items := make([]Item, 0, len(tools))

	for _, tool := range tools {
		if tool.State == AccessUnset || tool.State == AccessAllowed && tool.Managed && tool.listed {
			rule := brainRule(tool.Rule)
			items = append(items, Item{File: file, Kind: rule.Kind, Path: rule.Path, Mode: 0o600})
		}
	}

	return items
}

func brainRule(rule string) ValueRecord {
	return ValueRecord{Kind: KindJSONString, Path: []string{"permissions", "allow", rule}}
}

// permissionRules are the strings of permissions.<list> in Claude Code's
// settings.
func permissionRules(settings []byte, list string) ([]string, error) {
	raw, found, err := edit.JSONGet(settings, "permissions", list)
	if err != nil || !found {
		return nil, err
	}

	var values []any
	if err = sonic.ConfigStd.Unmarshal(raw, &values); err != nil {
		return nil, fmt.Errorf("%w: permissions.%s is not an array", edit.ErrLayout, list)
	}

	rules := make([]string, 0, len(values))

	for _, value := range values {
		if rule, ok := value.(string); ok {
			rules = append(rules, rule)
		}
	}

	return rules, nil
}

// coversTool reports whether a permission rule covers tool, one of server's
// (code.claude.com/docs/en/permissions): its name, its server's, or a glob. An
// allow rule's glob counts only after the server's literal name.
func coversTool(rule, server, tool string, allow bool) bool {
	if rule == tool || rule == server {
		return true
	}

	if !strings.Contains(rule, "*") || allow && !strings.HasPrefix(rule, server+"__") {
		return false
	}

	matched, err := path.Match(rule, tool)

	return err == nil && matched
}

// coversCommand reports whether a permission rule covers command with any
// arguments, or none: Bash itself, or a pattern of it, where * is any text. A last
// ":*" makes the rest a plain prefix instead, where * is only itself. A glob of the tool's name counts only to restrict.
func coversCommand(rule, command string, allow bool) bool {
	pattern, ok := strings.CutPrefix(rule, "Bash(")
	if !ok {
		return rule == "Bash" || !allow && matchesText(rule, "Bash")
	}

	pattern = strings.TrimSpace(strings.TrimSuffix(pattern, ")"))
	if prefix, ok := strings.CutSuffix(pattern, ":*"); ok {
		return strings.HasPrefix(command+" ", prefix+" ")
	}

	// Only a rule's one wildcard also stands for no arguments.
	if allow && strings.Count(pattern, "*") > 1 && !matchesText(pattern, command) {
		return false
	}

	// Only a wildcard matches the "*" that stands for any arguments.
	return matchesText(pattern, command+" *")
}

// matchesText reports whether pattern, where * is any text, matches all of text.
func matchesText(pattern, text string) bool {
	expression := strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, `(?s:.*)`)

	return regexp.MustCompile("^" + expression + "$").MatchString(text)
}
