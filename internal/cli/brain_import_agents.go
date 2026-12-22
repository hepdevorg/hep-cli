package cli

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// claudeInstructionFiles are the checkout's files whose presence makes Claude
// Code ignore AGENTS.md (code.claude.com/docs/en/memory, "When Claude Code
// reads AGENTS.md"), and claudeAgentsFiles the ones it then ignores.
var (
	claudeInstructionFiles = []string{"CLAUDE.md", ".claude/CLAUDE.md", brainLocalFile}
	claudeAgentsFiles      = []string{brainAgentsFile, ".claude/AGENTS.md"}
)

// claudeImportHops is how deep Claude Code follows imports.
const claudeImportHops = 4

var (
	// claudeImport is an import: an @path that starts a word, whose spaces are
	// escaped.
	claudeImport = regexp.MustCompile(`(?:^|[\s*_])@((?:\\ |[^\s\\])+)`)
	codeSpan     = regexp.MustCompile("`[^`]*`")
	htmlComment  = regexp.MustCompile(`(?s)<!--.*?-->`)
)

// instructionView is the checkout's files as a sync leaves them: its planned
// changes over what is there.
type instructionView struct {
	checkout *brainCheckoutFS
	planned  map[string][]byte
}

// hiddenAgents are the import lines the personal block in output needs so
// Claude Code still reads the checkout's AGENTS.md files, which it ignores
// next to its own instruction files; empty when it reads them anyway. current
// is output's content, block the personal block without imports, and changes
// the sync's other writes.
func (c *brainCheckoutFS) hiddenAgents(
	output string,
	current brainCheckoutFile,
	block []byte,
	changes []brainFileChange,
) (string, error) {
	if !slices.Contains(claudeInstructionFiles, output) {
		return "", nil
	}

	change, err := planBrainBlock(output, current, block, "", false)
	if err != nil {
		return "", err
	}

	view := instructionView{checkout: c, planned: make(map[string][]byte, len(changes)+1)}

	for _, planned := range slices.Concat(changes, []brainFileChange{change}) {
		switch {
		case planned.path == "" || planned.verifyOnly:
		case planned.remove:
			view.planned[planned.path] = nil
		default:
			view.planned[planned.path] = planned.body
		}
	}

	if change.path == "" {
		view.planned[output] = current.bytes
	}

	loaded := map[string]int{}
	for _, file := range claudeInstructionFiles {
		view.load(file, claudeImportHops, loaded)
	}

	var imports strings.Builder

	for _, agents := range claudeAgentsFiles {
		body, err := view.read(agents)
		if err != nil || len(bytes.TrimSpace(body)) == 0 {
			continue
		}

		if _, ok := loaded[view.identity(agents)]; ok {
			continue
		}

		target, err := filepath.Rel(filepath.Dir(output), agents)
		if err != nil {
			return "", err
		}

		imports.WriteString("@" + filepath.ToSlash(target) + "\n")
	}

	return imports.String(), nil
}

// read is path's content, following links inside the checkout only.
func (v instructionView) read(path string) ([]byte, error) {
	if body, ok := v.planned[v.identity(path)]; ok {
		if body == nil {
			return nil, fs.ErrNotExist
		}

		return body, nil
	}

	info, err := v.checkout.root.Stat(path)
	if err != nil {
		return nil, err
	}

	if !info.Mode().IsRegular() || info.Size() > brainMaxFile {
		return nil, errBrainPath
	}

	return v.checkout.root.ReadFile(path)
}

// identity is path with its links resolved, relative to the checkout.
func (v instructionView) identity(path string) string {
	root, err := filepath.EvalSymlinks(v.checkout.root.Name())
	if err != nil {
		return path
	}

	resolved, err := filepath.EvalSymlinks(filepath.Join(root, path))
	if errors.Is(err, os.ErrNotExist) {
		return path
	}

	relative, relErr := filepath.Rel(root, resolved)
	if err != nil || relErr != nil {
		return path
	}

	return relative
}

// load records path and every file it imports, at most hops deep, with the
// hops each had left.
func (v instructionView) load(path string, hops int, loaded map[string]int) {
	id := v.identity(path)
	if left, ok := loaded[id]; ok && left >= hops {
		return
	}

	body, err := v.read(path)
	if err != nil {
		return
	}

	loaded[id] = hops

	if hops == 0 {
		return
	}

	for _, target := range claudeImports(body) {
		if !filepath.IsAbs(target) {
			target = filepath.Join(v.checkout.root.Name(), filepath.Dir(path), target)
		}

		if relative, err := filepath.Rel(v.checkout.root.Name(), target); err == nil && filepath.IsLocal(relative) {
			v.load(relative, hops-1, loaded)
		}
	}
}

// claudeImports are the paths body imports. Claude Code skips HTML comments,
// code spans and code blocks.
func claudeImports(body []byte) []string {
	var (
		paths []string
		fence string
		blank = true
	)

	for line := range strings.Lines(htmlComment.ReplaceAllString(string(body), "")) {
		text := strings.TrimSpace(line)
		indented := strings.HasPrefix(line, "    ") || strings.HasPrefix(line, "\t")

		switch {
		case fence != "":
			if strings.HasPrefix(text, fence) && strings.Trim(text, fence[:1]) == "" {
				fence = ""
			}
		case strings.HasPrefix(text, "```"), strings.HasPrefix(text, "~~~"):
			fence = text[:len(text)-len(strings.TrimLeft(text, text[:1]))]
		case indented && blank:
			// An indented code block continues until a line that is not indented.
			continue
		default:
			for _, match := range claudeImport.FindAllStringSubmatch(codeSpan.ReplaceAllString(text, " "), -1) {
				path, _, _ := strings.Cut(strings.ReplaceAll(match[1], `\ `, " "), "#")
				paths = append(paths, strings.TrimRight(path, ".,;:!?*_"))
			}
		}

		blank = text == ""
	}

	return paths
}
