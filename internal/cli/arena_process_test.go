package cli

import (
	"context"
	"os"
	"testing"
)

func TestSessionProcessSkipsShells(t *testing.T) {
	names := map[int]string{os.Getppid(): "/bin/zsh", 40: "-bash", 30: "/opt/Claude Code/claude", 20: "zsh"}
	above := map[int]int{os.Getppid(): 40, 40: 30, 30: 20}

	got, err := sessionProcess(t.Context(), func(_ context.Context, pid int) (int, string, error) {
		return above[pid], names[pid], nil
	})
	if err != nil || got != 30 {
		t.Errorf("got %d, %v", got, err)
	}

	if _, err = sessionProcess(
		t.Context(),
		func(context.Context, int) (int, string, error) { return 1, "sh", nil },
	); err == nil {
		t.Error("only shells: want an error, or the agent stays in the room forever")
	}
}

func TestParentOfReadsARunningProcess(t *testing.T) {
	above, name, err := parentOf(t.Context(), os.Getpid())
	if err != nil || above != os.Getppid() || name == "" {
		t.Errorf("got %d %q, %v", above, name, err)
	}
}
