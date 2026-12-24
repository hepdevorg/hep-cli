package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

type brainExportItem struct {
	Path        string  `json:"path"`
	ID          string  `json:"id"`
	Kind        string  `json:"kind"`
	Title       string  `json:"title"`
	State       string  `json:"state"`
	Enforcement string  `json:"enforcement,omitempty"`
	Number      int     `json:"number,omitempty"`
	Revision    int64   `json:"revision"`
	Body        *string `json:"rendered_body"`
}

func (c *brainCommands) exports() *cobra.Command {
	var scope, format, output string

	cmd := &cobra.Command{
		Use: "export", Short: "Export readable vault notes without exposing restricted links", Args: noArgs,
		Long: "Export readable vault notes without exposing restricted links. Each path exports the entry in " +
			"force, or the current provisional entry when none is; proposed changes are left out and counted on " +
			"stderr. JSONL reaches stdout only once the export is complete, and Markdown directories are removed " +
			"when it fails, so a failed export leaves no output.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !brainclient.ValidScope(scope) || strings.HasPrefix(scope, "/people/") {
				return exit.New(exit.Usage, "provide a Brain scope root; use /me for your personal scope")
			}

			switch format {
			case "jsonl":
				if output != "" {
					return exit.New(exit.Usage, "JSONL is written to stdout; redirect stdout to save it")
				}
			case "obsidian", "adr":
				if output == "" {
					output = "brain-export"
				}
			default:
				return exit.New(exit.Usage, "--format must be obsidian, adr, or jsonl")
			}

			return c.runExport(cmd, scope, format, output)
		},
	}
	cmd.Flags().StringVar(&scope, "scope", "", "Scope root to export; /me selects your personal vault")
	cmd.Flags().StringVar(&format, "format", "jsonl", "Output format: obsidian, adr, or jsonl")
	cmd.Flags().
		StringVar(&output, "output", "", "New directory for Obsidian or ADR Markdown files (default: brain-export)")

	return cmd
}

func (c *brainCommands) runExport(cmd *cobra.Command, scope, format, output string) (err error) {
	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	if format == "jsonl" {
		return exportBrainJSONL(cmd, run, scope)
	}

	if err := os.Mkdir(output, 0o700); err != nil {
		return exit.New(exit.Failure, "could not create a new, private Brain export directory")
	}

	finished := false
	defer func() {
		if !finished && os.RemoveAll(output) != nil {
			err = errors.Join(err, exit.New(exit.Failure, "could not clean up the incomplete export directory"))
		}
	}()

	root, err := os.OpenRoot(output)
	if err != nil {
		return errBrainWrite
	}
	defer root.Close() //nolint:errcheck // Each file's write and close are checked.

	count := 0

	proposed, err := walkBrainExport(cmd, run, scope, func(item brainExportItem) error {
		if format == "adr" && item.Kind != "decision" {
			return nil
		}

		relative := strings.TrimPrefix(item.Path, scope+"/")
		if !brainMarkdownPath(relative) {
			return brainclient.ErrResponse
		}

		if err := root.MkdirAll(filepath.FromSlash(path.Dir(relative)), 0o700); err != nil {
			return errBrainWrite
		}

		file, err := root.OpenFile(filepath.FromSlash(relative), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return errBrainWrite
		}

		writeErr := writeBrainExportItem(file, format, item)

		closeErr := file.Close()
		if writeErr != nil || closeErr != nil {
			return errBrainWrite
		}

		count++

		return nil
	})
	if err != nil {
		return err
	}

	finished = true
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Exported %d Brain items.\n", count)
	noteBrainProposals(cmd, proposed)

	return err
}

// exportBrainJSONL writes the export to a private temporary file and copies
// it to stdout only once complete, so a failed export writes nothing.
func exportBrainJSONL(cmd *cobra.Command, run *brainRun, scope string) (err error) {
	file, err := os.CreateTemp("", "hep-brain-export-*.jsonl")
	if err != nil {
		return errBrainWrite
	}

	defer func() {
		closeErr := file.Close()
		if removeErr := os.Remove(file.Name()); removeErr != nil || closeErr != nil {
			err = errors.Join(err, exit.New(exit.Failure, "could not remove the temporary Brain export file"))
		}
	}()

	encoder := sonic.ConfigDefault.NewEncoder(file)

	proposed, err := walkBrainExport(cmd, run, scope, func(item brainExportItem) error {
		if encoder.Encode(item) != nil {
			return errBrainWrite
		}

		return nil
	})
	if err != nil {
		return err
	}

	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return errBrainWrite
	}

	if _, err = io.Copy(cmd.OutOrStdout(), file); err != nil {
		return exit.New(exit.Failure, "could not write the Brain export to stdout")
	}

	noteBrainProposals(cmd, proposed)

	return nil
}

func noteBrainProposals(cmd *cobra.Command, proposed int) {
	if proposed == 0 {
		return
	}

	noun := "changes"
	if proposed == 1 {
		noun = "change"
	}

	fmt.Fprintf(cmd.ErrOrStderr(), "Left out %d proposed %s: each path exports the entry in force, or the "+
		"current provisional entry when none is.\n", proposed, noun)
}

// errBrainExport names why Brain's answer can't be exported.
func errBrainExport(why string) error {
	return exit.New(exit.Failure, why+". Nothing was exported.")
}

// walkBrainExport emits each readable path's entry once and returns how many
// other entries (proposed changes) shared a path. An entry and its proposed
// changes share a name in a folder listing; the path itself answers with the
// entry that governs it: the one in force, or the current provisional one.
func walkBrainExport(
	cmd *cobra.Command, run *brainRun, scope string, emit func(brainExportItem) error,
) (int, error) {
	ctx := cmd.Context()
	proposed := 0

	dirs := []string{scope + "/"}
	for len(dirs) > 0 {
		dir := dirs[len(dirs)-1]
		dirs = dirs[:len(dirs)-1]
		listed := make(map[string]string)
		cursor := ""

		for {
			page, err := brainRequest(ctx, run, func(token string) (brainclient.Page, error) {
				return run.client.List(ctx, token, dir, cursor)
			})
			if err != nil {
				return 0, err
			}

			for _, entry := range page.Entries {
				if !brainOutputPath(entry.Name) || strings.Contains(entry.Name, "/") {
					return 0, errBrainExport("Brain listed an unsafe name in " + dir)
				}

				vaultPath := dir + entry.Name

				if earlier, ok := listed[entry.Name]; ok {
					if earlier != "item" || entry.Type != "item" {
						return 0, errBrainExport("Brain listed " + vaultPath + " as both a folder and an entry")
					}

					proposed++

					continue
				}

				listed[entry.Name] = entry.Type

				switch entry.Type {
				case "directory":
					if !brainclient.ValidPath(vaultPath) {
						return 0, errBrainExport("Brain listed an unsafe folder in " + dir)
					}

					dirs = append(dirs, vaultPath+"/")
				case "item":
					item, err := readBrainExportItem(ctx, run, vaultPath, entry)
					if err != nil {
						return 0, err
					}

					if err := emit(item); err != nil {
						return 0, err
					}
				default:
					return 0, errBrainExport("Brain listed an entry of an unknown type in " + dir)
				}
			}

			if page.NextCursor == "" {
				break
			}

			if len(page.Entries) == 0 || page.NextCursor == cursor {
				return 0, errBrainExport("Brain's listing of " + dir + " repeated a page")
			}

			cursor = page.NextCursor
		}
	}

	return proposed, nil
}

// readBrainExportItem reads the entry governing vaultPath. Listed as a
// provisional entry, the path may answer with the entry in force instead.
func readBrainExportItem(
	ctx context.Context, run *brainRun, vaultPath string, entry brainclient.Entry,
) (brainExportItem, error) {
	var item brainExportItem

	result, err := run.jsonRequest(ctx, http.MethodGet, "/v1/vault"+vaultPath, nil)
	if err != nil {
		return item, err
	}

	if sonic.Unmarshal(result.Body, &item) != nil || item.Body == nil || !brainclient.ValidID(item.ID) ||
		item.Revision < 1 {
		return item, errBrainExport("Brain's answer for " + vaultPath + " was unreadable")
	}

	if item.ID != entry.ID && entry.State != "provisional" {
		return item, errBrainExport("Brain's entry at " + vaultPath + " doesn't match the folder listing; " +
			"the vault may have changed during the export, so try again")
	}

	item.Path = vaultPath

	return item, nil
}

func writeBrainExportItem(out *os.File, format string, item brainExportItem) error {
	var header string
	if format == "adr" {
		header = fmt.Sprintf("# %s\n\nStatus: %s\n\n", terminalText(item.Title), terminalText(item.State))
	} else {
		frontmatter, err := yaml.Marshal(struct {
			Title  string `yaml:"title"`
			Status string `yaml:"status"`
			Kind   string `yaml:"kind"`
		}{item.Title, item.State, item.Kind})
		if err != nil {
			return err
		}

		header = "---\n" + string(frontmatter) + "---\n"
	}

	if _, err := out.WriteString(header); err != nil {
		return err
	}

	_, err := out.WriteString(*item.Body)

	return err
}
