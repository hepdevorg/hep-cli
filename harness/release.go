package harness

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
)

// OmpChat is the omp Chat extension module users load with `omp -e`. Every
// module it imports ships beside it under the same name in each release.
const OmpChat = "omp-chat.ts"

// OmpChatPattern names every shipped module: users download exactly the
// release assets that match it.
const OmpChatPattern = "omp-chat*.ts"

// ReadOmpChatModule reads one module, refusing anything but a regular file:
// a symlink would ship whatever it points to, not a reviewed module.
func ReadOmpChatModule(fsys fs.FS, name string) ([]byte, error) {
	info, err := fs.Lstat(fsys, name)
	if err != nil {
		return nil, fmt.Errorf("omp Chat module %s: %w", name, err)
	}

	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("omp Chat module %s is not a regular file", name)
	}

	return fs.ReadFile(fsys, name)
}

// A relative module specifier: `from "./x.ts"` (imports and re-exports),
// `import "./x.ts"` and `import("./x.ts")`.
var relativeImport = regexp.MustCompile(`(?:\bfrom|\bimport)\s*\(?\s*["'](\.\.?/[^"']*)["']`)

// OmpChatModules returns, sorted, the omp Chat extension's modules in fsys:
// OmpChat, every other omp-chat-*.ts that is not a test, and every module
// they reach through relative imports. Each relative import must name a
// non-test .ts module beside the importer that exists in fsys, so a module
// left out of a bundle fails here rather than when omp loads it.
func OmpChatModules(fsys fs.FS) ([]string, error) {
	queue := []string{OmpChat}

	siblings, err := fs.Glob(fsys, "omp-chat-*.ts")
	if err != nil {
		return nil, err
	}

	for _, name := range siblings {
		if !strings.HasSuffix(name, ".test.ts") {
			queue = append(queue, name)
		}
	}

	seen := map[string]bool{}

	for len(queue) > 0 {
		name := queue[len(queue)-1]
		queue = queue[:len(queue)-1]

		if seen[name] {
			continue
		}

		data, err := ReadOmpChatModule(fsys, name)
		if err != nil {
			return nil, err
		}

		seen[name] = true

		for _, match := range relativeImport.FindAllSubmatch(data, -1) {
			target, ok := strings.CutPrefix(string(match[1]), "./")
			if !ok || target == "" || strings.Contains(target, "/") || !strings.HasSuffix(target, ".ts") ||
				strings.HasSuffix(target, ".test.ts") {
				return nil, fmt.Errorf("omp Chat module %s imports %q, which is not a module beside it", name, match[1])
			}

			queue = append(queue, target)
		}
	}

	modules := make([]string, 0, len(seen))
	for name := range seen {
		modules = append(modules, name)
	}

	slices.Sort(modules)

	return modules, nil
}

// CheckOmpChatBundle checks a release bundle against the source modules: it
// holds exactly those modules, as regular files named like OmpChatPattern and
// byte for byte, every import among them resolves inside the bundle, and
// SHA256SUMS lists each with its checksum.
func CheckOmpChatBundle(source, bundle fs.FS) error {
	want, err := OmpChatModules(source)
	if err != nil {
		return err
	}

	got, err := OmpChatModules(bundle)
	if err != nil {
		return fmt.Errorf("release bundle: %w", err)
	}

	if !slices.Equal(got, want) {
		return fmt.Errorf("release bundle has omp Chat modules %v, want %v", got, want)
	}

	for _, name := range got {
		if matched, err := path.Match(OmpChatPattern, name); err != nil || !matched {
			return fmt.Errorf("release bundle module %s is not named %s, so users would not download it", name,
				OmpChatPattern)
		}
	}

	sums, err := fs.ReadFile(bundle, "SHA256SUMS")
	if err != nil {
		return fmt.Errorf("release bundle: %w", err)
	}

	listed := map[string]string{}

	lines := bufio.NewScanner(bytes.NewReader(sums))
	for lines.Scan() {
		// "<sum>  <name>" in text mode, "<sum> *<name>" in binary mode.
		sum, name, ok := strings.Cut(lines.Text(), " ")
		if ok {
			listed[strings.TrimPrefix(strings.TrimPrefix(name, " "), "*")] = sum
		}
	}

	var problems []error

	for _, name := range want {
		data, err := ReadOmpChatModule(bundle, name)
		if err != nil {
			return err
		}

		original, err := ReadOmpChatModule(source, name)
		if err != nil {
			return err
		}

		if !bytes.Equal(data, original) {
			problems = append(problems, fmt.Errorf("release bundle's %s differs from the source", name))
		}

		digest := sha256.Sum256(data)
		if listed[name] != hex.EncodeToString(digest[:]) {
			problems = append(problems, fmt.Errorf("SHA256SUMS does not list %s with its checksum", name))
		}
	}

	return errors.Join(problems...)
}
