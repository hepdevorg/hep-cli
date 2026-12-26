package gateway

import (
	"errors"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// AccountRoot is the root of the file system that hep reads the system's
// account files in. Tests replace it before they run.
var AccountRoot = "/"

// groupIsYou reports whether only you can use the group write permission of
// path, whose group is gid: it is your own group, and no access control list
// gives anybody else what the permission allows.
func groupIsYou(path string, gid uint32) bool {
	return ownGroup(AccountRoot, gid) && noACL(path)
}

// noACL reports whether path has no POSIX access control list. With one, the
// group permission is the most any named person or group gets.
func noACL(path string) bool {
	_, err := unix.Lgetxattr(path, "system.posix_acl_access", nil)

	return errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP)
}

// ownGroup reports whether gid is the group of your own that Linux systems
// make for each person: your primary group, named like you, with nobody else
// in it according to the account files below root. Writable by that group is
// writable by you. When accounts can come from elsewhere (a directory
// service, macOS) or a file does not tell, it reports false. It cannot see a
// group password in gshadow, which only root reads, nor who has the same
// number outside a container or on a network drive.
func ownGroup(root string, gid uint32) bool {
	you, err := user.LookupId(strconv.Itoa(os.Getuid()))
	if err != nil || !localAccounts(root) {
		return false
	}

	uid, uidErr := accountID(you.Uid)
	primary, gidErr := accountID(you.Gid)

	if uidErr != nil || gidErr != nil || primary != uint64(gid) {
		return false
	}

	return groupHasOnly(root, primary, you.Username) && accountHasOnly(root, primary, uid)
}

// groupHasOnly reports whether the group file has gid once, named name, that
// nobody can join with a password, and with no other member.
func groupHasOnly(root string, gid uint64, name string) bool {
	found := false

	for _, group := range accountLines(root, "group", 4) {
		id, err := accountID(group[2])
		if err != nil {
			return false
		}

		if id != gid {
			continue
		}

		members := strings.FieldsFunc(group[3], func(r rune) bool { return r == ',' })
		if found || group[0] != name || !slices.Contains([]string{"", "x", "!", "*"}, group[1]) ||
			slices.ContainsFunc(members, func(member string) bool { return member != name }) {
			return false
		}

		found = true
	}

	return found
}

// accountHasOnly reports whether the passwd file has uid, and no other
// account whose primary group is gid.
func accountHasOnly(root string, gid, uid uint64) bool {
	found := false

	for _, account := range accountLines(root, "passwd", 7) {
		id, idErr := accountID(account[2])
		primary, gidErr := accountID(account[3])

		switch {
		case idErr != nil || gidErr != nil:
			return false
		case id == uid:
			found = true
		case primary == gid:
			return false
		}
	}

	return found
}

// accountID is a user or group number as the C library reads it: "01000" is 1000.
func accountID(text string) (uint64, error) { return strconv.ParseUint(text, 10, 32) }

// localAccounts reports whether nsswitch.conf takes accounts, groups and
// their members only from the local files, or from systemd while it has none
// of its own.
func localAccounts(root string) bool {
	body, err := os.ReadFile(filepath.Join(root, "etc/nsswitch.conf")) //nolint:gosec // G304: a system file.
	if err != nil {
		return false
	}

	files := map[string]bool{}

	for line := range strings.Lines(string(body)) {
		line, _, _ = strings.Cut(line, "#")

		name, services, _ := strings.Cut(line, ":")
		if name = strings.TrimSpace(name); name != "passwd" && name != "group" && name != "initgroups" {
			continue
		}

		for _, service := range strings.Fields(services) {
			switch {
			case service == "files":
				files[name] = true
			case service == "systemd" && noSystemdAccounts(root):
			default:
				return false
			}
		}
	}

	return files["passwd"] && files["group"]
}

// noSystemdAccounts reports whether systemd has no account or membership of
// its own, which neither passwd nor group shows.
func noSystemdAccounts(root string) bool {
	for _, dir := range []string{
		"etc/userdb", "run/userdb", "run/host/userdb", "usr/local/lib/userdb", "usr/lib/userdb", "var/lib/systemd/home",
	} {
		records, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false
		}

		// The socket of a service is not a record.
		if slices.ContainsFunc(records, func(record fs.DirEntry) bool { return record.Type()&fs.ModeSocket == 0 }) {
			return false
		}
	}

	return true
}

// accountLines are the entries of an account file with fields fields; one
// with another number makes the file unreadable, which leaves none.
func accountLines(root, name string, fields int) [][]string {
	body, err := os.ReadFile(filepath.Join(root, "etc", name)) //nolint:gosec // G304: a system file.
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
