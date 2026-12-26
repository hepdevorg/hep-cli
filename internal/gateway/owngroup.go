package gateway

import (
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// AccountFiles is where the system keeps passwd, group and nsswitch.conf.
// Tests replace it before they run.
var AccountFiles = "/etc"

// ownGroup reports whether gid is the group of your own that Linux systems
// make for each person: your primary group, named like you, with nobody else
// in it. Writable by that group is writable by you. When the accounts come
// from elsewhere than the local files (a directory service, macOS), nobody
// can tell who else is in it, and it reports false.
func ownGroup(gid uint32) bool { return ownGroupIn(AccountFiles, gid) }

// ownGroupIn is ownGroup with the account files in dir.
func ownGroupIn(dir string, gid uint32) bool {
	id := strconv.FormatUint(uint64(gid), 10)

	you, err := user.LookupId(strconv.Itoa(os.Getuid()))
	if err != nil || you.Gid != id || !localAccounts(dir) {
		return false
	}

	found := false

	for _, group := range accountLines(dir, "group", 4) {
		if group[2] != id {
			continue
		}

		members := strings.FieldsFunc(group[3], func(r rune) bool { return r == ',' })
		if found || group[0] != you.Username ||
			slices.ContainsFunc(members, func(name string) bool { return name != you.Username }) {
			return false
		}

		found = true
	}

	if !found {
		return false
	}

	// Your own account has to be there, or the file does not tell.
	listed := false

	for _, account := range accountLines(dir, "passwd", 7) {
		switch {
		case account[2] == you.Uid:
			listed = true
		case account[3] == id:
			return false
		}
	}

	return listed
}

// localAccounts reports whether nsswitch.conf takes accounts and groups only
// from the local files, and from systemd, which adds none to a person's group.
func localAccounts(dir string) bool {
	body, err := os.ReadFile(filepath.Join(dir, "nsswitch.conf")) //nolint:gosec // G304: a system file.
	if err != nil {
		return false
	}

	databases := map[string]bool{"passwd": false, "group": false}

	for line := range strings.Lines(string(body)) {
		line, _, _ = strings.Cut(line, "#")

		name, services, ok := strings.Cut(line, ":")
		if _, wanted := databases[strings.TrimSpace(name)]; !ok || !wanted {
			continue
		}

		for _, service := range strings.Fields(services) {
			if service != "files" && service != "systemd" {
				return false
			}
		}

		databases[strings.TrimSpace(name)] = strings.Contains(services, "files")
	}

	return databases["passwd"] && databases["group"]
}

// accountLines are the entries of an account file with fields fields; one
// with another number makes the file unreadable, which leaves none.
func accountLines(dir, name string, fields int) [][]string {
	body, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // G304: a system file.
	if err != nil {
		return nil
	}

	var entries [][]string

	for line := range strings.Lines(string(body)) {
		line = strings.TrimRight(line, "\r\n")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		entry := strings.Split(line, ":")
		if len(entry) != fields {
			return nil
		}

		entries = append(entries, entry)
	}

	return entries
}
