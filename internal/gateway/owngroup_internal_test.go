package gateway

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// Without account files hep cannot tell who is in a group, so the tests see
// its warnings whoever runs them.
func TestMain(m *testing.M) {
	AccountRoot = "/nonexistent"

	os.Exit(m.Run())
}

// TestOwnGroup: only a group that holds nobody but you counts as yours;
// whatever hep cannot tell does not.
func TestOwnGroup(t *testing.T) {
	t.Parallel()

	you, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}

	const switches = "passwd: files systemd\ngroup: files systemd # local\nhosts: files dns\n"

	account := fmt.Sprintf("%s:x:%s:%s:You:/home/you:/bin/sh\n", you.Username, you.Uid, you.Gid)
	group := fmt.Sprintf("%s:x:%s:", you.Username, you.Gid)

	for name, files := range map[string]struct {
		accounts, group, nsswitch string
		// record is another file that exists.
		record string
		own    bool
	}{
		"only you": {
			accounts: "root:x:0:0::/root:/bin/sh\n" + account, group: "adm:x:4:sys\n" + group + "\n", nsswitch: switches,
			own: true,
		},
		"you, named":     {accounts: account, group: group + you.Username + "\n", nsswitch: switches, own: true},
		"another member": {accounts: account, group: group + "casey\n", nsswitch: switches},
		"another's group": {
			accounts: account + "casey:x:4242:" + you.Gid + "::/home/casey:/bin/sh\n", group: group + "\n", nsswitch: switches,
		},
		"another's group with a leading zero": {
			accounts: account + "casey:x:4242:0" + you.Gid + "::/home/casey:/bin/sh\n", group: group + "\n", nsswitch: switches,
		},
		"another entry with a leading zero": {
			accounts: account, group: group + "\nstaff:x:0" + you.Gid + ":casey\n", nsswitch: switches,
		},
		"a group password": {
			accounts: account, group: you.Username + ":$6$abc:" + you.Gid + ":\n", nsswitch: switches,
		},
		"a shared name":     {accounts: account, group: "staff:x:" + you.Gid + ":\n", nsswitch: switches},
		"twice":             {accounts: account, group: group + "\n" + group + "casey\n", nsswitch: switches},
		"directory service": {accounts: account, group: group + "\n", nsswitch: "passwd: files sss\ngroup: files sss\n"},
		"members from a directory service": {
			accounts: account, group: group + "\n", nsswitch: switches + "initgroups: files sss\n",
		},
		"an action": {
			accounts: account, group: group + "\n", nsswitch: "passwd: files\ngroup: files [SUCCESS=merge] systemd\n",
		},
		"a systemd account":   {accounts: account, group: group + "\n", nsswitch: switches, record: "etc/userdb/casey.user"},
		"nothing said":        {accounts: account, group: group + "\n", nsswitch: "hosts: files\n"},
		"no nsswitch":         {accounts: account, group: group + "\n"},
		"you are not listed":  {accounts: "root:x:0:0::/root:/bin/sh\n", group: group + "\n", nsswitch: switches},
		"unreadable accounts": {accounts: account + "broken\n", group: group + "\n", nsswitch: switches},
		"group is not listed": {accounts: account, group: "adm:x:4:sys\n", nsswitch: switches},
		"unreadable groups":   {accounts: account, group: group + "\nbroken\n", nsswitch: switches},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()

			for file, body := range map[string]string{
				"etc/passwd": files.accounts, "etc/group": files.group, "etc/nsswitch.conf": files.nsswitch, files.record: "{}",
			} {
				if file == "" || body == "" {
					continue
				}

				path := filepath.Join(root, file)
				if err := errors.Join(
					os.MkdirAll(filepath.Dir(path), 0o700),
					os.WriteFile(path, []byte(body), 0o600),
				); err != nil {
					t.Fatal(err)
				}
			}

			gid := uint32(os.Getgid()) //nolint:gosec // G115: a gid fits uint32.
			if own := ownGroup(root, gid); own != files.own {
				t.Errorf("own group = %v, want %v", own, files.own)
			}

			if ownGroup(root, gid+1) {
				t.Error("another group counts as yours")
			}
		})
	}
}

// TestNoACL: with an access control list, the group permission is no longer
// about the group.
func TestNoACL(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if !noACL(dir) {
		t.Skip("this file system does not tell")
	}

	// Version 2: you, user 12345, the group and the mask may write.
	list := binary.LittleEndian.AppendUint32(nil, 2)

	for _, entry := range []struct {
		tag, perm uint16
		id        uint32
	}{{1, 7, 0xffffffff}, {2, 7, 12345}, {4, 7, 0xffffffff}, {0x10, 7, 0xffffffff}, {0x20, 0, 0xffffffff}} {
		list = binary.LittleEndian.AppendUint16(list, entry.tag)
		list = binary.LittleEndian.AppendUint16(list, entry.perm)
		list = binary.LittleEndian.AppendUint32(list, entry.id)
	}

	if err := unix.Lsetxattr(dir, "system.posix_acl_access", list, 0); err != nil {
		t.Skipf("no access control lists here: %v", err)
	}

	if noACL(dir) {
		t.Error("a folder another user may write counts as yours")
	}

	if noACL(filepath.Join(dir, "missing")) {
		t.Error("a path hep cannot ask about counts as yours")
	}
}
