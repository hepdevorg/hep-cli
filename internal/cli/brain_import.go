package cli

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	brainImportFiles     = 256
	brainImportBytes     = 1 << 20
	brainImportFileBytes = 256 << 10
)

type brainImportMapping struct {
	Directory string `yaml:"directory" json:"directory"`
	Scope     string `yaml:"scope"     json:"scope"`
	Kind      string `yaml:"kind"      json:"kind,omitempty"`
}

type brainImportFile struct {
	Path     string `json:"path"`
	Markdown string `json:"markdown"`
}

type brainImportRequest struct {
	Kind     string               `json:"kind"`
	Source   string               `json:"source"`
	Revision string               `json:"revision,omitempty"`
	Mappings []brainImportMapping `json:"mappings"`
	Files    []brainImportFile    `json:"files"`
	// Seen are the heads of the entries this import may replace.
	Seen  []string `json:"seen,omitempty"`
	bytes int
	// folder is where a local vault is; Brain only gets its name.
	folder string
}

var errBrainImportLimit = exit.New(
	exit.Usage,
	"Brain import exceeds its file count or size limit; split the mapping into smaller imports",
)

// The kinds of Markdown source Brain imports from.
const (
	importObsidian = "obsidian"
	importRepo     = "repo"
	importADR      = "adr"
)

func (c *brainCommands) importMarkdown() *cobra.Command {
	var (
		as, mapFile, dir, scope string
		matches                 []string
	)

	cmd := &cobra.Command{
		Use: "import <source>", Short: "Import a vault's or a repository's Markdown into the Brain scopes you name",
		Long: brainImportKinds + "\n\n" + brainImportMapHelp + "\n\n" + brainImportRemembers,
		Args: brainArgs(1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("as") && as != importObsidian && as != importRepo && as != importADR {
				return exit.New(exit.Usage, "--as must be obsidian, repo or adr")
			}

			var mapping []brainImportMapping

			switch {
			case mapFile != "" && dir == "" && scope == "":
				var err error

				mapping, err = readBrainImportMap(mapFile)
				if err != nil {
					return err
				}
			case (as == "" || as == importADR) && mapFile == "" && dir != "" && scope != "":
				as, mapping = importADR, []brainImportMapping{{Directory: dir, Scope: scope, Kind: "decision"}}
			default:
				return exit.New(exit.Usage, "provide --map; for decision records (adr) you can instead use --dir and "+
					"--scope together")
			}

			stated, err := brainImportStated(matches)
			if err != nil {
				return err
			}

			if as == "" {
				if as, err = brainImportKind(args[0], mapping); err != nil {
					return err
				}

				fmt.Fprintln(cmd.ErrOrStderr(), "hep: importing "+brainImportSaid[as])
			}

			return c.runImport(cmd, as, args[0], mapping, stated)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&as, "as", "", "What the source is: obsidian, repo or adr (default: what hep sees it is)")
	flags.StringVar(&mapFile, "map", "", "YAML mappings from source directories to Brain scopes")
	flags.StringArrayVar(&matches, "if-match", nil, "Replace an entry at the revision you read: its ETag or "+
		"head from hep brain show. Repeat it for each entry")
	flags.StringVar(&dir, "dir", "", "Repository directory containing decisions (adr)")
	flags.StringVar(&scope, "scope", "", "Destination scope for the --dir directory (adr)")

	return cmd
}

var brainImportSaid = map[string]string{
	importObsidian: "the files of a local vault (--as obsidian)",
	importRepo:     "the committed Markdown of a repository (--as repo)",
}

// brainCheckout is the Git checkout source is in: source itself or a directory
// above it; "" for none. A parent hep cannot look into is an error, not a no.
func brainCheckout(source string) (root string, itself bool, err error) {
	dir, err := filepath.Abs(source)
	if err != nil {
		return "", false, err
	}

	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return "", false, err
	}

	for itself = true; ; itself = false {
		_, err = os.Lstat(filepath.Join(dir, ".git"))
		if !errors.Is(err, fs.ErrNotExist) {
			return dir, itself, err
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false, nil
		}

		dir = parent
	}
}

// brainImportKind is what source, imported with mappings, can only be. Where
// two kinds fit, the person says which with --as: Brain reads a repository's
// files as decisions with adr only, and a vault's as they are on disk.
func brainImportKind(source string, mappings []brainImportMapping) (string, error) {
	remote := strings.Contains(source, "://")
	if !remote {
		if info, err := os.Lstat(source); err != nil || !info.IsDir() {
			return "", errBrainPath
		}

		root, itself, err := brainCheckout(source)

		switch {
		case err != nil:
			return "", exit.New(exit.Usage, "hep cannot tell whether the source is in a Git checkout: use --as "+
				"obsidian to import the files on disk, or --as repo or --as adr to import what is committed")
		case root == "":
			return importObsidian, nil
		case !itself:
			// Its files on disk can be uncommitted, and nobody meant to share them.
			return "", exit.New(exit.Usage, "the source is inside the Git checkout "+terminalText(root)+": give that "+
				"root to import what is committed, or use --as obsidian to import this directory's files on disk")
		}

		// Obsidian keeps a vault's settings there.
		if _, err = os.Lstat(filepath.Join(source, ".obsidian")); err == nil {
			return "", exit.New(exit.Usage, "the source is an Obsidian vault and a Git checkout: use --as obsidian to "+
				"import the files on disk, or --as repo or --as adr to import what is committed")
		}
	}

	// Decision records take only decisions.
	if slices.ContainsFunc(mappings, func(m brainImportMapping) bool { return m.Kind != "" && m.Kind != "decision" }) {
		return importRepo, nil
	}

	return "", exit.New(exit.Usage, "a repository's Markdown can be imported two ways: use --as adr when every "+
		"mapped file is a decision record, else --as repo (or --as obsidian for a local directory's files as they "+
		"are on disk)")
}

func (r *brainRun) sendImport(cmd *cobra.Command, request *brainImportRequest) (brainclient.JSONResult, error) {
	body, err := sonic.Marshal(request)
	if err != nil {
		return brainclient.JSONResult{}, err
	}

	if len(body) > brainclient.MaxDocument {
		return brainclient.JSONResult{}, errBrainImportLimit
	}

	return r.jsonExchange(cmd.Context(), http.MethodPost, "/v1/imports", body)
}

func brainImportsIntoMe(mapping brainImportMapping) bool { return mapping.Scope == "/me" }

const brainImportKinds = "Import Markdown into the Brain scopes you name. A source is one of three kinds:\n\n" +
	"  obsidian  a local vault directory; names starting with . are skipped\n" +
	"  repo      a GitHub repository's Markdown: the root of a local checkout with a github.com origin, or an " +
	"https://github.com/OWNER/REPO URL, cloned without your Git credentials. hep reads the files committed at " +
	"HEAD, not uncommitted changes\n" +
	"  adr       a repository, as for repo, whose mapped files are architecture decision records, imported as " +
	"decisions. Give --map, or --dir and --scope together to import one directory\n\n" +
	"hep looks which one it is: a directory outside any Git checkout is a vault, --dir and --scope mean " +
	"decision records, and a map with a learning or preference means a repository. Where two fit, such as a " +
	"directory below a checkout's root, a vault kept in Git, or a repository with a map that only names " +
	"decisions or no kind, it imports nothing (exit 2) and asks for the root or --as."

// brainImportMapHelp is the --map format, for each import's help.
const brainImportMapHelp = "--map names a YAML file that says which source directory goes to which scope:\n\n" +
	"  mappings:\n" +
	"    - directory: notes            # relative to the source; \".\" is all of it\n" +
	"      scope: /projects/accounts   # a scope you can read, or /me for your personal memory\n" +
	"      kind: learning              # optional: learning, decision or preference\n\n" +
	"Directories must be distinct. Only .md and .markdown files in mapped directories are sent: up to 256 " +
	"files of at most 256 KiB, 1 MiB in all."

// brainImportRemembers says what hep keeps between imports, and where.
const brainImportRemembers = "hep remembers, on this machine, which version of each entry its last import of " +
	"this source wrote, so importing a changed file again replaces it; it keeps file names, entry IDs and version " +
	"tags, no text, in ~/.local/state/hep/brain/imports, or in $XDG_STATE_HOME/hep/brain/imports when " +
	"XDG_STATE_HOME is set. If an entry changed since, by an edit in Brain or an import elsewhere, or hep has no " +
	"note of it, nothing is imported and hep names the entries to read: read each with hep brain show, then " +
	"import again with --if-match and its ETag."

func readBrainImportMap(file string) ([]brainImportMapping, error) {
	dir, name := filepath.Split(file)
	if dir == "" {
		dir = "."
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, errBrainRead
	}

	data, err := readBrainImportFile(root, name, 64<<10)
	if closeErr := root.Close(); closeErr != nil {
		return nil, errBrainRead
	}

	if err != nil {
		return nil, err
	}

	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)

	var cfg struct {
		Mappings []brainImportMapping `yaml:"mappings"`
	}
	if err := decoder.Decode(&cfg); err != nil {
		return nil, exit.New(exit.Usage, "invalid import YAML; supply mappings with directory, scope and optional kind")
	}

	var more yaml.Node
	if err := decoder.Decode(&more); !errors.Is(err, io.EOF) {
		return nil, exit.New(exit.Usage, "the Brain import map must contain one YAML document")
	}

	return cfg.Mappings, nil
}

func readBrainImportFile(root *os.Root, path string, limit int) ([]byte, error) {
	flags := os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK

	file, err := root.OpenFile(path, flags, 0)
	if err != nil {
		return nil, errBrainRead
	}
	defer file.Close() //nolint:errcheck // The input is read-only.

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errBrainPath
	}

	if info.Size() > int64(limit) {
		return nil, errBrainImportLimit
	}

	data, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil {
		return nil, errBrainRead
	}

	if len(data) > limit {
		return nil, errBrainImportLimit
	}

	return data, nil
}

func validBrainImportPath(name string) bool {
	if !fs.ValidPath(name) || len(name) > 512 || strings.ContainsAny(name, "\\%:@") ||
		strings.ContainsFunc(name, unicode.IsControl) {
		return false
	}

	for part := range strings.SplitSeq(name, "/") {
		if strings.TrimSpace(part) != part {
			return false
		}
	}

	return true
}

func brainImportMarkdown(name string) bool {
	ext := path.Ext(name)
	return strings.EqualFold(ext, ".md") || strings.EqualFold(ext, ".markdown")
}

func (req *brainImportRequest) mapped(name string, ancestor bool) bool {
	for _, mapping := range req.Mappings {
		dir := mapping.Directory
		if dir == "." || name == dir || strings.HasPrefix(name, dir+"/") ||
			(ancestor && (name == "." || strings.HasPrefix(dir, name+"/"))) {
			return true
		}
	}

	return false
}

func (req *brainImportRequest) add(name string, content []byte) error {
	if len(req.Files) >= brainImportFiles || len(content) > brainImportBytes-req.bytes {
		return errBrainImportLimit
	}

	if !utf8.Valid(content) {
		return exit.New(exit.Usage, "Brain imports require UTF-8 Markdown")
	}

	req.bytes += len(content)
	req.Files = append(req.Files, brainImportFile{Path: name, Markdown: string(content)})

	return nil
}

func (req *brainImportRequest) obsidian(source string) error {
	info, err := os.Lstat(source)
	if err != nil || !info.IsDir() {
		return errBrainPath
	}

	root, err := os.OpenRoot(source)
	if err != nil {
		return errBrainRead
	}
	defer root.Close() //nolint:errcheck // The input is read-only.

	abs, err := filepath.Abs(source)
	if err != nil {
		return errBrainPath
	}

	req.Source, req.folder = filepath.Base(abs), abs
	if !validBrainImportPath(req.Source) || req.Source == "." || len(req.Source) > 100 {
		return exit.New(exit.Usage, "provide a local Obsidian directory with a valid vault name")
	}

	visited := 0

	return fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		visited++
		if visited > 16_384 {
			return errBrainImportLimit
		}

		if err != nil {
			return errBrainRead
		}

		if name != "." && strings.HasPrefix(path.Base(name), ".") {
			if entry.IsDir() {
				return fs.SkipDir
			}

			return nil
		}

		if entry.IsDir() && !req.mapped(name, true) {
			return fs.SkipDir
		}

		if !req.mapped(name, true) || entry.IsDir() {
			return nil
		}

		if entry.Type()&fs.ModeSymlink != 0 {
			return errBrainPath
		}

		if !brainImportMarkdown(name) {
			return nil
		}

		if !validBrainImportPath(name) {
			return errBrainPath
		}

		data, err := readBrainImportFile(root, name, min(brainImportFileBytes, brainImportBytes-req.bytes))
		if err != nil {
			return err
		}

		return req.add(name, data)
	})
}

func (c *brainCommands) runImport(
	cmd *cobra.Command, kind, source string, mappings []brainImportMapping, stated []string,
) error {
	if len(mappings) == 0 || len(mappings) > brainImportFiles {
		return exit.New(exit.Usage, "provide between 1 and 256 explicit Brain import mappings")
	}

	seen := make(map[string]bool, len(mappings))
	for _, mapping := range mappings {
		if !validBrainImportPath(mapping.Directory) || !brainclient.ValidScope(mapping.Scope) ||
			seen[mapping.Directory] ||
			(mapping.Kind != "" && mapping.Kind != "learning" && mapping.Kind != "decision" && mapping.Kind != "preference") {
			return exit.New(
				exit.Usage,
				"invalid import mapping; use unique relative directories, explicit scope roots, and a valid kind",
			)
		}

		seen[mapping.Directory] = true
	}

	request := brainImportRequest{Kind: kind, Mappings: mappings}

	var err error
	if kind == importObsidian {
		err = request.obsidian(source)
	} else {
		err = request.repository(cmd.Context(), c.env, source)
	}

	if err != nil {
		return err
	}

	if len(request.Files) == 0 {
		return exit.New(exit.NotFound, "no Markdown matched the Brain import map")
	}

	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	// An import replaces what this machine imported last, or what its author read.
	headsPath, earlierHeads := run.importHeadsPath(c.env, &request)
	heads := readBrainImportHeads(headsPath, earlierHeads)
	request.Seen = heads.seen(request.Files, stated)

	res, err := run.sendImport(cmd, &request)

	// A Brain from before brains#125 refuses /me with no field named, and
	// writes nothing: it takes the person's own scope by its path.
	if problem, ok := errors.AsType[*brainclient.Problem](err); ok && problem.Code == "invalid_import" &&
		len(problem.Fields) == 0 && slices.ContainsFunc(request.Mappings, brainImportsIntoMe) {
		if err = run.personalImportScope(cmd, request.Mappings); err != nil {
			return err
		}

		res, err = run.sendImport(cmd, &request)
	}

	if err != nil {
		return brainImportError(cmd, err, run.profile.Name, &request)
	}

	var receipt struct {
		ID         string `json:"id"`
		Created    int    `json:"created"`
		Updated    int    `json:"updated"`
		Proposed   int    `json:"proposed"`
		Duplicate  int    `json:"duplicate"`
		Skipped    int    `json:"skipped"`
		Unresolved int    `json:"unresolved"`
		// Withdrawn are entries withdrawn, replaced or expired earlier at
		// paths this import created new ones at.
		Withdrawn []string        `json:"withdrawn"`
		Entries   []brainImported `json:"entries"`
	}
	if sonic.Unmarshal(res.Body, &receipt) != nil || !brainclient.ValidID(receipt.ID) {
		return brainclient.ErrResponse
	}

	// The import is done: what follows can only cost the next one a question.
	if len(receipt.Entries) > 0 && (!heads.record(request.Files, receipt.Entries) || heads.save(headsPath) != nil) {
		fmt.Fprintln(
			cmd.ErrOrStderr(),
			"hep couldn't note which versions this import wrote. The next import of a changed "+
				"file will ask you to read its entry first.",
		)
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, res.Body)
	}

	out := bufio.NewWriter(cmd.OutOrStdout())

	duplicates := plural(receipt.Duplicate, "duplicate")

	fmt.Fprintf(
		out,
		"Brain import %s: %d created, %d updated, %d proposed, %s, %d skipped, %d unresolved.\n",
		receipt.ID,
		receipt.Created,
		receipt.Updated,
		receipt.Proposed,
		duplicates,
		receipt.Skipped,
		receipt.Unresolved,
	)

	var shown []string

	for _, id := range receipt.Withdrawn {
		if brainclient.ValidID(id) && !slices.Contains(shown, id) {
			shown = append(shown, id)
		}
	}

	if len(shown) > 0 {
		fmt.Fprintln(out, "Earlier entries at paths this import reused were withdrawn, replaced or had expired. "+
			"Read each to check whether its advice should be back:")

		for _, id := range shown {
			fmt.Fprintln(out, "  "+commandHint(cmd, "hep brain show "+id))
		}
	}

	return out.Flush()
}
