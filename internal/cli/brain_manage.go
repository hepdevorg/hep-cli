package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

func (r *brainRun) jsonRequest(
	ctx context.Context,
	method, target string,
	body []byte,
) (brainclient.JSONResult, error) {
	result, err := r.jsonExchange(ctx, method, target, body)

	return result, brainError(err, r.profile.Name)
}

func (r *brainRun) jsonExchange(
	ctx context.Context,
	method, target string,
	body []byte,
) (brainclient.JSONResult, error) {
	endpoint, ok := brainclient.ParseEndpoint(method, target)
	if !ok {
		return brainclient.JSONResult{}, exit.New(exit.Usage, "provide a supported Brain API method and /v1 path")
	}

	return brainBearerRequest(ctx, r, func(token string) (brainclient.JSONResult, error) {
		return r.client.JSON(ctx, token, endpoint, body)
	})
}

func brainObject(data json.RawMessage) (map[string]json.RawMessage, error) {
	var object map[string]json.RawMessage
	if sonic.Unmarshal(data, &object) != nil || object == nil {
		return nil, brainclient.ErrResponse
	}

	return object, nil
}

type brainCursors map[string]struct{}

func (seen brainCursors) record(cursor string) error {
	if _, repeated := seen[cursor]; repeated {
		return brainclient.ErrResponse
	}

	seen[cursor] = struct{}{}

	return nil
}

func brainPages(ctx context.Context, run *brainRun, path, key string) ([]json.RawMessage, error) {
	entries := make([]json.RawMessage, 0)
	seen := make(brainCursors)
	target := path

	for {
		res, err := run.jsonRequest(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}

		page, err := brainObject(res.Body)
		if err != nil {
			return nil, err
		}

		var batch []json.RawMessage
		if sonic.Unmarshal(page[key], &batch) != nil || batch == nil {
			return nil, brainclient.ErrResponse
		}

		entries = append(entries, batch...)

		var cursor string
		if field, ok := page["next_cursor"]; ok && sonic.Unmarshal(field, &cursor) != nil {
			return nil, brainclient.ErrResponse
		}

		if cursor == "" {
			return entries, nil
		}

		if err := seen.record(cursor); err != nil {
			return nil, err
		}

		separator := "?"
		if strings.Contains(path, "?") {
			separator = "&"
		}

		target = path + separator + "cursor=" + url.QueryEscape(cursor)
	}
}

func (c *brainCommands) category() *cobra.Command {
	group := brainGroup("category", "Discover categories on readable Brain items")
	group.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List distinct categories on current, readable items",
		Args:  noArgs,
		RunE:  c.listCategories,
	})

	return group
}

func (c *brainCommands) listCategories(cmd *cobra.Command, _ []string) error {
	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	ctx := cmd.Context()
	seen := make(brainCursors)

	var (
		categories []string
		cursor     string
	)

	for {
		page, err := brainRequest(ctx, run, func(token string) (brainclient.CategoryPage, error) {
			return run.client.ListCategories(ctx, token, cursor)
		})
		if err != nil {
			return err
		}

		if categories == nil {
			categories = page.Categories
		} else {
			categories = append(categories, page.Categories...)
		}

		cursor = page.NextCursor
		if cursor == "" {
			break
		}

		if err := seen.record(cursor); err != nil {
			return err
		}
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, brainclient.CategoryPage{Categories: categories})
	}

	out := cmd.OutOrStdout()
	for _, name := range categories {
		if _, err := fmt.Fprintln(out, terminalText(name)); err != nil {
			return err
		}
	}

	return nil
}

type brainScope struct {
	ID       string `json:"id"`
	ParentID string `json:"parent_id"`
	Path     string `json:"path"`
	Kind     string `json:"kind"`
	Via      string `json:"via"`
	Revision int64  `json:"revision"`
}

func (c *brainCommands) scopes() *cobra.Command {
	return &cobra.Command{
		Use: "scopes [path]", Short: "List the scopes you can read in their hierarchy, or show one",
		Args: brainArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return c.showScopes(cmd, "")
			}

			path := strings.TrimSuffix(args[0], "/")
			if !brainclient.ValidScope(path) {
				return exit.New(exit.Usage, "provide a Brain scope root, such as /teams/payments or /me")
			}

			return c.showScopes(cmd, path)
		},
	}
}

// showScopes prints the scope at path, or the tree of all of them without one.
func (c *brainCommands) showScopes(cmd *cobra.Command, path string) error {
	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	entries, err := brainPages(cmd.Context(), run, "/v1/scopes", "scopes")
	if err != nil {
		return err
	}

	if path == "" && jsonOutput(cmd) {
		return printJSON(cmd, map[string][]json.RawMessage{"scopes": entries})
	}

	tree := make([]brainScope, 0, len(entries))
	for _, entry := range entries {
		var scope brainScope
		if sonic.Unmarshal(entry, &scope) != nil || scope.ID == "" || scope.Path == "" {
			return brainclient.ErrResponse
		}

		if path != "" && (path == scope.Path || (path == "/me" && scope.Kind == "person")) {
			if jsonOutput(cmd) {
				return printJSON(cmd, entry)
			}

			_, err := fmt.Fprintf(
				cmd.OutOrStdout(),
				"%s (%s)\nID: %s\nRevision: %d\nAccess: %s\n",
				terminalText(
					scope.Path,
				),
				terminalText(scope.Kind),
				terminalText(scope.ID),
				scope.Revision,
				terminalText(scope.Via),
			)

			return err
		}

		tree = append(tree, scope)
	}

	if path != "" {
		return exit.New(exit.NotFound, "Brain resource not found")
	}

	return printBrainScopeTree(cmd.OutOrStdout(), tree)
}

func printBrainScopeTree(out io.Writer, scopes []brainScope) error {
	readable := make(map[string]bool, len(scopes))

	children := make(map[string][]brainScope, len(scopes))
	for _, scope := range scopes {
		readable[scope.ID] = true
	}

	for _, scope := range scopes {
		parent := scope.ParentID
		if !readable[parent] {
			parent = ""
		}

		children[parent] = append(children[parent], scope)
	}

	var writeTree func(string, string) error

	writeTree = func(parent, indent string) error {
		for _, scope := range children[parent] {
			if !readable[scope.ID] {
				continue
			}

			delete(readable, scope.ID)

			if _, err := fmt.Fprintf(
				out,
				"%s%s (%s)\n",
				indent,
				terminalText(scope.Path),
				terminalText(scope.Via),
			); err != nil {
				return err
			}

			if err := writeTree(scope.ID, indent+"  "); err != nil {
				return err
			}
		}

		return nil
	}

	if err := writeTree("", ""); err != nil {
		return err
	}

	if len(readable) != 0 {
		return brainclient.ErrResponse
	}

	return nil
}

func (c *brainCommands) show() *cobra.Command {
	var (
		revisions, backlinks, raw bool
		revision                  int64
	)

	cmd := &cobra.Command{
		Use:   "show <id|path>",
		Short: "Show a Brain item and its revision, history or backlinks, or its Markdown with --raw",
		Args:  brainArgs(1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if raw {
				if revisions || backlinks || cmd.Flags().Changed("revision") {
					return exit.New(exit.Usage, "--raw prints the current Markdown only; use it without --revision, "+
						"--revisions and --backlinks")
				}

				if err := brainPathArgs(cmd, args); err != nil {
					return err
				}

				return c.showRaw(cmd, args[0])
			}

			if cmd.Flags().Changed("revision") && revision < 1 {
				return exit.New(exit.Usage, "--revision must be a positive revision number")
			}

			return c.showItem(cmd, args[0], revision, revisions, backlinks)
		},
	}
	cmd.Flags().BoolVar(&revisions, "revisions", false, "Include revision history")
	cmd.Flags().BoolVar(&backlinks, "backlinks", false, "Include readable backlinks")
	cmd.Flags().Int64Var(&revision, "revision", 0, "Show a specific revision")
	cmd.Flags().BoolVar(&raw, "raw", false, "Print the Markdown at this path exactly as stored, and nothing else "+
		"(with --json: as the markdown field)")

	return cmd
}

func (c *brainCommands) showItem(cmd *cobra.Command, id string, revision int64, revisions, backlinks bool) error {
	byID := brainclient.ValidID(id)

	target := "/v1/items/" + id
	if !byID {
		if !brainclient.ValidPath(id) || !strings.HasSuffix(id, ".md") {
			return exit.New(exit.Usage, "provide a Brain item UUID or an absolute Markdown vault path")
		}

		if !brainclient.ValidVaultPath(id) {
			return errBrainVaultPath
		}

		target = "/v1/vault" + id
	}

	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	if byID && revision > 0 {
		target += "/revisions/" + strconv.FormatInt(revision, 10)
	}

	result, err := run.jsonRequest(cmd.Context(), http.MethodGet, target, nil)
	if err != nil {
		return err
	}

	var item brainItemView
	if sonic.Unmarshal(result.Body, &item) != nil || !brainclient.ValidID(item.ID) {
		return brainclient.ErrResponse
	}

	base := "/v1/items/" + item.ID
	if !byID && revision > 0 {
		result, err = run.jsonRequest(
			cmd.Context(),
			http.MethodGet,
			base+"/revisions/"+strconv.FormatInt(revision, 10),
			nil,
		)
		if err != nil {
			return err
		}

		item = brainItemView{}
		if sonic.Unmarshal(result.Body, &item) != nil || base != "/v1/items/"+item.ID {
			return brainclient.ErrResponse
		}
	}

	return printBrainItem(cmd, run, base, result, item, revisions, backlinks)
}

type brainItemView struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Path         string `json:"path"`
	State        string `json:"state"`
	Revision     int64  `json:"revision"`
	Head         string `json:"head"`
	RenderedBody string `json:"rendered_body"`
	// Decision is what keeps agents from getting it accepted and the
	// evidence given for it; absent where Brain doesn't send it.
	Decision *brainDecisionView `json:"decision"`
}

func printBrainItem(
	cmd *cobra.Command,
	run *brainRun,
	base string,
	result brainclient.JSONResult,
	item brainItemView,
	revisions, backlinks bool,
) error {
	if item.Revision < 1 || !brainclient.SameETag(result.ETag, item.Head) {
		return brainclient.ErrResponse
	}

	extras := make([]brainItemExtra, 0, 2)

	for _, field := range []struct {
		name string
		show bool
	}{{"revisions", revisions}, {"backlinks", backlinks}} {
		if !field.show {
			continue
		}

		entries, err := brainPages(cmd.Context(), run, base+"/"+field.name, field.name)
		if err != nil {
			return err
		}

		extras = append(extras, brainItemExtra{field.name, entries})
	}

	if jsonOutput(cmd) {
		return printBrainItemJSON(cmd, result, extras)
	}

	out := cmd.OutOrStdout()
	if _, err := fmt.Fprintf(
		out,
		"%s\n%s\nID: %s\nState: %s\nRevision: %d (ETag: %s)\n\n",
		terminalText(
			item.Title,
		),
		terminalText(item.Path),
		item.ID,
		terminalText(item.State),
		item.Revision,
		result.ETag,
	); err != nil {
		return err
	}

	for line := range strings.SplitSeq(item.RenderedBody, "\n") {
		if _, err := fmt.Fprintln(out, terminalText(line)); err != nil {
			return err
		}
	}

	printBrainDecision(out, item.Decision)

	for _, extra := range extras {
		if err := printBrainItemExtra(out, extra); err != nil {
			return err
		}
	}

	return nil
}

type brainItemExtra struct {
	name    string
	entries []json.RawMessage
}

func printBrainItemJSON(cmd *cobra.Command, result brainclient.JSONResult, extras []brainItemExtra) error {
	item, err := brainObject(result.Body)
	if err != nil {
		return err
	}

	item["etag"], err = sonic.Marshal(result.ETag)
	if err != nil {
		return err
	}

	for _, extra := range extras {
		item[extra.name], err = sonic.Marshal(extra.entries)
		if err != nil {
			return err
		}
	}

	return printJSON(cmd, item)
}

func printBrainItemExtra(out io.Writer, extra brainItemExtra) error {
	if _, err := fmt.Fprintf(out, "\n%s:\n", extra.name); err != nil {
		return err
	}

	for _, entry := range extra.entries {
		var item brainItemView
		if sonic.Unmarshal(entry, &item) != nil || item.Path == "" {
			return brainclient.ErrResponse
		}

		prefix := "  "
		if item.Revision > 0 {
			prefix += strconv.FormatInt(item.Revision, 10) + "  "
		}

		if _, err := fmt.Fprintf(
			out,
			"%s%s  %s (%s)\n",
			prefix,
			terminalText(item.Path),
			terminalText(item.Title),
			terminalText(item.State),
		); err != nil {
			return err
		}
	}

	return nil
}

// errBrainVaultPath is a path outside every scope, which no Brain entry has.
var errBrainVaultPath = exit.New(exit.Usage, "a Brain path starts with its scope: /me, /company, or "+
	"/divisions, /teams, /projects or /people and a name in lower case, such as /me/learnings/note.md or "+
	"/projects/checkout/decisions/0001-retries.md")
