package edit_test

import (
	"errors"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/edit"
)

const ompModels = `# omp models
providers:
  # the team proxy
  other:
    baseUrl: https://other.example/v1 # inline
    models:
      - id: a

defaults:
  model: other/a
`

const hepProvider = `{"baseUrl":"https://gw.hep.dev/v1","apiKey":"!hep auth","headers":{"X-Harness-ID":"omp"},` +
	`"models":[{"id":"claude","name":"Claude 1","tags":["a","1"]}],"compat":{},"port":8080,"on":"yes"}`

const hepProviderYAML = `  hep-qa:
    baseUrl: https://gw.hep.dev/v1
    apiKey: "!hep auth"
    headers:
      X-Harness-ID: omp
    models:
      - id: claude
        name: "Claude 1"
        tags:
          - a
          - "1"
    compat: {}
    port: 8080
    "on": "yes"
`

func TestYAMLSet(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		src   string
		value string
		want  string
	}{
		{
			name:  "comments and another provider",
			src:   ompModels,
			value: hepProvider,
			want: `# omp models
providers:
  # the team proxy
  other:
    baseUrl: https://other.example/v1 # inline
    models:
      - id: a
` + hepProviderYAML + `
defaults:
  model: other/a
`,
		},
		{
			name:  "no providers mapping",
			src:   "defaults:\n  model: x\n",
			value: `{"baseUrl":"u"}`,
			want:  "defaults:\n  model: x\nproviders:\n  hep-qa:\n    baseUrl: u\n",
		},
		{
			name:  "empty file",
			src:   "",
			value: hepProvider,
			want:  "providers:\n" + hepProviderYAML,
		},
		{
			name:  "empty providers key",
			src:   "providers: # none yet\ndefaults: {}\n",
			value: `{"baseUrl":"u"}`,
			want:  "providers: # none yet\n  hep-qa:\n    baseUrl: u\ndefaults: {}\n",
		},
		{
			name:  "replace keeps neighbours",
			src:   "providers:\n  a:\n    x: 1\n  hep-qa:\n    baseUrl: old # old\n    # retired: true\n\n  z:\n    y: 2\n",
			value: `{"baseUrl":"new"}`,
			want:  "providers:\n  a:\n    x: 1\n  hep-qa:\n    baseUrl: new\n\n  z:\n    y: 2\n",
		},
		{
			name:  "four-space indentation",
			src:   "providers:\n    other:\n        x: 1\n",
			value: `{"m":{"k":"v"}}`,
			want:  "providers:\n    other:\n        x: 1\n    hep-qa:\n        m:\n            k: v\n",
		},
		{
			name:  "crlf without final newline",
			src:   "providers:\r\n  other:\r\n    x: 1",
			value: `{"y":[{"a":1,"b":2}]}`,
			want:  "providers:\r\n  other:\r\n    x: 1\r\n  hep-qa:\r\n    \"y\":\r\n      - a: 1\r\n        b: 2",
		},
		{
			name:  "strings needing quotes",
			src:   "",
			value: `{"a":"x: y","b":"#c","c":"","d":"null","e":"line\nbreak","f":"2024-01-01","g":"é","h":"\u0085"}`,
			want: "providers:\n  hep-qa:\n    a: \"x: y\"\n    b: \"#c\"\n    c: \"\"\n    d: \"null\"\n" +
				"    e: \"line\\nbreak\"\n    f: \"2024-01-01\"\n    g: é\n    h: \"\\u0085\"\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := edit.YAMLSet([]byte(tt.src), "providers", "hep-qa", []byte(tt.value))
			if err != nil {
				t.Fatalf("YAMLSet: %v", err)
			}

			if string(got) != tt.want {
				t.Fatalf("YAMLSet:\n got %q\nwant %q", got, tt.want)
			}

			canon, found, err := edit.YAMLGet(got, "providers", "hep-qa")
			if err != nil || !found {
				t.Fatalf("YAMLGet after set: found=%v err=%v", found, err)
			}

			want, err := edit.Canonical([]byte(tt.value))
			if err != nil {
				t.Fatalf("Canonical: %v", err)
			}

			if string(canon) != string(want) {
				t.Fatalf("YAMLGet = %s, want %s", canon, want)
			}

			again, err := edit.YAMLSet(got, "providers", "hep-qa", []byte(tt.value))
			if err != nil || string(again) != string(got) {
				t.Fatalf("second YAMLSet changed the document (err %v):\n%q", err, again)
			}
		})
	}
}

func TestYAMLRoundTrip(t *testing.T) {
	t.Parallel()

	layouts := []struct {
		name string
		src  string
	}{
		{"comments and another provider", ompModels},
		{"no providers mapping", "defaults:\n  model: x\n"},
		{"providers last", "defaults:\n  model: x\nproviders:\n  other:\n    x: 1\n# trailing comment\n"},
		{"empty file", ""},
		{"comments only", "# nothing yet\n"},
		{"no final newline", "defaults:\n  model: x"},
		{"providers without final newline", "providers:\n  other:\n    x: 1"},
		{"crlf", "providers:\r\n  other:\r\n    x: 1\r\n"},
		{"document marker", "---\ndefaults:\n  model: x\n"},
	}

	for _, l := range layouts {
		t.Run(l.name, func(t *testing.T) {
			t.Parallel()

			out, err := edit.YAMLSet([]byte(l.src), "providers", "hep-qa", []byte(hepProvider))
			if err != nil {
				t.Fatalf("YAMLSet: %v", err)
			}

			back, err := edit.YAMLDelete(out, "providers", "hep-qa")
			if err != nil {
				t.Fatalf("YAMLDelete: %v", err)
			}

			if string(back) != l.src {
				t.Fatalf("round trip:\n got %q\nwant %q\n set %q", back, l.src, out)
			}
		})
	}
}

func TestYAMLDelete(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		src  string
		want string
	}{
		{"absent", ompModels, ompModels},
		{"absent top", "defaults: {}\n", "defaults: {}\n"},
		{
			name: "providers with a comment stays",
			src:  "providers: # managed\n  hep-qa:\n    x: 1\nd: 1\n",
			want: "providers: # managed\nd: 1\n",
		},
		{
			name: "entry with block scalar and nested comment",
			src:  "providers:\n  hep-qa:\n    note: |\n      # not a comment\n\n      text\n    # mine\n  other: {}\n",
			want: "providers:\n  other: {}\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := edit.YAMLDelete([]byte(tt.src), "providers", "hep-qa")
			if err != nil {
				t.Fatalf("YAMLDelete: %v", err)
			}

			if string(got) != tt.want {
				t.Fatalf("YAMLDelete:\n got %q\nwant %q", got, tt.want)
			}
		})
	}
}

func TestYAMLLayoutErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		src  string
	}{
		{"flow providers", "providers: {other: {a: 1}, hep-qa: {a: 2}}\n"},
		{"flow root", "{providers: {hep-qa: {a: 1}}}\n"},
		{"providers is a list", "providers:\n  - hep-qa\n"},
		{"document end", "providers:\n  hep-qa:\n    a: 1\n...\n"},
		{"several documents", "a: 1\n---\nb: 2\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if _, err := edit.YAMLSet([]byte(tt.src), "providers", "hep-qa", []byte(`{"a":3}`)); !errors.Is(
				err, edit.ErrLayout) {
				t.Fatalf("YAMLSet error = %v, want ErrLayout", err)
			}
		})
	}

	if _, err := edit.YAMLDelete([]byte(tests[0].src), "providers", "hep-qa"); !errors.Is(err, edit.ErrLayout) {
		t.Fatalf("YAMLDelete in a flow mapping: %v, want ErrLayout", err)
	}

	got, found, err := edit.YAMLGet([]byte(tests[0].src), "providers", "hep-qa")
	if err != nil || !found || string(got) != `{"a":2}` {
		t.Fatalf("YAMLGet in a flow mapping = %s %v %v", got, found, err)
	}
}
