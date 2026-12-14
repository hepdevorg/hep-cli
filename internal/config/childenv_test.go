package config_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
)

// ambient is a parent environment with what children need and what they
// must never get.
func ambient() config.Source {
	return config.Source{ //nolint:gosec // G101: a synthetic proxy URL.
		// Needed to run, on Linux, macOS and Windows.
		"PATH":           "/bin",
		"HOME":           "/home/ada",
		"TMPDIR":         "/tmp",
		"LANG":           "C",
		"LC_ALL":         "C",
		"XDG_STATE_HOME": "/state",
		"USERPROFILE":    `C:\Users\ada`,
		"APPDATA":        `C:\Users\ada\AppData`,
		"SystemRoot":     `C:\Windows`,
		"TEMP":           `C:\tmp`,
		// Named by a purpose.
		"HTTPS_PROXY":         "http://ada:secret@proxy:3128",
		"https_proxy":         "http://ada:secret@proxy:3128",
		"NO_PROXY":            "localhost",
		"SSL_CERT_FILE":       "/etc/ca.pem",
		"NODE_EXTRA_CA_CERTS": "/etc/extra.pem",
		"NODE_USE_SYSTEM_CA":  "1",
		"VOLTA_HOME":          "/volta",
		"npm_config_cache":    "/cache",
		"NPM_CONFIG_LOGLEVEL": "warn",
		"DISPLAY":             ":0",
		"SSH_AUTH_SOCK":       "/agent.sock",
		"GIT_NO_LAZY_FETCH":   "1",
		"CLAUDE_CONFIG_DIR":   "/claude",
		// Keys, settings that carry or select one, and what nobody reviewed.
		"HEP_FLOWS_API_KEY":       "synthetic-1",
		"HEP_TODO_API_KEY":        "synthetic-2",
		"HEP_APPROVALS_API_KEY":   "synthetic-3",
		"HEP_PUBLISH_API_KEY":     "synthetic-4",
		"HEP_CHAT_API_KEY":        "synthetic-5",
		"OPENAI_API_KEY":          "synthetic-6",
		"ANTHROPIC_API_KEY":       "synthetic-7",
		"GITHUB_TOKEN":            "synthetic-8",
		"NPM_TOKEN":               "synthetic-9",
		"npm_config__authToken":   "synthetic-10",
		"NPM_CONFIG__PASSWORD":    "synthetic-11",
		"npm_config_key":          "synthetic-12",
		"NPM_CONFIG_OTP":          "123456",
		"NPM_CONFIG_USERCONFIG":   "/evil/npmrc",
		"NPM_CONFIG_GLOBALCONFIG": "/evil/npmrc",
		"NPM_CONFIG_SCRIPT_SHELL": "/evil/sh",
		"NPM_CONFIG_NODE_OPTIONS": "--inspect",
		"NPM_CONFIG_REGISTRY":     "https://u:p@r/",
		"GIT_CONFIG_COUNT":        "1",
		"GIT_CONFIG_VALUE_0":      "Authorization: Bearer synthetic-13",
		"NODE_OPTIONS":            "--inspect",
		"AWS_SECRET_ACCESS_KEY":   "synthetic-14",
		"XDG_ACTIVATION_TOKEN":    "synthetic-15",
		"LC_FIXTURE_TOKEN":        "synthetic-16",
	}
}

func TestChildBaseKeepsOnlyHostBasics(t *testing.T) {
	t.Parallel()

	got := ambient().Child(nil)

	want := []string{
		"APPDATA=" + `C:\Users\ada\AppData`,
		"HOME=/home/ada",
		"LANG=C",
		"LC_ALL=C",
		"PATH=/bin",
		"SystemRoot=" + `C:\Windows`,
		"TEMP=" + `C:\tmp`,
		"TMPDIR=/tmp",
		"USERPROFILE=" + `C:\Users\ada`,
		"XDG_STATE_HOME=/state",
	}
	slices.Sort(want)

	if !slices.Equal(got, want) {
		t.Fatalf("Child =\n%q\nwant\n%q", got, want)
	}
}

func TestChildGroupsAreExact(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		names []string
		want  string
	}{
		"network": {config.NetworkNames, "HTTPS_PROXY=http://ada:secret@proxy:3128 NO_PROXY=localhost SSL_CERT_FILE=/etc/ca.pem " +
			"https_proxy=http://ada:secret@proxy:3128"},
		"node":        {config.NodeNames, "NODE_EXTRA_CA_CERTS=/etc/extra.pem NODE_USE_SYSTEM_CA=1 VOLTA_HOME=/volta"},
		"npm":         {config.NPMNames, "NPM_CONFIG_LOGLEVEL=warn npm_config_cache=/cache"},
		"git":         {config.GitNames, "GIT_NO_LAZY_FETCH=1 SSH_AUTH_SOCK=/agent.sock"},
		"browser":     {config.BrowserNames, "DISPLAY=:0"},
		"destination": {config.DestinationNames, "CLAUDE_CONFIG_DIR=/claude"},
	} {
		got := ambient().Child(nil, test.names...)
		base := ambient().Child(nil)

		var added []string

		for _, entry := range got {
			if !slices.Contains(base, entry) {
				added = append(added, entry)
			}
		}

		slices.Sort(added)

		want := strings.Fields(test.want)
		slices.Sort(want)

		if !slices.Equal(added, want) {
			t.Errorf("%s group added %q, want %q", name, added, want)
		}
	}
}

func TestChildNeverForwardsCredentialsOrNpmConfigSelectors(t *testing.T) {
	t.Parallel()

	all := config.Names(config.NetworkNames, config.NodeNames, config.NPMNames, config.BrowserNames, config.GitNames,
		config.HarnessNames, config.DestinationNames)

	for _, entry := range ambient().Child(nil, all...) {
		for _, never := range []string{
			"synthetic-", "OTP", "USERCONFIG", "GLOBALCONFIG", "SCRIPT_SHELL", "NODE_OPTIONS",
			"XDG_ACTIVATION_TOKEN", "NPM_CONFIG_REGISTRY", "GIT_CONFIG_COUNT", "GIT_CONFIG_VALUE",
		} {
			if strings.Contains(strings.ToUpper(entry), never) {
				t.Errorf("a child gets %q", entry)
			}
		}
	}
}

func TestChildExtraReplacesAnyCaseAndBringsItsKey(t *testing.T) {
	t.Parallel()

	source := config.Source{
		"PATH": "/bin", "NPM_CONFIG_UPDATE_NOTIFIER": "true", "GIT_CONFIG_COUNT": "9", "OPENAI_API_KEY": "synthetic-1",
	}

	got := strings.Join(source.Child(map[string]string{
		"npm_config_update_notifier": "false", "GIT_CONFIG_COUNT": "1", "TOKEN_FOR_THIS_CHILD": "synthetic-2",
	}, config.NPMNames...), "\n")

	want := "GIT_CONFIG_COUNT=1\nPATH=/bin\nTOKEN_FOR_THIS_CHILD=synthetic-2\nnpm_config_update_notifier=false"
	if got != want {
		t.Fatalf("Child with extra =\n%s\nwant\n%s", got, want)
	}
}

func TestSelectIsExactAndSetOnly(t *testing.T) {
	t.Parallel()

	source := config.Source{"PATH": "/bin", "HOME": " ", "HEP_FLOWS_API_KEY": "synthetic", "LANG": "C"}

	got := strings.Join(source.Select([]string{"PATH", "HOME", "LANG", "TMPDIR"}), "\n")
	if got != "LANG=C\nPATH=/bin" {
		t.Fatalf("Select = %q", got)
	}
}
