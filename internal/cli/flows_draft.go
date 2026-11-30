package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/aymanbagabas/go-udiff"
	"github.com/bytedance/sonic"
	"github.com/hepdevorg/hepflows/client"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// flowsFileSuffix names a pulled draft: <slug>.flow.yaml.
const flowsFileSuffix = ".flow.yaml"

// flowsBase is what `hep flows pull` last wrote for a draft file, kept
// beside it as .<file>.hep: the Workflow, the draft revision and the source
// as pulled, the base of push's revision check and pull --merge.
type flowsBase struct {
	WorkflowID string `json:"workflow_id"`
	Slug       string `json:"slug"`
	Revision   int64  `json:"revision"`
	Source     string `json:"source"`
}

func flowsBasePath(file string) string {
	return filepath.Join(filepath.Dir(file), "."+filepath.Base(file)+".hep")
}

// path resolves name against the working directory.
func (r *flowsRun) path(name string) (string, error) {
	if filepath.IsAbs(name) || r.env.Getwd == nil {
		return name, nil
	}

	cwd, err := r.env.Getwd()
	if err != nil {
		return "", err
	}

	return filepath.Join(cwd, name), nil
}

func readFlowsBase(file string) (*flowsBase, error) {
	raw, err := os.ReadFile(flowsBasePath(file))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil //nolint:nilnil // no base: the file was not pulled here.
	}

	if err != nil {
		return nil, err
	}

	var base flowsBase
	if err = sonic.Unmarshal(raw, &base); err != nil || base.WorkflowID == "" {
		return nil, exit.New(exit.Usage, "the pull record "+filepath.Base(flowsBasePath(file))+
			" is damaged; pull the workflow again")
	}

	return &base, nil
}

// writeFlowsFile writes the draft file and its base record, each atomically.
func writeFlowsFile(file, content string, base flowsBase) error {
	if err := writeFileAtomic(file, []byte(content)); err != nil {
		return err
	}

	raw, err := sonic.Marshal(base)
	if err != nil {
		return err
	}

	return writeFileAtomic(flowsBasePath(file), raw)
}

// writeFileAtomic replaces path with body through a temporary file in its
// directory, keeping an existing file's mode (0644 for a new one).
func writeFileAtomic(path string, body []byte) error {
	mode := fs.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}

	_, err = tmp.Write(body)

	err = errors.Join(err, tmp.Chmod(mode), tmp.Close())
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}

	if err != nil {
		return errors.Join(err, os.Remove(tmp.Name()))
	}

	return nil
}

func (f flowsCommands) pull() *cobra.Command {
	var (
		merge, force bool
		output       string
	)

	cmd := f.command("pull ID", "Write the draft to ID.flow.yaml, with its revision", 1, 1,
		func(r *flowsRun, args []string) error {
			ctx := r.cmd.Context()

			w, err := r.workflow(ctx, args[0])
			if err != nil {
				return err
			}

			draft, err := r.api.GetDraft(ctx, w.ID)
			if err != nil {
				return err
			}

			name := output
			if name == "" {
				name = w.Slug + flowsFileSuffix
			}

			file, err := r.path(name)
			if err != nil {
				return err
			}

			return r.pullInto(file, name, w, draft, merge, force)
		})
	cmd.Flags().BoolVar(&merge, "merge", false, "Merge the draft's changes into your edited file")
	cmd.Flags().BoolVar(&force, "force", false, "Overwrite your edited file with the draft")
	cmd.Flags().StringVarP(&output, "file", "f", "", "Write to this file instead of ID.flow.yaml")
	cmd.MarkFlagsMutuallyExclusive("merge", "force")

	return cmd
}

// flowsPulled is pull's --json result.
type flowsPulled struct {
	File     string `json:"file"`
	Workflow string `json:"workflow"`
	Revision int64  `json:"revision"`
	Merged   bool   `json:"merged"`
}

func (r *flowsRun) pullInto(file, name string, w client.Workflow, draft client.Draft, merge, force bool) error {
	base := flowsBase{WorkflowID: w.ID, Slug: w.Slug, Revision: draft.Revision, Source: draft.Source}
	content, merged := draft.Source, false

	local, err := os.ReadFile(file) //nolint:gosec // G304: the draft file the person named.

	switch {
	case errors.Is(err, fs.ErrNotExist):
		if merge {
			return exit.New(exit.NotFound, "there is no "+name+" to merge into; pull without --merge")
		}
	case err != nil:
		return err
	case string(local) == draft.Source || force:
	default:
		previous, err := readFlowsBase(file)
		if err != nil {
			return err
		}

		edited := previous == nil || previous.WorkflowID != w.ID || string(local) != previous.Source
		if !edited {
			break
		}

		if !merge {
			return &apiFailure{
				code: exit.Conflict, problem: "local_changes",
				next: "hep flows pull " + terminalText(w.Slug) + " --merge",
				message: name + " has changes that are not pushed. Merge the draft into it: hep flows pull " +
					terminalText(w.Slug) + " --merge, or overwrite it: --force",
			}
		}

		if previous == nil || previous.WorkflowID != w.ID {
			return exit.New(exit.Usage, name+" was not pulled from this workflow here, so there is no base to "+
				"merge from; pull into another file with --file")
		}

		content, err = merge3(previous.Source, string(local), draft.Source)
		if err != nil {
			return &apiFailure{
				code: exit.Conflict, problem: "merge_conflict",
				message: fmt.Sprintf("Your changes and revision %d overlap at line %v; %s is unchanged. "+
					"Edit it by hand, then: hep flows push %s --force", draft.Revision, err, name, name),
			}
		}

		merged = true
	}

	if err = writeFlowsFile(file, content, base); err != nil {
		return err
	}

	if r.json() {
		return printJSON(r.cmd, flowsPulled{File: name, Workflow: w.Slug, Revision: draft.Revision, Merged: merged})
	}

	if merged {
		r.print("Merged revision %d into %s: no overlapping changes.\n", draft.Revision, name)
	} else {
		r.print("Wrote %s (draft revision %d)\n", name, draft.Revision)
	}

	return nil
}

// mergeConflict is the line of base where two edits overlap.
type mergeConflict int

func (c mergeConflict) Error() string { return strconv.Itoa(int(c)) }

// merge3 applies both ours' and theirs' line edits of base. Edits that
// overlap, or insert different lines at one place, are a mergeConflict;
// identical edits apply once.
func merge3(base, ours, theirs string) (string, error) {
	x, y := udiff.Lines(base, ours), udiff.Lines(base, theirs)
	all := make([]udiff.Edit, 0, len(x)+len(y))

	for _, a := range x {
		for _, b := range y {
			if a == b {
				continue
			}

			overlap := a.Start < b.End && b.Start < a.End
			sameInsert := a.Start == a.End && b.Start == b.End && a.Start == b.Start
			// An insertion inside the other's replaced range also overlaps.
			inside := (a.Start == a.End && b.Start < a.Start && a.Start < b.End) ||
				(b.Start == b.End && a.Start < b.Start && b.Start < a.End)

			if overlap || sameInsert || inside {
				return "", mergeConflict(strings.Count(base[:min(a.Start, b.Start)], "\n") + 1)
			}
		}

		all = append(all, a)
	}

	for _, b := range y {
		if !slices.Contains(x, b) {
			all = append(all, b)
		}
	}

	udiff.SortEdits(all)

	return udiff.Apply(base, all)
}

func (f flowsCommands) push() *cobra.Command {
	var force bool

	cmd := f.command("push FILE", "Save the draft; refuses a stale revision unless --force", 1, 1,
		func(r *flowsRun, args []string) error {
			ctx := r.cmd.Context()

			file, err := r.path(args[0])
			if err != nil {
				return err
			}

			source, base, w, err := r.draftFile(file, args[0])
			if err != nil {
				return err
			}

			revision := int64(0)
			if base != nil {
				revision = base.Revision
			}

			if force {
				current, err := r.api.GetDraft(ctx, w.ID)
				if err != nil {
					return err
				}

				revision = current.Revision
			} else if base == nil {
				return exit.New(exit.Usage, args[0]+" was not pulled here, so hep does not know its revision; "+
					"pull and merge, or replace the draft with --force")
			}

			draft, err := r.api.PutDraft(ctx, w.ID, source, revision, nil)
			if client.IsCode(err, "revision_conflict") {
				current := "a newer revision"
				if at := client.DetailsOf(err).CurrentRevision; at != nil {
					current = "revision " + strconv.FormatInt(*at, 10)
				}

				return &apiFailure{
					code: exit.Conflict, problem: "revision_conflict",
					next: "hep flows pull " + terminalText(w.Slug) + " --merge",
					message: fmt.Sprintf("The draft changed since you pulled it: %s (you have %d).\n"+
						"Pull and merge, or replace it with: hep flows push %s --force", current, revision, args[0]),
				}
			}

			if err != nil {
				return err
			}

			err = writeFlowsFile(file, source,
				flowsBase{WorkflowID: w.ID, Slug: w.Slug, Revision: draft.Revision, Source: source})
			if err != nil {
				return err
			}

			if r.json() {
				return printJSON(r.cmd, draft)
			}

			r.print("Draft saved: revision %d.\n", draft.Revision)

			if errs := countErrors(draft.Problems); errs != 0 {
				r.print("It has %s, so it cannot become a version yet: hep flows validate %s\n",
					plural(errs, "error"), args[0])
			}

			return nil
		})
	cmd.Flags().BoolVar(&force, "force", false, "Replace the draft even if it changed since you pulled it")

	return cmd
}

// draftFile reads a draft file and finds its Workflow: from its pull
// record, or else from its name (<slug>.flow.yaml).
func (r *flowsRun) draftFile(file, name string) (string, *flowsBase, client.Workflow, error) {
	raw, err := os.ReadFile(file) //nolint:gosec // G304: the draft file the person named.
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, client.Workflow{}, exit.New(exit.NotFound, "there is no file "+name)
	}

	if err != nil {
		return "", nil, client.Workflow{}, err
	}

	base, err := readFlowsBase(file)
	if err != nil {
		return "", nil, client.Workflow{}, err
	}

	ref, ok := strings.CutSuffix(filepath.Base(file), flowsFileSuffix)
	if base != nil {
		ref = base.WorkflowID
	} else if !ok {
		return "", nil, client.Workflow{}, exit.New(exit.Usage, name+" was not pulled here and is not named "+
			"<workflow>"+flowsFileSuffix+", so hep cannot tell its workflow")
	}

	w, err := r.workflow(r.cmd.Context(), ref)

	return string(raw), base, w, err
}

func (f flowsCommands) validate() *cobra.Command {
	return f.command("validate FILE|ID", "Validate a draft file or a workflow's draft without saving", 1, 1,
		func(r *flowsRun, args []string) error {
			ctx := r.cmd.Context()

			file, err := r.path(args[0])
			if err != nil {
				return err
			}

			var (
				source *string
				w      client.Workflow
				label  = args[0]
			)

			if _, statErr := os.Stat(file); statErr == nil {
				text, _, found, err := r.draftFile(file, args[0])
				if err != nil {
					return err
				}

				source, w = &text, found
			} else if w, err = r.workflow(ctx, args[0]); err != nil {
				return err
			}

			v, err := r.api.ValidateDraft(ctx, w.ID, source)
			if client.IsCode(err, "validation_failed") {
				return r.reportProblems(label, client.DetailsOf(err).Problems, false)
			}

			if err != nil {
				return err
			}

			if r.json() {
				return printJSON(r.cmd, v)
			}

			if err = r.reportProblems(label, v.Problems, false); err != nil {
				return err
			}

			r.print("Valid.\n")

			return nil
		})
}

// reportProblems prints validation problems in the validator's own words
// and, when any is an error, fails with the usage code. forVersion says
// the draft could not become a version.
func (r *flowsRun) reportProblems(label string, problems []client.ValidationProblem, forVersion bool) error {
	errs := countErrors(problems)

	if r.json() {
		if errs == 0 {
			return nil
		}

		if problems == nil {
			problems = []client.ValidationProblem{}
		}

		if err := printJSON(r.cmd, map[string]any{"valid": false, "problems": problems}); err != nil {
			return err
		}
	} else {
		for _, p := range problems {
			r.print("%s:%d:%d  %s  %s  %s\n  %s\n", label, p.Line, p.Column, terminalText(p.Severity),
				terminalText(p.Code), terminalText(p.Path), terminalText(p.Message))
		}
	}

	if errs == 0 {
		return nil
	}

	message := plural(errs, "error") + ". A draft with errors can be pushed but not turned into a version."
	if forVersion {
		message = "The draft has " + plural(errs, "error") + ", so it cannot become a version. Fix them and push."
	}

	return &apiFailure{code: exit.Usage, problem: "draft_invalid", message: message}
}

func countErrors(problems []client.ValidationProblem) int {
	n := 0

	for _, p := range problems {
		if p.Severity == "error" {
			n++
		}
	}

	return n
}

// plural is "1 error" or "2 errors".
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}

	return strconv.Itoa(n) + " " + noun + "s"
}
