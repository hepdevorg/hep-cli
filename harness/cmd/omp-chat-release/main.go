// Command omp-chat-release is the release build's view of the omp Chat
// extension: `list SOURCE` prints the modules to ship, one per line, and
// `check SOURCE BUNDLE` fails unless the bundle holds exactly those modules,
// every import among them resolves, and its SHA256SUMS lists each one.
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
	case len(args) == 2 && args[0] == "list":
		modules, err := harness.OmpChatModules(os.DirFS(args[1]))
		if err != nil {
			return err
		}

		for _, name := range modules {
			fmt.Fprintln(out, name)
		}

		return nil
	case len(args) == 3 && args[0] == "check":
		return harness.CheckOmpChatBundle(os.DirFS(args[1]), os.DirFS(args[2]))
	default:
		return errors.New("usage: omp-chat-release list SOURCE | check SOURCE BUNDLE")
	}
}
