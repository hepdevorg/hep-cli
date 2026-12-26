package gateway

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"testing"
)

// Without account files hep cannot tell who is in a group, so the tests see
// its warnings whoever runs them.
func TestMain(m *testing.M) {
	AccountFiles = "/nonexistent"

	os.Exit(m.Run())
}

// TestOwnGroup: only a group that provably holds nobody but you counts as
// yours; whatever hep cannot tell does not.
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
		passwd, group, nsswitch string
		own                     bool
	}{
		"only you":            {"root:x:0:0::/root:/bin/sh\n" + account, "adm:x:4:sys\n" + group + "\n", switches, true},
		"you, named":          {account, group + you.Username + "\n", switches, true},
		"another member":      {account, group + "casey\n", switches, false},
		"another's group":     {account + "casey:x:4242:" + you.Gid + "::/home/casey:/bin/sh\n", group + "\n", switches, false},
		"a shared name":       {account, "staff:x:" + you.Gid + ":\n", switches, false},
		"twice":               {account, group + "\n" + group + "casey\n", switches, false},
		"directory service":   {account, group + "\n", "passwd: files sss\ngroup: files sss\n", false},
		"nothing said":        {account, group + "\n", "hosts: files\n", false},
		"no nsswitch":         {account, group + "\n", "", false},
		"you are not listed":  {"root:x:0:0::/root:/bin/sh\n", group + "\n", switches, false},
		"unreadable accounts": {account + "broken\n", group + "\n", switches, false},
		"group is not listed": {account, "adm:x:4:sys\n", switches, false},
		"unreadable groups":   {account, group + "\nbroken\n", switches, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			for file, body := range map[string]string{
				"passwd": files.passwd, "group": files.group, "nsswitch.conf": files.nsswitch,
			} {
				if body == "" {
					continue
				}

				if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			gid := uint32(os.Getgid()) //nolint:gosec // G115: a gid fits uint32.
			if own := ownGroupIn(dir, gid); own != files.own {
				t.Errorf("own group = %v, want %v", own, files.own)
			}

			if ownGroupIn(dir, gid+1) {
				t.Error("another group counts as yours")
			}
		})
	}
}
