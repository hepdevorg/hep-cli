package cli

import (
	"fmt"
	"strings"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// brainFileOwners are the entries a refusal says have one file name.
type brainFileOwners struct {
	owned, planned []string
}

// errBrainFileTaken explains a `file_taken` refusal: each file belongs to one
// entry. It names the files and the entries Brain says have them, from fields
// hep checked, never Brain's text. A file without an entry is only called
// taken: it may be reserved, or its owner one the caller can't read. unlisted
// counts files Brain named that aren't shown. A refused render (sync) is
// blocked (exit 6), not out of date; a refused write is a conflict (exit 4).
func errBrainFileTaken(files []brainclient.TakenFile, unlisted int, exported bool) error {
	var (
		order          []string
		company, named bool
	)

	owners := make(map[string]*brainFileOwners, len(files))

	for _, file := range files {
		if !brainclient.ValidContributionPath(file.Path) {
			unlisted++

			continue
		}

		owner := owners[file.Path]
		if owner == nil {
			owner = &brainFileOwners{}
			owners[file.Path] = owner
			order = append(order, file.Path)
		}

		switch {
		case !brainclient.ValidPath(file.Entry):
		case file.Planned:
			owner.planned = append(owner.planned, file.Entry)
			named = true
		default:
			owner.owned = append(owner.owned, file.Entry)
			named = true
			company = company || strings.HasPrefix(file.Entry, "/company/")
		}
	}

	var message strings.Builder

	for _, name := range order {
		owner := owners[name]

		switch {
		case len(owner.owned) == 2:
			message.WriteString(name + " belongs to both " + owner.owned[0] + " and " + owner.owned[1] + ". ")
		case len(owner.owned) > 0:
			message.WriteString(name + " belongs to " + strings.Join(owner.owned, ", ") + ". ")
		case len(owner.planned) > 0:
			message.WriteString(name + " is planned by a pending change to " + strings.Join(owner.planned, ", ") + ". ")
		default:
			message.WriteString("The file name " + name + " is taken. ")
		}
	}

	switch {
	case unlisted > 0 && message.Len() == 0:
		fmt.Fprintf(&message, "%d file names are taken. ", unlisted)
	case unlisted == 1:
		message.WriteString("1 more file name is taken. ")
	case unlisted > 1:
		fmt.Fprintf(&message, "%d more file names are taken. ", unlisted)
	case message.Len() == 0:
		message.WriteString("A file name is taken. ")
	}

	switch {
	case exported && named:
		message.WriteString("Nothing was exported. Revise one of the entries to use another name.")

		return exit.New(exit.Blocked, message.String())
	case exported:
		message.WriteString("Nothing was exported. Give the file another name.")

		return exit.New(exit.Blocked, message.String())
	case named:
		message.WriteString("Nothing was saved. Revise the entry that has the file, or give yours another name.")
	default:
		message.WriteString("Nothing was saved. Give yours another name.")
	}

	if company {
		message.WriteString(" A company file reaches every project, so a project can't use its name.")
	}

	return exit.New(exit.Conflict, message.String())
}
