package cli

import (
	"bytes"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/hepdevorg/hep-cli/internal/brainclient"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	brainMarkerBegin = "<!-- hep-brain:begin"
	brainMarkerEnd   = "<!-- hep-brain:end -->"
	brainAgentsOwner = "<!-- hep-brain:agents "
	brainRuleOwner   = "<!-- hep-brain:rule "
)

type brainFileChange struct {
	body   []byte
	path   string
	mode   fs.FileMode
	remove bool
}

func (c *brainCheckoutFS) apply(changes []brainFileChange) error {
	for _, change := range changes {
		if change.remove {
			if err := c.root.Remove(change.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return errBrainWrite
			}

			continue
		}

		if err := c.write(change.path, change.body, change.mode, false); err != nil {
			return err
		}
	}

	return nil
}

func brainETagValid(etag string) bool {
	return len(etag) <= 256 && brainName(etag, `_.-:"+/=`)
}

func brainMarkerLine(line []byte) bool {
	return bytes.HasPrefix(line, []byte(brainMarkerBegin)) || bytes.HasPrefix(line, []byte("<!-- hep-brain:end"))
}

func brainBlock(etag, body, committedPath string) ([]byte, error) {
	if !brainETagValid(etag) {
		return nil, brainclient.ErrResponse
	}

	for line := range strings.SplitSeq(body, "\n") {
		if brainMarkerLine([]byte(line)) {
			return nil, brainclient.ErrResponse
		}
	}

	var block bytes.Buffer
	block.Grow(len(body) + len(etag) + len(brainMarkerBegin) + len(brainMarkerEnd) +
		len(brainAgentsOwner) + len(committedPath) + 20)
	block.WriteString(brainMarkerBegin)
	block.WriteString(" etag=")
	block.WriteString(etag)
	block.WriteString(" -->\n")

	if committedPath != "" {
		block.WriteString(brainAgentsOwner + committedPath + " -->\n")
	}

	block.WriteString(body)

	if body != "" && !strings.HasSuffix(body, "\n") {
		block.WriteByte('\n')
	}

	block.WriteString(brainMarkerEnd)
	block.WriteByte('\n')

	return block.Bytes(), nil
}

// brainBlockSpan locates only whole marker lines. Everything outside the span
// belongs to the person, even in files with mixed line endings.
func brainBlockSpan(body []byte) (int, int, bool) {
	start, end := -1, -1

	var offset int

	for part := range bytes.SplitAfterSeq(body, []byte("\n")) {
		line := bytes.TrimSuffix(bytes.TrimSuffix(part, []byte("\n")), []byte("\r"))

		switch {
		case bytes.HasPrefix(line, []byte(brainMarkerBegin)):
			if start >= 0 || !bytes.HasPrefix(line, []byte(brainMarkerBegin+" etag=")) ||
				!bytes.HasSuffix(line, []byte(" -->")) {
				return 0, 0, false
			}

			start = offset
		case bytes.HasPrefix(line, []byte("<!-- hep-brain:end")):
			if start < 0 || end >= 0 || !bytes.Equal(line, []byte(brainMarkerEnd)) {
				return 0, 0, false
			}

			end = offset + len(part)
		}

		offset += len(part)
	}

	return start, end, (start < 0) == (end < 0)
}

// A nil desired block removes prior generated content, but only that content.
func planBrainBlock(
	path string,
	current brainCheckoutFile,
	block []byte,
	mode fs.FileMode,
	check bool,
) (brainFileChange, error) {
	start, end, valid := brainBlockSpan(current.bytes)
	if !valid {
		if check {
			return brainFileChange{path: path}, nil
		}

		return brainFileChange{}, exit.New(
			exit.Conflict,
			"Brain management markers are malformed or duplicated; repair the markers before syncing",
		)
	}

	if start < 0 && block == nil || start >= 0 && bytes.Equal(current.bytes[start:end], block) {
		return brainFileChange{}, nil
	}

	change := brainFileChange{path: path, mode: mode}
	if check {
		return change, nil
	}

	if current.exists {
		change.mode = current.mode
	}

	if start >= 0 {
		change.body = make([]byte, 0, start+len(block)+len(current.bytes)-end)
		change.body = append(change.body, current.bytes[:start]...)
		change.body = append(change.body, block...)
		change.body = append(change.body, current.bytes[end:]...)
		change.remove = len(change.body) == 0

		return change, nil
	}

	change.body = make([]byte, 0, len(current.bytes)+len(block)+2)
	change.body = append(change.body, current.bytes...)

	if len(change.body) > 0 && !bytes.HasSuffix(change.body, []byte("\n\n")) {
		if change.body[len(change.body)-1] != '\n' {
			change.body = append(change.body, '\n')
		}

		change.body = append(change.body, '\n')
	}

	change.body = append(change.body, block...)

	return change, nil
}

func (c *brainCheckoutFS) listRules(dir string, retired bool) (map[string]struct{}, error) {
	exists, err := c.directory(dir)
	if err != nil || !exists {
		return nil, err
	}

	root, err := c.root.OpenRoot(dir)
	if err != nil {
		return nil, errBrainRead
	}
	defer root.Close() //nolint:errcheck // The root is only used for reads here.

	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, errBrainRead
	}

	rules := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if retired && entry.IsDir() {
			continue
		}

		if entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 {
			return nil, errBrainPath
		}

		name := entry.Name()
		if strings.EqualFold(filepath.Ext(name), ".md") {
			if !entry.Type().IsRegular() {
				return nil, errBrainPath
			}

			rules[name] = struct{}{}
		}
	}

	return rules, nil
}

// Rules own whole files. Refuse to repurpose a former block destination
// until its surrounding handwritten instructions have been moved elsewhere.
func (c *brainCheckoutFS) readRule(path string) (brainCheckoutFile, error) {
	file, err := c.read(path)
	if err != nil || !bytes.Contains(file.bytes, []byte(brainAgentsOwner)) || !brainOwnedBlock(path, file.bytes) {
		return file, err
	}

	start, end, valid := brainBlockSpan(file.bytes)
	if !valid || start != 0 || end != len(file.bytes) {
		return brainCheckoutFile{}, exit.New(
			exit.Conflict,
			"Brain rules would overwrite text outside a managed block; move the text or choose another rules directory",
		)
	}

	return file, nil
}

func (c *brainCheckoutFS) planRules(
	dir string,
	current map[string]struct{},
	desired []brainclient.Rule,
	check bool,
) ([]brainFileChange, error) {
	var changes []brainFileChange

	names := make(map[string]string, len(desired))
	for _, rule := range desired {
		name := rule.Name
		if !brainMarkdownPath(name) || strings.Contains(name, "/") || name == ".md" {
			return nil, brainclient.ErrResponse
		}

		key := strings.ToLower(name)
		if _, exists := names[key]; exists {
			return nil, brainclient.ErrResponse
		}

		names[key] = name
	}

	// Remove obsolete names first, including case-only renames on macOS.
	for name := range current {
		if names[strings.ToLower(name)] != name {
			path := filepath.Join(dir, name)
			if !check {
				if _, err := c.readRule(path); err != nil {
					return nil, err
				}
			}

			changes = append(changes, brainFileChange{path: path, remove: true})
		}
	}

	for _, rule := range desired {
		path := filepath.Join(dir, rule.Name)

		var file brainCheckoutFile

		if _, exists := current[rule.Name]; exists {
			var err error

			file, err = c.readRule(path)
			if err != nil {
				return nil, err
			}
		}

		// Leave path-scoped YAML frontmatter at the very start of the file.
		suffix := brainRuleOwner + path + " -->\n"
		if !strings.HasSuffix(rule.Content, "\n") {
			suffix = "\n" + suffix
		}

		if content, ok := bytes.CutSuffix(
			file.bytes,
			[]byte(suffix),
		); ok &&
			bytes.Equal(content, []byte(rule.Content)) {
			continue
		}

		mode := fs.FileMode(0o644)
		if file.exists {
			mode = file.mode
		}

		change := brainFileChange{path: path, mode: mode}
		if !check {
			change.body = []byte(rule.Content + suffix)
		}

		changes = append(changes, change)
	}

	return changes, nil
}
