package todo_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hepdevorg/hep-cli/pkg/todo"
)

// A lean task cut from a full item would silently lack its body, kind and labels.
func TestFullClaimAnswersOnlyTheItem(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := io.WriteString(w, `{"id":"TODO-1","kind":"task","body":"Body","lease":{"token":12}}`); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()

	c := todo.New(server.URL, "key")

	claimed, err := c.Claim(context.Background(), "TODO-1", todo.ClaimOptions{Full: true})
	if err != nil || claimed.Task != nil || claimed.Item == nil || claimed.Item.Body != "Body" ||
		claimed.Item.Lease == nil || claimed.Item.Lease.Token != 12 {
		t.Fatalf("full claim = %+v, %v", claimed, err)
	}

	claimed, err = c.Claim(context.Background(), "TODO-1", todo.ClaimOptions{Body: true})
	if err != nil || claimed.Item != nil || claimed.Task == nil || claimed.Task.Body != "Body" {
		t.Fatalf("lean claim = %+v, %v", claimed, err)
	}
}
