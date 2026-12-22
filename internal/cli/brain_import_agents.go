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

// claudeImport is an import: an @path that starts a word, also an
// emphasised one, whose spaces are escaped.
var claudeImport = regexp.MustCompile(`(?:^|\s)[*_]*@((?:\\ |[^\s\\])+)`)

// instructionView is the checkout's files as a sync leaves them: its planned
// changes over what is there.
type instructionView struct {
	checkout *brainCheckoutFS
	planned  map[string][]byte
}

// hiddenAgents are the import lines the personal block in output needs so
// Claude Code still reads the checkout's AGENTS.md files, which it ignores
// next to its own instruction files; empty when it reads them anyway, or when
// output is left without any text. current is output's content, block the
// personal block without imports (nil: none), and changes the sync's other
// writes.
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

	body, err := view.read(output)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}

	if len(bytes.TrimSpace(body)) == 0 {
		return "", nil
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

	// A link to a file the sync creates resolves only once it is there.
	for range claudeImportHops {
		if !errors.Is(err, os.ErrNotExist) {
			break
		}

		target, linkErr := os.Readlink(filepath.Join(root, path))
		if linkErr != nil {
			return path
		}

		if !filepath.IsAbs(target) {
			target = filepath.Join(root, filepath.Dir(path), target)
		}

		if path, linkErr = filepath.Rel(root, target); linkErr != nil || !filepath.IsLocal(path) {
			return path
		}

		resolved, err = filepath.EvalSymlinks(target)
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

// claudeImports are the paths body surely imports. Claude Code skips HTML, code
// spans and code blocks; text this cannot tell apart from those counts as no
// import, because Claude Code reads a file imported twice once.
func claudeImports(body []byte) []string {
	var (
		paths     []string
		paragraph []string
		skipUntil func(line string) bool
	)

	flush := func() {
		paths = append(paths, paragraphImports(paragraph)...)
		paragraph = paragraph[:0]
	}

	// interrupt ends a paragraph, but not HTML, which goes on to a blank line.
	interrupt := func() {
		if !slices.ContainsFunc(paragraph, func(line string) bool { return strings.Contains(line, "<") }) {
			flush()
		}
	}

	for n, line := range strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n") {
		if skipUntil != nil {
			if skipUntil(line) {
				skipUntil = nil
			}

			continue
		}

		text := blockPrefix.ReplaceAllString(line, "")

		switch {
		case strings.TrimSpace(text) == "":
			flush()
		case n == 0 && strings.TrimSpace(line) == "---":
			// Front matter.
			skipUntil = func(next string) bool { return strings.TrimSpace(next) == "---" }
		case codeFence.MatchString(text):
			interrupt()

			skipUntil = fenceEnd(line, codeFence.FindString(text))
		case strings.Contains(line, "<!--"):
			interrupt()

			if !strings.Contains(line[strings.LastIndex(line, "<!--"):], "-->") {
				skipUntil = func(next string) bool { return strings.Contains(next, "-->") }
			}
		case rawHTML.MatchString(line):
			interrupt()

			closing := "</" + strings.ToLower(rawHTML.FindStringSubmatch(line)[1])
			if !strings.Contains(strings.ToLower(line), closing) {
				skipUntil = func(next string) bool { return strings.Contains(strings.ToLower(next), closing) }
			}
		default:
			paragraph = append(paragraph, line)
		}
	}

	flush()

	return paths
}

var (
	// blockPrefix is the indentation, quote and list markers before a line's text.
	blockPrefix = regexp.MustCompile(`^(?:\s|>|[-*+]\s|\d{1,9}[.)]\s)*`)
	codeFence   = regexp.MustCompile("^(?:`{3,}|~{3,})")
	// rawHTML starts HTML that a blank line does not end. A declaration has no
	// name, so it hides the rest of the file.
	rawHTML   = regexp.MustCompile(`(?i)<(pre|script|style|textarea|[?!])`)
	backticks = regexp.MustCompile("`+")
	// indentedCode can start a code block, also right below a heading.
	indentedCode = regexp.MustCompile(`^(?: {4}| {0,3}\t)`)
)

// fenceEnd reports the line that closes the code block line opened with fence.
func fenceEnd(line, fence string) func(string) bool {
	before, _, _ := strings.Cut(line, fence)
	quoted := strings.Contains(before, ">")

	return func(next string) bool {
		text := strings.TrimLeft(next, " \t")
		if quoted {
			text = strings.TrimLeft(next, "> \t")
		}

		return len(next)-len(text) <= len(before)+3 && strings.HasPrefix(text, fence) &&
			strings.Trim(text, fence[:1]+" \t") == ""
	}
}

// paragraphImports are the imports of the lines between two blank ones. One
// counts only outside the code spans of both its line and the whole paragraph,
// which a list can split.
func paragraphImports(lines []string) []string {
	paragraph := strings.Join(lines, "\n")
	if strings.Contains(paragraph, "<") {
		return nil
	}

	outside := importPaths(withoutCode(paragraph))

	var paths []string

	for _, line := range lines {
		// A link definition is not text.
		if strings.Contains(line, "]:") || indentedCode.MatchString(line) {
			continue
		}

		for _, path := range importPaths(withoutCode(line)) {
			if slices.Contains(outside, path) {
				paths = append(paths, path)
			}
		}
	}

	return paths
}

// withoutCode is text without its code spans, up to a run of backticks that
// closes nowhere.
func withoutCode(text string) string {
	var kept strings.Builder

	for {
		open := backticks.FindStringIndex(text)
		if open == nil {
			kept.WriteString(text)

			return kept.String()
		}

		kept.WriteString(text[:open[0]] + "`")

		run, rest := text[open[0]:open[1]], text[open[1]:]

		end := -1

		for _, at := range backticks.FindAllStringIndex(rest, -1) {
			if rest[at[0]:at[1]] == run {
				end = at[1]

				break
			}
		}

		if end < 0 {
			return kept.String()
		}

		text = rest[end:]
	}
}

func importPaths(text string) []string {
	var paths []string

	for _, match := range claudeImport.FindAllStringSubmatch(text, -1) {
		path, _, _ := strings.Cut(strings.ReplaceAll(match[1], `\ `, " "), "#")
		paths = append(paths, strings.TrimRight(path, ".,;:!?*_`"))
	}

	return paths
}
