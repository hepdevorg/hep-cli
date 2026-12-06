// Command omp-chat-release is the release build's view of the omp Chat
// extension. `stage SOURCE DIR` copies the modules to ship, each a regular
// file in SOURCE, into DIR and prints their names one per line. `check SOURCE
// BUNDLE` fails unless the bundle holds exactly those modules, byte for byte
// and named like the assets users download, every import among them
// resolves, and its SHA256SUMS lists each one. SOURCE and BUNDLE are opened as
// roots, so no path, symlink or `..` reaches outside them.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/hepdevorg/hep-cli/harness"
)

func main() {
	if err := run(os.Stdout, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "omp-chat-release:", err)
		os.Exit(1)
	}
}

func run(out io.Writer, args []string) error {
	switch {
	case len(args) == 3 && args[0] == "stage":
		return stage(out, args[1], args[2])
	case len(args) == 3 && args[0] == "check":
		source, err := os.OpenRoot(args[1])
		if err != nil {
			return err
		}
		defer source.Close() //nolint:errcheck // Read-only.

		bundle, err := os.OpenRoot(args[2])
		if err != nil {
			return err
		}
		defer bundle.Close() //nolint:errcheck // Read-only.

		return harness.CheckOmpChatBundle(source.FS(), bundle.FS())
	default:
		return errors.New("usage: omp-chat-release stage SOURCE DIR | check SOURCE BUNDLE")
	}
}

// stage reads every module before writing any, so a refused module leaves
// DIR as it was.
func stage(out io.Writer, sourceDir, dir string) error {
	source, err := os.OpenRoot(sourceDir)
	if err != nil {
		return err
	}
	defer source.Close() //nolint:errcheck // Read-only.

	modules, err := harness.OmpChatModules(source.FS())
	if err != nil {
		return err
	}

	contents := make([][]byte, len(modules))
	for i, name := range modules {
		if contents[i], err = harness.ReadOmpChatModule(source.FS(), name); err != nil {
			return err
		}
	}

	target, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer target.Close() //nolint:errcheck // Every write is checked.

	for i, name := range modules {
		if err := target.WriteFile(name, contents[i], 0o644); err != nil {
			return err
		}

		fmt.Fprintln(out, name)
	}

	return nil
}
