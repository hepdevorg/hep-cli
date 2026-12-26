package edit_test

import (
	"errors"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/edit"
)

const codexConfig = `# Codex config
model = "gpt-5" # default

[model_providers.other]
name = "Other"
base_url = "https://other.example/v1"

# profiles
[profiles.fast]
model = "gpt-5-mini"
`

const hepTable = `{"name":"Hep QA","base_url":"https://gw.hep.dev/v1","wire_api":"responses",` +
	`"http_headers":{"X-Harness-ID":"codex","a.b":"q\"uote"},"query":[1,{"k":true}],` +
	`"auth":{"command":"hep","args":["auth","token"],"env":{"HEP_PROFILE":"qa"}}}`

const hepTableTOML = `[model_providers.hep-qa]
name = "Hep QA"
base_url = "https://gw.hep.dev/v1"
wire_api = "responses"
http_headers = { X-Harness-ID = "codex", "a.b" = "q\"uote" }
query = [1, { k = true }]

[model_providers.hep-qa.auth]
command = "hep"
args = ["auth", "token"]

[model_providers.hep-qa.auth.env]
HEP_PROFILE = "qa"
`

func TestTOMLSetTable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		src   string
		value string
		want  string
	}{
		{
			name:  "comments and another provider",
			src:   codexConfig,
			value: hepTable,
			want:  codexConfig + "\n" + hepTableTOML,
		},
		{
			name:  "empty file",
			src:   "",
			value: hepTable,
			want:  hepTableTOML,
		},
		{
			name: "split across two places",
			src: "[model_providers.hep-qa]\nname = \"old\" # old\n\n# other\n[other]\nx = 1\n\n" +
				"[model_providers.hep-qa.auth]\ncommand = \"old\"\n\n[last]\ny = 2\n",
			value: `{"name":"new","auth":{"command":"hep"}}`,
			want: "[model_providers.hep-qa]\nname = \"new\"\n\n[model_providers.hep-qa.auth]\ncommand = \"hep\"\n\n" +
				"# other\n[other]\nx = 1\n\n[last]\ny = 2\n",
		},
		{
			name:  "parent table defined earlier",
			src:   "[model_providers]\n\n[model_providers.hep-qa]\nname = \"old\"\n[x]\ny = 1\n",
			value: `{"name":"new"}`,
			want:  "[model_providers]\n\n[model_providers.hep-qa]\nname = \"new\"\n[x]\ny = 1\n",
		},
		{
			name:  "crlf without final newline",
			src:   "model = \"m\"\r\n\r\n[other]\r\nx = 1",
			value: `{"name":"n","auth":{"c":"d"}}`,
			want: "model = \"m\"\r\n\r\n[other]\r\nx = 1\r\n\r\n[model_providers.hep-qa]\r\nname = \"n\"\r\n\r\n" +
				"[model_providers.hep-qa.auth]\r\nc = \"d\"",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := edit.TOMLSetTable([]byte(tt.src), []byte(tt.value), "model_providers", "hep-qa")
			if err != nil {
				t.Fatalf("TOMLSetTable: %v", err)
			}

			if string(got) != tt.want {
				t.Fatalf("TOMLSetTable:\n got %q\nwant %q", got, tt.want)
			}

			canon, found, err := edit.TOMLGetTable(got, "model_providers", "hep-qa")
			if err != nil || !found {
				t.Fatalf("TOMLGetTable after set: found=%v err=%v", found, err)
			}

			want, err := edit.Canonical([]byte(tt.value))
			if err != nil {
				t.Fatalf("Canonical: %v", err)
			}

			if string(canon) != string(want) {
				t.Fatalf("TOMLGetTable = %s, want %s", canon, want)
			}

			again, err := edit.TOMLSetTable(got, []byte(tt.value), "model_providers", "hep-qa")
			if err != nil || string(again) != string(got) {
				t.Fatalf("second TOMLSetTable changed the document (err %v):\n%q", err, again)
			}
		})
	}
}

func TestTOMLTableRoundTrip(t *testing.T) {
	t.Parallel()

	layouts := []struct {
		name string
		src  string
	}{
		{"comments and other tables", codexConfig},
		{"empty file", ""},
		{"top-level keys only", "model = \"gpt-5\"\napproval = \"never\"\n"},
		{"ends with a blank line", "model = \"gpt-5\"\n\n"},
		{"no final newline", "[other]\nx = 1"},
		{"comment at the end", "[other]\nx = 1\n# the end\n"},
		{"crlf", "model = \"m\"\r\n\r\n[other]\r\nx = 1\r\n"},
	}

	for _, l := range layouts {
		t.Run(l.name, func(t *testing.T) {
			t.Parallel()

			out, err := edit.TOMLSetTable([]byte(l.src), []byte(hepTable), "model_providers", "hep-qa")
			if err != nil {
				t.Fatalf("TOMLSetTable: %v", err)
			}

			back, err := edit.TOMLDeleteTable(out, "model_providers", "hep-qa")
			if err != nil {
				t.Fatalf("TOMLDeleteTable: %v", err)
			}

			if string(back) != l.src {
				t.Fatalf("round trip:\n got %q\nwant %q\n set %q", back, l.src, out)
			}
		})
	}
}

func TestTOMLDeleteTable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		src  string
		want string
	}{
		{"absent", codexConfig, codexConfig},
		{
			name: "middle block keeps the comment before the next table",
			src:  "[a]\nx = 1\n\n[model_providers.hep-qa]\ny = 2 # mine\n\n# about b\n[b]\nz = 3\n",
			want: "[a]\nx = 1\n\n# about b\n[b]\nz = 3\n",
		},
		{
			name: "first block in the file",
			src:  "[model_providers.hep-qa]\ny = 2\n\n[b]\nz = 3\n",
			want: "[b]\nz = 3\n",
		},
		{
			name: "sub-tables in several places",
			src:  "[model_providers.hep-qa.auth]\nc = 1\n\n[b]\nz = 3\n\n[model_providers.hep-qa]\nn = 1\n",
			want: "[b]\nz = 3\n",
		},
		{
			name: "array of tables under the target",
			src:  "[b]\nz = 3\n\n[model_providers.hep-qa]\nn = 1\n\n[[model_providers.hep-qa.models]]\nid = \"m\"\n",
			want: "[b]\nz = 3\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := edit.TOMLDeleteTable([]byte(tt.src), "model_providers", "hep-qa")
			if err != nil {
				t.Fatalf("TOMLDeleteTable: %v", err)
			}

			if string(got) != tt.want {
				t.Fatalf("TOMLDeleteTable:\n got %q\nwant %q", got, tt.want)
			}
		})
	}
}

// TestTOMLDeleteTableKey: one key goes with its line alone, and its table once
// nothing else is in it.
func TestTOMLDeleteTableKey(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct{ name, src, want string }{
		{"absent key", "[models]\nother = 1\n", "[models]\nother = 1\n"},
		{"absent table", "x = 1\n", "x = 1\n"},
		{
			"beside others", "# a\n[models]\n# b\ndefault = \"m\" # c\nother = 1\n\n[b]\ndefault = 2\n",
			"# a\n[models]\n# b\nother = 1\n\n[b]\ndefault = 2\n",
		},
		{"alone", "[a]\nx = 1\n\n[models]\ndefault = \"m\"\n\n[b]\ny = 2\n", "[a]\nx = 1\n\n[b]\ny = 2\n"},
		{"above a sub-table", "[models]\ndefault = 1\n\n[models.x]\ny = 2\n", "[models]\n\n[models.x]\ny = 2\n"},
	} {
		if got, err := edit.TOMLDeleteTableKey(
			[]byte(tt.src),
			"default",
			"models",
		); err != nil ||
			string(got) != tt.want {
			t.Errorf("%s:\n got %q, %v\nwant %q", tt.name, got, err, tt.want)
		}
	}

	for _, src := range []string{"models.default = 1\n", "models = { default = 1 }\n"} {
		if _, err := edit.TOMLDeleteTableKey([]byte(src), "default", "models"); !errors.Is(err, edit.ErrLayout) {
			t.Errorf("%q: %v, want ErrLayout", src, err)
		}
	}
}

// TestTOMLStrings: a string comes into an array and goes out of it again, and every
// other byte stays.
func TestTOMLStrings(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct{ name, src, want string }{
		{"empty file", "", "[plugins]\nenabled = [\"hep\"]\n"},
		{"no table", "# mine\nx = 1 # keep\n", "# mine\nx = 1 # keep\n\n[plugins]\nenabled = [\"hep\"]\n"},
		{"no final newline", "x = 1", "x = 1\n\n[plugins]\nenabled = [\"hep\"]"},
		{
			"no array", "[plugins] # a\npaths = [\"p\"] # b\n\n[ui]\nx = 1\n",
			"[plugins] # a\npaths = [\"p\"] # b\nenabled = [\"hep\"]\n\n[ui]\nx = 1\n",
		},
		{"beside others", "[plugins]\nenabled = ['a', \"b\\\"#\"] # mine\n", "[plugins]\nenabled = ['a', \"b\\\"#\", \"hep\"] # mine\n"},
		{
			"on lines", "[plugins]\nenabled = [\n  \"a\", # one\n  \"b\", # two\n]\n",
			"[plugins]\nenabled = [\n  \"a\", # one\n  \"b\", \"hep\", # two\n]\n",
		},
		{"crlf", "[plugins]\r\nenabled = [\"a\"]\r\n", "[plugins]\r\nenabled = [\"a\", \"hep\"]\r\n"},
	} {
		out, err := edit.TOMLStringAdd([]byte(tt.src), "hep", "enabled", "plugins")
		if err != nil || string(out) != tt.want {
			t.Errorf("%s: add = %v\n got %q\nwant %q", tt.name, err, out, tt.want)

			continue
		}

		if again, err := edit.TOMLStringAdd(out, "hep", "enabled", "plugins"); err != nil || string(again) != tt.want {
			t.Errorf("%s: added twice: %q, %v", tt.name, again, err)
		}

		if back, err := edit.TOMLStringRemove(out, "hep", "enabled", "plugins"); err != nil || string(back) != tt.src {
			t.Errorf("%s: remove = %v\n got %q\nwant %q", tt.name, err, back, tt.src)
		}
	}

	for src, want := range map[string]string{
		"[plugins]\nenabled = []\n":                      "[plugins]\nenabled = []\n",
		"[plugins]\nenabled = [\"hep\", \"a\"]\n":        "[plugins]\nenabled = [\"a\"]\n",
		"[plugins]\nenabled = [\"a\", \"hep\", \"b\"]\n": "[plugins]\nenabled = [\"a\", \"b\"]\n",
	} {
		if got, err := edit.TOMLStringRemove(
			[]byte(src),
			"hep",
			"enabled",
			"plugins",
		); err != nil ||
			string(got) != want {
			t.Errorf("%q: remove = %q, %v", src, got, err)
		}
	}

	for _, src := range []string{
		"plugins.enabled = [\"hep\"]\n", "plugins = { enabled = [\"hep\"] }\n", "[plugins]\nenabled = [\"hep\", 1]\n",
		"[plugins]\nenabled = [\"a\", # mine\n\"hep\"]\n",
	} {
		if _, err := edit.TOMLStringRemove([]byte(src), "hep", "enabled", "plugins"); !errors.Is(err, edit.ErrLayout) {
			t.Errorf("%q: %v, want ErrLayout", src, err)
		}
	}
}

func TestTOMLTableLayoutErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		src  string
	}{
		{"dotted key in the parent table", "[model_providers]\nhep-qa.name = \"x\"\n"},
		{"dotted key at the top", "model_providers.hep-qa.name = \"x\"\n"},
		{"inline table in the parent", "[model_providers]\nhep-qa = { name = \"x\" }\n"},
		{"parent is an inline table", "model_providers = { other = { name = \"x\" } }\n"},
		{"array of tables", "[[model_providers.hep-qa]]\nname = \"x\"\n"},
		{"dotted key in an ancestor's table", "[model_providers]\nhep-qa.auth.c = 1\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := edit.TOMLSetTable([]byte(tt.src), []byte(`{"name":"y"}`), "model_providers", "hep-qa")
			if !errors.Is(err, edit.ErrLayout) {
				t.Fatalf("TOMLSetTable error = %v, want ErrLayout", err)
			}

			if _, err := edit.TOMLDeleteTable(
				[]byte(tt.src),
				"model_providers",
				"hep-qa",
			); !errors.Is(
				err,
				edit.ErrLayout,
			) {
				t.Fatalf("TOMLDeleteTable error = %v, want ErrLayout", err)
			}
		})
	}

	if _, err := edit.TOMLSetTable(nil, []byte(`{"a":null}`), "t"); err == nil {
		t.Fatal("TOMLSetTable accepted null")
	}

	if _, err := edit.TOMLSetTable(nil, []byte(`[1]`), "t"); err == nil {
		t.Fatal("TOMLSetTable accepted a non-object")
	}
}

func TestTOMLSetKey(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		src   string
		key   string
		value string
		want  string
	}{
		{
			name:  "after the last top-level key before the first table",
			src:   codexConfig,
			key:   "model_provider",
			value: `"hep-qa"`,
			want: `# Codex config
model = "gpt-5" # default
model_provider = "hep-qa"

[model_providers.other]
name = "Other"
base_url = "https://other.example/v1"

# profiles
[profiles.fast]
model = "gpt-5-mini"
`,
		},
		{
			name:  "no top-level key goes to the top",
			src:   "# header\n[x]\ny = 1\n",
			key:   "model_provider",
			value: `"hep-qa"`,
			want:  "model_provider = \"hep-qa\"\n# header\n[x]\ny = 1\n",
		},
		{
			name:  "replace in place",
			src:   "a = 1\nmodel = \"gpt-5\" # default\nb = [\n  1,\n]\n",
			key:   "model",
			value: `["x","y"]`,
			want:  "a = 1\nmodel = [\"x\", \"y\"] # default\nb = [\n  1,\n]\n",
		},
		{
			name:  "after a multi-line value",
			src:   "b = [\n  1,\n] # list\n\n[t]\n",
			key:   "k",
			value: `1.5`,
			want:  "b = [\n  1,\n] # list\nk = 1.5\n\n[t]\n",
		},
		{
			name:  "quoted key and escapes",
			src:   "",
			key:   "a.b c",
			value: "\"tab\\there \\u007f \\\\ é\"",
			want:  "\"a.b c\" = \"tab\\there \\u007F \\\\ é\"\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := edit.TOMLSetKey([]byte(tt.src), tt.key, []byte(tt.value))
			if err != nil {
				t.Fatalf("TOMLSetKey: %v", err)
			}

			if string(got) != tt.want {
				t.Fatalf("TOMLSetKey:\n got %q\nwant %q", got, tt.want)
			}

			canon, found, err := edit.TOMLGetKey(got, tt.key)
			if err != nil || !found {
				t.Fatalf("TOMLGetKey after set: found=%v err=%v", found, err)
			}

			want, err := edit.Canonical([]byte(tt.value))
			if err != nil {
				t.Fatalf("Canonical: %v", err)
			}

			if string(canon) != string(want) {
				t.Fatalf("TOMLGetKey = %s, want %s", canon, want)
			}
		})
	}
}

func TestTOMLKeyRoundTrip(t *testing.T) {
	t.Parallel()

	layouts := []struct {
		name string
		src  string
	}{
		{"comments and tables", codexConfig},
		{"empty file", ""},
		{"tables only", "[x]\ny = 1\n"},
		{"no final newline", "a = 1"},
		{"crlf", "a = 1\r\n\r\n[x]\r\ny = 1\r\n"},
	}

	for _, l := range layouts {
		t.Run(l.name, func(t *testing.T) {
			t.Parallel()

			out, err := edit.TOMLSetKey([]byte(l.src), "model_provider", []byte(`"hep-qa"`))
			if err != nil {
				t.Fatalf("TOMLSetKey: %v", err)
			}

			back, err := edit.TOMLDeleteKey(out, "model_provider")
			if err != nil {
				t.Fatalf("TOMLDeleteKey: %v", err)
			}

			if string(back) != l.src {
				t.Fatalf("round trip:\n got %q\nwant %q\n set %q", back, l.src, out)
			}
		})
	}
}

func TestTOMLKeyLayoutErrors(t *testing.T) {
	t.Parallel()

	for _, src := range []string{"model.x = 1\n", "[model]\nx = 1\n"} {
		if _, err := edit.TOMLSetKey([]byte(src), "model", []byte(`"m"`)); !errors.Is(err, edit.ErrLayout) {
			t.Fatalf("TOMLSetKey(%q) error = %v, want ErrLayout", src, err)
		}

		if _, err := edit.TOMLDeleteKey([]byte(src), "model"); !errors.Is(err, edit.ErrLayout) {
			t.Fatalf("TOMLDeleteKey(%q) error = %v, want ErrLayout", src, err)
		}
	}
}
