package mcpbridge

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func reader(body string, limit int64) (*sseReader, *streamState, *budget) {
	mem := &budget{limit: limit}
	state := &streamState{mem: mem}

	return newSSEReader(strings.NewReader(body), state), state, mem
}

// TestEventIDCountsAtTheBlankLine: an id is the stream's last event id only once its event
// is complete, an empty priming event included; an event the end cuts off leaves the id
// before it.
func TestEventIDCountsAtTheBlankLine(t *testing.T) {
	t.Parallel()

	events, state, _ := reader("id: p-0\ndata:\n\n"+"id: p-1\ndata: {\"a\":1}\n\n"+"id: p-2\ndata: {\"cut\"", 1<<20)

	data, err := events.next()
	if err != nil || string(data) != `{"a":1}` {
		t.Fatalf("next = %q, %v", data, err)
	}

	if state.lastEventID != "p-1" {
		t.Fatalf("last event id after the first event = %q, want p-1", state.lastEventID)
	}

	if _, err = events.next(); !errors.Is(err, io.EOF) {
		t.Fatalf("next at the cut = %v, want EOF", err)
	}

	if state.lastEventID != "p-1" {
		t.Fatalf("last event id after a cut event = %q, want p-1", state.lastEventID)
	}

	priming, state, _ := reader("id: only\n\n", 1<<20)
	if _, err = priming.next(); !errors.Is(err, io.EOF) || state.lastEventID != "only" {
		t.Fatalf("priming event: %v, id %q", err, state.lastEventID)
	}
}

// TestRetryIsClamped: the server's retry is kept within [firstRetry, maxRetry].
func TestRetryIsClamped(t *testing.T) {
	t.Parallel()

	for body, want := range map[string]time.Duration{
		"retry: 0\n\n":           firstRetry,
		"retry: 10\n\n":          firstRetry,
		"retry: 2500\n\n":        2500 * time.Millisecond,
		"retry: 999999999\n\n":   maxRetry,
		"retry: nonsense\n\n":    0,
		"retry: -5\n\n":          0,
		"retry: 86400000\n\n":    maxRetry,
		"retry: 1000\n\n":        firstRetry,
		"retry: 30000\n\n":       maxRetry,
		"retry: 30001\n\n":       maxRetry,
		"retry: 29999\n\n":       29999 * time.Millisecond,
		"retry: 1001\n\nid:\n\n": 1001 * time.Millisecond,
	} {
		events, state, _ := reader(body, 1<<20)
		if _, err := events.next(); !errors.Is(err, io.EOF) || state.retry != want {
			t.Errorf("%q: retry = %v (%v), want %v", body, state.retry, err, want)
		}
	}
}

// TestEventSizeIsBounded: an event over maxEventBytes, or over what the shared budget has
// left, stops the stream; what an event held goes back to the budget.
func TestEventSizeIsBounded(t *testing.T) {
	t.Parallel()

	huge := "data: " + strings.Repeat("a", maxEventBytes+1) + "\n\n"

	events, _, mem := reader(huge, 4*maxEventBytes)
	if _, err := events.next(); !errors.Is(err, errEventTooLarge) {
		t.Fatalf("event over the limit = %v", err)
	}

	events.close()

	if used := mem.used.Load(); used != 0 {
		t.Fatalf("the budget still holds %d bytes", used)
	}

	events, _, mem = reader("data: "+strings.Repeat("b", 4096)+"\n\n", 1024)
	if _, err := events.next(); !errors.Is(err, errEventTooLarge) {
		t.Fatalf("event over the shared budget = %v", err)
	}

	events.close()

	if used := mem.used.Load(); used != 0 {
		t.Fatalf("the budget still holds %d bytes after a refused event", used)
	}

	events, _, mem = reader("data: {\"x\":1}\n\ndata: {\"y\":2}\n\n", 1024)

	if data, err := events.next(); err != nil || string(data) != `{"x":1}` || mem.used.Load() == 0 {
		t.Fatalf("first event = %q, %v; held %d", data, err, mem.used.Load())
	}

	if data, err := events.next(); err != nil || string(data) != `{"y":2}` {
		t.Fatalf("second event = %q, %v", data, err)
	}

	events.close()

	if used := mem.used.Load(); used != 0 {
		t.Fatalf("the budget still holds %d bytes after close", used)
	}
}

// TestEventIDIsBoundedAndCharged: an id over 1 KiB is not kept, and leaves the stream
// without a usable cursor until an event's id is kept again; the id kept for resumption
// stays charged to the budget until it is replaced or released.
func TestEventIDIsBoundedAndCharged(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("i", maxEventIDBytes+1)
	events, state, mem := reader("id: abc\n\n"+"id: "+long+"\ndata: {}\n\n"+"id: abcdef\n\n", 1<<20)

	if data, err := events.next(); err != nil || string(data) != "{}" || state.lastEventID != "abc" ||
		!state.lost {
		t.Fatalf("next = %q, %v; last id %q, lost %v", data, err, state.lastEventID, state.lost)
	}

	events.close()

	if used := mem.used.Load(); used != 3 {
		t.Fatalf("the budget holds %d bytes for the id abc", used)
	}

	if _, err := events.next(); !errors.Is(err, io.EOF) || state.lastEventID != "abcdef" || state.lost {
		t.Fatalf("next = %v; last id %q, lost %v", err, state.lastEventID, state.lost)
	}

	events.close()

	if used := mem.used.Load(); used != 6 {
		t.Fatalf("the budget holds %d bytes for the id abcdef", used)
	}

	// An id the budget cannot keep (once the event that staged it still holds it) leaves
	// no usable cursor either.
	tight, tightState, _ := reader("id: 12345\n\n", 6)
	if _, err := tight.next(); !errors.Is(err, io.EOF) || !tightState.lost || tightState.lastEventID != "" {
		t.Fatalf("an id over the budget: %v, lost %v, id %q", err, tightState.lost, tightState.lastEventID)
	}

	state.release()

	if used := mem.used.Load(); used != 0 {
		t.Fatalf("the budget holds %d bytes after release", used)
	}
}

// TestHeaderValueEncoding: the spec's examples of Mcp-Param values.
func TestHeaderValueEncoding(t *testing.T) {
	t.Parallel()

	for value, want := range map[string]string{
		"us-west1":            "us-west1",
		"Hello, 世界":           "=?base64?SGVsbG8sIOS4lueVjA==?=",
		" padded ":            "=?base64?IHBhZGRlZCA=?=",
		"line1\nline2":        "=?base64?bGluZTEKbGluZTI=?=",
		"=?base64?literal?=":  "=?base64?PT9iYXNlNjQ/bGl0ZXJhbD89?=",
		"a\tb":                "a\tb",
		"\ttab":               "=?base64?CXRhYg==?=",
		"":                    "=?base64??=",
		"=?base64?not closed": "=?base64?not closed",
	} {
		if got := encodeHeaderValue(value); got != want {
			t.Errorf("%q = %q, want %q", value, got, want)
		}
	}
}

// TestToolHeaders: x-mcp-header annotations count only on string, integer or boolean
// properties reached through properties keys alone, with token names unique regardless of
// case; anything else makes the tool invalid.
func TestToolHeaders(t *testing.T) {
	t.Parallel()

	valid := `{"type":"object","properties":{"a":{"type":"string","x-mcp-header":"A"},` +
		`"o":{"type":"object","properties":{"n":{"type":"integer","x-mcp-header":"N"}}},` +
		`"d":{"type":"string","default":{"x-mcp-header":"data"}}}}`

	found, invalid := toolHeaders([]byte(valid))
	if invalid != "" || len(found) != 2 {
		t.Fatalf("valid schema: %v, %q", found, invalid)
	}

	want := map[string]string{"A": "a", "N": "o.n"}
	for _, p := range found {
		if want[p.name] != strings.Join(p.path, ".") {
			t.Fatalf("header %s at %v", p.name, p.path)
		}
	}

	// Names are not keywords: a property, a $defs entry or a dependentRequired key may be
	// called x-mcp-header.
	names := `{"type":"object","properties":{"x-mcp-header":{"type":"string"},` +
		`"p":{"type":"object","properties":{"x-mcp-header":{"type":"integer","x-mcp-header":"Deep"}}}},` +
		`"dependentRequired":{"x-mcp-header":["p"]},"required":["x-mcp-header"],` +
		`"$defs":{"x-mcp-header":{"type":"string"}}}`

	found, invalid = toolHeaders([]byte(names))
	if invalid != "" || len(found) != 1 || found[0].name != "Deep" ||
		strings.Join(found[0].path, ".") != "p.x-mcp-header" {
		t.Fatalf("schema with names called x-mcp-header: %v, %q", found, invalid)
	}

	for name, schema := range map[string]string{
		"root":      `{"type":"string","x-mcp-header":"Root"}`,
		"items":     `{"properties":{"l":{"type":"array","items":{"type":"string","x-mcp-header":"I"}}}}`,
		"oneOf":     `{"oneOf":[{"properties":{"s":{"type":"string","x-mcp-header":"S"}}}]}`,
		"ref":       `{"properties":{"r":{"$ref":"#/$defs/x"}},"$defs":{"x":{"type":"string","x-mcp-header":"X"}}}`,
		"pattern":   `{"patternProperties":{"^a":{"type":"string","x-mcp-header":"P"}}}`,
		"not":       `{"properties":{"s":{"type":"string","not":{"type":"string","x-mcp-header":"S"}}}}`,
		"number":    `{"properties":{"n":{"type":"number","x-mcp-header":"N"}}}`,
		"object":    `{"properties":{"o":{"type":"object","x-mcp-header":"O"}}}`,
		"empty":     `{"properties":{"s":{"type":"string","x-mcp-header":""}}}`,
		"not token": `{"properties":{"s":{"type":"string","x-mcp-header":"A B"}}}`,
		"twice":     `{"properties":{"a":{"type":"string","x-mcp-header":"Dup"},"b":{"type":"string","x-mcp-header":"dup"}}}`,
	} {
		if _, invalid := toolHeaders([]byte(schema)); invalid == "" {
			t.Errorf("%s: accepted %s", name, schema)
		}
	}
}

// TestArgumentValueBounds: an integer of more than 20 digits is too large; others are
// written as the header carries them, and null, objects and absent values have none.
func TestArgumentValueBounds(t *testing.T) {
	t.Parallel()

	big := strings.Repeat("9", 21)
	if _, _, err := argumentValue([]byte(`{"v":`+big+`}`), []string{"v"}); !errors.Is(err, errParamTooLarge) {
		t.Fatalf("21 digits = %v", err)
	}

	for args, want := range map[string]string{
		`{"v":` + big[:20] + `}`: big[:20],
		`{"v":-0}`:               "0",
		`{"v":42.0}`:             "42",
		`{"v":""}`:               "",
		`{"v":false}`:            "false",
		`{"v":null}`:             "",
		`{"v":{"a":1}}`:          "",
		`{}`:                     "",
	} {
		got, present, err := argumentValue([]byte(args), []string{"v"})
		if err != nil || got != want || present != (want != "" || args == `{"v":""}`) {
			t.Errorf("%s = %q, %v, %v; want %q", args, got, present, err, want)
		}
	}
}

// TestCanonicalID: ids match by value: a string by its text, a number by its value.
func TestCanonicalID(t *testing.T) {
	t.Parallel()

	same := [][2]string{{`7`, `7.0`}, {`7`, `7e0`}, {`"a"`, `"\u0061"`}, {`9007199254740993`, ` 9007199254740993 `}}
	for _, pair := range same {
		if !sameID([]byte(pair[0]), []byte(pair[1])) {
			t.Errorf("%s and %s differ", pair[0], pair[1])
		}
	}

	different := [][2]string{
		{`7`, `"7"`}, {`9007199254740993`, `9007199254740992`}, {`null`, `null`}, {`1e999`, `1e999`},
	}

	for _, pair := range different {
		if sameID([]byte(pair[0]), []byte(pair[1])) {
			t.Errorf("%s and %s match", pair[0], pair[1])
		}
	}
}
