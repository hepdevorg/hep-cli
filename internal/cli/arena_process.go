package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// maxParents is how far up a session's process can be from hep.
const maxParents = 10

var shells = map[string]bool{
	"ash": true, "bash": true, "csh": true, "dash": true, "fish": true,
	"ksh": true, "nu": true, "sh": true, "tcsh": true, "zsh": true,
}

// sessionProcess finds the process of the session that runs this command: the
// nearest parent that is not a shell. The agent then needs no variable for it,
// which Claude Code would ask the person about each time.
func sessionProcess(ctx context.Context, parent func(context.Context, int) (int, string, error)) (int, error) {
	pid := os.Getppid()

	for range maxParents {
		above, name, err := parent(ctx, pid)
		if err != nil {
			return 0, err
		}

		if !shells[strings.TrimPrefix(filepath.Base(name), "-")] {
			return pid, nil
		}

		pid = above
	}

	return 0, exit.New(exit.Usage, "hep cannot tell which process the session is: name it with --while")
}

// parentOf reads a process's parent and program.
func parentOf(ctx context.Context, pid int) (int, string, error) {
	//nolint:gosec // The argument is a number.
	out, err := exec.CommandContext(ctx, "ps", "-o", "ppid=,comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, "", fmt.Errorf("read process %d: %w", pid, err)
	}

	number, name, _ := strings.Cut(strings.TrimSpace(string(out)), " ")

	above, err := strconv.Atoi(number)
	if err != nil {
		return 0, "", fmt.Errorf("read process %d: %w", pid, err)
	}

	return above, strings.TrimSpace(name), nil
}
