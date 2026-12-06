package harness_test

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hepdevorg/hep-cli/harness"
)

// The shipped extension: every module the entry reaches, every non-test
// omp-chat-*.ts, and nothing the tests alone use.
func TestOmpChatModulesFollowTheRealImportGraph(t *testing.T) {
	t.Parallel()

	modules, err := harness.OmpChatModules(os.DirFS("."))
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"omp-chat.ts", "omp-chat-dm.ts", "omp-chat-dm-ui.ts", "omp-chat-present.ts"} {
		if !slices.Contains(modules, want) {
			t.Fatalf("modules %v leave out %s", modules, want)
		}
	}

	for _, name := range modules {
		if strings.HasSuffix(name, ".test.ts") || name == "testkit.ts" || !strings.HasPrefix(name, "omp-chat") {
			t.Fatalf("modules %v include %s", modules, name)
		}
	}
}

func TestOmpChatModulesRejectImportsThatCannotShip(t *testing.T) {
	t.Parallel()

	for name, entry := range map[string]string{
		"missing module":  `import { x } from "./omp-chat-gone.ts";`,
		"missing dynamic": `const m = await import("./lazy.ts");`,
		"parent module":   `export { x } from "../internal/x.ts";`,
		"nested module":   `import "./sub/x.ts";`,
		"test module":     `import { fixture } from "./omp-chat.test.ts";`,
	} {
		_, err := harness.OmpChatModules(fstest.MapFS{"omp-chat.ts": {Data: []byte(entry)}})
		if err == nil {
			t.Fatalf("%s: an import that cannot ship was accepted", name)
		}
	}

	// A module reached only through a multi-line or type import still ships.
	modules, err := harness.OmpChatModules(fstest.MapFS{
		"omp-chat.ts": {
			Data: []byte("import {\n  a,\n} from \"./omp-chat-a.ts\";\nimport type { T } from \"./shared.ts\";"),
		},
		"omp-chat-a.ts":      {Data: []byte(`import { b } from "@oh-my-pi/pi-tui";`)},
		"shared.ts":          {Data: []byte(`export type T = string;`)},
		"omp-chat-b.ts":      {Data: []byte(`export const b = 1;`)},
		"omp-chat-b.test.ts": {Data: []byte(`import { b } from "./omp-chat-b.ts";`)},
	})
	if err != nil || !slices.Equal(modules, []string{"omp-chat-a.ts", "omp-chat-b.ts", "omp-chat.ts", "shared.ts"}) {
		t.Fatalf("modules = %v, %v", modules, err)
	}
}

func sums(files fstest.MapFS, names ...string) []byte {
	var out strings.Builder

	for _, name := range names {
		digest := sha256.Sum256(files[name].Data)
		out.WriteString(hex.EncodeToString(digest[:]) + "  " + name + "\n")
	}

	return []byte(out.String())
}

func TestCheckOmpChatBundleRequiresEveryModuleAndItsChecksum(t *testing.T) {
	t.Parallel()

	source := fstest.MapFS{
		"omp-chat.ts":         {Data: []byte(`import { x } from "./omp-chat-present.ts";`)},
		"omp-chat-present.ts": {Data: []byte(`export const x = 1;`)},
		"omp-chat-dm.ts":      {Data: []byte(`export const y = 2;`)},
	}
	bundle := func(names ...string) fstest.MapFS {
		out := fstest.MapFS{"hep_v0_linux_amd64": {Data: []byte("binary")}}
		for _, name := range names {
			out[name] = source[name]
		}

		out["SHA256SUMS"] = &fstest.MapFile{Data: sums(out, append([]string{"hep_v0_linux_amd64"}, names...)...)}

		return out
	}

	all := []string{"omp-chat-dm.ts", "omp-chat-present.ts", "omp-chat.ts"}
	if err := harness.CheckOmpChatBundle(source, bundle(all...)); err != nil {
		t.Fatalf("a complete bundle was refused: %v", err)
	}

	// The release built from qa.7 shipped the entry alone.
	if err := harness.CheckOmpChatBundle(source, bundle("omp-chat.ts")); err == nil {
		t.Fatal("a bundle without the imported module was accepted")
	}

	if err := harness.CheckOmpChatBundle(source, bundle("omp-chat.ts", "omp-chat-present.ts")); err == nil {
		t.Fatal("a bundle leaving out an unimported adapter module was accepted")
	}

	unlisted := bundle(all...)
	unlisted["SHA256SUMS"] = &fstest.MapFile{
		Data: sums(unlisted, "hep_v0_linux_amd64", "omp-chat.ts", "omp-chat-dm.ts"),
	}

	if err := harness.CheckOmpChatBundle(
		source,
		unlisted,
	); err == nil ||
		!strings.Contains(err.Error(), "omp-chat-present.ts") {
		t.Fatalf("a module missing from SHA256SUMS was accepted: %v", err)
	}

	tampered := bundle(all...)
	tampered["omp-chat-dm.ts"] = &fstest.MapFile{Data: []byte(`export const y = 3;`)}

	if err := harness.CheckOmpChatBundle(source, tampered); err == nil {
		t.Fatal("a module whose checksum does not match was accepted")
	}
}

// A committed symlink would ship the bytes it points to, not a reviewed module.
func TestOmpChatModulesRefuseSymlinks(t *testing.T) {
	t.Parallel()

	_, err := harness.OmpChatModules(fstest.MapFS{
		"omp-chat.ts":   {Data: []byte(`export const x = 1;`)},
		"omp-chat-x.ts": {Mode: fs.ModeSymlink, Data: []byte("../../etc/passwd")},
	})
	if err == nil || !strings.Contains(err.Error(), "omp-chat-x.ts is not a regular file") {
		t.Fatalf("a symlinked module was accepted: %v", err)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "omp-chat.ts"), []byte(`import "./omp-chat-x.ts";`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "real.ts"), []byte(`export const x = 1;`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink("real.ts", filepath.Join(dir, "omp-chat-x.ts")); err != nil {
		t.Fatal(err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close() //nolint:errcheck // Read-only.

	if _, err := harness.OmpChatModules(root.FS()); err == nil {
		t.Fatal("a symlink inside the source root was followed")
	}
}

func TestCheckOmpChatBundleRefusesSymlinksAndUndownloadedNames(t *testing.T) {
	t.Parallel()

	source := fstest.MapFS{
		"omp-chat.ts": {Data: []byte(`import { x } from "./shared.ts";`)},
		"shared.ts":   {Data: []byte(`export const x = 1;`)},
	}
	bundle := fstest.MapFS{"omp-chat.ts": source["omp-chat.ts"], "shared.ts": source["shared.ts"]}
	bundle["SHA256SUMS"] = &fstest.MapFile{Data: sums(bundle, "omp-chat.ts", "shared.ts")}

	// The README downloads only omp-chat*.ts, so shared.ts would be missing for users.
	err := harness.CheckOmpChatBundle(source, bundle)
	if err == nil || !strings.Contains(err.Error(), "shared.ts is not named omp-chat*.ts") {
		t.Fatalf("a module users would not download was accepted: %v", err)
	}

	source = fstest.MapFS{"omp-chat.ts": {Data: []byte(`export const x = 1;`)}}
	bundle = fstest.MapFS{"omp-chat.ts": {Mode: fs.ModeSymlink, Data: []byte("/home/someone/omp-chat.ts")}}
	bundle["SHA256SUMS"] = &fstest.MapFile{Data: sums(source, "omp-chat.ts")}

	if err := harness.CheckOmpChatBundle(source, bundle); err == nil ||
		!strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("a symlinked bundle module was accepted: %v", err)
	}
}
