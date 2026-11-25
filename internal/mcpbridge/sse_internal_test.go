package mcpbridge

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func reader(body string, limit int64) (*sseReader, *streamState, *budget) {
	state := &streamState{}
	mem := &budget{limit: limit}

	return newSSEReader(strings.NewReader(body), state, mem), state, mem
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
