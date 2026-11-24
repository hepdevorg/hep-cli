package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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

// resolve follows symlinks of path's final element (a missing file resolves
// to itself).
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

// makeDirs creates dir and its missing parents with mode 0700 (they may hold
// a harness's credentials) and returns the directories it created, deepest
// last.
func makeDirs(dir string) ([]string, error) {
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

	created := make([]string, 0, len(missing))

	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return created, err
		}

		created = append(created, missing[i])
	}

	return created, nil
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
