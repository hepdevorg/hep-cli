package edit_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/edit"
)

const settingsWithComments = `{
  // Claude Code settings
  "model": "opus", // preferred
  "env": {
    "FOO": "bar" // trailing
  }
}
`

func TestJSONSet(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		src   string
		path  []string
		value string
		want  string
	}{
		{
			name:  "insert after trailing comment on last member",
			src:   settingsWithComments,
			path:  []string{"env", "HEP_TOKEN_HELPER"},
			value: `"hep auth token"`,
			want: `{
  // Claude Code settings
  "model": "opus", // preferred
  "env": {
    "FOO": "bar", // trailing
    "HEP_TOKEN_HELPER": "hep auth token"
  }
}
`,
		},
		{
			name:  "nested create",
			src:   "{\n  \"model\": \"opus\"\n}\n",
			path:  []string{"env", "X"},
			value: `"1"`,
			want:  "{\n  \"model\": \"opus\",\n  \"env\": {\n    \"X\": \"1\"\n  }\n}\n",
		},
		{
			name:  "replace keeps neighbours",
			src:   "{\n  \"a\": 1, // one\n  \"env\": {\"X\": \"old\"},\n  \"b\": 2\n}\n",
			path:  []string{"env"},
			value: `{"X":"new","Y":[1,{"z":null}],"E":{}}`,
			want: "{\n  \"a\": 1, // one\n  \"env\": {\n    \"X\": \"new\",\n    \"Y\": [\n      1,\n" +
				"      {\n        \"z\": null\n      }\n    ],\n    \"E\": {}\n  },\n  \"b\": 2\n}\n",
		},
		{
			name:  "replace inside one-line object stays on one line",
			src:   "{\n  \"env\": {\"X\": \"old\", \"Y\": \"y\"}\n}\n",
			path:  []string{"env", "X"},
			value: `{"a":1}`,
			want:  "{\n  \"env\": {\"X\": {\"a\": 1}, \"Y\": \"y\"}\n}\n",
		},
		{
			name:  "trailing commas",
			src:   "{\n  \"a\": 1,\n  \"b\": 2, // two\n}\n",
			path:  []string{"c"},
			value: `3`,
			want:  "{\n  \"a\": 1,\n  \"b\": 2, // two\n  \"c\": 3,\n}\n",
		},
		{
			name:  "empty object",
			src:   "{}",
			path:  []string{"k"},
			value: `"v"`,
			want:  "{\n  \"k\": \"v\"\n}",
		},
		{
			name:  "empty file",
			src:   "",
			path:  []string{"env", "X"},
			value: `"v"`,
			want:  "{\n  \"env\": {\n    \"X\": \"v\"\n  }\n}\n",
		},
		{
			name:  "empty nested object",
			src:   "{\n  \"env\": {}\n}\n",
			path:  []string{"env", "X"},
			value: `"v"`,
			want:  "{\n  \"env\": {\n    \"X\": \"v\"\n  }\n}\n",
		},
		{
			name:  "object holding only a comment",
			src:   "{\n  \"env\": {\n    // none yet\n  }\n}\n",
			path:  []string{"env", "X"},
			value: `"v"`,
			want:  "{\n  \"env\": {\n    // none yet\n    \"X\": \"v\"\n  }\n}\n",
		},
		{
			name:  "crlf",
			src:   "{\r\n  \"a\": 1 // one\r\n}\r\n",
			path:  []string{"b", "c"},
			value: `2`,
			want:  "{\r\n  \"a\": 1, // one\r\n  \"b\": {\r\n    \"c\": 2\r\n  }\r\n}\r\n",
		},
		{
			name:  "empty object inside a one-line object",
			src:   "{\n  \"a\": {\"env\": {}, \"b\": 1}\n}\n",
			path:  []string{"a", "env", "X"},
			value: `{"k":[1]}`,
			want:  "{\n  \"a\": {\"env\": {\"X\": {\"k\": [1]}}, \"b\": 1}\n}\n",
		},
		{
			name:  "tabs and no final newline",
			src:   "{\n\t\"a\": 1\n}",
			path:  []string{"b"},
			value: `{"c":true}`,
			want:  "{\n\t\"a\": 1,\n\t\"b\": {\n\t\t\"c\": true\n\t}\n}",
		},
		{
			name:  "one-line object",
			src:   `{"a": 1}`,
			path:  []string{"b"},
			value: `[1, 2]`,
			want:  `{"a": 1, "b": [1, 2]}`,
		},
		{
			name:  "keys and strings are escaped",
			src:   "{}\n",
			path:  []string{"we\"ird\\key", "X-Harness-ID"},
			value: `"é \u0001 \"q\""`,
			want:  "{\n  \"we\\\"ird\\\\key\": {\n    \"X-Harness-ID\": \"é \\u0001 \\\"q\\\"\"\n  }\n}\n",
		},
		{
			name:  "same value leaves bytes alone",
			src:   "{\"a\":{\"x\":1.0, \"y\":[2]}}",
			path:  []string{"a"},
			value: `{"y":[2],"x":1}`,
			want:  "{\"a\":{\"x\":1.0, \"y\":[2]}}",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := edit.JSONSet([]byte(tt.src), []byte(tt.value), tt.path...)
			if err != nil {
				t.Fatalf("JSONSet: %v", err)
			}

			if string(got) != tt.want {
				t.Fatalf("JSONSet:\n got %q\nwant %q", got, tt.want)
			}

			canon, found, err := edit.JSONGet(got, tt.path...)
			if err != nil || !found {
				t.Fatalf("JSONGet after set: found=%v err=%v", found, err)
			}

			want, err := edit.Canonical([]byte(tt.value))
			if err != nil {
				t.Fatalf("Canonical: %v", err)
			}

			if string(canon) != string(want) {
				t.Fatalf("JSONGet = %s, want %s", canon, want)
			}
		})
	}
}

func TestJSONRoundTrip(t *testing.T) {
	t.Parallel()

	layouts := []struct {
		name string
		src  string
	}{
		{"pretty", "{\n  \"model\": \"opus\",\n  \"env\": {\n    \"FOO\": \"bar\"\n  }\n}\n"},
		{"comments", settingsWithComments},
		{"trailing commas", "{\n  \"model\": \"opus\",\n  \"env\": {\n    \"FOO\": \"bar\",\n  },\n}\n"},
		{"crlf", "{\r\n  \"model\": \"opus\", // m\r\n  \"env\": {\r\n    \"FOO\": \"bar\"\r\n  }\r\n}\r\n"},
		{"no final newline", "{\n  \"model\": \"opus\"\n}"},
		{"one line", `{"model": "opus", "env": {"FOO": "bar"}}`},
		{"one line trailing comma", `{"model": "opus",}`},
		{"one line empty env", `{"env": {}}`},
		{"comment after the root", "{\n  \"a\": 1\n}\n// end\n"},
		{"empty object", "{}"},
		{"empty object newline", "{}\n"},
		{"empty file", ""},
	}

	paths := [][]string{{"HEP"}, {"env", "HEP"}, {"hep", "deep", "key"}}

	for _, l := range layouts {
		for _, path := range paths {
			t.Run(l.name+"/"+strings.Join(path, "."), func(t *testing.T) {
				t.Parallel()

				src := []byte(l.src)

				out, err := edit.JSONSet(src, []byte(`{"a":[1,"two"],"b":{}}`), path...)
				if err != nil {
					t.Fatalf("JSONSet: %v", err)
				}

				// Set created the file or a parent exactly when the parent was absent: then
				// JSONDeletePrune undoes it, otherwise JSONDelete does.
				created := l.src == ""
				if len(path) > 1 {
					_, had, err := edit.JSONGet(src, path[:len(path)-1]...)
					if err != nil {
						t.Fatalf("JSONGet: %v", err)
					}

					created = created || !had
				}

				del, want := edit.JSONDelete, l.src
				if created {
					del = edit.JSONDeletePrune

					if l.src == "{}" || l.src == "{}\n" {
						want = "" // prune empties a document left holding only `{}`
					}
				}

				back, err := del(out, path...)
				if err != nil {
					t.Fatalf("delete: %v", err)
				}

				if string(back) != want {
					t.Fatalf("round trip:\n got %q\nwant %q\n set %q", back, want, out)
				}
			})
		}
	}
}

func TestJSONDelete(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		src  string
		path []string
		want string
	}{
		{
			name: "absent",
			src:  settingsWithComments,
			path: []string{"env", "NOPE"},
			want: settingsWithComments,
		},
		{
			name: "through a non-object",
			src:  settingsWithComments,
			path: []string{"model", "x"},
			want: settingsWithComments,
		},
		{
			name: "middle member keeps comments",
			src:  "{\n  \"a\": 1, // one\n  \"b\": 2, // two\n  \"c\": 3\n}\n",
			path: []string{"b"},
			want: "{\n  \"a\": 1, // one\n  \"c\": 3\n}\n",
		},
		{
			name: "last member drops the comma before it",
			src:  "{\n  \"a\": 1, // one\n  \"b\": 2 // two\n}\n",
			path: []string{"b"},
			want: "{\n  \"a\": 1 // one\n}\n",
		},
		{
			name: "only member",
			src:  "{\n  \"env\": {\n    \"X\": 1\n  }\n}\n",
			path: []string{"env", "X"},
			want: "{\n  \"env\": {}\n}\n",
		},
		{
			name: "one-line first member",
			src:  `{"a": 1, "b": 2}`,
			path: []string{"a"},
			want: `{"b": 2}`,
		},
		{
			name: "inline member keeps the comment before the next member",
			src:  "{\"providers\": {\"hep-qa\": {\"x\": 1}, /* my provider */ \"mine\": {\"y\": 2}}}\n",
			path: []string{"providers", "hep-qa"},
			want: "{\"providers\": {/* my provider */ \"mine\": {\"y\": 2}}}\n",
		},
		{
			name: "inline member keeps a line comment before the next member",
			src:  "{\"a\": 1, \"b\": 2, // c is mine\n \"c\": 3}\n",
			path: []string{"b"},
			want: "{\"a\": 1, // c is mine\n \"c\": 3}\n",
		},
		{
			name: "last inline member keeps the previous member's comment",
			src:  "{\"a\": 1 /* one */, \"b\": 2}\n",
			path: []string{"b"},
			want: "{\"a\": 1 /* one */}\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := edit.JSONDelete([]byte(tt.src), tt.path...)
			if err != nil {
				t.Fatalf("JSONDelete: %v", err)
			}

			if string(got) != tt.want {
				t.Fatalf("JSONDelete:\n got %q\nwant %q", got, tt.want)
			}
		})
	}
}

func TestJSONDeletePrune(t *testing.T) {
	t.Parallel()

	src := "{\n  \"model\": \"opus\",\n  \"hep\": {\n    \"env\": {\n      \"X\": 1\n    }\n  }\n}\n"

	got, err := edit.JSONDeletePrune([]byte(src), "hep", "env", "X")
	if err != nil {
		t.Fatalf("JSONDeletePrune: %v", err)
	}

	if want := "{\n  \"model\": \"opus\"\n}\n"; string(got) != want {
		t.Fatalf("JSONDeletePrune:\n got %q\nwant %q", got, want)
	}

	kept := "{\n  \"env\": {\n    // keep me\n    \"X\": 1\n  }\n}\n"

	got, err = edit.JSONDeletePrune([]byte(kept), "env", "X")
	if err != nil {
		t.Fatalf("JSONDeletePrune: %v", err)
	}

	if want := "{\n  \"env\": {\n    // keep me\n  }\n}\n"; string(got) != want {
		t.Fatalf("JSONDeletePrune with a comment:\n got %q\nwant %q", got, want)
	}
}

func TestJSONLayoutErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		src  string
		path []string
	}{
		{"through a string", `{"model": "opus"}`, []string{"model", "x"}},
		{"root array", `[1]`, []string{"x"}},
		{"duplicate key", `{"a": {}, "a": {}}`, []string{"a", "x"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if _, err := edit.JSONSet([]byte(tt.src), []byte(`1`), tt.path...); !errors.Is(err, edit.ErrLayout) {
				t.Fatalf("JSONSet error = %v, want ErrLayout", err)
			}
		})
	}

	if _, found, err := edit.JSONGet([]byte(`{"model": "opus"}`), "model", "x"); found || err != nil {
		t.Fatalf("JSONGet through a string: found=%v err=%v", found, err)
	}

	if _, err := edit.JSONSet([]byte(`{}`), []byte(`{bad`), "a"); err == nil {
		t.Fatal("JSONSet accepted invalid JSON")
	}

	if _, err := edit.JSONSet([]byte(`{`), []byte(`1`), "a"); err == nil {
		t.Fatal("JSONSet accepted a broken document")
	}
}

func TestJSONGetCanonical(t *testing.T) {
	t.Parallel()

	a := "{\n  // c\n  \"p\": {\"b\": 1.0, \"a\": [true, null, \"x\"],},\n}"
	b := `{"p":{"a":[true,null,"x"],"b":1}}`

	ca, found, err := edit.JSONGet([]byte(a), "p")
	if err != nil || !found {
		t.Fatalf("JSONGet: found=%v err=%v", found, err)
	}

	cb, _, err := edit.JSONGet([]byte(b), "p")
	if err != nil {
		t.Fatalf("JSONGet: %v", err)
	}

	if want := `{"a":[true,null,"x"],"b":1}`; string(ca) != want || string(cb) != want {
		t.Fatalf("canonical = %s / %s, want %s", ca, cb, want)
	}
}
