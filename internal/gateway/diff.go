package gateway

import (
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/pelletier/go-toml/v2"
)

// displayJSON reads values with exact numbers and writes them without HTML
// escapes.
var displayJSON = sonic.Config{UseNumber: true}.Froze()

// maxDiffCells bounds the line-diff table; larger changes show a summary.
const maxDiffCells = 4 << 20

// Diff renders a change as a diff of the values hep manages in the file,
// read through the parsed document: one `path = value` line per leaf, with
// three lines of context. Nothing else in the file is shown, and values that
// can hold credentials show as <redacted> (see redactLeaf); secret files show
// only that they change.
func Diff(change *Change) string {
	switch {
	case change.Secret && change.Delete:
		return fmt.Sprintf("--- %s\n(secret file removed; not shown)\n", change.Path)
	case change.Secret:
		return fmt.Sprintf("+++ %s\n(secret file written, mode 0600; not shown)\n", change.Path)
	}

	from, to := change.Path, change.Path

	switch {
	case change.Delete:
		to = "/dev/null"
	case !change.Existed:
		from = "/dev/null"
	}

	var before, after []string

	for _, value := range change.values {
		if change.Existed {
			before = flatten(before, change.Path, value, change.Before)
		}

		if !change.Delete {
			after = flatten(after, change.Path, value, change.After)
		}
	}

	return unified(from, before, after, to)
}

// redacted replaces a value in a diff.
const redacted = "<redacted>"

var (
	// literalSecret is a credential written out: a bearer token or a key with
	// a well-known prefix.
	literalSecret = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{8,}|` +
		`\b(?:hep-v1-|sk-|sk_|ghp_|gho_|ghs_|ghu_|github_pat_|glpat-|xox[abposr]-|AKIA|AIza)[A-Za-z0-9_\-]{8,}`)
	// urlUserinfo is the credentials part of a URL.
	urlUserinfo = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^/\s@]+@`)
)

// sensitiveKey reports whether a setting named name can hold a credential or
// a command that prints one: helper commands, API keys, tokens, headers,
// auth tables and Claude Code's env.
func sensitiveKey(name string) bool {
	name = strings.ToLower(name)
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

// flatten appends the leaves of value in content as diff lines.
func flatten(dst []string, path string, value ValueRecord, content []byte) []string {
	raw, present, err := getValue(value, content)
	if err != nil {
		return append(dst, describe(path, value)+" (cannot be read; not shown)\n")
	}

	if !present {
		return dst
	}

	var tree any

	switch {
	case value.Kind != KindFile:
		err = decodeJSON(raw, &tree)
	case filepath.Ext(path) == ".json":
		err = decodeJSON(raw, &tree)
	case filepath.Ext(path) == ".toml":
		var table map[string]any

		err, tree = toml.Unmarshal(raw, &table), table
	default:
		return append(dst, fmt.Sprintf("(%d bytes; not shown)\n", len(raw)))
	}

	if err != nil {
		return append(dst, fmt.Sprintf("(%d bytes hep cannot parse; not shown)\n", len(raw)))
	}

	var (
		prefix    []byte
		sensitive bool
	)

	if value.Kind != KindFile {
		for i, segment := range value.Path {
			if i > 0 {
				prefix = append(prefix, '.')
			}

			prefix = appendSegment(prefix, segment)
			sensitive = sensitive || sensitiveKey(segment)
		}
	}

	return walk(dst, prefix, sensitive, tree)
}

func decodeJSON(raw []byte, tree *any) error {
	return displayJSON.Unmarshal(raw, tree)
}

// appendSegment appends a key, quoted unless it is a plain name.
func appendSegment(dst []byte, segment string) []byte {
	if segment != "" && !strings.ContainsAny(segment, ".[]= \t\"'") {
		return append(dst, segment...)
	}

	return strconv.AppendQuote(dst, segment)
}

// walk appends one line per leaf of v, under prefix.
func walk(dst []string, prefix []byte, sensitive bool, v any) []string {
	switch node := v.(type) {
	case map[string]any:
		if len(node) == 0 {
			return append(dst, leaf(prefix, "{}"))
		}

		for _, key := range slices.Sorted(maps.Keys(node)) {
			path := prefix
			if len(path) > 0 {
				path = append(path[:len(path):len(path)], '.')
			}

			dst = walk(dst, appendSegment(path, key), sensitive || sensitiveKey(key), node[key])
		}

		return dst
	case []any:
		if len(node) == 0 {
			return append(dst, leaf(prefix, "[]"))
		}

		for i, item := range node {
			path := fmt.Appendf(prefix[:len(prefix):len(prefix)], "[%d]", i)
			dst = walk(dst, path, sensitive, item)
		}

		return dst
	default:
		return append(dst, leaf(prefix, redactLeaf(node, sensitive)))
	}
}

func leaf(path []byte, text string) string {
	if len(path) == 0 {
		return text + "\n"
	}

	return string(path) + " = " + text + "\n"
}

// redactLeaf renders a scalar: <redacted> under a sensitive key, otherwise
// as JSON with literal credentials and URL credentials redacted.
func redactLeaf(v any, sensitive bool) string {
	if sensitive {
		return redacted
	}

	if s, ok := v.(string); ok {
		s = literalSecret.ReplaceAllString(s, redacted)
		v = urlUserinfo.ReplaceAllString(s, "${1}"+redacted+"@")
	}

	body, err := displayJSON.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}

	return string(body)
}

type op struct {
	text string
	kind byte // ' ', '-', '+'
}

func unified(from string, a, b []string, to string) string {
	var out strings.Builder

	fmt.Fprintf(&out, "--- %s\n+++ %s\n", from, to)

	if len(a)*len(b) > maxDiffCells {
		fmt.Fprintf(&out, "(%d values replaced by %d values; too many to show)\n", len(a), len(b))

		return out.String()
	}

	ops := diffOps(a, b)

	const context = 3

	changed := false

	for start := 0; start < len(ops); {
		// Find the next change.
		for start < len(ops) && ops[start].kind == ' ' {
			start++
		}

		if start == len(ops) {
			break
		}

		changed = true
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

		out.WriteString("@@\n")

		for _, o := range ops[first:end] {
			out.WriteByte(o.kind)
			out.WriteString(o.text)
		}

		start = end
	}

	if !changed {
		out.WriteString("(the managed values stay; only the file's layout changes)\n")
	}

	return out.String()
}

// diffOps is a longest-common-subsequence line diff.
func diffOps(a, b []string) []op {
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
			ops = append(ops, op{text: a[i], kind: ' '})
			i++
			j++
		case table[i+1][j] >= table[i][j+1]:
			ops = append(ops, op{text: a[i], kind: '-'})
			i++
		default:
			ops = append(ops, op{text: b[j], kind: '+'})
			j++
		}
	}

	for ; i < len(a); i++ {
		ops = append(ops, op{text: a[i], kind: '-'})
	}

	for ; j < len(b); j++ {
		ops = append(ops, op{text: b[j], kind: '+'})
	}

	return ops
}
