package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// homeHep is where the shell installer puts hep, as a shell writes it.
const homeHep = "$HOME/.local/bin/hep"

// hepLocations are where Homebrew and the shell installer put hep on macOS
// and Linux, in the order a portable command looks.
var hepLocations = []string{
	"/opt/homebrew/bin/hep", "/home/linuxbrew/.linuxbrew/bin/hep", "/usr/local/bin/hep", homeHep,
}

// portableCommand is a POSIX shell command that runs hep with args on any
// computer that has it in one of hepLocations, so that settings shared
// between macOS and Linux need no change. It runs only a hep that you own in
// a directory that you own: PATH is never searched, and another local user
// cannot put a program in the way. It has none of the characters some JSON
// writers escape (&, < and >), so a harness that rewrites its settings
// leaves the value as hep recorded it.
func portableCommand(locations, args []string) string {
	quoted := make([]string, len(locations))
	for i, location := range locations {
		quoted[i] = `"` + location + `"`
	}

	return "for h in " + strings.Join(quoted, " ") +
		`; do [ -x "$h" ] || continue; [ -O "$h" ] || continue; [ -O "${h%/*}" ] || continue; exec "$h" ` +
		strings.Join(args, " ") + `; done; : "${hep_not_found:?hep is not installed where this looks for it}"`
}

// portableTarget is the hep a portable command runs on this computer, ""
// for none.
func portableTarget(locations []string, home string) string {
	for _, location := range locations {
		path := strings.Replace(location, "$HOME", home, 1)
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			continue
		}

		if yours(path) && yours(filepath.Dir(path)) {
			return path
		}
	}

	return ""
}

// yours is the shell's -O: whether path, symlinks followed, belongs to you.
func yours(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}

	stat, ok := info.Sys().(*syscall.Stat_t)

	return ok && int(stat.Uid) == os.Geteuid()
}

// claudeHelper is Claude Code's apiKeyHelper, which a shell runs: portable
// when that would run this very hep here, else this hep by its path.
func claudeHelper(in PlanInput, locations []string) string {
	if in.HepPath != "" && portableTarget(locations, in.Home) == in.HepPath {
		return portableCommand(locations, tokenArgs(in, "claude-code"))
	}

	return tokenCommand(in, "claude-code")
}

// helperTarget is the executable a helper hep wrote runs on this computer.
func helperTarget(command, home string) string {
	prefix, _, _ := strings.Cut(portableCommand(hepLocations, nil), "exec ")
	if strings.HasPrefix(command, prefix) {
		return portableTarget(hepLocations, home)
	}

	return helperPath(command)
}
