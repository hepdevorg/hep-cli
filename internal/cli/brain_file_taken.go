package cli

import (
	"strings"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// brainFileOwners are the entries a refusal says have one file name.
type brainFileOwners struct {
	owned, planned []string
	unreadable     bool
}

// errBrainFileTaken explains a `file_taken` refusal: each file belongs to one
// entry. It names the files and the entries that have them, from fields hep
// checked, never Brain's text. exported is a render (sync) rather than a write.
func errBrainFileTaken(files []brainclient.TakenFile, exported bool) error {
	var (
		order   []string
		company bool
	)

	owners := make(map[string]*brainFileOwners, len(files))

	for _, file := range files {
		if !brainclient.ValidContributionPath(file.Path) {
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
			owner.unreadable = true
		case file.Planned:
			owner.planned = append(owner.planned, file.Entry)
		default:
			owner.owned = append(owner.owned, file.Entry)
			company = company || strings.HasPrefix(file.Entry, "/company/")
		}
	}

	var message strings.Builder

	for i, name := range order {
		if i > 0 {
			message.WriteString("; ")
		}

		owner := owners[name]
		message.WriteString(name)

		switch {
		case len(owner.owned) == 2:
			message.WriteString(" belongs to both " + owner.owned[0] + " and " + owner.owned[1])
		case len(owner.owned) > 0:
			message.WriteString(" belongs to " + strings.Join(owner.owned, ", "))
		case len(owner.planned) > 0:
			message.WriteString(" is planned by a pending change to " + strings.Join(owner.planned, ", "))
		default:
			message.WriteString(" belongs to an entry you can't read")
		}
	}

	if message.Len() == 0 {
		message.WriteString("A file this names belongs to another entry")
	}

	if exported {
		message.WriteString(". Nothing was exported. Revise one of them to use another name.")

		return exit.New(exit.Conflict, message.String())
	}

	message.WriteString(". Nothing was saved. Revise the entry that has the file, or give yours another name.")

	if company {
		message.WriteString(" A company file reaches every project, so a project can't use its name.")
	}

	return exit.New(exit.Conflict, message.String())
}
