package mcpbridge

import (
	"bytes"
	"encoding/json"
	"strconv"

	"github.com/bytedance/sonic"
)

// JSON-RPC error codes the bridge answers with. -32001 is the credential refusal the harness
// shows; the others follow JSON-RPC 2.0.
const (
	codeInvalidRequest = -32600
	codeCredential     = -32001
	codeUpstream       = -32000
)

// Fixed messages of the JSON-RPC errors the bridge writes. They never carry a server body.
const (
	msgRefused        = "hepos refused the credential; run `hep install` again or check `hep status`"
	msgSignedOut      = "hep has no usable hepos credential; run `hep install` again or check `hep status`"
	msgUnreachable    = "hep could not reach hepos"
	msgSessionExpired = "the hepos MCP session expired; restart the MCP server"
	msgStreamClosed   = "hepos closed the stream before it answered"
	msgUnexpectedType = "hepos answered with an unexpected content type"
	msgTooLarge       = "message refused: over 4 MiB"
	msgAnswerTooLarge = "hepos's answer is over 16 MiB, or hep holds too many large answers at once"
	msgBusy           = "hep is already forwarding 32 requests; retry once one of them finishes"
)

// cancelledMethod is the notification that cancels a request.
const cancelledMethod = "notifications/cancelled"

// message is one line from the harness. raw is forwarded byte for byte; the other fields are
// the few values the bridge reads to set headers and answer failures.
type message struct {
	method  string            // empty for responses, batches and unparseable lines
	name    string            // Mcp-Name: params.name or params.uri
	version string            // params._meta["io.modelcontextprotocol/protocolVersion"]
	raw     []byte            // the line, without its terminator
	id      json.RawMessage   // set for a request (a message with both id and method)
	cancels json.RawMessage   // params.requestId of notifications/cancelled
	batchID []json.RawMessage // ids of the requests inside a batch
	batch   bool
}

// request reports whether the message expects a response the harness waits for.
func (m *message) request() bool {
	return len(m.id) > 0 || len(m.batchID) > 0
}

// envelope reads the top level of a JSON-RPC message. Every field is raw so a value of an
// unexpected type is not a decode error; only invalid JSON is.
type envelope struct {
	ID     json.RawMessage `json:"id"`
	Method json.RawMessage `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
}

type paramsView struct {
	Name      json.RawMessage `json:"name"`
	URI       json.RawMessage `json:"uri"`
	RequestID json.RawMessage `json:"requestId"`
	Meta      json.RawMessage `json:"_meta"`
}

// metaView reads the request metadata of protocol 2026-07-28 and later, which carries the
// version in params._meta under its reserved key.
type metaView struct {
	ProtocolVersion json.RawMessage `json:"io.modelcontextprotocol/protocolVersion"`
}

type resultView struct {
	ProtocolVersion json.RawMessage `json:"protocolVersion"`
}

// parseMessage reads what the bridge needs from one harness line. A line that is not JSON is
// still forwarded; the server answers it.
func parseMessage(raw []byte) message {
	msg := message{raw: raw}

	if raw[0] == '[' {
		msg.batch = true

		var items []envelope
		if sonic.Unmarshal(raw, &items) != nil {
			return msg
		}

		for i := range items {
			if len(items[i].ID) > 0 && str(items[i].Method) != "" {
				msg.batchID = append(msg.batchID, items[i].ID)
			}
		}

		return msg
	}

	var env envelope
	if sonic.Unmarshal(raw, &env) != nil {
		return msg
	}

	msg.method = str(env.Method)
	if msg.method == "" {
		return msg
	}

	if len(env.ID) > 0 {
		msg.id = env.ID
	}

	var params paramsView
	if len(env.Params) == 0 || sonic.Unmarshal(env.Params, &params) != nil {
		return msg
	}

	switch msg.method {
	case "tools/call", "prompts/get":
		msg.name = str(params.Name)
	case "resources/read":
		msg.name = str(params.URI)
	case cancelledMethod:
		msg.cancels = params.RequestID
	}

	var meta metaView
	if len(params.Meta) > 0 && sonic.Unmarshal(params.Meta, &meta) == nil {
		msg.version = str(meta.ProtocolVersion)
	}

	return msg
}

// answers reports whether data, a message from the server, is the response to the request
// req, and for an initialize response also returns the protocol version it negotiated.
func answers(req *message, data []byte) (ok bool, version string) {
	if req == nil || len(req.id) == 0 {
		return false, ""
	}

	var env envelope
	if sonic.Unmarshal(data, &env) != nil || len(env.Method) > 0 || !sameID(env.ID, req.id) {
		return false, ""
	}

	if req.method != "initialize" || len(env.Result) == 0 {
		return true, ""
	}

	var result resultView
	if sonic.Unmarshal(env.Result, &result) != nil {
		return true, ""
	}

	return true, str(result.ProtocolVersion)
}

// str decodes a raw JSON string, or returns "" for anything else.
func str(raw json.RawMessage) string {
	var s string
	if len(raw) == 0 || raw[0] != '"' || sonic.Unmarshal(raw, &s) != nil {
		return ""
	}

	return s
}

func sameID(a, b json.RawMessage) bool {
	return len(a) > 0 && bytes.Equal(bytes.TrimSpace(a), bytes.TrimSpace(b))
}

// oversizedID returns the id of a request whose line was cut at the size limit, when the
// kept prefix shows it: the id must come before the cut and the message must not be a
// response (result or error) the harness sent.
func oversizedID(prefix []byte) (json.RawMessage, string) {
	node, err := sonic.Get(prefix, "id")
	if err != nil {
		return nil, ""
	}

	id, err := node.Raw()
	if err != nil {
		return nil, ""
	}

	for _, key := range []string{"result", "error"} {
		if node, err := sonic.Get(prefix, key); err == nil && node.Exists() {
			return nil, ""
		}
	}

	var method string

	if node, err := sonic.Get(prefix, "method"); err == nil {
		if s, err := node.StrictString(); err == nil {
			method = s
		}
	}

	return json.RawMessage(id), method
}

// errorResponse builds a JSON-RPC error response line (newline included) for id.
func errorResponse(id json.RawMessage, code int, text string) []byte {
	line := make([]byte, 0, 64+len(id)+len(text))
	line = append(line, `{"jsonrpc":"2.0","id":`...)
	line = append(line, bytes.TrimSpace(id)...)
	line = append(line, `,"error":{"code":`...)
	line = strconv.AppendInt(line, int64(code), 10)
	line = append(line, `,"message":`...)
	line = strconv.AppendQuote(line, text)

	return append(line, "}}\n"...)
}

// errorLines answers every request in msg with the same error: one line for a request, one
// JSON array line for the requests of a batch.
func errorLines(msg *message, code int, text string) []byte {
	if !msg.batch {
		return errorResponse(msg.id, code, text)
	}

	line := []byte{'['}

	for i, id := range msg.batchID {
		if i > 0 {
			line = append(line, ',')
		}

		item := errorResponse(id, code, text)
		line = append(line, item[:len(item)-1]...)
	}

	return append(line, "]\n"...)
}

// outputLine copies data into one output line: JSON never needs a raw CR or LF (inside a
// string they are escaped), so any that appear are whitespace between tokens and become
// spaces. Every other byte is kept.
func outputLine(data []byte) []byte {
	data = bytes.TrimSpace(data)

	line := make([]byte, len(data)+1)
	copy(line, data)

	for i, c := range line[:len(data)] {
		if c == '\n' || c == '\r' {
			line[i] = ' '
		}
	}

	line[len(data)] = '\n'

	return line
}

// logName returns the method for a log line, restricted to the characters MCP method names
// use so a hostile line cannot forge log output.
func logName(method string) string {
	const limit = 64

	out := make([]byte, 0, min(len(method), limit))

	for i := 0; i < len(method) && len(out) < limit; i++ {
		c := method[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '/' || c == '_' ||
			c == '-' || c == '.' {
			out = append(out, c)
		}
	}

	if len(out) == 0 {
		return "message"
	}

	return string(out)
}
