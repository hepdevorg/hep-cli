package gateway

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestScopedKeyShape(t *testing.T) {
	t.Parallel()

	key := ScopedKeyPrefix + strings.Repeat("aZ0-_", 18)[:ScopedKeyLength-len(ScopedKeyPrefix)]
	if !ScopedKeyShape([]byte(key)) {
		t.Fatal("a scoped key's shape was refused")
	}

	for _, bad := range []string{
		"", key[:len(key)-1], key + "a", "hep-v1-" + key[len(ScopedKeyPrefix):len(key)-3],
		"HEP_" + key[len(ScopedKeyPrefix):], key[:50] + "=" + key[51:], key[:50] + " " + key[51:],
	} {
		if ScopedKeyShape([]byte(bad)) {
			t.Errorf("accepted %d bytes without a scoped key's shape", len(bad))
		}
	}
}

// A pasted key is redacted from diffs, retired hep-v1- keys included.
func TestDiffRedactsKeys(t *testing.T) {
	t.Parallel()

	for _, key := range []string{
		ScopedKeyPrefix + strings.Repeat("k", ScopedKeyLength-len(ScopedKeyPrefix)),
		"hep-v1-" + strings.Repeat("k", 43),
	} {
		if shown := redactLeaf("token "+key+" here", false); strings.Contains(shown, "kkkkkkkk") ||
			!strings.Contains(shown, redacted) {
			t.Errorf("a key was not redacted: %s", shown)
		}
	}
}

func TestRequiredGrant(t *testing.T) {
	t.Parallel()

	for body, want := range map[string]string{
		`{"status":403,"code":"grant_required","grant":"todo.write_tasks","detail":"x"}`: "todo.write_tasks",
		`{"code":"grant_required","grant":"approvals.archive"}`:                          "approvals.archive",
		`{"code":"grant_required","grant":"todo.unknown"}`:                               "",
		`{"code":"grant_required","grant":"hep_secret\nline"}`:                           "",
		`{"code":"access_denied","grant":"todo.read"}`:                                   "",
		`{"code":"grant_required","detail":"todo.read"}`:                                 "",
		`not json`: "",
	} {
		if got := RequiredGrant([]byte(body)); got != want {
			t.Errorf("RequiredGrant(%s) = %q; want %q", body, got, want)
		}
	}

	body := `{"pad":"` + strings.Repeat("p", 2*maxProblem) + `","code":"grant_required","grant":"gateway.execute"}`
	response := &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader(body))}

	if grant := PeekRequiredGrant(response); grant != "" {
		t.Errorf("a problem past the read bound gave %q", grant)
	}

	rest, err := io.ReadAll(response.Body)
	if err != nil || string(rest) != body {
		t.Fatal("peeking lost the body")
	}

	response = &http.Response{
		StatusCode: http.StatusForbidden,
		Body:       io.NopCloser(strings.NewReader(`{"code":"grant_required","grant":"gateway.execute"}`)),
	}
	if grant := PeekRequiredGrant(response); grant != "gateway.execute" {
		t.Errorf("PeekRequiredGrant = %q", grant)
	}
}
