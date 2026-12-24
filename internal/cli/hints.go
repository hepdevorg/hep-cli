package cli

import (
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

// Someone else's words in hep's text sit between quoteStart and quoteEnd,
// so commandHints leaves the commands they quote as they are. terminalText
// escapes control characters, so only quotedText writes these two.
const (
	quoteStart = "\x0e"
	quoteEnd   = "\x0f"
)

// quotedText is someone else's words, such as a person's reason, made safe
// for a terminal and kept apart from hep's own suggestions. It goes only in
// text that commandHints prints.
func quotedText(text string) string { return quoteStart + terminalText(text) + quoteEnd }

// commandHints gives each `hep …` command in hep's own text the environment
// and workspace cmd ran with, where that command takes them and doesn't name
// them already, so a hint copied from QA output runs against QA. The
// default environment needs no flag. Quoted words stay as they are.
func commandHints(cmd *cobra.Command, text string) string {
	env, workspace := gateway.DefaultEnv, ""
	if cmd != nil {
		env, workspace = hintContext(cmd)
	}

	var out strings.Builder

	for text != "" {
		own, rest, quoted := strings.Cut(text, quoteStart)
		if env != gateway.DefaultEnv || workspace != "" {
			own = hintCommand.ReplaceAllStringFunc(own, func(command string) string {
				return "`" + withHintFlags(cmd.Root(), command[1:len(command)-1], env, workspace) + "`"
			})
		}

		out.WriteString(own)

		if !quoted {
			break
		}

		words, after, _ := strings.Cut(rest, quoteEnd)
		out.WriteString(words)

		text = after
	}

	return out.String()
}

// commandHint is commandHints for one command written without backquotes,
// such as a line to copy or a JSON next.
func commandHint(cmd *cobra.Command, line string) string {
	if line == "" {
		return line
	}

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
