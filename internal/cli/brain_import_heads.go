package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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
func (r *brainRun) importHeadsPath(env *Env, request *brainImportRequest) string {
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

	// XDG_STATE_HOME keeps them elsewhere, such as one place per machine.
	state := accountStateDir(env.accountHome())
	if dir := env.Source.Get("XDG_STATE_HOME"); filepath.IsAbs(dir) {
		state = filepath.Join(filepath.Clean(dir), "hep")
	}

	return filepath.Join(state, "brain", "imports", hex.EncodeToString(sum[:])+".json")
}

// readBrainImportHeads answers no heads when there are none hep can use: Brain
// then asks for those it needs.
func readBrainImportHeads(path string) brainImportHeads {
	heads := make(brainImportHeads)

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

// personalImportScope writes /me in mappings as the person's own scope,
// which Brain's imports name by its path.
func (r *brainRun) personalImportScope(cmd *cobra.Command, mappings []brainImportMapping) error {
	if !slices.ContainsFunc(mappings, func(m brainImportMapping) bool { return m.Scope == "/me" }) {
		return nil
	}

	entries, err := brainPages(cmd.Context(), r, "/v1/scopes", "scopes")
	if err != nil {
		return err
	}

	personal := ""

	for _, entry := range entries {
		var scope brainScope
		if sonic.Unmarshal(entry, &scope) == nil && scope.Kind == "person" && brainclient.ValidScope(scope.Path) {
			personal = scope.Path

			break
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

// brainImportError explains why Brain refused to replace entries: it names
// them, and says how to state that they were read. Only checked fields are shown.
func brainImportError(err error, envName string) error {
	problem, ok := errors.AsType[*brainclient.Problem](err)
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

		message.WriteString("\n  `hep brain show " + target + "`")
	}

	if unlisted > 0 {
		message.WriteString("\n  and " + strconv.Itoa(unlisted) + " more")
	}

	message.WriteString("\nRead each one. To replace it with your file, import again with --if-match and the ETag it " +
		"prints; repeat --if-match for each entry.")

	return exit.New(exit.Conflict, message.String())
}
