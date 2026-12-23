package gateway_test

import (
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// TestConsoleIsBesideTheGateway: Pi's extension (harness/pi.ts, budgetPage)
// knows only the gateway's origin and links people to the console at app.
// where that has gw.; an environment laid out otherwise would get a dead link.
func TestConsoleIsBesideTheGateway(t *testing.T) {
	t.Parallel()

	for _, env := range gateway.EnvNames() {
		profile, err := gateway.LookupProfile(env)
		if err != nil {
			t.Fatal(err)
		}

		if want := strings.Replace(profile.Gateway, "https://gw.", "https://app.", 1); profile.Console != want {
			t.Errorf("%s: the console is %s, not %s", env, profile.Console, want)
		}
	}
}
