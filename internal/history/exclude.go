package history

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Excluded are the directories and sessions the person left out.
type Excluded struct {
	Projects []string `json:"projects"`
	Sessions []string `json:"sessions"`
}

// ErrUnclear is a directory whose place can't be told: whether it is in a
// project that is left out is unknown, and nobody may claim either.
var ErrUnclear = exit.New(
	exit.Blocked,
	"hep can't tell where that directory leads: it has a link that is broken or goes "+
		"in a circle, or needs a permission; name the directory the link leads to",
)

// LeavesOut is the one answer to whether what happens in directory, by the name
// a session records, is left out: that name, or where it leads today, is in a
// project of e or in where that leads. All others that decide ask it.
func (e *Excluded) LeavesOut(directory string) (bool, error) {
	if len(e.Projects) == 0 {
		return false, nil
	}

	directory = filepath.Clean(directory)
	inProject := func(name string) bool {
		return slices.ContainsFunc(e.Projects, func(project string) bool {
			if within(name, project) {
				return true
			}

			// Where a project led when it was left out is on the list too, so
			// one that leads nowhere clear today is still that.
			target, _, err := follow(project)

			return err == nil && within(name, target)
		})
	}

	if inProject(directory) {
		return true, nil
	}

	target, _, err := follow(directory)
	if err != nil {
		return false, err
	}

	return inProject(target), nil
}

// LeavesOutEvery reports whether each of a directory's names is left out. Only
// then is no session there read, whichever name it records.
func (e *Excluded) LeavesOutEvery(names []string) (bool, error) {
	for _, name := range names {
		if out, err := e.LeavesOut(name); err != nil || !out {
			return false, err
		}
	}

	return true, nil
}

// LeavesOutSession reports whether a session is left out: by its ID, or by any
// directory it works in. It is ErrUnclear when none is and one can't be told.
func (e *Excluded) LeavesOutSession(s Session) (bool, error) {
	if slices.Contains(e.Sessions, s.ID) {
		return true, nil
	}

	var unclear error

	for _, directory := range s.Directories {
		out, err := e.LeavesOut(directory)
		if out {
			return true, nil
		}

		unclear = errors.Join(unclear, err)
	}

	if unclear != nil {
		return false, ErrUnclear
	}

	return false, nil
}

// Names are the names sessions can record for the directory path: its own and,
// when that is another, where it leads. It is ErrUnclear when a link on the way
// is broken.
func Names(path string) ([]string, error) {
	path = filepath.Clean(path)

	target, broken, err := follow(path)
	if err != nil || broken {
		return nil, ErrUnclear
	}

	if target == path {
		return []string{path}, nil
	}

	return []string{path, target}, nil
}

// maxLinks is how many links a path may go through, as in Linux.
const maxLinks = 40

// follow is where path leads through every link on its way. What does not exist
// stays as it is named: a session's directory can be deleted since, and is still
// where it was. broken is whether a link on the way leads to nothing.
func follow(path string) (target string, broken bool, err error) {
	const separator = string(filepath.Separator)

	links := 0
	target = separator
	rest := strings.Split(filepath.Clean(path), separator)

	for len(rest) > 0 {
		next := rest[0]
		rest = rest[1:]

		switch next {
		case "", ".":
			continue
		case "..":
			target = filepath.Dir(target)

			continue
		}

		next = filepath.Join(target, next)

		info, err := os.Lstat(next)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			target = next

			continue
		}

		if err != nil {
			return "", false, ErrUnclear
		}

		if info.Mode()&fs.ModeSymlink == 0 {
			target = next

			continue
		}

		link, err := os.Readlink(next)
		if links++; err != nil || links > maxLinks {
			return "", false, ErrUnclear
		}

		if _, err = os.Stat(next); errors.Is(err, fs.ErrNotExist) {
			broken = true
		}

		if filepath.IsAbs(link) {
			target = separator
		}

		rest = append(strings.Split(link, separator), rest...)
	}

	return target, broken, nil
}

// within reports whether directory is project or below it.
func within(directory, project string) bool {
	return directory == project || strings.HasPrefix(directory, strings.TrimSuffix(project, "/")+"/")
}
