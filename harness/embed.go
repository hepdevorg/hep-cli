// Package harness holds the hepos Gateway extension for omp and Pi and the
// plugin for OpenCode (hep-cli#10). They are compiled into the hep binary, so
// `hep install` installs exactly the version released with it.
package harness

import (
	"embed"
	"fmt"
)

//go:embed gateway.ts omp.ts pi.ts opencode.ts
var files embed.FS

// Icon is the hepos anvil, which omp shows beside the provider: icon.svg at the
// 64 px omp draws. After a change of icon.svg, make it again in this directory:
//
//	npx @resvg/resvg-js-cli@2.6.2-beta.1 --no-system-font --fit-width 64 icon.svg icon.png
//
//go:embed icon.png
var Icon []byte

// Entry is the installed name of the entry module; Shared is the installed
// name of the shared Gateway module the entry imports as "./gateway.ts".
const (
	Entry  = "index.ts"
	Shared = "gateway.ts"
)

// Extension returns the files to install for harness id (omp, pi or
// opencode), keyed by installed name (Entry and Shared).
func Extension(id string) (map[string][]byte, error) {
	switch id {
	case "omp", "pi", "opencode":
	default:
		return nil, fmt.Errorf("no hepos Gateway extension for %q", id)
	}

	entry, err := files.ReadFile(id + ".ts")
	if err != nil {
		return nil, err
	}

	shared, err := files.ReadFile(Shared)
	if err != nil {
		return nil, err
	}

	return map[string][]byte{Entry: entry, Shared: shared}, nil
}
