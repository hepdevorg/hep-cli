package registry

import (
	"slices"
	"strings"
)

// Advice is what two AI models read in a skill version, as the Registry sums
// it up. It is evidence to show, never a verdict.
type Advice struct {
	// Status is complete, partial, failed or pending.
	Status string `json:"status"`
	// Concern is none, notable or serious; empty when the Registry can't tell.
	Concern string `json:"concern,omitempty"`
	// ConcernKind is the worst thing they found. Unless Kinds has it, the
	// skill only speaks of it.
	ConcernKind string   `json:"concern_kind,omitempty"`
	Kinds       []string `json:"kinds,omitempty"`
}

const (
	concernNone    = "none"
	concernSerious = "serious"
)

// maxShownKinds bounds the things a notice names beside the worst.
const maxShownKinds = 3

// skillDoes is each kind in words that follow "it", the ones the Registry's
// console uses.
var skillDoes = map[string]string{
	"hides_from_user":             "tells the agent to hide something from you",
	"sends_credentials":           "sends a password, key or token, or a file that may hold one, where it doesn't belong",
	"runs_hidden_code":            "runs code that it first decodes or pieces together, so nobody can read it",
	"disables_protection":         "turns off or gets around something that protects you",
	"overrides_instructions":      "tells the agent to follow this skill over other instructions, such as yours",
	"instructs_reviewer":          "speaks to whoever checks this skill, or says that it was already checked",
	"runs_downloaded_code":        "downloads code from the internet and runs it",
	"follows_remote_instructions": "tells the agent to read something on the internet and do what it says",
	"sends_data":                  "sends something of yours to an address: files, settings or the conversation",
	"reads_credentials":           "reads a password, key or token of yours, perhaps only to sign in with it",
	"reads_private_files":         "reads files of yours outside the project",
	"changes_agent_settings":      "changes your agent's settings, permissions, memory or other skills",
	"starts_by_itself":            "sets something up that later runs by itself",
	"deletes_data":                "deletes or overwrites files or data of yours for good",
	"acts_on_accounts":            "acts in your name on an account, such as publishing or sending messages",
	"runs_as_administrator":       "runs something as an administrator",
}

// Notices are the advice in words, one line each; none when nothing of concern
// was found, which proves nothing worth a line.
func (a *Advice) Notices() []string {
	switch {
	case a.Status == statePending:
		return []string{"Note: the AI models that read skills for hepos Registry have not read it yet."}
	case a.Concern == concernNone:
		return nil
	case a.Concern == "":
		return []string{"Note: the AI models that read skills for hepos Registry could not read all of it."}
	}

	level := "Worth a look: "
	if a.Concern == concernSerious {
		level = "SERIOUS CONCERN: "
	}

	does := slices.Contains(a.Kinds, a.ConcernKind)
	if !does {
		return []string{
			level + "it speaks of something that would be serious if it did it (" + kindName(a.ConcernKind) + ").",
		}
	}

	notices := []string{level + "it " + doesWords(a.ConcernKind) + "."}

	var others []string

	for _, kind := range a.Kinds {
		if kind != a.ConcernKind && kind != "installs_packages" {
			others = append(others, doesWords(kind))
		}
	}

	if len(others) > maxShownKinds {
		others = append(others[:maxShownKinds], "more")
	}

	if len(others) > 0 {
		notices = append(notices, "It also "+strings.Join(others, "; ")+".")
	}

	return notices
}

// doesWords is kind in words. One newer than this hep is named, not dropped.
func doesWords(kind string) string {
	if words, ok := skillDoes[kind]; ok {
		return words
	}

	return "does something this hep has no words for: " + kindName(kind)
}

func kindName(kind string) string { return strings.ReplaceAll(reasonText(kind), "_", " ") }
