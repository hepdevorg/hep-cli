package gateway

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// maxDiffCells bounds the line-diff table; larger files show a summary.
const maxDiffCells = 4 << 20

// Diff renders a change as a unified diff (three lines of context). Secret
// files show only that they change; values that can hold credentials show as
// <redacted> (see redact).
func Diff(change *Change) string {
	toml := filepath.Ext(change.Path) == ".toml"

	switch {
	case change.Secret && change.Delete:
		return fmt.Sprintf("--- %s\n(secret file removed; not shown)\n", change.Path)
	case change.Secret:
		return fmt.Sprintf("+++ %s\n(secret file written, mode 0600; not shown)\n", change.Path)
	case change.Delete:
		return unified(change.Path, change.Before, nil, "/dev/null", toml)
	case !change.Existed:
		return unified("/dev/null", nil, change.After, change.Path, toml)
	default:
		return unified(change.Path, change.Before, change.After, change.Path, toml)
	}
}

// redacted replaces a value in a diff.
const redacted = "<redacted>"

var (
	// keyLine is a "key: value" (YAML, JSON) or "key = value" (TOML) line.
	keyLine = regexp.MustCompile(
		`^(\s*(?:-\s+)?)("(?:[^"\\]|\\.)*"|'[^']*'|[^\s:="'{}\[\],#]+)(\s*[:=]\s*)(.*?)(\r?\n)?$`,
	)
	// tomlHeader is a TOML table header.
	tomlHeader = regexp.MustCompile(`^\s*\[\[?\s*([^\]=]+?)\s*\]\]?\s*(?:#.*)?\r?\n?$`)
	// literalSecret is a credential written out: a bearer token or a key with
	// a well-known prefix.
	literalSecret = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{8,}|` +
		`\b(?:hep-v1-|sk-|sk_|ghp_|gho_|ghs_|ghu_|github_pat_|glpat-|xox[abposr]-|AKIA|AIza)[A-Za-z0-9_\-]{8,}`)
)

// sensitiveKey reports whether a setting named name can hold a credential or
// a command that prints one: helper commands, API keys, tokens, headers,
// auth tables and Claude Code's env.
func sensitiveKey(name string) bool {
	name = strings.ToLower(strings.Trim(name, `"'`))
	if name == "env" {
		return true
	}

	for _, part := range []string{"key", "token", "secret", "passw", "auth", "header", "credential", "cookie"} {
		if strings.Contains(name, part) {
			return true
		}
	}

	return false
}

// redact is lines as a diff shows them: the value of a sensitive setting,
// everything nested under one, and any literal credential become <redacted>;
// keys and layout stay. Nesting is told by indentation (JSON, YAML) or by
// table headers (TOML).
func redact(lines []string, toml bool) []string {
	out := make([]string, len(lines))
	block := -1 // indentation of the open sensitive container, or -1
	table := false

	for i, line := range lines {
		body := strings.TrimRight(line, "\r\n")
		eol := line[len(body):]
		trimmed := strings.TrimLeft(body, " \t")
		indent := len(body) - len(trimmed)

		if toml {
			if header := tomlHeader.FindStringSubmatch(line); header != nil {
				names := strings.Split(header[1], ".")
				table = sensitiveKey(strings.TrimSpace(names[len(names)-1]))
				out[i] = line

				continue
			}
		}

		if block >= 0 && trimmed != "" && indent <= block {
			block = -1
		}

		inside := table || block >= 0

		match := keyLine.FindStringSubmatch(line)
		switch {
		case trimmed == "" || strings.Trim(trimmed, "{}[], ") == "":
			out[i] = line
		case match == nil && inside:
			out[i] = body[:indent] + redacted + eol
		case match == nil:
			out[i] = literalSecret.ReplaceAllString(line, redacted)
		case inside || sensitiveKey(match[2]):
			value := strings.TrimSpace(match[4])
			if value == "" || value == "{" || value == "[" || strings.HasPrefix(value, "|") ||
				strings.HasPrefix(value, ">") {
				// A container (or YAML block scalar): what it holds is
				// redacted line by line.
				if !inside {
					block = indent
				}

				out[i] = line

				continue
			}

			comma := ""
			if strings.HasSuffix(value, ",") {
				comma = ","
			}

			out[i] = match[1] + match[2] + match[3] + redacted + comma + eol
		default:
			out[i] = literalSecret.ReplaceAllString(line, redacted)
		}
	}

	return out
}

func lines(content []byte) []string {
	if len(content) == 0 {
		return nil
	}

	text := string(content)
	parts := strings.SplitAfter(text, "\n")

	if parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}

	return parts
}

type op struct {
	text string
	kind byte // ' ', '-', '+'
}

func unified(from string, before, after []byte, to string, toml bool) string {
	a, b := lines(before), lines(after)

	var out strings.Builder

	fmt.Fprintf(&out, "--- %s\n+++ %s\n", from, to)

	if len(a)*len(b) > maxDiffCells {
		fmt.Fprintf(&out, "(%d lines replaced by %d lines; too large to show)\n", len(a), len(b))

		return out.String()
	}

	ops := diffOps(a, b, redact(a, toml), redact(b, toml))

	const context = 3

	for start := 0; start < len(ops); {
		// Find the next change.
		for start < len(ops) && ops[start].kind == ' ' {
			start++
		}

		if start == len(ops) {
			break
		}

		first := max(start-context, 0)
		end := start

		for end < len(ops) {
			if ops[end].kind != ' ' {
				end++

				continue
			}

			run := end
			for run < len(ops) && ops[run].kind == ' ' {
				run++
			}

			if run == len(ops) || run-end > 2*context {
				end = min(end+context, len(ops))

				break
			}

			end = run
		}

		writeHunk(&out, ops, first, end)

		start = end
	}

	return out.String()
}

func writeHunk(out *strings.Builder, ops []op, first, end int) {
	oldStart, newStart := 1, 1

	for _, o := range ops[:first] {
		if o.kind != '+' {
			oldStart++
		}

		if o.kind != '-' {
			newStart++
		}
	}

	oldCount, newCount := 0, 0

	for _, o := range ops[first:end] {
		if o.kind != '+' {
			oldCount++
		}

		if o.kind != '-' {
			newCount++
		}
	}

	fmt.Fprintf(out, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)

	for _, o := range ops[first:end] {
		out.WriteByte(o.kind)
		out.WriteString(o.text)

		if !strings.HasSuffix(o.text, "\n") {
			out.WriteString("\n\\ No newline at end of file\n")
		}
	}
}

// diffOps is a longest-common-subsequence line diff of a and b, showing
// their redacted lines ra and rb.
func diffOps(a, b, ra, rb []string) []op {
	table := make([][]int, len(a)+1)
	for i := range table {
		table[i] = make([]int, len(b)+1)
	}

	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				table[i][j] = table[i+1][j+1] + 1
			} else {
				table[i][j] = max(table[i+1][j], table[i][j+1])
			}
		}
	}

	ops := make([]op, 0, len(a)+len(b))

	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			ops = append(ops, op{text: ra[i], kind: ' '})
			i++
			j++
		case table[i+1][j] >= table[i][j+1]:
			ops = append(ops, op{text: ra[i], kind: '-'})
			i++
		default:
			ops = append(ops, op{text: rb[j], kind: '+'})
			j++
		}
	}

	for ; i < len(a); i++ {
		ops = append(ops, op{text: ra[i], kind: '-'})
	}

	for ; j < len(b); j++ {
		ops = append(ops, op{text: rb[j], kind: '+'})
	}

	return ops
}
