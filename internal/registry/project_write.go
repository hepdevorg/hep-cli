package registry

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const maxProjectLock = 1 << 20

type projectInstall struct {
	destination, canonical, lockName string
	files                            []bundleFile
	original, lockBody               []byte
	originalInfo                     fs.FileInfo
	installed                        bool
}

func (p *projectInstall) apply(root *os.Root, dir string) (err error) {
	stage, err := makeProjectStage(root, ".")
	if err != nil {
		return err
	}

	defer func() { err = errors.Join(err, projectIO("remove the staging directory", root.RemoveAll(stage))) }()

	mode := fs.FileMode(0o644)
	if p.originalInfo != nil {
		mode = p.originalInfo.Mode().Perm()
	}

	stagedLock := stage + "/lock"
	if err = writeProjectFile(root, stagedLock, p.lockBody, mode); err != nil {
		return err
	}

	if p.originalInfo != nil {
		if err = p.backUpLock(dir); err != nil {
			return err
		}
	}

	rollback, err := p.publishArtifact(root)
	if err != nil {
		return err
	}

	if err = p.publishLock(root, stagedLock); err != nil {
		return errors.Join(err, rollback())
	}

	return nil
}

func (p *projectInstall) backUpLock(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return projectIO("open hep's backup directory", err)
	}

	defer root.Close() //nolint:errcheck // Directory handle only.

	const backups = "native-registry-backups"
	if err = root.Mkdir(backups, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return projectIO("create the Registry lock backup directory", err)
	}

	info, err := root.Lstat(backups)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return projectConflict("hep's Registry backup directory must be a private directory, not a symlink")
	}

	return writeProjectFile(root, backups+"/"+p.lockName+"-"+rand.Text(), p.original, 0o600)
}

func (p *projectInstall) publishLock(root *os.Root, stagedLock string) error {
	if p.originalInfo == nil {
		return projectIO("publish the new project lock", root.Link(stagedLock, p.lockName))
	}

	body, info, err := readProjectFile(root, p.lockName, maxProjectLock)
	if err != nil {
		return err
	}

	if info == nil || !os.SameFile(info, p.originalInfo) || info.Mode() != p.originalInfo.Mode() ||
		!bytes.Equal(body, p.original) {
		return projectConflict("the project lock changed during the install")
	}

	return projectIO("publish the project lock", root.Rename(stagedLock, p.lockName))
}

func (p *projectInstall) publishArtifact(root *os.Root) (rollback func() error, err error) {
	dir := path.Dir(p.destination)
	if err = makeProjectDirs(root, dir); err != nil {
		return nil, err
	}

	parent := dir
	if p.canonical != "" {
		parent = path.Dir(p.canonical)
		if err = makeProjectDirs(root, parent); err != nil {
			return nil, err
		}
	}

	stage, err := makeProjectStage(root, parent)
	if err != nil {
		return nil, err
	}

	defer func() {
		cleanup := projectIO("remove the artifact staging directory", root.RemoveAll(stage))
		if cleanup != nil && rollback != nil {
			cleanup = errors.Join(cleanup, rollback())
		}

		err = errors.Join(err, cleanup)
	}()

	if p.canonical == "" {
		return p.publishAgent(root, stage)
	}

	return p.publishSkill(root, stage)
}

func (p *projectInstall) publishAgent(root *os.Root, stage string) (func() error, error) {
	staged := stage + "/agent"
	if err := writeProjectFile(root, staged, p.files[0].data, 0o644); err != nil {
		return nil, err
	}

	if err := root.Link(staged, p.destination); err != nil {
		return nil, projectIO("publish the agent without overwriting existing data", err)
	}

	return func() error {
		if !projectFileMatches(root, p.destination, p.files[0].data, 0o644) {
			return projectConflict("newly published agent changed before its lock could be written")
		}

		return projectIO("roll back the new agent", root.Remove(p.destination))
	}, nil
}

func (p *projectInstall) publishSkill(root *os.Root, stage string) (func() error, error) {
	staged := stage + "/skill"
	if err := root.Mkdir(staged, 0o755); err != nil {
		return nil, projectIO("stage the skill directory", err)
	}

	for _, file := range p.files {
		dest := staged + "/" + file.Path
		if err := root.MkdirAll(path.Dir(dest), 0o755); err != nil {
			return nil, projectIO("stage the skill's directories", err)
		}

		if err := writeProjectFile(root, dest, file.data, file.mode); err != nil {
			return nil, err
		}
	}

	if err := publishDirectory(root, staged, p.canonical); err != nil {
		return nil, projectIO("publish the skill without overwriting existing data", err)
	}

	link := "../../" + p.canonical
	if err := root.Symlink(link, p.destination); err != nil {
		return nil, errors.Join(projectIO("link the Claude Code skill without overwriting existing data", err),
			p.removeSkillFiles(root))
	}

	return func() error {
		if found, err := root.Readlink(p.destination); err != nil || found != link {
			return projectConflict("newly published skill link changed before its lock could be written")
		}

		return errors.Join(projectIO("roll back the link", root.Remove(p.destination)), p.removeSkillFiles(root))
	}, nil
}

// Remove only verified files and the empty directories we created. A concurrent
// edit or an extra file remains intact, even on rollback.
func (p *projectInstall) removeSkillFiles(root *os.Root) error {
	if err := checkProjectDirs(root, p.canonical); err != nil {
		return err
	}

	var err error

	for _, file := range p.files {
		rel := p.canonical + "/" + file.Path
		if checkProjectDirs(root, path.Dir(rel)) != nil || !projectFileMatches(root, rel, file.data, file.mode) {
			continue
		}

		err = errors.Join(err, projectIO("roll back a newly staged skill file", root.Remove(rel)))
	}

	for _, file := range p.files {
		for dir := path.Dir(p.canonical + "/" + file.Path); dir != p.canonical; dir = path.Dir(dir) {
			if root.Remove(dir) != nil {
				break
			}
		}
	}

	return errors.Join(err, projectIO("roll back the new skill directory", root.Remove(p.canonical)))
}

func makeProjectStage(root *os.Root, parent string) (string, error) {
	name := path.Join(parent, ".hep-registry-"+rand.Text())

	return name, projectIO("create a private staging directory", root.Mkdir(name, 0o700))
}

func readProjectFile(root *os.Root, name string, limit int) ([]byte, fs.FileInfo, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}

	if err != nil {
		return nil, nil, projectIO("inspect a project file", err)
	}

	if !info.Mode().IsRegular() || info.Size() > int64(limit) {
		return nil, nil, projectConflict("a project file is not regular or is too large")
	}

	file, err := root.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, projectIO("open a project file", err)
	}

	defer file.Close() //nolint:errcheck // Read-only file.

	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, nil, projectConflict("a project file changed while it was opened")
	}

	body, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil || len(body) > limit {
		return nil, nil, projectConflict("could not read a bounded project file")
	}

	return body, info, nil
}

func projectFileMatches(root *os.Root, name string, want []byte, mode fs.FileMode) bool {
	body, info, err := readProjectFile(root, name, len(want))

	return err == nil && info != nil && info.Mode() == mode && bytes.Equal(want, body)
}

func writeProjectFile(root *os.Root, name string, body []byte, mode fs.FileMode) error {
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return projectIO("create a new project file", err)
	}

	if err = file.Chmod(mode); err == nil {
		_, err = file.Write(body)
	}

	if err == nil {
		err = file.Sync()
	}

	return projectIO("write a project file", errors.Join(err, file.Close()))
}

func refuseExistingProjectPath(root *os.Root, name string) error {
	if err := checkProjectDirs(root, path.Dir(name)); err != nil {
		return err
	}

	_, err := root.Lstat(name)
	if err == nil {
		return projectConflict("the install path exists; refusing to replace an unowned file or directory")
	}

	if !errors.Is(err, fs.ErrNotExist) {
		return projectIO("inspect the install path", err)
	}

	return nil
}

func makeProjectDirs(root *os.Root, dir string) error { return projectDirs(root, true, dir) }

func checkProjectDirs(root *os.Root, dirs ...string) error { return projectDirs(root, false, dirs...) }

func projectDirs(root *os.Root, create bool, dirs ...string) error {
	for _, dir := range dirs {
		current := "."

		for component := range strings.SplitSeq(dir, "/") {
			current = path.Join(current, component)
			info, err := root.Lstat(current)

			if errors.Is(err, fs.ErrNotExist) {
				if !create {
					break
				}

				if err = root.Mkdir(current, 0o755); err == nil {
					continue
				}

				if !errors.Is(err, fs.ErrExist) {
					return projectIO("create a project directory", err)
				}

				info, err = root.Lstat(current)
			}

			if err != nil {
				return projectIO("inspect a project directory", err)
			}

			if !info.IsDir() {
				return projectConflict("a project path component is not a directory or is a symlink")
			}
		}
	}

	return nil
}

func projectConflict(what string) error { return exit.New(exit.Conflict, "Registry install: "+what) }

// Keep filesystem-supplied path components out of CLI errors.
func projectIO(what string, err error) error {
	if err == nil {
		return nil
	}

	switch {
	case errors.Is(err, fs.ErrExist):
		return projectConflict(what + ": path already exists")
	case errors.Is(err, fs.ErrPermission):
		return exit.New(exit.Failure, "Registry install: "+what+": permission denied")
	default:
		return exit.New(exit.Failure, "Registry install: could not "+what)
	}
}
