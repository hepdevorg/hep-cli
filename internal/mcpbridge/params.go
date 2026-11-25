package mcpbridge

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/bytedance/sonic"
)

// From protocol 2026-07-28 a tool's inputSchema may mark arguments with x-mcp-header; a
// Streamable HTTP client mirrors each one present in a tools/call into an Mcp-Param-<name>
// header, and leaves out of tools/list any tool whose annotations break the rules.
const (
	headerParamPrefix = "Mcp-Param-"
	annotation        = "x-mcp-header"
	base64Prefix      = "=?base64?"
	base64Suffix      = "?="
)

// headerParam is one argument mirrored into a header: its name and the chain of
// properties keys leading to it from the schema root.
type headerParam struct {
	name string
	path []string
}

// The JSON Schema keywords whose values are schemas, by shape; every other keyword holds
// data or names (required, enum, dependentRequired, ...), never an annotation.
var (
	schemaKeywords = map[string]bool{
		"items": true, "additionalItems": true, "additionalProperties": true, "unevaluatedProperties": true,
		"unevaluatedItems": true, "contains": true, "propertyNames": true, "not": true, "if": true,
		"then": true, "else": true, "contentSchema": true,
	}
	schemaListKeywords = map[string]bool{"allOf": true, "anyOf": true, "oneOf": true, "prefixItems": true}
	schemaMapKeywords  = map[string]bool{
		"patternProperties": true, "$defs": true, "definitions": true, "dependentSchemas": true,
		"dependencies": true,
	}
)

// toolHeaders returns the arguments schema marks for headers, or why the tool definition
// is invalid.
func toolHeaders(schema json.RawMessage) ([]headerParam, string) {
	if len(bytes.TrimSpace(schema)) == 0 {
		return nil, ""
	}

	var root any
	if sonic.Unmarshal(schema, &root) != nil {
		return nil, "its inputSchema is not JSON"
	}

	w := schemaWalk{seen: map[string]bool{}}
	w.walk(root, true, nil)

	return w.found, w.invalid
}

type schemaWalk struct {
	seen    map[string]bool // lowercased header names
	invalid string
	found   []headerParam
}

// walk visits the schema node; reachable is whether it is reached from the root through
// properties keys only, path the property names along the way. Only schema-valued keywords
// are followed; the keys of a name map (properties, $defs, ...) are names, not keywords.
func (w *schemaWalk) walk(node any, reachable bool, path []string) {
	schema, ok := node.(map[string]any)
	if !ok || w.invalid != "" {
		return
	}

	if raw, ok := schema[annotation]; ok {
		w.mark(schema, raw, reachable && len(path) > 0, path)
	}

	for key, child := range schema {
		switch {
		case key == "properties":
			w.walkMap(child, reachable, path)
		case schemaMapKeywords[key]:
			w.walkMap(child, false, path)
		case schemaKeywords[key] || schemaListKeywords[key]:
			// items is a list of schemas in older drafts.
			if list, ok := child.([]any); ok {
				for _, item := range list {
					w.walk(item, false, path)
				}

				continue
			}

			w.walk(child, false, path)
		}
	}
}

// walkMap visits the schemas of a map from names to schemas; under properties, reachable
// carries on and each name extends the path.
func (w *schemaWalk) walkMap(node any, reachable bool, path []string) {
	named, ok := node.(map[string]any)
	if !ok {
		return
	}

	for name, sub := range named {
		next := path
		if reachable {
			next = slices.Concat(path, []string{name})
		}

		w.walk(sub, reachable, next)
	}
}

// mark records one annotated property, or why its annotation is invalid.
func (w *schemaWalk) mark(schema map[string]any, raw any, reachable bool, path []string) {
	name, isString := raw.(string)
	if !isString {
		name = ""
	}

	kind, isString := schema["type"].(string)
	if !isString {
		kind = ""
	}

	switch {
	case !reachable:
		w.invalid = annotation + " on a property not reached through properties alone"
	case !token(name):
		w.invalid = annotation + " is not an HTTP field name"
	case w.seen[strings.ToLower(name)]:
		w.invalid = annotation + " " + name + " is used twice"
	case kind != "string" && kind != "integer" && kind != "boolean":
		w.invalid = annotation + " " + name + " is on a property that is not a string, integer or boolean"
	default:
		w.seen[strings.ToLower(name)] = true
		w.found = append(w.found, headerParam{name: name, path: path})
	}
}

// token reports whether s is an RFC 9110 token (1*tchar).
func token(s string) bool {
	if s == "" {
		return false
	}

	for i := range len(s) {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0 {
			continue
		}

		return false
	}

	return true
}

// encodeHeaderValue is value as a header carries it: as is when it is plain ASCII without
// leading or trailing whitespace, else (and for a value that looks encoded, or is empty, as
// an empty header reads as a missing one) the Base64 sentinel form.
func encodeHeaderValue(value string) string {
	plain := value != "" && (!strings.HasPrefix(value, base64Prefix) || !strings.HasSuffix(value, base64Suffix))

	if plain {
		first, last := value[0], value[len(value)-1]
		plain = first != ' ' && first != '\t' && last != ' ' && last != '\t'
	}

	for i := 0; plain && i < len(value); i++ {
		c := value[i]
		plain = c == '\t' || c >= 0x20 && c <= 0x7e
	}

	if plain {
		return value
	}

	return base64Prefix + base64.StdEncoding.EncodeToString([]byte(value)) + base64Suffix
}

// Bounds on what an argument may put in a header: a larger value gets none.
const (
	maxParamBytes  = 8 << 10
	maxParamDigits = 20
)

// argumentValue is the header form of the argument at path, or false when there is none
// (absent, null, not a primitive, or over maxParamBytes).
func argumentValue(arguments json.RawMessage, path []string) (string, bool) {
	if len(arguments) == 0 {
		return "", false
	}

	keys := make([]any, len(path))
	for i, p := range path {
		keys[i] = p
	}

	node, err := sonic.Get(arguments, keys...)
	if err != nil {
		return "", false
	}

	raw, err := node.Raw()
	if err != nil || raw == "" || len(raw) > maxParamBytes {
		return "", false
	}

	switch raw[0] {
	case '"':
		var s string
		if sonic.UnmarshalString(raw, &s) != nil {
			return "", false
		}

		return s, true
	case 't', 'f':
		return raw, raw == "true" || raw == "false"
	case 'n', '{', '[':
		return "", false
	}

	return integerText(raw)
}

// integerText writes a JSON number as a decimal integer when it is one (42.0 is 42). An
// integer literal is already in that form (JSON has no leading zeros); one over
// maxParamDigits digits gets no header.
func integerText(raw string) (string, bool) {
	if !strings.ContainsAny(raw, ".eE") {
		if len(strings.TrimPrefix(raw, "-")) > maxParamDigits {
			return "", false
		}

		if raw == "-0" {
			return "0", true
		}

		return raw, true
	}

	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || f != math.Trunc(f) || math.Abs(f) >= 1<<53 {
		return raw, err == nil
	}

	return strconv.FormatInt(int64(f), 10), true
}

// learnedTool is a tool's x-mcp-header arguments, learnt under credential generation gen.
type learnedTool struct {
	params []headerParam
	gen    uint64
}

// paramHeaders are the Mcp-Param headers of a tools/call sent with credential generation
// gen: name and encoded value. Annotations learnt with another credential do not count.
func (b *bridge) paramHeaders(msg *message, gen uint64) [][2]string {
	if msg.method != "tools/call" || msg.name == "" {
		return nil
	}

	tool, ok := b.tools.Load(msg.name)
	if !ok || tool.gen != gen {
		return nil
	}

	var headers [][2]string

	for _, p := range tool.params {
		if value, ok := argumentValue(msg.arguments, p.path); ok {
			headers = append(headers, [2]string{headerParamPrefix + p.name, encodeHeaderValue(value)})
		}
	}

	return headers
}

// listView reads a tools/list answer.
type listView struct {
	Result *struct {
		Tools []json.RawMessage `json:"tools"`
	} `json:"result"`
}

type toolView struct {
	Name        json.RawMessage `json:"name"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// learnTools records the x-mcp-header annotations of a tools/list answer, received with
// credential generation gen, and returns the answer without the tools whose annotations are
// invalid (data itself when there are none).
func (b *bridge) learnTools(data []byte, gen uint64) []byte {
	var list listView
	if sonic.Unmarshal(data, &list) != nil || list.Result == nil {
		return data
	}

	var rejected []int

	for i, raw := range list.Result.Tools {
		var tool toolView
		if sonic.Unmarshal(raw, &tool) != nil {
			continue
		}

		name := str(tool.Name)

		params, invalid := toolHeaders(tool.InputSchema)
		if invalid != "" {
			b.logf("hep mcp: tools/list: left out the tool %s: %s", logName(name), invalid)

			rejected = append(rejected, i)

			b.tools.Delete(name)

			continue
		}

		if name != "" {
			b.tools.Store(name, learnedTool{params: params, gen: gen})
		}
	}

	if len(rejected) == 0 {
		return data
	}

	return withoutTools(data, list.Result.Tools, rejected)
}

// withoutTools rewrites a tools/list answer without the tools at the rejected indexes.
func withoutTools(data []byte, tools []json.RawMessage, rejected []int) []byte {
	kept := make([]json.RawMessage, 0, len(tools)-len(rejected))

	for i, tool := range tools {
		if len(rejected) > 0 && rejected[0] == i {
			rejected = rejected[1:]

			continue
		}

		kept = append(kept, tool)
	}

	var top, result map[string]json.RawMessage
	if sonic.Unmarshal(data, &top) != nil || sonic.Unmarshal(top["result"], &result) != nil {
		return data
	}

	var err error

	if result["tools"], err = sonic.Marshal(kept); err != nil {
		return data
	}

	if top["result"], err = sonic.Marshal(result); err != nil {
		return data
	}

	out, err := sonic.Marshal(top)
	if err != nil {
		return data
	}

	return out
}
