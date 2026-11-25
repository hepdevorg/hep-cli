// Package harness holds the hepos Gateway extension for omp and Pi and the
// plugin for OpenCode (hep-cli#10). They are compiled into the hep binary, so
// `hep install gateway` installs exactly the version released with it.
package harness

import (
	"embed"
	"fmt"
)

//go:embed gateway.ts omp.ts pi.ts opencode.ts
var files embed.FS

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
