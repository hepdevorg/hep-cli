package cli

import (
	"strings"
	"testing"
)

func TestChatDeviceLockHomeRequiresAnOSAccountEntry(t *testing.T) {
	t.Setenv("HOME", "/fixture/override")

	const accounts = "system:x:4:4::/srv/system:/bin/false\n" +
		"person:x:101:101::/home/person:/bin/sh\n" +
		"broken:x:102:102::local/not-absolute:/bin/sh\n"

	for _, pair := range []struct{ uid, want string }{
		{"101", "/home/person"}, {"999", ""}, {"102", ""},
	} {
		if got := chatDevicePasswdHome(strings.NewReader(accounts), pair.uid); got != pair.want {
			t.Fatalf("uid %s: lock home %q; want %q", pair.uid, got, pair.want)
		}
	}
}
