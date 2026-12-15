package cli

import (
	"net/url"
	"path/filepath"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"
)

var brainMarkdown = goldmark.DefaultParser()

// Rules and the always-loaded block are rendered relative to logical AGENTS.md.
// Only replace destination bytes, not labels, code examples or link titles.
func (o brainOutputs) rebaseLinks(body, logical, actual string) (string, error) {
	if logical == actual && o.Agents == brainAgentsFile || !strings.Contains(body, "[") {
		return body, nil
	}

	source := []byte(body)
	root := brainMarkdown.Parse(text.NewReader(source))

	var (
		result strings.Builder
		offset int
	)

	err := ast.Walk(root, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		// Process an image inside a link before its enclosing destination.
		if entering {
			return ast.WalkContinue, nil
		}

		var dest []byte

		switch link := n.(type) {
		case *ast.Link:
			if link.Reference == nil {
				dest = link.Destination
			}
		case *ast.Image:
			if link.Reference == nil {
				dest = link.Destination
			}
		case *ast.LinkReferenceDefinition:
			dest = link.Destination
		}

		if len(dest) == 0 {
			return ast.WalkContinue, nil
		}

		replacement := o.rebaseDestination(dest, logical, actual)
		if replacement == "" || replacement == string(dest) {
			return ast.WalkContinue, nil
		}

		// Goldmark returns a subslice of the source for destinations. Verify
		// that identity rather than guessing which occurrence to replace.
		start := cap(source) - cap(dest)
		if start < offset || start+len(dest) > len(source) || &source[start] != &dest[0] {
			return ast.WalkStop, brainclient.ErrResponse
		}

		result.WriteString(body[offset:start])
		result.WriteString(replacement)

		offset = start + len(dest)

		return ast.WalkContinue, nil
	})
	if err != nil {
		return "", err
	}

	if offset == 0 {
		return body, nil
	}

	result.WriteString(body[offset:])

	return result.String(), nil
}

func (o brainOutputs) rebaseDestination(dest []byte, logical, actual string) string {
	u, err := url.Parse(string(util.URLEscape(dest, true)))
	if err != nil || u.Scheme != "" || u.Host != "" || u.Path == "" || filepath.IsAbs(u.Path) {
		return ""
	}

	target := filepath.Join(filepath.Dir(logical), u.Path)
	if target == brainAgentsFile {
		target = o.Agents
	} else if logical == actual || !brainclient.ValidContributionPath(target) {
		return ""
	}

	relative, err := filepath.Rel(filepath.Dir(actual), target)
	if err != nil {
		return ""
	}

	u.Path = filepath.ToSlash(relative)
	u.RawPath = ""

	return u.String()
}
