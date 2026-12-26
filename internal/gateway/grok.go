package gateway

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/edit"
)

// grokModels is the table of the models in Grok Build's config.toml.
const grokModels = "model"

// grokDefault is where Grok's /model saves its choice.
var grokDefault = []string{"models", "default"}

// grokHome is Grok Build's directory: $GROK_HOME, else ~/.grok.
func grokHome(source config.Source, home string) (string, error) {
	dir, err := dirVar(source, "GROK_HOME")
	if err != nil || dir != "" {
		return dir, err
	}

	return filepath.Join(home, ".grok"), nil
}

func grokConfig(in PlanInput) (string, error) {
	dir, err := grokHome(in.Source, in.Home)

	return filepath.Join(dir, "config.toml"), err
}

// grokLoadsClaudeServers reports whether Grok Build with this configuration
// loads the MCP servers of Claude Code's state file, as it does unless told not
// to.
func grokLoadsClaudeServers(file string) (bool, error) {
	content, _, _, err := readFile(file)
	if err != nil {
		return false, err
	}

	raw, found, err := edit.TOMLGetTable(content, "compat", "claude", "mcps")

	return !found || string(raw) != "false", err
}

// releaseGrokDefault extends out, which takes the models an earlier build of hep
// wrote out of Grok Build's configuration: the default model goes when it is one
// of hepos's that is no longer there. Grok's /model saved it, so hep has no
// record of it, and Grok would start without a model it can use.
func releaseGrokDefault(provider string, out *planned) error {
	for _, change := range out.changes {
		if change.Delete || !change.release {
			continue
		}

		raw, found, err := edit.TOMLGetTable(change.After, grokDefault...)
		if err != nil {
			return layoutError(change.Path, err)
		}

		var model string
		if !found || sonic.Unmarshal(raw, &model) != nil || !strings.HasPrefix(model, provider+"/") {
			continue
		}

		// Left when the person has a model of their own by that name.
		if _, found, err = edit.TOMLGetTable(change.After, grokModels, model); err != nil || found {
			continue
		}

		after, err := edit.TOMLDeleteTableKey(change.After, grokDefault[1], grokDefault[0])
		if errors.Is(err, edit.ErrLayout) {
			// A dotted key or an inline table, which only the person writes.
			out.notes = append(out.notes, change.Path+" still names one of the hepos models hep takes out as Grok "+
				"Build's default; hep cannot edit it safely, so take "+strings.Join(grokDefault, ".")+" out yourself")

			continue
		}

		if err != nil {
			return layoutError(change.Path, err)
		}

		change.After = after

		change.values = append(slices.Clone(change.values), ValueRecord{Kind: KindTOMLTable, Path: grokDefault})

		// No longer the backup byte for byte, so the backup stays.
		if change.Restore != "" {
			out.kept = append(out.kept, KeptBackup{File: change.Path, Backup: change.Restore})
			change.Restore = ""
		}

		change.Delete = !change.record.Existed && emptyDocument(change.After)
	}

	return nil
}
