//go:build !linux

package approvals

import (
	"fmt"
	"io/fs"
	"os"
)

// renameNoReplace renames from to to, failing with fs.ErrExist when to
// exists. Outside Linux the check and the rename are two steps.
func renameNoReplace(from, to string) error {
	if _, err := os.Lstat(to); err == nil {
		return fmt.Errorf("%s: %w", to, fs.ErrExist)
	}

	return os.Rename(from, to)
}
