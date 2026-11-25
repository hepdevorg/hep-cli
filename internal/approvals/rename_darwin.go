package approvals

import "golang.org/x/sys/unix"

// renameNoReplace renames from to to, failing with fs.ErrExist (EEXIST)
// when to exists, atomically.
func renameNoReplace(from, to string) error {
	return unix.RenamexNp(from, to, unix.RENAME_EXCL)
}
