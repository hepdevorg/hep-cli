package cli

import (
	"io"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/gateway"
)

var (
	// hintCommand is a command hep suggests, in backquotes.
	hintCommand = regexp.MustCompile("`hep [^`\n]+`")
	// hintShell is where the shell takes over from the command: a pipe or a
	// redirection, never a placeholder such as <slug>.
	hintShell = regexp.MustCompile(` [<>|] `)
)

// commandHints gives each `hep …` command in text the environment and
// workspace cmd ran with, where that command takes them and doesn't name
// them already, so a hint copied from QA output runs against QA. The
// default environment needs no flag.
func commandHints(cmd *cobra.Command, text string) string {
	if cmd == nil {
		return text
	}

	env, workspace := hintContext(cmd)
	if env == gateway.DefaultEnv && workspace == "" {
		return text
	}

	return hintCommand.ReplaceAllStringFunc(text, func(quoted string) string {
		return "`" + withHintFlags(cmd.Root(), quoted[1:len(quoted)-1], env, workspace) + "`"
	})
}

// hintedOut is w with commandHints applied to every write: for text output
// that suggests commands, never for JSON or text printed verbatim.
func hintedOut(cmd *cobra.Command, w io.Writer) io.Writer {
	if env, workspace := hintContext(cmd); env == gateway.DefaultEnv && workspace == "" {
		return w
	}

	return hintedWriter{cmd: cmd, w: w}
}

type hintedWriter struct {
	cmd *cobra.Command
	w   io.Writer
}

func (h hintedWriter) Write(p []byte) (int, error) {
	if _, err := io.WriteString(h.w, commandHints(h.cmd, string(p))); err != nil {
		return 0, err
	}

	return len(p), nil
}

// commandHint is commandHints for one command written without backquotes.
func commandHint(cmd *cobra.Command, line string) string {
	quoted := commandHints(cmd, "`"+line+"`")

	return quoted[1 : len(quoted)-1]
}

// hintContext is the environment and the --workspace cmd ran with.
func hintContext(cmd *cobra.Command) (string, string) {
	env := gateway.DefaultEnv
	if flag := cmd.Flags().Lookup("env"); flag != nil {
		env = flag.Value.String()
	}

	if qa, err := cmd.Flags().GetBool("qa"); err == nil && qa {
		env = "qa"
	}

	workspace := ""
	if flag := cmd.Flags().Lookup("workspace"); flag != nil && flag.Changed {
		workspace = flag.Value.String()
	}

	return env, workspace
}

func withHintFlags(root *cobra.Command, line, env, workspace string) string {
	// Flags go before anything the shell reads, such as a redirection.
	command, rest := line, ""
	if at := hintShell.FindStringIndex(line); at != nil {
		command, rest = line[:at[0]], line[at[0]:]
	}

	target, _, err := root.Find(strings.Fields(command)[1:])
	if err != nil || target == root {
		return line
	}

	takes := func(name string) bool {
		return target.Flags().Lookup(name) != nil || target.InheritedFlags().Lookup(name) != nil
	}
	names := func(flag string) bool {
		return strings.Contains(" "+command+" ", " "+flag+" ") || strings.Contains(command, " "+flag+"=")
	}

	if env != gateway.DefaultEnv && takes("env") && !names("--env") && !names("--qa") {
		command += " --env " + env
	}

	if workspace != "" && takes("workspace") && !names("--workspace") {
		command += " --workspace " + shellWord(workspace)
	}

	return command + rest
}

// shellWord is word as one shell word: as it is when it is plain, else in
// single quotes.
func shellWord(word string) string {
	plain := func(r rune) bool {
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./:@", r)
	}

	if word != "" && !strings.ContainsFunc(word, func(r rune) bool { return !plain(r) }) {
		return word
	}

	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}
