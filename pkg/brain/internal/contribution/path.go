package contribution

import (
	"path"
	"regexp"
	"strings"
)

var document = regexp.MustCompile(
	`^docs/([a-z0-9][a-z0-9_-]*/)*[a-z0-9][a-z0-9_-]*\.(md|sh|py|js|ts|sql|png|jpg|jpeg)$`,
)

func ValidPath(s string) bool {
	if s == "AGENTS.md" || s == "LEARNINGS.md" {
		return true
	}

	if len(s) > 240 || !document.MatchString(s) {
		return false
	}

	// Case-insensitive checkouts must not acquire new nested instruction files.
	switch path.Base(s) {
	case "agents.md", "learnings.md", "claude.md", "gemini.md":
		return false
	}

	for part := range strings.SplitSeq(strings.TrimSuffix(s, path.Ext(s)), "/") {
		switch part {
		case "aux", "con", "nul", "prn":
			return false
		}

		if len(part) == 4 && (part[:3] == "com" || part[:3] == "lpt") && part[3] >= '1' && part[3] <= '9' {
			return false
		}
	}

	return true
}
