package cli

import (
	"errors"
	"net/http"
	"os"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// errBrainIfMatch refuses an --if-match value that is not an entry tag. The
// tag is opaque: today's '"3"' and a newer head are both sent back unchanged.
var errBrainIfMatch = exit.New(exit.Usage, "--if-match takes the ETag or head `hep brain show` printed, "+
	`such as '"3"'`)

// errBrainMoved explains a change refused because the entry moved since its
// author read it. hep never retries it.
func errBrainMoved(target string) error {
	return exit.New(exit.Conflict, target+" changed since you read it: someone saved a newer revision, or "+
		"another entry is at that path now. Nothing was saved. Look at it with `hep brain show "+target+
		" --revisions`, then make your change again from its new ETag.")
}

// brainChangeError explains Brain's refusals of a change to target in plain
// words: which revision it needs, what changed and where to look, and that
// nothing was saved. Other refusals keep brainError's words.
func brainChangeError(err error, envName, target string) error {
	problem, ok := errors.AsType[*brainclient.Problem](err)

	switch {
	case !ok:
	case problem.Code == "revision_required":
		return exit.New(exit.Conflict, "Brain needs to know which revision of "+target+" you read before "+
			"changing it, and nothing was saved. Read it with `hep brain show "+target+"`, then pass its ETag "+
			"with --if-match.")
	case problem.Code == "stale_revision":
		return errBrainMoved(target)
	case problem.Code == "exists" || problem.Status == http.StatusPreconditionFailed:
		return exit.New(exit.Conflict, "An entry is already at "+target+", and nothing was saved: without "+
			"--if-match, write only creates. To replace it, read it with `hep brain show "+target+
			"` and pass its ETag with --if-match.")
	}

	return brainError(err, envName)
}

// keepBrainDraft saves an edit Brain refused, so the person's work survives
// the refusal, and says where it is.
func keepBrainDraft(refusal error, draft []byte) error {
	file, err := os.CreateTemp("", "hep-brain-draft-*.md")
	if err != nil {
		return exit.New(exit.CodeOf(refusal), refusal.Error()+" hep couldn't keep your edited draft.")
	}

	_, writeErr := file.Write(draft)
	if closeErr := file.Close(); writeErr != nil || closeErr != nil {
		return exit.New(exit.CodeOf(refusal), refusal.Error()+" hep couldn't keep your edited draft.")
	}

	return exit.New(exit.CodeOf(refusal), refusal.Error()+" Your edited draft is in "+file.Name()+".")
}
