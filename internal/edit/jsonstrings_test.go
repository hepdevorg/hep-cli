package edit_test

import (
	"errors"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/edit"
)

// TestJSONStrings: adding a string to an array and removing it again gives the
// file back byte for byte, whatever its layout, and a comment that could be lost
// is refused.
func TestJSONStrings(t *testing.T) {
	t.Parallel()

	path := []string{"permissions", "allow", "new"}

	for name, tt := range map[string]struct {
		src, want string
		prune     bool
	}{
		"new file":      {"", "{\n  \"permissions\": {\n    \"allow\": [\n      \"new\"\n    ]\n  }\n}\n", true},
		"new array":     {"{\"a\": 1}\n", "{\"a\": 1, \"permissions\": {\"allow\": [\"new\"]}}\n", true},
		"one line":      {`{"permissions": {"allow": ["a", 1]}}`, `{"permissions": {"allow": ["a", 1, "new"]}}`, false},
		"own lines":     {"{\"permissions\": {\"allow\": [\n\t\"a\"\n]}}", "{\"permissions\": {\"allow\": [\n\t\"a\",\n\t\"new\"\n]}}", false},
		"windows lines": {"{\"permissions\": {\"allow\": [\r\n  \"a\"\r\n]}}\r\n", "{\"permissions\": {\"allow\": [\r\n  \"a\",\r\n  \"new\"\r\n]}}\r\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			added, err := edit.JSONStringAdd([]byte(tt.src), path...)
			if err != nil || string(added) != tt.want {
				t.Fatalf("add = %q, %v; want %q", added, err, tt.want)
			}

			if again, err := edit.JSONStringAdd(added, path...); err != nil || string(again) != tt.want {
				t.Fatalf("adding it again = %q, %v", again, err)
			}

			removed, err := edit.JSONStringRemove(added, tt.prune, path...)
			if err != nil || string(removed) != tt.src {
				t.Fatalf("remove = %q, %v; want %q", removed, err, tt.src)
			}
		})
	}

	// The first one goes with its comma; a person's own duplicate stays.
	for src, want := range map[string]string{
		`{"permissions": {"allow": ["new", "b"]}}`:   `{"permissions": {"allow": ["b"]}}`,
		`{"permissions": {"allow": ["new", "new"]}}`: `{"permissions": {"allow": ["new"]}}`,
		`{"permissions": {"allow": ["new"]}}`:        `{"permissions": {"allow": []}}`,
	} {
		if got, err := edit.JSONStringRemove([]byte(src), false, path...); err != nil || string(got) != want {
			t.Errorf("remove from %s = %s, %v; want %s", src, got, err, want)
		}
	}

	for _, src := range []string{
		`{"permissions": {"allow": "all"}}`, `{"permissions": []}`,
		"{\"permissions\": {\"allow\": [\"a\", // why\n]}}", "{\"permissions\": {\"allow\": [ /* none */ ]}}",
	} {
		if got, err := edit.JSONStringAdd([]byte(src), path...); !errors.Is(err, edit.ErrLayout) {
			t.Errorf("add to %s = %s, %v; want ErrLayout", src, got, err)
		}
	}

	commented := "{\"permissions\": {\"allow\": [\n\"new\", /* about b */ \"b\"]}}"
	if got, err := edit.JSONStringRemove([]byte(commented), false, path...); !errors.Is(err, edit.ErrLayout) {
		t.Errorf("remove beside a comment = %s, %v; want ErrLayout", got, err)
	}
}
