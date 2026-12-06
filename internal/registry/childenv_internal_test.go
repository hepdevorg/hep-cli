package registry

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
)

// ambientKeys are product and provider keys, and npm settings that carry or
// select a credential, the person exported in the shell hep runs in:
// synthetic, one per name.
var ambientKeys = []string{
	"HEP_FLOWS_API_KEY", "HEP_TODO_API_KEY", "HEP_APPROVALS_API_KEY", "HEP_PUBLISH_API_KEY", "HEP_CHAT_API_KEY",
	"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GITHUB_TOKEN", "NPM_TOKEN", "NPM_CONFIG__AUTHTOKEN", "HF_TOKEN",
	"AWS_SECRET_ACCESS_KEY", "NPM_CONFIG_OTP", "NPM_CONFIG_USERCONFIG", "NPM_CONFIG_GLOBALCONFIG",
	"NPM_CONFIG_SCRIPT_SHELL", "NPM_CONFIG_REGISTRY", "NODE_OPTIONS", "XDG_ACTIVATION_TOKEN",
}

// recordingSource is a source with a fake program named name on PATH that
// writes its environment to the file it returns, then runs script; every
// ambient key is set, with the proxy (and its password) and the Node
// settings a person behind a corporate network has.
func recordingSource(t *testing.T, name, script string) (config.Source, string) {
	t.Helper()

	dir := t.TempDir()
	record := filepath.Join(dir, name+".env")

	//nolint:gosec // G306: a fake program.
	if err := os.WriteFile(filepath.Join(dir, name),
		[]byte("#!/bin/sh\n/usr/bin/env > '"+record+"'\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	source := config.Source{ //nolint:gosec // G101: a synthetic proxy URL.
		"PATH":                dir + ":/usr/bin:/bin",
		"HOME":                dir,
		"TMPDIR":              dir,
		"LANG":                "C",
		"HTTPS_PROXY":         "http://ada:proxy-secret@proxy.test:3128",
		"NO_PROXY":            "localhost",
		"SSL_CERT_FILE":       "/etc/ca.pem",
		"NODE_EXTRA_CA_CERTS": "/etc/extra.pem",
		"NODE_USE_SYSTEM_CA":  "1",
		"VOLTA_HOME":          filepath.Join(dir, "volta"),
		"npm_config_cache":    filepath.Join(dir, "cache"),
		"NPM_CONFIG_LOGLEVEL": "warn",
	}
	for _, name := range ambientKeys {
		source[name] = "synthetic-" + name
	}

	return source, record
}

// recorded is what the fake program saw, with no ambient key in it.
func recorded(t *testing.T, record string) string {
	t.Helper()

	//nolint:gosec // G304: the test's own record.
	body, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("the fake program did not run: %v", err)
	}

	for _, name := range ambientKeys {
		if strings.Contains(string(body), name+"=") || strings.Contains(string(body), "synthetic-") {
			t.Fatalf("a child got an ambient key (%s):\n%s", name, body)
		}
	}

	for _, kept := range []string{
		"PATH=", "HOME=", "LANG=C", "VOLTA_HOME=", "NODE_USE_SYSTEM_CA=1",
		"NODE_EXTRA_CA_CERTS=/etc/extra.pem",
	} {
		if !strings.Contains(string(body), kept) {
			t.Fatalf("a Node-backed child lost %s:\n%s", kept, body)
		}
	}

	return string(body)
}

// TestPreflightProbeGetsNoKeys: the Node version probe finds node through
// the version manager and trusts what the person's Node trusts, but does no
// network I/O and so gets no proxy.
func TestPreflightProbeGetsNoKeys(t *testing.T) {
	t.Parallel()

	source, record := recordingSource(t, "node", "echo v99.0.0")
	npm := filepath.Join(filepath.Dir(record), "npm")

	//nolint:gosec // G306: a fake program.
	if err := os.WriteFile(npm, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := (&Toolbox{Source: source}).Preflight(context.Background()); err != nil {
		t.Fatal(err)
	}

	body := recorded(t, record)
	for _, proxy := range []string{"HTTPS_PROXY", "NO_PROXY", "SSL_CERT_FILE", "proxy-secret", "npm_config_"} {
		if strings.Contains(body, proxy) {
			t.Fatalf("the probe got %s:\n%s", proxy, body)
		}
	}
}

// TestSkillsInstallGetsNoKeys: `npm ci --ignore-scripts` of the pinned skills
// CLI gets the proxy and CA settings its network I/O needs and the npm
// settings that are no credential, and nothing else. The fake npm installs
// nothing, so hep refuses the tree after it ran.
func TestSkillsInstallGetsNoKeys(t *testing.T) {
	t.Parallel()

	source, record := recordingSource(t, "npm", "")
	box := &Toolbox{Source: source, Output: io.Discard, Dir: filepath.Join(t.TempDir(), "tools")}

	if err := box.ensureSkills(context.Background()); err == nil {
		t.Fatal("a fake npm that installed nothing was accepted")
	}

	body := recorded(t, record)
	for _, kept := range []string{
		"HTTPS_PROXY=http://ada:proxy-secret@proxy.test:3128", "NO_PROXY=localhost",
		"SSL_CERT_FILE=/etc/ca.pem", "npm_config_cache=", "NPM_CONFIG_LOGLEVEL=warn", "npm_config_update_notifier=false",
	} {
		if !strings.Contains(body, kept) {
			t.Fatalf("npm lost %s:\n%s", kept, body)
		}
	}
}

// TestNpmMirrorReachesOnlyNpmAndOnlyWhenPlain: a registry mirror the person
// configured reaches `npm ci` when it is an absolute https URL with no
// userinfo, query or fragment (npm rewrites the lock's registry.npmjs.org
// URLs to it); a URL that can carry a credential, or is not https, is
// dropped, in any case of the variable's name.
func TestNpmMirrorReachesOnlyNpmAndOnlyWhenPlain(t *testing.T) {
	t.Parallel()

	const mirror = "https://mirror.corp.example/artifactory/api/npm/npm/"

	for name, test := range map[string]struct {
		variable, value string
		accepted        bool
	}{
		"mirror":       {"NPM_CONFIG_REGISTRY", mirror, true},
		"lower case":   {"npm_config_registry", mirror, true},
		"userinfo":     {"NPM_CONFIG_REGISTRY", "https://ada:secret@mirror.corp.example/npm/", false},
		"user only":    {"NPM_CONFIG_REGISTRY", "https://token@mirror.corp.example/npm/", false},
		"token query":  {"NPM_CONFIG_REGISTRY", mirror + "?token=abc", false},
		"fragment":     {"NPM_CONFIG_REGISTRY", mirror + "#abc", false},
		"plain http":   {"NPM_CONFIG_REGISTRY", "http://mirror.corp.example/npm/", false},
		"relative":     {"NPM_CONFIG_REGISTRY", "/npm/", false},
		"no host":      {"NPM_CONFIG_REGISTRY", "https:///npm/", false},
		"not a URL":    {"NPM_CONFIG_REGISTRY", "synthetic-registry", false},
		"with newline": {"NPM_CONFIG_REGISTRY", mirror + "\nnpm_config__authToken=x", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			source, record := recordingSource(t, "npm", "")
			delete(source, "NPM_CONFIG_REGISTRY")

			source[test.variable] = test.value
			box := &Toolbox{Source: source, Output: io.Discard, Dir: filepath.Join(t.TempDir(), "tools")}

			if err := box.ensureSkills(context.Background()); err == nil {
				t.Fatal("a fake npm that installed nothing was accepted")
			}

			body, err := os.ReadFile(record) //nolint:gosec // G304: the test's own record.
			if err != nil {
				t.Fatal(err)
			}

			got := strings.Contains(
				strings.ToLower(string(body)),
				"npm_config_registry="+strings.ToLower(test.value)+"\n",
			)
			if got != test.accepted || !test.accepted && strings.Contains(strings.ToLower(string(body)), "registry") ||
				strings.Contains(string(body), "authToken") {
				t.Fatalf("accepted = %v, want %v:\n%s", got, test.accepted, body)
			}
		})
	}
}

// TestNpmMirrorIsNotForTheOtherChildren: the Node probe and the Registry
// tools' environment never carry the npm registry.
func TestNpmMirrorIsNotForTheOtherChildren(t *testing.T) {
	t.Parallel()

	source := config.Source{"PATH": "/bin", "NPM_CONFIG_REGISTRY": "https://mirror.corp.example/npm/"}

	for _, env := range [][]string{source.Child(nil, config.NodeNames...), Env(source, "https://git.registry.test", nil)} {
		for _, entry := range env {
			if strings.Contains(strings.ToLower(entry), "registry=") {
				t.Fatalf("a child other than npm ci got %s", entry)
			}
		}
	}
}
