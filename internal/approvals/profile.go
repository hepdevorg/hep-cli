// Package approvals supplies the CLI's compiled Approvals origins, local
// capture bundles, and checks of covered paths against the local Git tree.
// The wire client and manifest rules come from the Approvals module.
package approvals

import (
	"errors"
	"sort"
	"strings"
)

// Profile is one hepos environment's Approvals hosts, compiled into the
// binary: hosts never come from a downloaded file (ADR 0001).
type Profile struct {
	// Name is the --env value.
	Name string
	// API is the api plane's origin (no trailing slash, no /v1).
	API string
	// Console is the Approvals console's origin, where people decide.
	Console string
}

var profiles = map[string]Profile{
	"qa": {
		Name:    "qa",
		API:     "https://api.approvals.qa.hep.dev",
		Console: "https://app.approvals.qa.hep.dev",
	},
	"prod": {
		Name:    "prod",
		API:     "https://api.approvals.hep.dev",
		Console: "https://app.approvals.hep.dev",
	},
}

// DefaultEnv is the environment of this internal QA build (owner decision D7).
const DefaultEnv = "qa"

// LookupProfile returns the compiled-in profile for name.
func LookupProfile(name string) (Profile, error) {
	profile, ok := profiles[name]
	if !ok {
		// The rejected value is not repeated: it may be a pasted key.
		names := make([]string, 0, len(profiles))
		for n := range profiles {
			names = append(names, n)
		}

		sort.Strings(names)

		return Profile{}, errors.New("unknown --env; choose " + strings.Join(names, " or "))
	}

	return profile, nil
}
