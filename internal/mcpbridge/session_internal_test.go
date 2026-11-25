package mcpbridge

import (
	"context"
	"errors"
	"testing"

	"github.com/puzpuzpuz/xsync/v4"
)

// TestReopenUnderASubscriptionIsNeverUsable: a reopened session published while a
// subscription came in is never carried by a request, even one under the same credential
// arriving between the publication and the decision; a subscription the old session
// accepts afterwards sees it replaced.
func TestReopenUnderASubscriptionIsNeverUsable(t *testing.T) {
	t.Parallel()

	b := &bridge{subscriptions: xsync.NewMap[string, struct{}]()}
	b.bind("old", 1, false)
	b.subscriptions.Store("file:///a", struct{}{})

	if err := b.publish("new", 2); !errors.Is(err, errSubscribed) {
		t.Fatalf("publish under a subscription = %v, want errSubscribed", err)
	}

	session, err := b.sessionFor(context.Background(), Credential{Token: "t", Generation: 2}, sessionReopen)
	if session != "" || !errors.Is(err, errSubscribed) {
		t.Fatalf("a request under the renewed credential got session %q (%v)", session, err)
	}

	if !b.track(&message{method: "resources/subscribe", uri: "file:///b", session: "old"}) {
		t.Fatal("a subscription the old session accepted after the reopen does not see it replaced")
	}
}
