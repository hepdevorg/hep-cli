package cli_test

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	nativeSourceID  = "01a213e2-968d-70e8-9e6b-b52efefaef20"
	nativeVersionID = "01a213e2-968d-70e8-9e6b-b52efefaef21"
	nativeCommitID  = "01a213e2-968d-70e8-9e6b-b52efefaef22"
	nativeSourceURL = "https://github.com/acme/approved"
	nativeSkillMD   = "---\nname: binary-skill\ndescription: Handles an asset\n---\nUse the binary asset.\n"
	nativeAgentMD   = "---\nname: reviewer\ndescription: Review source code\ntools: Read, Grep\n---\nReview it.\n"
	// Independent v2 hash of the path/NUL/length/NUL/bytes frames below.
	nativeSkillHash = "f0b580e58bfc4f08c0df5bed3d964eeda8ec4aa45fd24d8106eaacdcc1933f12"
)

type nativeFixtureFile struct {
	path       string
	data       string
	role       string
	executable bool
}

type nativeFixtureBundle struct {
	kind, name, path string
	files            []nativeFixtureFile
	mutate           func(map[string]any)
	// version changes the resolved version, and content answers the content
	// request instead of the archive.
	version func(map[string]any)
	content http.HandlerFunc
}

func nativeSkillBundle() nativeFixtureBundle {
	return nativeFixtureBundle{
		kind: "skill",
		name: "binary-skill",
		path: "skills/binary-skill/SKILL.md",
		files: []nativeFixtureFile{
			{path: "SKILL.md", data: nativeSkillMD},
			{path: "assets/a.bin", data: "\x00\x80\xff\r\n", executable: true},
		},
	}
}

func nativeAgentBundle() nativeFixtureBundle {
	return nativeFixtureBundle{
		kind: "agent", name: "reviewer", path: ".claude/agents/reviewer.md",
		files: []nativeFixtureFile{
			{path: ".claude/agents/reviewer.md", data: nativeAgentMD, role: "variant"},
			{path: "LICENSE", data: "Sample license", role: "license"},
		},
	}
}

func nativeBundleFixture(t *testing.T, bundle nativeFixtureBundle) *fixture {
	t.Helper()

	f := newFixture(t)
	f.write("project/README.md", "test project\n")

	archive := nativeArchive(t, bundle)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !f.issuer.validAccess(r.Header.Get("Authorization"), registryAudience) {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		w.Header().Set("Cache-Control", "no-store")

		switch r.URL.Path {
		case "/v1/sources/resolve":
			nativeResolveFixture(t, w, r, bundle)
		case "/v1/" + bundle.kind + "s/" + greeterID + "/content":
			if r.Method != http.MethodGet || r.URL.Query().Get("version") != nativeVersionID ||
				r.URL.Query().Get("format") != "tar" || r.Header.Get("Accept") != "application/x-tar" {
				t.Errorf("unpinned archive request: %s %s", r.Method, r.URL.RequestURI())
			}

			if bundle.content != nil {
				bundle.content(w, r)

				return
			}

			w.Header().Set("Content-Type", "application/x-tar")

			if _, err := w.Write(archive); err != nil {
				t.Error(err)
			}
		default:
			t.Errorf("unexpected Registry request: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	f.registryURL = server.URL
	f.login()

	return f
}

func nativeResolveFixture(t *testing.T, w http.ResponseWriter, r *http.Request, bundle nativeFixtureBundle) {
	t.Helper()

	if r.Method != http.MethodPost {
		t.Errorf("resolve method: %s", r.Method)
	}

	var resolve struct {
		URL string `json:"url"`
	}

	if err := sonic.ConfigDefault.NewDecoder(r.Body).Decode(&resolve); err != nil || resolve.URL != nativeSourceURL {
		t.Errorf("resolve request: %+v, %v", resolve, err)
	}

	version := map[string]any{
		"id": nativeVersionID, bundle.kind + "_id": greeterID, "commit_id": nativeCommitID,
		"commit": skillCommit, "name": bundle.name, "floor": map[string]bool{"passed": true},
	}
	if bundle.kind == "agent" {
		version["path"], version["layout"], version["source_id"] = bundle.path, "native_layout", nativeSourceID
	} else {
		version["skill_path"] = bundle.path
	}

	if bundle.version != nil {
		bundle.version(version)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)

	result := map[string]any{
		"source":          map[string]string{"id": nativeSourceID, "url": nativeSourceURL},
		"commit":          map[string]string{"id": nativeCommitID, "source_id": nativeSourceID, "commit": skillCommit},
		bundle.kind + "s": []any{version},
	}
	if err := sonic.ConfigDefault.NewEncoder(w).Encode(result); err != nil {
		t.Error(err)
	}
}

func nativeArchive(t *testing.T, bundle nativeFixtureBundle) []byte {
	t.Helper()

	var buf bytes.Buffer

	archive := tar.NewWriter(&buf)
	files := make([]map[string]any, 0, len(bundle.files))

	for _, file := range bundle.files {
		metadata := map[string]any{
			"path":   file.path,
			"size":   len(file.data),
			"sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(file.data))),
		}
		if file.role != "" {
			metadata["role"] = file.role
		}

		if file.role == "variant" {
			metadata["harness"] = "claude"
		}

		files = append(files, metadata)
	}

	manifest := map[string]any{
		"source":  map[string]any{"id": nativeSourceID, "url": nativeSourceURL},
		"version": map[string]any{"id": nativeVersionID, "commit": skillCommit, "path": bundle.path},
		"name":    bundle.name, "kind": bundle.kind, "files": files,
	}
	if bundle.kind == "agent" {
		manifest["layout"] = "native_layout"
		manifest["closure_valid"] = true
		manifest["dependencies"] = []any{}
	}

	if bundle.mutate != nil {
		bundle.mutate(manifest)
	}

	body, err := sonic.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}

	writeNativeFixtureTar(t, archive, "manifest.json", string(body), 0o644)

	for _, file := range bundle.files {
		mode := int64(0o644)
		if file.executable {
			mode = 0o755
		}

		writeNativeFixtureTar(t, archive, "files/"+file.path, file.data, mode)
	}

	if err = archive.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

func writeNativeFixtureTar(t *testing.T, archive *tar.Writer, path, body string, mode int64) {
	t.Helper()

	if err := archive.WriteHeader(
		&tar.Header{Name: path, Mode: mode, Size: int64(len(body)), Typeflag: tar.TypeReg},
	); err != nil {
		t.Fatal(err)
	}

	if _, err := archive.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
}

func TestNativeRegistryProductionDefault(t *testing.T) {
	f := nativeBundleFixture(t, nativeSkillBundle())
	f.useDefaultEnvironment = true

	args := []string{"skills", "add", "acme/approved", "--skill", "binary-skill", "--agent", "claude-code", "-y"}

	out, stderr, code := f.run("", args...)
	if code != int(exit.Auth) {
		t.Fatalf("bare install used the QA sign-in: %d, %s %s", code, out, stderr)
	}

	f.login()

	if out, stderr, code = f.run("", args...); code != int(exit.OK) {
		t.Fatalf("bare install with production sign-in: %d, %s %s", code, out, stderr)
	}
}

// TestNativeRegistryHelpNamesItsKind: the two commands' help reads as English.
func TestNativeRegistryHelpNamesItsKind(t *testing.T) {
	f := newFixture(t)

	for command, want := range map[string]string{
		"subagent": "lists the agents your workspace approved", "skills": "lists the skills your workspace approved",
	} {
		if out := f.mustRun("", command, "--help"); !strings.Contains(out, want) {
			t.Errorf("hep %s --help lacks %q:\n%s", command, want, out)
		}
	}
}

func TestNativeRegistryQAFlag(t *testing.T) {
	f := nativeBundleFixture(t, nativeAgentBundle())
	f.useDefaultEnvironment = true

	args := []string{
		"subagent",
		"add",
		"acme/approved",
		"--agent",
		"reviewer",
		"--harness",
		"claude-code",
		"-y",
		"--qa",
	}

	out, stderr, code := f.run("", append(args, "--env", "prod")...)
	if code != int(exit.Usage) || !strings.Contains(stderr, "--qa conflicts with --env") {
		t.Fatalf("contradictory environment flags: %d, %s %s", code, out, stderr)
	}

	if out, stderr, code = f.run("", args...); code != int(exit.OK) {
		t.Fatalf("QA subagent install: %d, %s %s", code, out, stderr)
	}

	f.env = map[string]string{"HEP_ISSUER_URL": f.gateway.URL, "HEP_REGISTRY_API_URL": f.registryURL}

	if out, stderr, code = f.run("", args...); code != int(exit.OK) {
		t.Fatalf("explicit QA origins lost the shared sign-in: %d, %s %s", code, out, stderr)
	}

	f.env["HEP_REGISTRY_CONSOLE_URL"] = "https://app.registry.custom.example"

	if out, stderr, code = f.run("", args...); code != int(exit.Auth) {
		t.Fatalf("overridden origins reused the regular QA sign-in: %d, %s %s", code, out, stderr)
	}

	f.login("--qa")

	if out, stderr, code = f.run("", args...); code != int(exit.OK) {
		t.Fatalf("QA subagent install with origin overrides: %d, %s %s", code, out, stderr)
	}
}

func TestNativeRegistrySkill(t *testing.T) {
	f := nativeBundleFixture(t, nativeSkillBundle())
	f.write("project/skills-lock.json", `{"version":2,"skills":{"other":{"source":"org/repo","computedHash":"keep"}}}`)

	args := []string{"skills", "add", "acme/approved", "--skill", "binary-skill", "--agent", "claude-code", "-y"}

	out, stderr, code := f.run("", args...)
	if code != int(exit.OK) {
		t.Fatalf("add skill: %d, %s %s", code, out, stderr)
	}

	if got := f.read("project/.claude/skills/binary-skill/assets/a.bin"); got != "\x00\x80\xff\r\n" {
		t.Errorf("binary asset: %x", got)
	}

	asset, err := os.Stat(f.path("project/.claude/skills/binary-skill/assets/a.bin"))
	if err != nil || asset.Mode().Perm() != 0o755 {
		t.Fatalf("bundle executable permission was lost: %v", err)
	}

	lock := f.read("project/skills-lock.json")
	for _, text := range []string{"skills/binary-skill/SKILL.md", nativeSkillHash, skillCommit, `"other"`, `"keep"`} {
		if !strings.Contains(lock, text) {
			t.Errorf("skills lock missing %q: %s", text, lock)
		}
	}

	out, stderr, code = f.run("", args...)
	if code != int(exit.OK) || !strings.Contains(out, "Already installed") {
		t.Fatalf("repeat add: %d, %s %s", code, out, stderr)
	}

	f.write("project/.agents/skills/binary-skill/assets/a.bin", "changed by the user")

	out, stderr, code = f.run("", args...)
	if code != int(exit.Conflict) ||
		f.read("project/.claude/skills/binary-skill/assets/a.bin") != "changed by the user" {
		t.Fatalf("modified skill must not be overwritten: %d, %s %s", code, out, stderr)
	}
}

func TestNativeRegistryAgent(t *testing.T) {
	bundle := nativeAgentBundle()
	bundle.mutate = func(manifest map[string]any) {
		// Distinct role bindings can refer to one tar payload.
		files, ok := manifest["files"].([]map[string]any)
		if !ok {
			t.Error("fixture requires manifest files")

			return
		}

		variant := files[0]
		manifest["files"] = append(files, map[string]any{
			"path": variant["path"], "size": variant["size"], "sha256": variant["sha256"],
			"role": "variant", "harness": "codex",
		})
	}
	f := nativeBundleFixture(t, bundle)

	out, stderr, code := f.run(
		"",
		"subagent",
		"add",
		"acme/approved",
		"--agent",
		"reviewer",
		"--harness",
		"claude-code",
		"--yes",
	)
	if code != int(exit.OK) {
		t.Fatalf("add agent: %d, %s %s", code, out, stderr)
	}

	if got := f.read("project/.claude/agents/reviewer.md"); got != nativeAgentMD {
		t.Errorf("agent contents changed: %s", got)
	}

	lock := f.read("project/agnthub-lock.json")
	for _, text := range []string{
		`.claude/agents/reviewer.md`, `"native"`, skillCommit, `"claude"`,
		`"kind": "github"`, `"locator": "acme/approved"`, `"requires": []`,
	} {
		if !strings.Contains(lock, text) {
			t.Errorf("agent lock missing %q: %s", text, lock)
		}
	}

	if f.exists("project/.claude/agents/LICENSE") {
		t.Fatal("archive support material installed as an agent")
	}
}

func TestNativeRegistryRefusesUnsafeInstall(t *testing.T) {
	t.Run("dependency", func(t *testing.T) {
		bundle := nativeAgentBundle()
		bundle.mutate = func(manifest map[string]any) { manifest["dependencies"] = []any{map[string]any{"name": "other"}} }
		f := nativeBundleFixture(t, bundle)

		out, stderr, code := f.run(
			"",
			"subagent",
			"add",
			"acme/approved",
			"--agent",
			"reviewer",
			"--harness",
			"claude-code",
			"--yes",
		)
		if code != int(exit.Blocked) || f.exists("project/.claude") || f.exists("project/agnthub-lock.json") {
			t.Fatalf("unsafe agent install: %d, %s %s", code, out, stderr)
		}
	})

	t.Run("wrong archive source", func(t *testing.T) {
		bundle := nativeSkillBundle()
		bundle.mutate = func(manifest map[string]any) {
			manifest["source"] = map[string]any{"id": nativeSourceID, "url": "https://github.com/another/source"}
		}
		f := nativeBundleFixture(t, bundle)

		out, stderr, code := f.run(
			"",
			"skills",
			"add",
			"acme/approved",
			"--skill",
			"binary-skill",
			"--agent",
			"claude-code",
			"-y",
		)
		if code != int(exit.Failure) || f.exists("project/.claude") || f.exists("project/skills-lock.json") {
			t.Fatalf("unsafe skill install: %d, %s %s", code, out, stderr)
		}
	})

	t.Run("wrong asset digest", func(t *testing.T) {
		bundle := nativeSkillBundle()
		bundle.mutate = func(manifest map[string]any) {
			for _, file := range nativeManifestFiles(t, manifest) {
				if file["path"] == "assets/a.bin" {
					file["sha256"] = strings.Repeat("0", 64)
				}
			}
		}

		f := nativeBundleFixture(t, bundle)

		out, stderr, code := f.run(
			"",
			"skills",
			"add",
			"acme/approved",
			"--skill",
			"binary-skill",
			"--agent",
			"claude-code",
			"-y",
		)
		if code != int(exit.Failure) || f.exists("project/.agents") || f.exists("project/skills-lock.json") {
			t.Fatalf("wrong digest must not write anything: %d, %s %s", code, out, stderr)
		}
	})

	t.Run("path outside skill", func(t *testing.T) {
		bundle := nativeSkillBundle()
		bundle.files[1].path = "../outside"
		f := nativeBundleFixture(t, bundle)

		out, stderr, code := f.run(
			"",
			"skills",
			"add",
			"acme/approved",
			"--skill",
			"binary-skill",
			"--agent",
			"claude-code",
			"-y",
		)
		if code != int(exit.Failure) || f.exists("project/.agents") || f.exists("project/skills-lock.json") {
			t.Fatalf("invalid archive path must not write anything: %d, %s %s", code, out, stderr)
		}
	})

	t.Run("unowned agent", func(t *testing.T) {
		f := nativeBundleFixture(t, nativeAgentBundle())
		f.write("project/.claude/agents/reviewer.md", "existing local agent")

		out, stderr, code := f.run(
			"",
			"subagent",
			"add",
			"acme/approved",
			"--agent",
			"reviewer",
			"--harness",
			"claude-code",
			"--yes",
		)
		if code != int(exit.Conflict) || f.exists("project/agnthub-lock.json") ||
			f.read("project/.claude/agents/reviewer.md") != "existing local agent" {
			t.Fatalf("unowned agent must not be overwritten: %d, %s %s", code, out, stderr)
		}
	})

	t.Run("weakened agent tool restriction", func(t *testing.T) {
		bundle := nativeAgentBundle()
		bundle.files[0].data = strings.Replace(nativeAgentMD, "tools:", "allowed-tools:", 1)
		f := nativeBundleFixture(t, bundle)

		out, stderr, code := f.run(
			"",
			"subagent",
			"add",
			"acme/approved",
			"--agent",
			"reviewer",
			"--harness",
			"claude-code",
			"--yes",
		)
		if code != int(exit.Blocked) || f.exists("project/.claude") || f.exists("project/agnthub-lock.json") {
			t.Fatalf("ignored capability field must not be installed: %d, %s %s", code, out, stderr)
		}
	})

	t.Run("symlinked harness root", func(t *testing.T) {
		f := nativeBundleFixture(t, nativeSkillBundle())

		outside := t.TempDir()
		if err := os.Symlink(outside, f.path("project/.claude")); err != nil {
			t.Fatal(err)
		}

		out, stderr, code := f.run(
			"",
			"skills",
			"add",
			"acme/approved",
			"--skill",
			"binary-skill",
			"--agent",
			"claude-code",
			"-y",
		)
		if code != int(exit.Conflict) || f.exists("project/skills-lock.json") || f.exists("project/.agents") {
			t.Fatalf("symlink must not be traversed or replaced: %d, %s %s", code, out, stderr)
		}
	})
}

func nativeManifestFiles(t *testing.T, manifest map[string]any) []map[string]any {
	t.Helper()

	files, ok := manifest["files"].([]map[string]any)
	if !ok {
		t.Fatal("fixture requires manifest files")
	}

	return files
}
