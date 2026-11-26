package mcpbridge

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestRenewable: a 401, or a 403 whose problem code is access_denied, is
// worth a fresh credential; any other 403 (insufficient_scope,
// origin_refused, no problem) is not. A 403's body is still readable.
func TestRenewable(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		body   string
		status int
		want   bool
	}{
		{"", http.StatusUnauthorized, true},
		{`{"type":"about:blank","status":403,"code":"access_denied","detail":"access_denied"}`, 403, true},
		{`{"type":"about:blank","status":403,"code":"insufficient_scope"}`, 403, false},
		{`{"code":"origin_refused"}`, 403, false},
		{"forbidden", 403, false},
		{`{"code":"access_denied"}`, http.StatusInternalServerError, false},
	} {
		resp := &http.Response{StatusCode: c.status, Body: io.NopCloser(strings.NewReader(c.body))}

		if got := renewable(resp); got != c.want {
			t.Fatalf("renewable(%d %s) = %v", c.status, c.body, got)
		}

		if body, err := io.ReadAll(resp.Body); err != nil || string(body) != c.body {
			t.Fatalf("the body of %d %s was not kept: %q", c.status, c.body, body)
		}
	}
}
