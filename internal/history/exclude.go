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

// Disk is what tells where a directory is, and whether two names are one.
type Disk interface {
	Stat(name string) (fs.FileInfo, error)
	Lstat(name string) (fs.FileInfo, error)
	Readlink(name string) (string, error)
	ReadDir(name string) ([]fs.DirEntry, error)
}

// OSDisk is the computer's own.
type OSDisk struct{}

// Stat is os.Stat.
func (OSDisk) Stat(name string) (fs.FileInfo, error) { return os.Stat(name) }

// Lstat is os.Lstat.
func (OSDisk) Lstat(name string) (fs.FileInfo, error) { return os.Lstat(name) }

// Readlink is os.Readlink.
func (OSDisk) Readlink(name string) (string, error) { return os.Readlink(name) }

// ReadDir is os.ReadDir.
func (OSDisk) ReadDir(name string) ([]fs.DirEntry, error) { return os.ReadDir(name) }

// Excluded are the directories and sessions the person left out.
type Excluded struct {
	Projects []string `json:"projects"`
	Sessions []string `json:"sessions"`

	Disk Disk `json:"-"`

	// led are the first len(led) projects, each looked up once.
	led []led
	// told is what was found of a directory: many sessions share one.
	told map[string]verdict
}

type verdict struct {
	out   bool
	alias alias
	err   error
}

// led is where a project leads today: its names, and the last directory on its
// way that exists, with the rest.
type led struct {
	names []string
	info  fs.FileInfo
	rest  string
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
// project of e or in where that leads. Directories are compared by name, for those
// that are gone, and by identity, for a disk that ignores case or how an accent is
// written. All others that decide ask this.
func (e *Excluded) LeavesOut(directory string) (bool, error) {
	out, _, err := e.leavesOut(directory)

	return out, err
}

// leavesOut is LeavesOut, looked up once for each directory. When only the disk
// could tell that directory is in a project, other is the project's name as
// directory has it.
func (e *Excluded) leavesOut(directory string) (out bool, other alias, err error) {
	if len(e.Projects) == 0 {
		return false, alias{}, nil
	}

	if len(e.led) < len(e.Projects) {
		e.lookUp()
	}

	v, ok := e.told[directory]
	if !ok {
		v.out, v.alias, v.err = e.tell(filepath.Clean(directory))
		e.told[directory] = v
	}

	return v.out, v.alias, v.err
}

// alias is another name for the project of.
type alias struct{ name, of string }

// lookUp finds where the projects lead.
func (e *Excluded) lookUp() {
	e.told = map[string]verdict{}

	for _, project := range e.Projects[len(e.led):] {
		p := led{names: []string{project}}

		// Where a project led when it was left out is on the list too, so one
		// that leads nowhere clear today is still that.
		if target, _, err := follow(e.Disk, project); err == nil {
			p.names = append(p.names, target)
		}

		for above := project; p.info == nil; above = filepath.Dir(above) {
			info, err := e.Disk.Stat(above)
			if err == nil {
				p.info, p.rest = info, strings.TrimPrefix(project, above)
			} else if above == filepath.Dir(above) {
				break
			}
		}

		e.led = append(e.led, p)
	}
}

// tell is leavesOut for a directory that was not looked up yet.
func (e *Excluded) tell(directory string) (out bool, other alias, err error) {
	named := func(name string) bool {
		return slices.ContainsFunc(e.led, func(p led) bool {
			return slices.ContainsFunc(p.names, func(project string) bool { return within(name, project) })
		})
	}

	if named(directory) {
		return true, alias{}, nil
	}

	target, _, err := follow(e.Disk, directory)
	if err != nil {
		return false, alias{}, err
	}

	if named(target) {
		return true, alias{}, nil
	}

	for _, name := range slices.Compact([]string{directory, target}) {
		if other = e.alias(name); other.name != "" {
			return true, other, nil
		}
	}

	return false, alias{}, nil
}

// alias is the name that directory has for a project it is in, by the identity of
// a directory on its way; "" when it is in none. What does not exist has no
// identity, and is compared by name.
func (e *Excluded) alias(directory string) alias {
	for above := directory; ; above = filepath.Dir(above) {
		if info, err := e.Disk.Stat(above); err == nil {
			rest := filepath.Join("/", strings.TrimPrefix(directory, above))

			for _, p := range e.led {
				if p.info != nil && os.SameFile(p.info, info) && within(rest, filepath.Join("/", p.rest)) {
					return alias{filepath.Join(above, p.rest), p.names[0]}
				}
			}
		}

		if above == filepath.Dir(above) {
			return alias{}
		}
	}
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
	out, _, err := e.leavesOutSession(s)

	return out, err
}

func (e *Excluded) leavesOutSession(s Session) (out bool, other alias, err error) {
	if slices.Contains(e.Sessions, s.ID) {
		return true, alias{}, nil
	}

	for _, directory := range s.Directories {
		out, other, e := e.leavesOut(directory)
		if out {
			return true, other, nil
		}

		err = errors.Join(err, e)
	}

	if err != nil {
		return false, alias{}, ErrUnclear
	}

	return false, alias{}, nil
}

// leavesOut is e.LeavesOutSession. A name for a project that only the disk could
// tell is recorded: it still counts when the directory is deleted.
func (s *Store) leavesOut(e *Excluded, session Session) (bool, error) {
	out, other, err := e.leavesOutSession(session)
	if err != nil || other.name == "" {
		return out, err
	}

	e.Projects = append(e.Projects, other.name)

	return out, s.run("INSERT OR IGNORE INTO excluded VALUES('alias',?,?)", nil, other.name, other.of)
}

// Names are the names sessions can record for the directory path, as the disk
// spells them: its own and, when that is another, where it leads. It is
// ErrUnclear when a link on the way is broken.
func Names(disk Disk, path string) ([]string, error) {
	target, broken, err := follow(disk, path)
	if err != nil || broken {
		return nil, ErrUnclear
	}

	return slices.Compact([]string{spelled(disk, filepath.Clean(path)), spelled(disk, target)}), nil
}

// spelled is path with each part as its directory lists it.
func spelled(disk Disk, path string) string {
	above := filepath.Dir(path)
	if above == path {
		return path
	}

	above = spelled(disk, above)
	path = filepath.Join(above, filepath.Base(path))

	info, err := disk.Lstat(path)
	if err != nil {
		return path // it does not exist
	}

	// Without permission to list, the name is what it was called.
	entries, _ := disk.ReadDir(above) //nolint:errcheck // As above.
	if slices.ContainsFunc(entries, func(entry fs.DirEntry) bool { return entry.Name() == filepath.Base(path) }) {
		return path
	}

	for _, entry := range entries {
		if other, err := entry.Info(); err == nil && os.SameFile(info, other) {
			return filepath.Join(above, entry.Name())
		}
	}

	return path
}

// maxLinks is how many links a path may go through, as in Linux.
const maxLinks = 40

// follow is where path leads through every link on its way. What does not exist
// stays as it is named: a session's directory can be deleted since, and is still
// where it was. broken is whether a link on the way leads to nothing.
func follow(disk Disk, path string) (target string, broken bool, err error) {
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

		info, err := disk.Lstat(next)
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

		link, err := disk.Readlink(next)
		if links++; err != nil || links > maxLinks {
			return "", false, ErrUnclear
		}

		if _, err = disk.Stat(next); errors.Is(err, fs.ErrNotExist) {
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
