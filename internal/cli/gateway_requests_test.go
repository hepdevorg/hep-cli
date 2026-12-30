package cli_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	recordedPath = "/workspaces/" + acmeWorkspace + "/recorded-requests"
	recordedID   = "01934c53-8da2-7ddc-9140-9ba6a314423f"
	recordedMeta = `"request_id":"` + recordedID + `","workspace_id":"` + acmeWorkspace + `","token_id":"t",` +
		`"session_id":"s-1","protocol":"messages","requested_model":"anthropic/claude\u001b[2J",` +
		`"created_at":"2026-12-30T00:20:00Z","changed":true,"body_bytes":42`
)

func TestGatewayRequestsListsAndPrintsTheExactBody(t *testing.T) {
	t.Parallel()

	const body = `{"z":1, "a":[1.0,"é"]}`

	f := byokFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RequestURI() {
		case recordedPath + "?limit=5&session_id=s-1":
			fmt.Fprint(w, `{"data":[{`+recordedMeta+`}],"next_cursor":"next"}`)
		case recordedPath + "/" + recordedID:
			fmt.Fprint(w, `{`+recordedMeta+`,"body":`+body+`}`)
		default:
			t.Errorf("unexpected request: %s", r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
		}
	})

	out, stderr, code := f.run("", "gateway", "requests", "--session", "s-1", "--limit", "5")
	if code != 0 || !strings.Contains(out, recordedID) || !strings.Contains(out, "--cursor next") ||
		strings.Contains(out, "\x1b") {
		t.Fatalf("list = %d, %q %s", code, out, stderr)
	}

	out, stderr, code = f.run("", "gateway", "requests", recordedID)
	if code != 0 || out != body+"\n" || !strings.Contains(stderr, "changed this request") {
		t.Fatalf("one request = %d, %q %s", code, out, stderr)
	}
}

func TestGatewayRequestsNamesWhyItCannotRead(t *testing.T) {
	t.Parallel()

	for status, want := range map[int]exit.Code{
		http.StatusUnauthorized: exit.Auth, http.StatusForbidden: exit.Blocked, http.StatusNotFound: exit.NotFound,
		http.StatusBadRequest: exit.Usage,
	} {
		f := byokFixture(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })

		if out, _, code := f.run("", "gateway", "requests", recordedID); code != int(want) || out != "" {
			t.Errorf("HTTP %d = exit %d, %q", status, code, out)
		}
	}

	f := byokFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("an invalid ID was sent") })
	if _, _, code := f.run("", "gateway", "requests", "../provider-connections"); code != int(exit.Usage) {
		t.Errorf("invalid ID = exit %d", code)
	}
}

func TestGatewayRequestsKeepsFlagValuesOutOfNetworkErrors(t *testing.T) {
	t.Parallel()

	const session, cursor = "session-do-not-print", "cursor-do-not-print"

	f := byokFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		connection, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)

			return
		}

		if err = connection.Close(); err != nil {
			t.Error(err)
		}
	})

	out, stderr, code := f.run("", "gateway", "requests", "--session", session, "--cursor", cursor, "--json")
	if code == 0 || strings.Contains(out+stderr, session) || strings.Contains(out+stderr, cursor) {
		t.Fatalf("lost connection = %d, %s%s", code, out, stderr)
	}
}
