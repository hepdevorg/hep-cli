package capture_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/capture"
)

// TestBuildProofNamesAFullCommit: a preview proves its build with a full
// SHA-1 or SHA-256 commit ID, answered as it is; anything else is refused.
func TestBuildProofNamesAFullCommit(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, commit string
		ok           bool
	}{
		{name: "SHA-1", commit: strings.Repeat("a1", 20), ok: true},
		{name: "SHA-256", commit: strings.Repeat("a1", 32), ok: true},
		{name: "39 digits", commit: strings.Repeat("a", 39)},
		{name: "41 digits", commit: strings.Repeat("a", 41)},
		{name: "63 digits", commit: strings.Repeat("a", 63)},
		{name: "65 digits", commit: strings.Repeat("a", 65)},
		{name: "uppercase SHA-1", commit: strings.Repeat("A1", 20)},
		{name: "uppercase SHA-256", commit: strings.Repeat("A1", 32)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if _, err := io.WriteString(w, `{"commit":"`+tc.commit+`"}`); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(server.Close)

			target, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}

			got, err := capture.BuildProof(t.Context(), server.Client(), target)
			if tc.ok && (err != nil || got != tc.commit) {
				t.Errorf("BuildProof = %q, %v; want %s", got, err, tc.commit)
			}

			if !tc.ok && (!errors.Is(err, capture.ErrRefused) || got != "") {
				t.Errorf("BuildProof = %q, %v; want a refusal", got, err)
			}
		})
	}
}
