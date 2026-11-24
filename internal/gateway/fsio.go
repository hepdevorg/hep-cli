package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"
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

// resolve follows the symlinks in path (a missing file resolves to itself;
// a dangling symlink is an error).
func resolve(path string) (string, error) {
	target, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		if _, lerr := os.Lstat(path); lerr == nil {
			return "", fmt.Errorf("%s is a dangling symlink", path)
		}

		return path, nil
	}

	return target, err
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

	return os.Rename(temp, target)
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

// writeBackup creates the new file path (never replacing one) with content.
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

	return errors.Join(err, file.Close())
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
