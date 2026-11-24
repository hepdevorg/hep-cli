package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// readFile reads path; a missing file is (nil, false, nil). Through a
// symlink it reads the link's target, which is also what writeFile writes, so
// dotfiles managed as symlinks stay symlinks.
func readFile(path string) (content []byte, exists bool, mode fs.FileMode, err error) {
	target, err := resolve(path)
	if err != nil {
		return nil, false, 0, err
	}

	info, err := os.Stat(target)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, 0, nil
	}

	if err != nil {
		return nil, false, 0, err
	}

	if !info.Mode().IsRegular() {
		return nil, false, 0, fmt.Errorf("%s is not a regular file", path)
	}

	content, err = os.ReadFile(target) //nolint:gosec // G304: a harness configuration file the person chose to change.
	if err != nil {
		return nil, false, 0, err
	}

	return content, true, info.Mode().Perm(), nil
}

// resolve follows the symlinks in path. A missing file resolves through its
// directory, so two paths that alias one directory resolve alike; a dangling
// symlink is an error.
func resolve(path string) (string, error) {
	target, err := filepath.EvalSymlinks(path)
	if !errors.Is(err, fs.ErrNotExist) {
		return target, err
	}

	if _, lerr := os.Lstat(path); lerr == nil {
		return "", fmt.Errorf("%s is a dangling symlink", path)
	}

	dir := filepath.Dir(path)
	if dir == path {
		return path, nil
	}

	parent, err := resolve(dir)
	if err != nil {
		return "", err
	}

	return filepath.Join(parent, filepath.Base(path)), nil
}

// fileID is which file a path names: its resolved target and, when it
// exists, the target's file info.
type fileID struct {
	info   fs.FileInfo
	target string
}

// same reports whether a and b are one file with one mode.
func (a fileID) same(b fileID) bool {
	if a.target != b.target || (a.info == nil) != (b.info == nil) {
		return false
	}

	return a.info == nil || (os.SameFile(a.info, b.info) && a.info.Mode() == b.info.Mode())
}

func identify(path string) (fileID, error) {
	target, err := resolve(path)
	if err != nil {
		return fileID{}, err
	}

	info, err := os.Stat(target)
	if errors.Is(err, fs.ErrNotExist) {
		return fileID{target: target}, nil
	}

	return fileID{target: target, info: info}, err
}

// syncDir makes the entries of dir (a rename, a new or removed file)
// durable; tests replace it to fail.
var syncDir = syncDirectory

// errNotDurable is a change that landed but may not survive a crash: its
// directory could not be synced.
var errNotDurable = errors.New("the change was written, but syncing its directory failed")

func syncDirectory(dir string) (resultErr error) {
	file, err := os.Open(dir) //nolint:gosec // G304: the directory of a file hep just changed.
	if err != nil {
		return err
	}

	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()

	return file.Sync()
}

// syncNearest syncs dir, or when it is gone (pruned) the nearest directory
// above it that exists, which records its removal.
func syncNearest(dir string) error {
	for {
		info, err := os.Lstat(dir)
		if err == nil && info.IsDir() {
			return syncDir(dir)
		}

		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return syncDir(dir)
		}

		dir = parent
	}
}

// notDurable marks a failed sync after a change landed.
func notDurable(err error) error {
	if err == nil {
		return nil
	}

	return errors.Join(errNotDurable, err)
}

// removeFile removes path durably; a missing file is fine.
func removeFile(path string) error {
	if err := os.Remove(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}

		return err
	}

	return notDurable(syncDir(filepath.Dir(path)))
}

// privateFileError refuses a credential file hep keeps that is not a
// regular mode-0600 file owned by this user in a private directory owned by
// this user (a missing file is fine).
func privateFileError(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return err
	}

	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || !ownedByMe(info) ||
		!dir.IsDir() || dir.Mode().Perm()&0o077 != 0 || !ownedByMe(dir) {
		return exit.New(exit.Blocked, path+" must be a regular mode-0600 file owned by you (not a symlink) "+
			"in a mode-0700 directory owned by you; fix or remove it and re-run")
	}

	return nil
}

// writeFile atomically replaces path (through a symlink: its target) with
// content: a temporary file in the same directory, fsync, then rename. The
// file keeps mode.
func writeFile(path string, content []byte, mode fs.FileMode) (resultErr error) {
	target, err := resolve(path)
	if err != nil {
		return err
	}

	file, err := os.CreateTemp(filepath.Dir(target), "."+filepath.Base(target)+".hep-*")
	if err != nil {
		return err
	}

	temp := file.Name()

	defer func() {
		if e := os.Remove(temp); e != nil && !errors.Is(e, fs.ErrNotExist) {
			resultErr = errors.Join(resultErr, e)
		}
	}()

	if err = file.Chmod(mode); err == nil {
		_, err = file.Write(content)
	}

	if err == nil {
		err = file.Sync()
	}

	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}

	if err = os.Rename(temp, target); err != nil {
		return err
	}

	return notDurable(syncDir(filepath.Dir(target)))
}

// missingDirs lists the directories makeDirs(dir) would create, outermost
// first.
func missingDirs(dir string) ([]string, error) {
	var missing []string

	for current := dir; ; current = filepath.Dir(current) {
		if _, err := os.Lstat(current); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}

		missing = append(missing, current)

		if filepath.Dir(current) == current {
			break
		}
	}

	slices.Reverse(missing)

	return missing, nil
}

// makeDirs creates dir and its missing parents with mode 0700 (they may hold
// a harness's credentials) and returns the directories it created, deepest
// last.
func makeDirs(dir string) ([]string, error) {
	missing, err := missingDirs(dir)
	if err != nil {
		return nil, err
	}

	for i, path := range missing {
		if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return missing[:i], err
		}

		if err := syncDir(filepath.Dir(path)); err != nil {
			return missing[:i+1], err
		}
	}

	return missing, nil
}

// backupName is a free name for a backup of path taken at now.
func backupName(path string, now time.Time) (string, error) {
	base := path + ".hep-backup-" + now.UTC().Format("20060102T150405Z")
	name := base

	for n := 2; ; n++ {
		if _, err := os.Lstat(name); errors.Is(err, fs.ErrNotExist) {
			return name, nil
		} else if err != nil {
			return "", err
		}

		name = base + "-" + strconv.Itoa(n)
	}
}

// errBackupChanged is a backup that is no longer what hep backed up.
var errBackupChanged = errors.New("the backup changed since hep took it")

// readBackup reads the backup hep took at path: never through a symlink,
// only a regular file, and only while it has the bytes hep backed up (hash).
// A missing backup is (nil, nil, nil); any other mismatch is
// errBackupChanged.
func readBackup(path, hash string) (content []byte, info fs.FileInfo, resultErr error) {
	//nolint:gosec // G304: the backup hep recorded, opened without following symlinks.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}

	if errors.Is(err, syscall.ELOOP) {
		return nil, nil, errBackupChanged
	}

	if err != nil {
		return nil, nil, err
	}

	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()

	if info, err = file.Stat(); err != nil {
		return nil, nil, err
	}

	if !info.Mode().IsRegular() {
		return nil, nil, errBackupChanged
	}

	if content, err = io.ReadAll(file); err != nil {
		return nil, nil, err
	}

	if hash == "" || digest(content) != hash {
		return nil, nil, errBackupChanged
	}

	return content, info, nil
}

// writeBackup durably creates the new file path (never replacing one) with
// content.
func writeBackup(path string, content []byte, mode fs.FileMode) (resultErr error) {
	//nolint:gosec // G304: a new file next to the harness file it backs up.
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}

	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, os.Remove(path))
		}
	}()

	if _, err = file.Write(content); err == nil {
		err = file.Sync()
	}

	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}

	return syncDir(filepath.Dir(path))
}

// removeEmptyDirs removes dirs (deepest last, as makeDirs returns them) that
// are empty, deepest first.
func removeEmptyDirs(dirs []string) {
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Remove(dirs[i]); err != nil {
			return
		}
	}
}

func digest(content []byte) string {
	sum := sha256.Sum256(content)

	return hex.EncodeToString(sum[:])
}
