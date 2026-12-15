package cli

import (
	"bytes"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	brainMarkerBegin = "<!-- hep-brain:begin"
	brainMarkerEnd   = "<!-- hep-brain:end -->"
	brainAgentsOwner = "<!-- hep-brain:agents "
	brainFileOwner   = "<!-- hep-brain:file "
	brainRuleOwner   = "<!-- hep-brain:rule "
)

var errBrainOwnership = exit.New(
	exit.Conflict,
	"Brain management markers are missing, malformed or ambiguous; check ownership before syncing",
)

type brainFileChange struct {
	before     brainCheckoutFile
	body       []byte
	path       string
	mode       fs.FileMode
	remove     bool
	verifyOnly bool
}

func (c *brainCheckoutFS) apply(changes []brainFileChange) error {
	// Rendering may take several requests. Recheck the snapshots before any
	// writes so a concurrent edit or a newly placed symlink aborts the plan.
	for _, change := range changes {
		now, err := c.read(change.path)
		if err != nil {
			return err
		}

		if now.exists != change.before.exists || now.mode != change.before.mode ||
			!bytes.Equal(now.bytes, change.before.bytes) {
			return errBrainChanged
		}

		if len(change.body) > brainMaxFile {
			return exit.New(exit.Usage, "Brain output exceeds the 4 MiB checkout file limit")
		}
	}

	for _, change := range changes {
		if change.verifyOnly {
			continue
		}

		if change.remove {
			if err := c.root.Remove(change.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return errBrainWrite
			}

			continue
		}

		if err := c.write(change.path, change.body, change.mode, !change.before.exists); err != nil {
			return err
		}
	}

	return nil
}

func brainETagValid(etag string) bool {
	return len(etag) <= 256 && brainName(etag, `_.-:"+/=`)
}

func brainBlock(etag, body, owner string) ([]byte, error) {
	if !brainETagValid(etag) || strings.Contains(body, "hep-brain:") {
		return nil, brainclient.ErrResponse
	}

	var block bytes.Buffer
	block.Grow(len(body) + len(etag) + len(brainMarkerBegin) + len(brainMarkerEnd) +
		len(owner) + 20)
	block.WriteString(brainMarkerBegin)
	block.WriteString(" etag=")
	block.WriteString(etag)
	block.WriteString(" -->\n")

	if owner != "" {
		block.WriteString(owner)
		block.WriteString(" -->\n")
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
func brainBlockSpan(path string, body []byte, owner string) (int, int, bool) {
	start, end, claimOffset := -1, -1, -1

	var (
		offset  int
		claimed bool
	)

	for part := range bytes.SplitAfterSeq(body, []byte("\n")) {
		line := bytes.TrimSuffix(bytes.TrimSuffix(part, []byte("\n")), []byte("\r"))

		switch {
		case bytes.HasPrefix(line, []byte(brainMarkerBegin)):
			etag, ok := bytes.CutPrefix(line, []byte(brainMarkerBegin+" etag="))
			if start >= 0 || !ok || !bytes.HasSuffix(etag, []byte(" -->")) ||
				!brainETagValid(string(bytes.TrimSuffix(etag, []byte(" -->")))) {
				return 0, 0, false
			}

			start, claimOffset = offset, offset+len(part)
		case bytes.HasPrefix(line, []byte(brainAgentsOwner)), bytes.HasPrefix(line, []byte(brainFileOwner)):
			if owner == "" || offset != claimOffset || !brainOwnerLine(path, line) {
				return 0, 0, false
			}

			claimed = true
		case bytes.HasPrefix(line, []byte(brainRuleOwner)):
			return 0, 0, false
		case bytes.HasPrefix(line, []byte("<!-- hep-brain:end")):
			if start < 0 || end >= 0 || !bytes.Equal(line, []byte(brainMarkerEnd)) {
				return 0, 0, false
			}

			end = offset + len(part)
		}

		offset += len(part)
	}

	// Only legacy AGENTS and personal blocks can be anonymous.
	return start, end, (start < 0) == (end < 0) && (start < 0 || owner != brainFileOwner || claimed)
}

// A nil desired block removes prior generated content, but only that content.
func planBrainBlock(
	path string,
	current brainCheckoutFile,
	block []byte,
	owner string,
	check bool,
) (brainFileChange, error) {
	change := brainFileChange{path: path, mode: 0o644, before: current}
	if owner == "" {
		change.mode = 0o600
	}

	rule, err := brainOwnedRule(path, current.bytes)
	if err != nil {
		return brainFileChange{}, err
	}

	// A former whole-file rule can become a public block, never a personal file.
	if rule {
		if owner == "" {
			return brainFileChange{}, errBrainOwnership
		}

		current.bytes = nil
	}

	start, end, valid := brainBlockSpan(path, current.bytes, owner)
	if !valid {
		return brainFileChange{}, errBrainOwnership
	}

	if start < 0 && block == nil || start >= 0 && bytes.Equal(current.bytes[start:end], block) {
		return brainFileChange{}, nil
	}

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

	if len(current.bytes) == 0 {
		change.body = block

		return change, nil
	}

	change.body = make([]byte, 0, len(current.bytes)+len(block)+2)
	change.body = append(change.body, current.bytes...)

	if !bytes.HasSuffix(change.body, []byte("\n\n")) && !bytes.HasSuffix(change.body, []byte("\n\r\n")) {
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
func (c *brainCheckoutFS) readRule(path string) (brainCheckoutFile, bool, error) {
	file, err := c.read(path)
	if err != nil {
		return brainCheckoutFile{}, false, err
	}

	rule, err := brainOwnedRule(path, file.bytes)
	if err != nil || rule || !brainOwnedBlock(path, file.bytes) {
		return file, rule, err
	}

	start, end, valid := brainBlockSpan(path, file.bytes, brainFileOwner)
	if !valid || start != 0 || end != len(file.bytes) {
		return brainCheckoutFile{}, false, errBrainOwnership
	}

	return file, true, nil
}

func (c *brainCheckoutFS) planRules(
	outputs brainOutputs,
	current map[string]struct{},
	desired []brainclient.Rule,
	check bool,
) ([]brainFileChange, error) {
	var changes []brainFileChange

	names := make(map[string]string, len(desired))
	for _, rule := range desired {
		name := rule.Name
		if !brainMarkdownPath(name) || strings.Contains(name, "/") || name == ".md" ||
			strings.Contains(rule.Content, "hep-brain:") {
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
			path := filepath.Join(outputs.Rules, name)

			file, owned, err := c.readRule(path)
			if err != nil {
				return nil, err
			}

			if owned {
				changes = append(changes, brainFileChange{path: path, before: file, remove: true})
			} else if names[strings.ToLower(name)] != "" {
				return nil, errBrainOwnership
			}
		}
	}

	for _, rule := range desired {
		path := filepath.Join(outputs.Rules, rule.Name)

		var file brainCheckoutFile

		if _, exists := current[rule.Name]; exists {
			var (
				owned bool
				err   error
			)

			file, owned, err = c.readRule(path)
			if err != nil {
				return nil, err
			}

			if !owned {
				return nil, errBrainOwnership
			}
		}

		body, err := outputs.rebaseLinks(rule.Content, brainAgentsFile, path)
		if err != nil {
			return nil, err
		}

		// Leave path-scoped YAML frontmatter at the very start of the file.
		suffix := brainRuleOwner + path + " -->\n"
		if !strings.HasSuffix(body, "\n") {
			suffix = "\n" + suffix
		}

		if content, ok := bytes.CutSuffix(
			file.bytes,
			[]byte(suffix),
		); ok &&
			bytes.Equal(content, []byte(body)) {
			continue
		}

		mode := fs.FileMode(0o644)
		if file.exists {
			mode = file.mode
		}

		change := brainFileChange{path: path, mode: mode, before: file}
		if !check {
			change.body = []byte(body + suffix)
		}

		changes = append(changes, change)
	}

	return changes, nil
}
