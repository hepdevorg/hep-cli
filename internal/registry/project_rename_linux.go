package registry

import (
	"os"
	"path"

	"golang.org/x/sys/unix"
)

func publishDirectory(root *os.Root, from, to string) error {
	source, err := root.Open(path.Dir(from))
	if err != nil {
		return err
	}

	defer source.Close() //nolint:errcheck // Directory handle only.

	target, err := root.Open(path.Dir(to))
	if err != nil {
		return err
	}

	defer target.Close() //nolint:errcheck // Directory handle only.

	return unix.Renameat2(int(source.Fd()), path.Base(from), int(target.Fd()), path.Base(to), unix.RENAME_NOREPLACE)
}
