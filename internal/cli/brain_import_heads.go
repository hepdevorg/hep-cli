package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	// brainImportHeadsFile bounds what hep reads back of an import's heads.
	brainImportHeadsFile = 4 << 20
	// brainImportSeen is how many heads Brain takes with one import.
	brainImportSeen = 4096
)

// brainImportHeads are the entries as the last import from one source on this
// machine left them: by source file, each entry's ID and head. They hold no
// text. Another machine's import moves the heads, so it can't be overwritten.
type brainImportHeads map[string]map[string]string

// importHeadsPath is where hep keeps the heads of a source, apart by Brain,
// workspace and source. Two vaults can have one name, so a folder counts too.
// Under XDG_STATE_HOME, earlier is where hep v0.1.30 kept them, read until
// the first import writes the new place.
func (r *brainRun) importHeadsPath(env *Env, request *brainImportRequest) (string, string) {
	workspace := r.workspace
	if workspace == "" && r.key == "" {
		if session, err := r.service.CurrentSession(r.profile); err == nil {
			workspace = strings.ToLower(session.Workspace)
		}
	}

	sum := sha256.Sum256(
		[]byte(strings.Join([]string{
			r.profile.BrainAPI, workspace, request.Kind, strings.ToLower(request.Source), request.folder,
		}, "\x00")),
	)

	name := filepath.Join("brain", "imports", hex.EncodeToString(sum[:])+".json")
	account := filepath.Join(accountStateDir(env.accountHome()), name)

	// XDG_STATE_HOME keeps them elsewhere, such as one place per machine.
	if dir := env.Source.Get("XDG_STATE_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(filepath.Clean(dir), "hep", name), account
	}

	return account, ""
}

// readBrainImportHeads answers no heads when there are none hep can use: Brain
// then asks for those it needs.
func readBrainImportHeads(path, earlier string) brainImportHeads {
	heads := make(brainImportHeads)

	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) && earlier != "" {
		path = earlier
	}

	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return heads
	}
	defer root.Close() //nolint:errcheck // Closing the directory handle changes nothing.

	data, err := readBrainImportFile(root, filepath.Base(path), brainImportHeadsFile)
	if err != nil || sonic.Unmarshal(data, &heads) != nil || heads == nil {
		return make(brainImportHeads)
	}

	return heads
}

// seen are the heads of the files an import sends, with those a person passed.
func (h brainImportHeads) seen(files []brainImportFile, stated []string) []string {
	seen := stated

	for _, file := range files {
		for _, head := range h[file.Path] {
			if validBrainHead(head) && len(seen) < brainImportSeen {
				seen = append(seen, head)
			}
		}
	}

	return seen
}

// brainImported is one entry of an import's receipt.
type brainImported struct {
	File int    `json:"file"`
	ID   string `json:"id"`
	Head string `json:"head"`
}

// record keeps what an import left. A file that Brain answered nothing for
// keeps its earlier heads: its entry says something else by now.
func (h brainImportHeads) record(files []brainImportFile, entries []brainImported) bool {
	fresh := make(brainImportHeads, len(files))

	for _, entry := range entries {
		if entry.File < 0 || entry.File >= len(files) || !brainclient.ValidID(entry.ID) || !validBrainHead(entry.Head) {
			return false
		}

		name := files[entry.File].Path
		if fresh[name] == nil {
			fresh[name] = make(map[string]string, 1)
		}

		fresh[name][entry.ID] = entry.Head
	}

	for name, heads := range fresh {
		h[name] = heads
	}

	return true
}

func (h brainImportHeads) save(path string) error {
	data, err := sonic.ConfigStd.Marshal(h)
	if err != nil {
		return err
	}

	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	info, err := os.Lstat(path)
	if err == nil && !info.Mode().IsRegular() {
		return fs.ErrInvalid
	}

	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	return writeFileAtomic(path, data)
}

func validBrainHead(head string) bool {
	return !strings.HasPrefix(head, `"`) && brainclient.ValidETag(`"`+head+`"`)
}

// brainImportStated are the heads --if-match gives.
func brainImportStated(values []string) ([]string, error) {
	heads := make([]string, 0, len(values))

	for _, value := range values {
		tag, ok := brainclient.QuotedETag(value)
		if !ok {
			return nil, errBrainIfMatch
		}

		heads = append(heads, strings.Trim(tag, `"`))
	}

	return heads, nil
}

// personalImportScope writes /me in mappings as the person's own scope, for
// a Brain whose imports name it only by its path: /people/<their user ID>,
// which that Brain creates if need be, or else the one /v1/scopes lists.
func (r *brainRun) personalImportScope(cmd *cobra.Command, mappings []brainImportMapping) error {
	personal := ""
	if subject := strings.ToLower(r.subject()); brainclient.ValidID(subject) {
		personal = "/people/" + subject
	}

	if personal == "" {
		entries, err := brainPages(cmd.Context(), r, "/v1/scopes", "scopes")
		if err != nil {
			return err
		}

		for _, entry := range entries {
			var scope brainScope
			if sonic.Unmarshal(entry, &scope) == nil && scope.Kind == "person" && brainclient.ValidScope(scope.Path) {
				personal = scope.Path

				break
			}
		}
	}

	if personal == "" {
		return exit.New(exit.NotFound, "Brain has no personal memory of yours yet to import into. Write one note "+
			"with `hep brain write /me/learnings/NAME.md`, then import again.")
	}

	for i := range mappings {
		if mappings[i].Scope == "/me" {
			mappings[i].Scope = personal
		}
	}

	return nil
}

// brainImportFileField is a refused field of one file of the import.
var brainImportFileField = regexp.MustCompile(`^files\[([0-9]{1,3})\]`)

// brainImportFields are the fields Brain named, each file's with its own
// path, since Brain's words never repeat what was sent.
func brainImportFields(fields []string, request *brainImportRequest) []string {
	named := make([]string, 0, len(fields))

	for _, field := range fields {
		if at := brainImportFileField.FindStringSubmatch(field); at != nil {
			if i, err := strconv.Atoi(at[1]); err == nil && i < len(request.Files) {
				field += " (" + terminalText(request.Files[i].Path) + ")"
			}
		}

		named = append(named, field)
	}

	return named
}

// brainImportError explains why Brain refused to replace entries: it names
// them, and says how to state that they were read. Only checked fields are shown.
func brainImportError(cmd *cobra.Command, err error, envName string, request *brainImportRequest) error {
	problem, ok := errors.AsType[*brainclient.Problem](err)
	if ok && (problem.Code == "invalid_import" || problem.Code == "invalid_request") && len(problem.Fields) > 0 {
		return exit.New(exit.Usage, "Brain refused the import, and nothing was imported; Brain names "+
			strings.Join(brainImportFields(problem.Fields, request), ", "))
	}

	if !ok || problem.Code != "revision_required" && problem.Code != "stale_revision" {
		return brainError(err, envName)
	}

	var message strings.Builder

	if problem.Code == "revision_required" {
		message.WriteString("Brain already has entries where this import would write, and it doesn't know that you " +
			"read them. Nothing was imported.")
	} else {
		message.WriteString("Entries that this import would replace changed since you read or imported them, here or " +
			"on another machine. Nothing was imported.")
	}

	unlisted := problem.EntriesUnlisted

	for _, entry := range problem.Entries {
		if !brainclient.ValidPath(entry.Path) || !brainclient.ValidID(entry.ItemID) {
			unlisted++

			continue
		}

		// A withdrawn entry has no path to read it at.
		target := entry.Path
		if entry.State == "retired" {
			target = entry.ItemID
		}

		message.WriteString("\n  " + commandHint(cmd, "hep brain show "+target))
	}

	if unlisted > 0 {
		message.WriteString("\n  and " + strconv.Itoa(unlisted) + " more")
	}

	message.WriteString("\nRead each one. To replace it with your file, import again with --if-match and the ETag it " +
		"prints; repeat --if-match for each entry.")

	return exit.New(exit.Conflict, message.String())
}
