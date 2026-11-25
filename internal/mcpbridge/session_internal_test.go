package mcpbridge

import (
	"sync"
	"sync/atomic"
	"testing"
)

// TestSubscriptionFence: a subscription starts only while no reopen runs, and a reopen
// only while no subscription is held or in flight.
func TestSubscriptionFence(t *testing.T) {
	t.Parallel()

	b := &bridge{}

	steps := []struct {
		do   func() bool
		name string
		want bool
	}{
		{name: "subscribe", do: b.beginSubscribe, want: true},
		{name: "reopen with a subscription in flight", do: b.beginReopen, want: false},
		{name: "refused subscription ends", do: func() bool { b.endSubscribe(false); return true }, want: true},
		{name: "reopen", do: b.beginReopen, want: true},
		{name: "subscribe while reopening", do: b.beginSubscribe, want: false},
		{name: "reopen ends", do: func() bool { b.endReopen(); return true }, want: true},
		{name: "subscribe", do: b.beginSubscribe, want: true},
		{name: "accepted subscription ends", do: func() bool { b.endSubscribe(true); return true }, want: true},
		{name: "reopen with a subscription held", do: b.beginReopen, want: false},
	}

	for _, step := range steps {
		if got := step.do(); got != step.want {
			t.Fatalf("%s = %v, want %v", step.name, got, step.want)
		}
	}
}

// TestSubscriptionFenceUnderContention: subscriptions and reopens racing never overlap.
func TestSubscriptionFenceUnderContention(t *testing.T) {
	t.Parallel()

	var (
		b                   bridge
		subscribing, reopen atomic.Int64
		overlaps            atomic.Int64
		wait                sync.WaitGroup
	)

	for range 8 {
		wait.Go(func() {
			for range 2000 {
				if b.beginSubscribe() {
					subscribing.Add(1)

					if reopen.Load() != 0 {
						overlaps.Add(1)
					}

					subscribing.Add(-1)
					b.endSubscribe(false)
				}
			}
		})

		wait.Go(func() {
			for range 2000 {
				if b.beginReopen() {
					reopen.Add(1)

					if subscribing.Load() != 0 {
						overlaps.Add(1)
					}

					reopen.Add(-1)
					b.endReopen()
				}
			}
		})
	}

	wait.Wait()

	if overlaps.Load() != 0 {
		t.Fatalf("%d overlaps of a subscription and a reopen", overlaps.Load())
	}
}
