package cli

import (
	"errors"
	"fmt"
	"net/http"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// errBrainIfMatch refuses an --if-match value that is not an entry tag. The
// tag is opaque: today's '"3"' and a newer head are both sent back unchanged.
var errBrainIfMatch = exit.New(exit.Usage, "--if-match takes the ETag or head `hep brain show` printed, "+
	`such as '"3"'`)

// brainChange is a change to one entry, as Brain's refusals of it are
// explained: the command, the path or ID it was given, and whether it sent
// the tag of the revision its author read.
type brainChange struct {
	action, target string
	tagged         bool
}

// errBrainMoved explains a change refused because the entry is no longer the
// revision its author read. hep never retries it.
func errBrainMoved(target string) error {
	return exit.New(exit.Conflict, target+" changed since you read it: it has a newer revision, it was "+
		"withdrawn, or another entry is at that path now. Nothing was saved. Look at it with `hep brain show "+
		target+" --revisions` (if hep finds nothing, it was withdrawn), then make your change again from its "+
		"new ETag.")
}

// errBrainTagDiffers explains a tag hep compared with the entry's current one
// before sending anything: either the entry changed, or the tag predates a
// Brain update that changed the tag's form.
func errBrainTagDiffers(target string) error {
	return exit.New(exit.Conflict, "The tag you passed doesn't match the current one for "+target+", and "+
		"nothing changed: the entry changed since you read it, or your tag is from before a Brain update. "+
		"Read it again with `hep brain show "+target+"` and use the ETag it prints.")
}

// brainChangeError explains Brain's refusals of a change in plain words: what
// it needs or what changed, where to look, and that nothing was saved. Other
// refusals keep brainError's words.
func brainChangeError(err error, envName string, change brainChange) error {
	problem, ok := errors.AsType[*brainclient.Problem](err)
	if !ok {
		return brainError(err, envName)
	}

	target := change.target

	switch {
	case problem.Code == "withdrawn":
		return errBrainWithdrawn(target, problem.Withdrawn)
	case problem.Code == "revision_required":
		return exit.New(exit.Conflict, "Brain needs to know which revision of "+target+" you read before "+
			"changing it, and nothing was saved. Read it with `hep brain show "+target+"`, then pass its ETag "+
			"with --if-match.")
	case change.tagged && problem.Status == http.StatusBadRequest && problem.Code == "invalid_request":
		// Brain refuses a tag it never gave, such as today's "3" once heads ship.
		return exit.New(exit.Conflict, "Brain didn't recognise the revision tag sent for "+target+": it isn't "+
			"one this Brain gave, perhaps from before an update. Nothing was saved. Read the entry again with "+
			"`hep brain show "+target+"` and use the ETag it prints.")
	case problem.Code == "stale_revision" && change.action == "restore":
		return exit.New(exit.Conflict, target+" couldn't be restored: it isn't retired or a suspended rule, or "+
			"it changed since you read it. Nothing was saved. Look at it with `hep brain show "+target+"`.")
	case problem.Code == "stale_revision", problem.Status == http.StatusPreconditionFailed && change.tagged:
		return errBrainMoved(target)
	case problem.Code == "id_mismatch" && change.tagged:
		return exit.New(exit.Conflict, "Brain refused to save "+target+", and nothing was saved: the document's "+
			"id belongs to another entry. Keep the id `hep brain show "+target+" --raw` shows, or remove it; either way "+
			"this replaces the entry at "+target+".")
	case problem.Code == "id_mismatch":
		return exit.New(exit.Conflict, "Brain refused to save "+target+", and nothing was saved: the document's "+
			"id belongs to another entry. Remove the id from its frontmatter to create a new entry at "+target+".")
	case (problem.Code == "exists" || problem.Status == http.StatusPreconditionFailed) && change.tagged:
		// Writing where an entry was withdrawn, with that entry's id left in.
		return exit.New(exit.Conflict, "Brain refused to save "+target+", and nothing was saved: the document "+
			"still carries the id of the entry that was there. Remove the id from its frontmatter and write "+
			"again with the same --if-match.")
	case problem.Code == "exists" || problem.Status == http.StatusPreconditionFailed:
		return exit.New(exit.Conflict, "Brain refused to create "+target+", and nothing was saved: an entry is "+
			"already there, or the document's id belongs to another entry. Without --if-match, write only "+
			"creates. To replace the entry at "+target+", read it with `hep brain show "+target+"` and pass its "+
			"ETag with --if-match; to save a copy of another entry, remove the id from its frontmatter.")
	}

	return brainError(err, envName)
}

// errBrainWithdrawn explains a create refused because an entry at target was
// withdrawn, and how to create there anyway. Only checked fields are shown.
func errBrainWithdrawn(target string, entry *brainclient.ProblemEntry) error {
	id, about, restore := "<id>", "", ""

	if entry != nil && brainclient.ValidID(entry.ItemID) && brainclient.ValidPath(entry.Path) && entry.Revision > 0 {
		id = entry.ItemID
		about = fmt.Sprintf(" (ID %s, revision %d, %s)", entry.ItemID, entry.Revision, terminalText(entry.State))

		// Restore brings back only a retired entry, not an expired or replaced one.
		if entry.State == "retired" {
			restore = " If its advice still holds, restore it with `hep brain restore " + id + "`."
		}
	}

	return exit.New(exit.Conflict, "An entry at "+target+" was withdrawn, replaced or has expired"+about+", so "+
		"Brain didn't create a new one there. Nothing was saved. Read it with `hep brain show "+id+"`."+restore+
		" To write something new there anyway, run `hep brain write "+target+" --if-match <its ETag>` with no id "+
		"in the document.")
}
