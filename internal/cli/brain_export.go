package cli

import (
	"errors"
	"fmt"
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
		encoder := sonic.ConfigDefault.NewEncoder(cmd.OutOrStdout())

		return walkBrainExport(cmd, run, scope, func(item brainExportItem) error {
			return encoder.Encode(item)
		})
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

	err = walkBrainExport(cmd, run, scope, func(item brainExportItem) error {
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

	return err
}

func walkBrainExport(cmd *cobra.Command, run *brainRun, scope string, emit func(brainExportItem) error) error {
	ctx := cmd.Context()

	dirs := []string{scope + "/"}
	for len(dirs) > 0 {
		dir := dirs[len(dirs)-1]
		dirs = dirs[:len(dirs)-1]
		seen := make(map[string]bool)
		cursor := ""

		for {
			page, err := brainRequest(ctx, run, func(token string) (brainclient.Page, error) {
				return run.client.List(ctx, token, dir, cursor)
			})
			if err != nil {
				return err
			}

			for _, entry := range page.Entries {
				if !brainOutputPath(entry.Name) || strings.Contains(entry.Name, "/") || seen[entry.Name] {
					return brainclient.ErrResponse
				}

				seen[entry.Name] = true

				vaultPath := dir + entry.Name
				switch entry.Type {
				case "directory":
					if !brainclient.ValidPath(vaultPath) {
						return brainclient.ErrResponse
					}

					dirs = append(dirs, vaultPath+"/")
				case "item":
					result, err := run.jsonRequest(cmd.Context(), http.MethodGet, "/v1/vault"+vaultPath, nil)
					if err != nil {
						return err
					}

					var item brainExportItem
					if sonic.Unmarshal(result.Body, &item) != nil || item.Body == nil ||
						!brainclient.ValidID(item.ID) ||
						item.ID != entry.ID ||
						item.Revision < 1 {
						return brainclient.ErrResponse
					}

					item.Path = vaultPath
					if err := emit(item); err != nil {
						return err
					}
				default:
					return brainclient.ErrResponse
				}
			}

			if page.NextCursor == "" {
				break
			}

			if len(page.Entries) == 0 || page.NextCursor == cursor {
				return brainclient.ErrResponse
			}

			cursor = page.NextCursor
		}
	}

	return nil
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
